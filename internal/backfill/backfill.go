// Package backfill sends the metadata of sessions already on disk that no
// hook has read, for any harness: it holds the backfill lock, walks the
// harness's sessions newest first, queues each one's events, flushes about
// a batch at a time, waits out ingest backoff, and records where a paused
// run resumes. An adapter supplies only its sessions and how to queue one.
package backfill

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/gofrs/flock"

	"github.com/neo-tax/harness-plugins/internal/agent"
	"github.com/neo-tax/harness-plugins/internal/cursor"
	"github.com/neo-tax/harness-plugins/internal/enroll"
)

var (
	// ErrRunning means another backfill holds the backfill lock.
	ErrRunning = errors.New("a backfill is already running")
	// ErrCannotSend means the device is not enrolled or needs re-enrollment,
	// so a backfill would only fill the queue.
	ErrCannotSend = errors.New("this device cannot send yet; enroll it first")
)

// Session is one session's main transcript on disk and its modification
// time, by which sessions are ordered newest first.
type Session struct {
	Path string
	Mod  time.Time
}

// SortNewestFirst orders sessions newest first by modification time, then
// by path, as Source.Sessions lists them.
func SortNewestFirst(ss []Session) {
	sort.SliceStable(ss, func(i, j int) bool {
		if !ss[i].Mod.Equal(ss[j].Mod) {
			return ss[i].Mod.After(ss[j].Mod)
		}
		return ss[i].Path < ss[j].Path
	})
}

// Source is a harness's sessions on disk.
type Source interface {
	// Sessions lists every session's main transcript, newest first by
	// modification time, then by path, so a resume point's count of
	// sessions at its boundary names the same ones on the next run.
	Sessions() []Session
	// Queue emits a session's events into a, read from the start of its
	// transcripts, and returns how many it queued and the cursors those
	// transcripts would move to once queued.
	Queue(a *agent.Agent, s Session, deviceID string) (int, map[string]cursor.Cursor, error)
}

// Options configures a backfill.
type Options struct {
	DataDir string
	// HarnessName is the harness as engineers know it, for messages.
	HarnessName string
	// Again is how the engineer runs the backfill again, as it completes
	// "Run ... again later"; Claude Code's backfill skill when empty.
	Again string
	Now   func() time.Time
	HTTP  *http.Client
	Out   io.Writer
	// QueueLimit is how many bytes the queue may hold before the backfill
	// stops reading transcripts and waits for the queue to drain. Defaults
	// to half the queue cap, so the cap never evicts the newest sessions a
	// backfill queued first.
	QueueLimit int64
	// WaitBudget bounds the total time a backfill waits out ingest backoff
	// before it pauses. Defaults to 6 hours.
	WaitBudget time.Duration
	// Sleep waits for d or until ctx is done. Defaults to a timer; tests
	// replace it to advance a fake clock.
	Sleep func(ctx context.Context, d time.Duration) error
	// Restart ignores a paused backfill's resume point: every cursor is
	// reset and every transcript is read again, newest first.
	Restart bool
}

// DefaultWaitBudget is how long a backfill waits out ingest backoff, in
// total, before it pauses.
const DefaultWaitBudget = 6 * time.Hour

// minRetry is the shortest wait between flushes while the queue is over its
// limit: when no backoff is recorded, a hook holds the flush lock.
const minRetry = 5 * time.Second

// flushEvery is roughly one ingest batch of queued events.
const flushEvery = 256 << 10

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// waitResult is how a wait for the queue to drain ended.
type waitResult int

const (
	drained waitResult = iota
	waitNeedsEnrollment
	waitBudgetSpent
	waitCanceled
)

