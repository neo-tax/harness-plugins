package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/neo-tax/harness-plugins/contract"
	"github.com/neo-tax/harness-plugins/internal/adapter"
	"github.com/neo-tax/harness-plugins/internal/agent"
	"github.com/neo-tax/harness-plugins/internal/backfill"
	"github.com/neo-tax/harness-plugins/internal/cursor"
	"github.com/neo-tax/harness-plugins/internal/gitident"
)

// BackfillOptions configures a backfill of Claude Code sessions.
type BackfillOptions struct {
	DataDir      string
	ConfigDir    string // Claude Code's config directory; ConfigDir() when empty
	AgentVersion string
	Now          func() time.Time
	HTTP         *http.Client
	Out          io.Writer
	// QueueLimit, WaitBudget, Sleep, and Restart are backfill.Options'.
	QueueLimit int64
	WaitBudget time.Duration
	Sleep      func(ctx context.Context, d time.Duration) error
	Restart    bool
}

// ConfigDir is Claude Code's configuration directory: $CLAUDE_CONFIG_DIR, or
// ~/.claude.
func ConfigDir() string {
	if d := os.Getenv("CLAUDE_CONFIG_DIR"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude")
}

// Backfill sends every Claude Code session on disk that the agent has not
// read, through the shared backfill driver.
func Backfill(ctx context.Context, o BackfillOptions) error {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.ConfigDir == "" {
		o.ConfigDir = ConfigDir()
	}
	return backfill.Run(ctx, backfill.Options{
		DataDir: o.DataDir, HarnessName: "Claude Code", Now: o.Now, HTTP: o.HTTP, Out: o.Out,
		QueueLimit: o.QueueLimit, WaitBudget: o.WaitBudget, Sleep: o.Sleep, Restart: o.Restart,
	}, &sessionsOnDisk{o: o})
}

// sessionsOnDisk is the Claude Code sessions under the config directory's
// projects/.
type sessionsOnDisk struct {
	o     BackfillOptions
	forks map[string]map[string]bool
}

// Sessions lists the main transcripts. Forks are found across every one of
// them, before a resume point drops some, since a fork's parent may already
// have been queued.
func (s *sessionsOnDisk) Sessions() []backfill.Session {
	ts := mainTranscripts(filepath.Join(s.o.ConfigDir, "projects"))
	s.forks = findForks(ts)
	return ts
}

func (s *sessionsOnDisk) Queue(a *agent.Agent, t backfill.Session, deviceID string) (int, map[string]cursor.Cursor, error) {
	return backfillOne(a, t.Path, deviceID, s.forks[t.Path], s.o)
}

// mainTranscripts lists every session's main transcript under projects/,
// newest first by modification time, then by path.
//
// Older Claude Code builds wrote subagent transcripts beside the main ones
// as agent-<id>.jsonl; newer builds put them under <session>/subagents/,
// which tailWith reads. The legacy files are skipped rather than attached to
// their parent through the sessionId on their lines: the hook path never
// reads them, no fixture covers that format, and backfilling one on its own
// would open a session named agent-<id> and count its turns as main-thread
// turns.
//
// A transcript's file name becomes its session id, so only files named as
// Claude Code names them, a UUID, are read. Anything else under projects/
// (a hand-made copy, a renamed backup) is skipped rather than sending its
// file name in an event. The legacy agent-<id>.jsonl files fail the same
// check.
//
// @spec: session-event-wire-contract#subagent-turns-belong-to-parent
// @spec: event-queue-and-backfill#backfill-session-id-from-harness
func mainTranscripts(projectsDir string) []backfill.Session {
	all, _ := filepath.Glob(filepath.Join(projectsDir, "*", "*.jsonl"))
	var ts []backfill.Session
	for _, p := range all {
		if !isSessionID(sessionIDOf(p)) {
			continue
		}
		t := backfill.Session{Path: p}
		if fi, err := os.Stat(p); err == nil {
			t.Mod = fi.ModTime().UTC()
		}
		ts = append(ts, t)
	}
	// Ties are broken by path so that a resume point's count of transcripts
	// at its boundary names the same ones on the next run.
	backfill.SortNewestFirst(ts)
	return ts
}

// sessionStart is what a backfill knows about how a past session began. Cwd
// is read only to find the repository; it never reaches an event.
type sessionStart struct {
	// UUID is the session's first line uuid. A fork's transcript begins
	// with copies of its parent's lines, uuids included, so a fork and its
	// parent share it.
	UUID       string    `json:"uuid"`
	Timestamp  time.Time `json:"timestamp"`
	Cwd        string    `json:"cwd"`
	GitBranch  string    `json:"gitBranch"`
	Entrypoint string    `json:"entrypoint"`
	Version    string    `json:"version"`
}

func readSessionStart(path string) (sessionStart, bool) {
	f, err := os.Open(path)
	if err != nil {
		return sessionStart{}, false
	}
	defer f.Close()
	var out sessionStart
	found := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	// These fields appear in a session's first lines; look a bounded way
	// past the first timestamped line rather than parse the whole file.
	lookahead := 50
	for sc.Scan() {
		if found {
			if lookahead == 0 {
				break
			}
			lookahead--
		}
		var s sessionStart
		if json.Unmarshal(sc.Bytes(), &s) != nil || s.Timestamp.IsZero() {
			continue
		}
		if out.UUID == "" {
			out.UUID = s.UUID
		}
		if !found {
			uuid := out.UUID
			out, found = s, true
			if uuid != "" {
				out.UUID = uuid
			}
		}
		if out.Cwd == "" {
			out.Cwd = s.Cwd
		}
		if out.GitBranch == "" {
			out.GitBranch = s.GitBranch
		}
		if out.Entrypoint == "" {
			out.Entrypoint = s.Entrypoint
		}
		if out.Version == "" {
			out.Version = s.Version
		}
		if out.Cwd != "" && out.GitBranch != "" && out.Entrypoint != "" && out.Version != "" && out.UUID != "" {
			break
		}
	}
	return out, found
}

// backfillOne queues a past session's session.opened and every turn and
// pull-request link in its transcripts. The session's repository comes from
// its working directory as it is today; branches come from the transcript,
// and head_sha is null because the commit at the time is unknown.
func backfillOne(a *agent.Agent, path, deviceID string, copied map[string]bool, o BackfillOptions) (int, map[string]cursor.Cursor, error) {
	start, ok := readSessionStart(path)
	if !ok {
		return 0, nil, nil
	}
	git := gitident.Identify(start.Cwd)
	sessionID := sessionIDOf(path)
	ctx := Context{Context: adapter.Context{DeviceID: deviceID, AgentVersion: o.AgentVersion, SessionID: sessionID, Now: o.Now()}, copied: copied}
	var source *string
	if copied != nil {
		source = nonEmpty("fork")
	}

	res, moves, err := tailWith(ctx, path, nil)
	if err != nil {
		// Keep what was read; moves holds only the transcripts read
		// successfully.
		agent.Logf(o.DataDir, "backfill transcript read failed: %s", agent.ErrClass(err))
	}
	// The session.opened goes ahead of the session's turns, so the server
	// knows the session's rank before it sees any turn it shares.
	// @spec: session-event-wire-contract#opened-before-turns
	opened := contract.NewOpened(ctx.envelope(start.Version), contract.OpenedFields{
		StartedAt:  start.Timestamp.UTC(),
		Entrypoint: nonEmpty(start.Entrypoint),
		Source:     source,
		Repo:       git.Repo,
		Branch:     nonEmpty(start.GitBranch),
	})
	events := append([]any{opened}, res.Events...)
	// The close carries the version the session ended on, as SessionEnd's
	// does; the read's cursor holds the last one the transcript recorded.
	endVersion := start.Version
	if v := moves[path].Version; v != "" {
		endVersion = v
	}
	// Side usage is the session totals less every turn in the transcript,
	// copies included, as at SessionEnd.
	if c, ok := backfillClose(ctx, path, endVersion, append(append([]any(nil), res.Events...), res.CopiedTurns...), err); ok {
		events = append(events, c)
	}
	if err := a.Emit(events...); err != nil {
		return 0, nil, err
	}
	return len(events), moves, nil
}

// backfillClose is a past session's session.closed, when its transcript
// ends with current session totals: a clean exit. It carries the side usage
// no turn reports, computed from the session's turns as read, and is
// timestamped from the transcript so a re-run sends the same event. A read
// that failed for any of the session's transcripts left turns out, and
// subtracting too few would over-report, so it gets no close.
//
// @spec: event-queue-and-backfill#backfill-closes-ended-sessions
func backfillClose(ctx Context, path, version string, turns []any, readErr error) (contract.Closed, bool) {
	if readErr != nil {
		return contract.Closed{}, false
	}
	totals, ok := currentTotals(path)
	if !ok {
		return contract.Closed{}, false
	}
	side := lessTurns(totals, turns)
	ended, err := latestTimestamp(path)
	if err != nil || ended.IsZero() {
		return contract.Closed{}, false
	}
	return contract.NewClosed(ctx.envelope(version), contract.ClosedFields{EndedAt: ended.UTC(), SideUsage: side}), true
}

func sessionIDOf(path string) string {
	base := filepath.Base(path)
	return base[:len(base)-len(filepath.Ext(base))]
}

// isSessionID reports whether s has the shape of a Claude Code session id:
// a UUID in its canonical lowercase hyphenated form.
func isSessionID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
				return false
			}
		}
	}
	return true
}

