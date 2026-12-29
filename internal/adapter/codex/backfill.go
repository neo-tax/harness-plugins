package codex

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/neo-tax/harness-plugins/contract"
	"github.com/neo-tax/harness-plugins/internal/adapter"
	"github.com/neo-tax/harness-plugins/internal/agent"
	"github.com/neo-tax/harness-plugins/internal/backfill"
	"github.com/neo-tax/harness-plugins/internal/cursor"
	"github.com/neo-tax/harness-plugins/internal/gitident"
)

// BackfillOptions configures a backfill of Codex sessions.
type BackfillOptions struct {
	DataDir      string
	Home         string // Codex's home directory; Home() when empty
	AgentVersion string
	Now          func() time.Time
	HTTP         *http.Client
	Out          io.Writer
	// QueueLimit, WaitBudget, Sleep, and Restart are backfill.Options'.
	QueueLimit int64
	WaitBudget time.Duration
	Sleep      func(ctx context.Context, d time.Duration) error
	Restart    bool
	// Again is how the engineer runs the backfill again, for messages.
	Again string
}

// Home is Codex's home directory: $CODEX_HOME, or ~/.codex.
func Home() string {
	if d := os.Getenv("CODEX_HOME"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".codex")
}

// Backfill sends every Codex session on disk that the agent has not read,
// through the shared backfill driver.
//
// @spec: codex-adapter#backfill-sessions
func Backfill(ctx context.Context, o BackfillOptions) error {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Home == "" {
		o.Home = Home()
	}
	return backfill.Run(ctx, backfill.Options{
		DataDir: o.DataDir, HarnessName: "Codex", Again: o.Again, Now: o.Now, HTTP: o.HTTP, Out: o.Out,
		QueueLimit: o.QueueLimit, WaitBudget: o.WaitBudget, Sleep: o.Sleep, Restart: o.Restart,
	}, &rolloutsOnDisk{o: o})
}

// rolloutsOnDisk is the Codex sessions under a Codex home.
type rolloutsOnDisk struct {
	o         BackfillOptions
	subagents map[string][]subagent // by session id
}

// Sessions lists every main rollout, live and archived, by the .jsonl path
// it was written as, and indexes every subagent rollout by its session in
// the same pass, reading each rollout's first line once.
//
// @spec: codex-adapter#backfill-main-rollouts-only
func (r *rolloutsOnDisk) Sessions() []backfill.Session {
	r.subagents = map[string][]subagent{}
	var out []backfill.Session
	seen := map[string]bool{}
	for _, dir := range []string{"sessions", "archived_sessions"} {
		filepath.WalkDir(filepath.Join(r.o.Home, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !rolloutName.MatchString(d.Name()) {
				return nil
			}
			path := strings.TrimSuffix(p, ".zst")
			if seen[path] {
				return nil
			}
			seen[path] = true
			m, ok := readMeta(path)
			if !ok || m.ID == "" {
				return nil
			}
			if m.SessionID != m.ID {
				r.subagents[m.SessionID] = append(r.subagents[m.SessionID], subagent{path: path, thread: m.ID})
				return nil
			}
			if threadFromName(path) != m.ID {
				return nil
			}
			s := backfill.Session{Path: path}
			if fi, err := d.Info(); err == nil {
				s.Mod = fi.ModTime().UTC()
			}
			out = append(out, s)
			return nil
		})
	}
	backfill.SortNewestFirst(out)
	return out
}

// Queue queues a past session's session.opened and every turn in its
// rollouts. Its git state is the one its rollout recorded at its start.
//
// @spec: codex-adapter#backfill-opened-from-session-meta
// @spec: codex-adapter#backfill-no-close
func (r *rolloutsOnDisk) Queue(a *agent.Agent, s backfill.Session, deviceID string) (int, map[string]cursor.Cursor, error) {
	m, ok := readMeta(s.Path)
	if !ok {
		return 0, nil, nil
	}
	git := gitident.Identity{Repo: gitident.ParseRemoteURL(m.Git.RepositoryURL), Branch: nonEmpty(m.Git.Branch), HeadSHA: nonEmpty(m.Git.CommitHash)}
	ctx := Context{adapter.Context{DeviceID: deviceID, AgentVersion: r.o.AgentVersion, SessionID: m.ID, Now: r.o.Now(), Git: git}}
	res, moves, err := tailWith(ctx, s.Path, nil, r.subagents[m.ID])
	if err != nil {
		agent.Logf(r.o.DataDir, "backfill rollout read failed: %s", agent.ErrClass(err))
	}
	var source *string
	if m.ForkedFrom != "" {
		source = nonEmpty("fork")
	}
	// @spec: session-event-wire-contract#opened-before-turns
	opened := contract.NewOpened(ctx.envelope(m.CLIVersion), contract.OpenedFields{
		StartedAt:  m.Timestamp.UTC(),
		Entrypoint: nonEmpty(m.Originator),
		Source:     source,
		Repo:       git.Repo,
		Branch:     git.Branch,
		HeadSHA:    git.HeadSHA,
	})
	events := append([]any{opened}, res.Events...)
	if err := a.Emit(events...); err != nil {
		return 0, nil, err
	}
	return len(events), moves, nil
}