// Run emits events for every session src lists that the agent has not
// read, newest first, from the beginning, flushing as it goes. A session
// whose main transcript has a cursor was read by a hook or an earlier
// backfill, which queued its events, so it is skipped and its cursor kept;
// o.Restart resets every cursor and reads every session again. A run that
// follows a paused one resumes after the sessions the paused run queued,
// unless o.Restart is set. It runs as its own command, never under a hook.
//
// @spec: event-queue-and-backfill#backfill-scope
// @spec: event-queue-and-backfill#backfill-lock
// @spec: event-queue-and-backfill#backfill-command
// @spec: event-queue-and-backfill#backfill-idempotent-server-side
// @spec: event-queue-and-backfill#backfill-waits-out-backoff
// @spec: event-queue-and-backfill#backfill-resumes-after-pause
func Run(ctx context.Context, o Options, src Source) error {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Out == nil {
		o.Out = io.Discard
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if o.WaitBudget == 0 {
		o.WaitBudget = DefaultWaitBudget
	}
	if o.Sleep == nil {
		o.Sleep = sleepCtx
	}
	if err := Check(o.DataDir); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(o.DataDir, "backfill.lock"))
	ok, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !ok {
		return ErrRunning
	}
	defer lock.Unlock()

	a := agent.New(o.DataDir)
	a.Queue.Now = o.Now
	dev, _ := enroll.Load(o.DataDir)
	if _, err := enroll.Client(o.DataDir, o.HTTP); err != nil {
		return ErrCannotSend
	}
	if o.QueueLimit == 0 {
		o.QueueLimit = a.Queue.Cap / 2
	}
	// The client is rebuilt for each flush, so a login during the backfill
	// is picked up instead of the replaced key being used (and rejected).
	lastSize := a.Queue.Size()
	flush := func() {
		defer func() { lastSize = a.Queue.Size() }()
		client, err := enroll.Client(o.DataDir, o.HTTP)
		if err != nil {
			return
		}
		fctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()
		a.Queue.Flush(fctx, client)
	}
	// waitBelow flushes until the queue holds at most limit bytes, sleeping
	// until each recorded next-attempt time, for at most the wait budget
	// across the whole run.
	var waited time.Duration
	waitBelow := func(limit int64) waitResult {
		for {
			if a.Queue.NeedsEnrollment() {
				return waitNeedsEnrollment
			}
			if a.Queue.Size() <= limit {
				return drained
			}
			if ctx.Err() != nil {
				return waitCanceled
			}
			d := max(a.Queue.State().NextAttemptAt.Sub(o.Now()), minRetry)
			if waited+d > o.WaitBudget {
				return waitBudgetSpent
			}
			agent.Logf(o.DataDir, "backfill waiting %ds for the ingest backoff", int(d/time.Second))
			if o.Sleep(ctx, d) != nil {
				return waitCanceled
			}
			waited += d
			flush()
		}
	}

	prev, _ := ReadStatus(o.DataDir)
	// A resume point is left by a paused run, or by one that was killed
	// after queuing some sessions; a finished run clears it.
	resume := prev.Resume
	if o.Restart {
		resume = nil
	}
	status := Status{StartedAt: o.Now().UTC(), Resume: resume}
	store := cursor.Open(o.DataDir)
	if o.Restart {
		if err := withCursorLock(store, store.Reset); err != nil {
			return err
		}
	} else if resume != nil {
		// The sessions already queued keep the cursors the paused run
		// recorded; the ones after the resume point are read unless a hook
		// has read them since.
		status.Sessions, status.Events = prev.Sessions, prev.Events
		fmt.Fprintln(o.Out, "Resuming the paused backfill.")
	}
	writeStatus(o.DataDir, status)

	sessions := src.Sessions()
	if resume != nil {
		sessions = after(sessions, *resume)
	}
	// @spec: event-queue-and-backfill#backfill-skips-read-transcripts
	if !o.Restart {
		sessions = unread(sessions, store.All())
	}
	count, events := status.Sessions, status.Events
	// Cursors were reset, or the sessions left have none, so transcripts
	// are read from the start; the moves are recorded once per flushed
	// batch rather than per session.
	pending := map[string]cursor.Cursor{}
	commit := func() {
		if len(pending) == 0 {
			return
		}
		if err := withCursorLock(store, func() error { return store.Merge(pending) }); err != nil {
			agent.Logf(o.DataDir, "backfill cursor update failed: %s", agent.ErrClass(err))
		}
		pending = map[string]cursor.Cursor{}
	}
	// done is the resume point after the sessions queued so far.
	done := resume
	finish := func(paused bool) {
		commit()
		status.Sessions, status.Events, status.Paused, status.FinishedAt = count, events, paused, o.Now().UTC()
		status.Resume = nil
		if paused {
			status.Resume = done
		}
		writeStatus(o.DataDir, status)
	}
	again := o.Again
	if again == "" {
		again = "neo-tax:backfill"
	}
	pause := func(result waitResult) error {
		finish(true)
		switch result {
		case waitNeedsEnrollment:
			return ErrCannotSend
		case waitCanceled:
			return ctx.Err()
		}
		fmt.Fprintf(o.Out, "Backfilled %d sessions (%d events), then paused after waiting %s in total for Neo.Tax to accept events. Run %s again later to continue where this one stopped.\n", count, events, waited, again)
		return nil
	}
	// A queue already over its limit, such as the one a paused run left,
	// drains before more is read.
	if a.Queue.Size() > o.QueueLimit {
		flush()
		if r := waitBelow(o.QueueLimit); r != drained {
			return pause(r)
		}
	}
	for _, s := range sessions {
		if ctx.Err() != nil {
			return pause(waitCanceled)
		}
		n, moves, err := src.Queue(a, s, dev.DeviceID)
		if err != nil {
			agent.Logf(o.DataDir, "backfill transcript failed: %s", agent.ErrClass(err))
		}
		for p, c := range moves {
			pending[p] = c
		}
		if n > 0 {
			count++
			events += n
		}
		if done == nil || !s.Mod.Equal(done.Boundary) {
			done = &ResumePoint{Boundary: s.Mod}
		}
		done.AtBoundary++
		// Flush about a batch at a time: once a batch has been queued since
		// the last flush, whether or not that flush drained the queue.
		size := a.Queue.Size()
		lastSize = min(lastSize, size) // a hook may have drained the queue since
		if size-lastSize < min(flushEvery, o.QueueLimit) {
			continue
		}
		flush()
		commit()
		// Record progress, so a run killed from here on resumes rather
		// than starts over.
		status.Sessions, status.Events, status.Resume = count, events, done
		writeStatus(o.DataDir, status)
		// Reading on while the queue is over its limit would only push it
		// to the cap, so wait out the backoff first.
		if r := waitBelow(o.QueueLimit); r != drained {
			return pause(r)
		}
	}
	flush()
	switch r := waitBelow(0); r {
	case drained:
		finish(false)
		fmt.Fprintf(o.Out, "Backfilled %d sessions (%d events).\n", count, events)
	case waitBudgetSpent:
		// Every session is queued; hooks send the rest.
		finish(false)
		fmt.Fprintf(o.Out, "Backfilled %d sessions (%d events). Neo.Tax is not accepting events right now, so some are still queued; they are sent as you keep using %s.\n", count, events, o.HarnessName)
	default:
		return pause(r)
	}
	return nil
}

