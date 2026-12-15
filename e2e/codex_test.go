package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	return w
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
	if out, code := w.agent("et\n", "login", "--harness", "codex", "--server", w.url, "--token-stdin", "--email", "e@example.com"); code != 0 {
		t.Fatalf("login exit %d: %s", code, out)
	}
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