// findForks finds the forks among a backfill's transcripts and, for each,
// the uuids of the lines Claude Code copied into it from the sessions it
// was forked from. Claude Code marks neither a fork nor its copies, but a
// copy keeps its line's uuid, so a fork shares its first line's uuid with
// its parent. Among transcripts that share one, a transcript all of whose
// lines another also has is the earlier (a parent that stopped once
// forked); otherwise the earlier is the one whose first timestamped line
// is earlier, since a fork opens with its own start lines, timestamped
// after the copies that follow them. Each later transcript is a fork of
// the earlier ones, and its copies are the lines it shares with them.
// Only transcripts that share a first line are read in full.
//
// @spec: event-queue-and-backfill#backfill-skips-fork-copies
func findForks(ts []backfill.Session) map[string]map[string]bool {
	type member struct {
		path  string
		start time.Time
		lines map[string]bool
	}
	byFirst := map[string][]*member{}
	for _, t := range ts {
		if st, ok := readSessionStart(t.Path); ok && st.UUID != "" {
			byFirst[st.UUID] = append(byFirst[st.UUID], &member{path: t.Path, start: st.Timestamp})
		}
	}
	forks := map[string]map[string]bool{}
	for _, group := range byFirst {
		if len(group) < 2 {
			continue
		}
		for _, m := range group {
			m.lines = lineUUIDs(m.path)
		}
		// only counts a's lines that b lacks.
		only := func(a, b *member) int {
			n := 0
			for u := range a.lines {
				if !b.lines[u] {
					n++
				}
			}
			return n
		}
		sort.SliceStable(group, func(i, j int) bool {
			a, b := group[i], group[j]
			ai, bi := only(a, b), only(b, a)
			switch {
			case ai == 0 && bi > 0:
				return true
			case bi == 0 && ai > 0:
				return false
			case !a.start.Equal(b.start):
				return a.start.Before(b.start)
			}
			return a.path < b.path
		})
		earlier := map[string]bool{}
		for i, m := range group {
			if i > 0 {
				copied := map[string]bool{}
				for u := range m.lines {
					if earlier[u] {
						copied[u] = true
					}
				}
				forks[m.path] = copied
			}
			for u := range m.lines {
				earlier[u] = true
			}
		}
	}
	return forks
}

// lineUUIDs is the set of line uuids in a transcript.
func lineUUIDs(path string) map[string]bool {
	out := map[string]bool{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 256<<10)
	for {
		raw, err := r.ReadBytes('\n')
		var l struct {
			UUID string `json:"uuid"`
		}
		if len(raw) > 0 && json.Unmarshal(raw, &l) == nil && l.UUID != "" {
			out[l.UUID] = true
		}
		if err != nil {
			return out
		}
	}
}