// after returns the sessions a paused backfill had not yet queued: those
// modified before the resume point's boundary, and those modified at it
// beyond the first AtBoundary. Sessions modified after the boundary were
// queued by the paused run, or have been written since it reset their
// cursors, in which case the hook that wrote them read them from the start.
func after(ss []Session, r ResumePoint) []Session {
	var out []Session
	at := 0
	for _, s := range ss {
		switch {
		case s.Mod.After(r.Boundary):
			continue
		case s.Mod.Equal(r.Boundary):
			at++
			if at <= r.AtBoundary {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

// unread is the sessions with no cursor on their main transcript: those no
// hook or earlier backfill has read. A session's subagent transcripts are
// read with its main one, so the main transcript's cursor decides.
func unread(ss []Session, cursors map[string]cursor.Cursor) []Session {
	var out []Session
	for _, s := range ss {
		if _, ok := cursors[s.Path]; !ok {
			out = append(out, s)
		}
	}
	return out
}

// Status is the last backfill's progress, kept in backfill.json. Sessions
// and Events count from the start of the full run a resumed run continues.
type Status struct {
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	Sessions   int       `json:"sessions"`
	Events     int       `json:"events"`
	Paused     bool      `json:"paused,omitempty"`
	// Resume is where the next backfill continues this one: set while a
	// run is in progress and when it pauses, nil once it finishes or when
	// it had queued nothing, so the next run starts over.
	Resume *ResumePoint `json:"resume,omitempty"`
}

// ResumePoint marks how far a paused backfill got through the sessions,
// newest first, without naming any of them: every session modified after
// Boundary was queued, and so were the first AtBoundary of those modified
// at it, in path order.
type ResumePoint struct {
	Boundary   time.Time `json:"boundary"`
	AtBoundary int       `json:"at_boundary"`
}

func writeStatus(dataDir string, s Status) {
	b, _ := json.Marshal(s)
	tmp := filepath.Join(dataDir, "backfill.json.tmp")
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, filepath.Join(dataDir, "backfill.json"))
	}
}

// ReadStatus returns the last backfill's status.
func ReadStatus(dataDir string) (Status, error) {
	var s Status
	b, err := os.ReadFile(filepath.Join(dataDir, "backfill.json"))
	if err != nil {
		return s, err
	}
	return s, json.Unmarshal(b, &s)
}

// Check reports whether a backfill can run now: the device is enrolled and
// accepted, and no other backfill holds the lock.
func Check(dataDir string) error {
	if _, err := enroll.Load(dataDir); err != nil {
		return ErrCannotSend
	}
	if agent.New(dataDir).Queue.NeedsEnrollment() {
		return ErrCannotSend
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	l := flock.New(filepath.Join(dataDir, "backfill.lock"))
	ok, err := l.TryLock()
	if err != nil {
		return err
	}
	if !ok {
		return ErrRunning
	}
	return l.Unlock()
}

func withCursorLock(store *cursor.Store, fn func() error) error {
	unlock, err := store.Lock()
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}
