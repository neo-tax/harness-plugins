package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/neo-tax/harness-plugins/contract"
	"github.com/neo-tax/harness-plugins/internal/adapter"
	"github.com/neo-tax/harness-plugins/internal/agent"
	"github.com/neo-tax/harness-plugins/internal/cursor"
	"github.com/neo-tax/harness-plugins/internal/enroll"
	"github.com/neo-tax/harness-plugins/internal/gitident"
)

// Hooks are the Codex hooks the plugin and the managed hooks files register.
//
// @spec: codex-adapter#hook-set
var Hooks = []string{"SessionStart", "Stop", "SessionEnd"}

// hookPayload is the subset of a hook payload the adapter reads. Fields that
// carry model output (last_assistant_message) have no field here, so they
// are reduced away before anything leaves the hook's own process.
//
// @spec: codex-adapter#payload-reduced-before-handoff
// @spec: field-allowlist#content-bearing-payloads-reduced
type hookPayload struct {
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	Source         string `json:"source,omitempty"`
	Reason         string `json:"reason,omitempty"`
}

// maxPayload bounds how much of a hook payload is read: Stop's carries the
// last assistant message, which can be long.
const maxPayload = 16 << 20

// ReducePayload reads a Codex hook payload and returns it reduced to the
// fields the adapter reads, for the hook to hand to the detached agent
// process. It reports false for a payload that is not JSON or names no
// session.
//
// @spec: codex-adapter#payload-reduced-before-handoff
func ReducePayload(r io.Reader) ([]byte, bool) {
	p, ok := readPayload(r)
	if !ok {
		return nil, false
	}
	b, err := json.Marshal(p)
	return b, err == nil
}

// readPayload decodes the fields of a hook payload the adapter reads; a
// payload without a session id is unreadable.
func readPayload(r io.Reader) (hookPayload, bool) {
	var p hookPayload
	err := json.NewDecoder(io.LimitReader(r, maxPayload)).Decode(&p)
	return p, err == nil && p.SessionID != ""
}

// IsHook reports whether name is one of the hooks the adapter handles.
func IsHook(name string) bool {
	for _, h := range Hooks {
		if h == name {
			return true
		}
	}
	return false
}

// CursorWait is how long a hook waits for another hook's rollout read.
var CursorWait = 10 * time.Second

// HookOptions configures one hook invocation.
type HookOptions struct {
	DataDir      string
	AgentVersion string
	Now          func() time.Time
	HTTP         *http.Client
	FlushTimeout time.Duration
}

// RunHook does a Codex hook's work: it reads the session's new rollout
// tail, queues the events, and flushes the queue. It runs in the detached
// process a hook starts, never in the hook's own, since Codex kills async
// hooks at shutdown and waits on synchronous ones. It never returns an
// error for bad input or a failed flush; those go to the agent log.
//
// @spec: codex-adapter#hooks-hand-off
// @spec: event-queue-and-backfill#flush-on-every-hook
func RunHook(ctx context.Context, name string, stdin io.Reader, o HookOptions) (err error) {
	defer func() {
		if r := recover(); r != nil {
			agent.Logf(o.DataDir, "hook=%s harness=codex panic", name)
			err = nil
		}
	}()
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.FlushTimeout == 0 {
		o.FlushTimeout = 20 * time.Second
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 15 * time.Second}
	}
	if !IsHook(name) {
		return nil
	}
	p, ok := readPayload(stdin)
	if !ok {
		agent.Logf(o.DataDir, "hook=%s harness=codex unreadable payload", name)
		return nil
	}
	a := agent.New(o.DataDir)
	a.Queue.Now = o.Now
	if err := emit(a, name, p, o); err != nil {
		agent.Logf(o.DataDir, "hook=%s harness=codex emit failed: %s", name, agent.ErrClass(err))
	}
	a.Queue.PruneDeadLetters()
	if client, err := enroll.Client(o.DataDir, o.HTTP); err == nil {
		fctx, cancel := context.WithTimeout(ctx, o.FlushTimeout)
		defer cancel()
		res, err := a.Queue.Flush(fctx, client)
		if err != nil || res.Failed || res.NeedsEnrollment {
			agent.Logf(o.DataDir, "hook=%s harness=codex flush sent=%d failed=%v needs_enrollment=%v", name, res.Sent, res.Failed, res.NeedsEnrollment)
		}
	}
	return nil
}

func emit(a *agent.Agent, name string, p hookPayload, o HookOptions) error {
	// An ephemeral thread has no rollout, so it can never have turns; its
	// hooks send nothing rather than an empty session. The hook still
	// flushes what other sessions queued.
	// @spec: codex-adapter#no-rollout-no-events
	if p.TranscriptPath == "" {
		return nil
	}
	dev, _ := enroll.Load(o.DataDir) // events queue before enrollment; device_id is stamped at send
	git := gitident.Identify(p.Cwd)
	ctx := Context{adapter.Context{DeviceID: dev.DeviceID, AgentVersion: o.AgentVersion, SessionID: p.SessionID, Now: o.Now(), Git: git}}

	// The cursor lock serializes rollout reads and the dropped count. When
	// another hook holds it too long, opened and closed are still emitted,
	// carrying no count, and a skipped tail is read by the session's next
	// hook. SessionEnd has no next hook, so it waits three times as long.
	// Neither wait delays the engineer: this runs detached.
	store := cursor.Open(o.DataDir)
	wait := CursorWait
	if name == "SessionEnd" {
		wait *= 3
	}
	unlock, lockErr := store.LockWithin(wait)
	locked := lockErr == nil
	if locked {
		defer unlock()
	} else {
		agent.Logf(o.DataDir, "hook=%s harness=codex cursor lock busy; rollout tail deferred", name)
	}

	var events []any
	commit := func() error { return nil }
	var dropped, carried int64
	if locked {
		dropped = a.Queue.State().DroppedEvents
	}
	m, _ := readMeta(p.TranscriptPath)
	version := m.CLIVersion
	if v := store.Get(p.TranscriptPath).Version; v != "" {
		version = v
	}
	switch name {
	case "SessionStart":
		// @spec: codex-adapter#opened-on-session-start
		// @spec: session-event-wire-contract#opened-before-turns
		events = append(events, contract.NewOpened(ctx.envelope(version), contract.OpenedFields{
			StartedAt:     ctx.Now.UTC(),
			Entrypoint:    nonEmpty(m.Originator),
			Source:        nonEmpty(p.Source),
			Repo:          git.Repo,
			Branch:        git.Branch,
			HeadSHA:       git.HeadSHA,
			DroppedEvents: dropped,
		}))
		carried = dropped
	case "Stop", "SessionEnd":
		if locked {
			res, err := TailEvents(ctx, p.TranscriptPath, store)
			if err != nil {
				agent.Logf(o.DataDir, "hook=%s harness=codex rollout read failed: %s", name, agent.ErrClass(err))
			}
			if res.ParseFailures > 0 {
				agent.Logf(o.DataDir, "hook=%s harness=codex parse_failures=%d harness_version=%s", name, res.ParseFailures, version)
			}
			events, commit = res.Events, res.Commit
		}
		if name == "SessionEnd" {
			// @spec: codex-adapter#closed-on-session-end
			events = append(events, contract.NewClosed(ctx.envelope(version), contract.ClosedFields{
				EndedAt: ctx.Now.UTC(), Reason: nonEmpty(p.Reason), DroppedEvents: dropped,
			}))
			carried = dropped
		}
	}
	if err := a.Emit(events...); err != nil {
		return err
	}
	return errors.Join(commit(), a.Queue.ConsumeDropped(carried))
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
