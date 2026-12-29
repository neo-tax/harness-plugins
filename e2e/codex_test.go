package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neo-tax/harness-plugins/internal/backfill"
	"github.com/neo-tax/harness-plugins/internal/queue"
)

const codexFixture = "../internal/adapter/codex/testdata/fixtures/synthetic-0.177.3"

// codexWorld is a world whose rollouts live in a Codex sessions tree.
type codexWorld struct {
	*world
	home    string // CODEX_HOME
	session string
}

func newCodexWorld(t *testing.T) *codexWorld {
	w := &codexWorld{world: newWorld(t), home: t.TempDir(), session: "01a2aaaa-0000-7000-8000-000000000001"}
	// Runs before the temp dirs are removed: the detached agent processes
	// hooks start outlive them, and may still be writing.
	t.Cleanup(w.settle)
	return w
}

// settle waits until nothing in the data directory has changed for half a
// second, so the detached agent processes have finished.
func (w *codexWorld) settle() {
	deadline := time.Now().Add(15 * time.Second)
	var last time.Time
	stable := time.Now()
	for time.Now().Before(deadline) && time.Since(stable) < 500*time.Millisecond {
		var newest time.Time
		filepath.Walk(w.dataDir(), func(_ string, fi os.FileInfo, err error) error {
			if err == nil && fi.ModTime().After(newest) {
				newest = fi.ModTime()
			}
			return nil
		})
		if !newest.Equal(last) {
			last, stable = newest, time.Now()
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// writeRollouts puts the synthetic fixture's rollouts in the sessions tree.
func (w *codexWorld) writeRollouts() {
	day := filepath.Join(w.home, "sessions", "2026", "12", "12")
	os.MkdirAll(day, 0o755)
	names, _ := filepath.Glob(filepath.Join(codexFixture, "rollout-*.jsonl"))
	for _, n := range names {
		b, _ := os.ReadFile(n)
		os.WriteFile(filepath.Join(day, filepath.Base(n)), b, 0o600)
		if strings.Contains(n, w.session) {
			w.transcript = filepath.Join(day, filepath.Base(n))
		}
	}
}

// login enrolls the Codex device and waits for the backfill login starts.
func (w *codexWorld) login() {
	w.t.Helper()
	before := time.Now()
	if out, code := w.agent("et\n", "login", "--harness", "codex", "--server", w.url, "--token-stdin", "--email", "e@example.com"); code != 0 {
		w.t.Fatalf("login exit %d: %s", code, out)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		st, err := backfill.ReadStatus(w.dataDir())
		if err == nil && st.StartedAt.After(before.Add(-time.Second)) && !st.FinishedAt.IsZero() {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatal("backfill after login did not finish")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// env runs the agent as Codex runs a managed hook: no plugin variables, the
// data directory found from CODEX_HOME.
func (w *codexWorld) env() []string {
	var env []string
	for _, kv := range w.world.env() {
		if !strings.HasPrefix(kv, "NEO_TAX_DATA_DIR=") {
			env = append(env, kv)
		}
	}
	return append(env, "CODEX_HOME="+w.home)
}

func (w *codexWorld) dataDir() string {
	return filepath.Join(w.home, "plugins", "data", "neo-tax-neo-tax-plugins")
}

func (w *codexWorld) agent(stdin string, args ...string) (string, int) {
	w.t.Helper()
	cmd := exec.Command(agentBin, args...)
	cmd.Env = w.env()
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		w.t.Fatal(err)
	}
	return stdout.String() + stderr.String(), code
}

// hook runs a Codex hook and checks it returns at once, silently.
func (w *codexWorld) hook(name string, extra map[string]any) {
	w.t.Helper()
	p := map[string]any{"session_id": w.session, "transcript_path": w.transcript, "cwd": w.repo, "hook_event_name": name,
		"model": "gpt-5.5", "last_assistant_message": "Acme"}
	for k, v := range extra {
		p[k] = v
	}
	b, _ := json.Marshal(p)
	start := time.Now()
	out, code := w.agent(string(b), "hook", "--harness", "codex", name)
	if code != 0 || out != "" {
		w.t.Fatalf("hook %s: exit %d output %q", name, code, out)
	}
	if d := time.Since(start); d > 2*time.Second {
		w.t.Fatalf("hook %s took %s", name, d)
	}
}

// waitFor polls the fake ingest until it has recorded n events.
func (w *codexWorld) waitFor(n int) []map[string]any {
	w.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		got := w.recorded()
		if len(got) >= n || time.Now().After(deadline) {
			return got
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A Codex session's hooks, as managed hooks run them, hand off to detached
// agent processes that deliver opened, its turns (subagent's included), and
// closed.
// @spec: test-and-release#end-to-end-against-fake-ingest
// @spec: codex-adapter#hooks-hand-off
// @spec: codex-adapter#hook-command-shape
func TestCodexSessionLifecycle(t *testing.T) {
	w := newCodexWorld(t)
	w.login()
	w.writeRollouts()
	w.hook("SessionStart", map[string]any{"source": "startup"})
	if k := kinds(w.waitFor(1)); k != "opened" {
		t.Fatalf("after SessionStart: %s", k)
	}
	w.hook("Stop", map[string]any{"turn_id": "turn-2"})
	w.waitFor(5)
	w.hook("SessionEnd", map[string]any{"reason": "other"})
	got := w.waitFor(6)
	if k := kinds(got); k != "opened,turn,turn,turn,turn,closed" {
		t.Fatalf("recorded %s", k)
	}
	for _, e := range got {
		if e["harness"] != "codex" || e["session_id"] != w.session || e["device_id"] == "" {
			t.Fatalf("envelope %v", e)
		}
	}
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), "Acme") || strings.Contains(string(b), w.repo) {
		t.Fatal("content reached an event")
	}
	if _, err := os.Stat(filepath.Join(w.dataDir(), "device.json")); err != nil {
		t.Fatalf("device not in the Codex data directory: %v", err)
	}
}

// Sessions already on disk when the engineer enrolls are backfilled by the
// detached backfill login starts: opened and turns, no close.
// @spec: codex-adapter#backfill-after-login
// @spec: codex-adapter#backfill-sessions
func TestCodexBackfillAfterLogin(t *testing.T) {
	w := newCodexWorld(t)
	w.writeRollouts()
	w.login()
	got := w.recorded()
	byID := map[string][]string{}
	for _, e := range got {
		id := e["session_id"].(string)
		byID[id] = append(byID[id], strings.TrimPrefix(e["event_kind"].(string), "session."))
	}
	if k := strings.Join(byID[w.session], ","); k != "opened,turn,turn,turn,turn" {
		t.Fatalf("backfilled %s", k)
	}
	if len(byID) != 2 {
		t.Fatalf("sessions %v", byID)
	}
}

// A hook returns at once even when Neo.Tax stalls, because the detached
// agent, not the hook's own process, flushes; when that flush times out,
// the turns stay queued for a later flush, with a backoff recorded.
// @spec: codex-adapter#hooks-hand-off
func TestCodexHookReturnsWhileIngestStalls(t *testing.T) {
	w := newCodexWorld(t)
	w.login()
	w.writeRollouts()
	w.hook("SessionStart", map[string]any{"source": "startup"})
	w.waitFor(1)
	w.fault("stall", 1)
	w.hook("Stop", map[string]any{"turn_id": "turn-2"}) // fails if it takes 2s
	q := queue.New(w.dataDir())
	// The stalled flush gives up after 15s.
	deadline := time.Now().Add(25 * time.Second)
	for q.State().NextAttemptAt.IsZero() {
		if time.Now().After(deadline) {
			t.Fatal("the stalled flush never gave up")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !q.SessionIDs()[w.session] {
		t.Fatalf("the session's turns are not queued after the stalled flush: %v", q.SessionIDs())
	}
	// Clear the backoff; the next hook's flush sends every queued turn.
	if err := q.Enrolled(); err != nil {
		t.Fatal(err)
	}
	w.hook("Stop", map[string]any{"turn_id": "turn-2"})
	if k := kinds(w.waitFor(5)); k != "opened,turn,turn,turn,turn" {
		t.Fatalf("recorded %s", k)
	}
}
