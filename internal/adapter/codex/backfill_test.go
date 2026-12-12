package codex_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/neo-tax/harness-plugins/internal/adapter/codex"
)

// codexHome lays out a Codex home with every fixture: the synthetic
// session (a main rollout, its guardian's, and another session's) and the
// real exec session under sessions/, the real tui session compressed under
// its day, and the Desktop session archived. Beside them sit files a
// backfill must skip.
func codexHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	put := func(fixture, dir string, compressed bool) {
		names, _ := filepath.Glob(filepath.Join("testdata/fixtures", fixture, "rollout-*.jsonl"))
		os.MkdirAll(filepath.Join(home, dir), 0o755)
		for _, n := range names {
			b, _ := os.ReadFile(n)
			dst := filepath.Join(home, dir, filepath.Base(n))
			os.WriteFile(dst, b, 0o644)
			if compressed {
				compress(t, dst)
			}
		}
	}
	put("synthetic-0.177.3", "sessions/2026/12/12", false)
	put("real-exec-0.172.0", "sessions/2026/12/10", false)
	put("real-tui-0.163.0", "sessions/2026/11/10", true)
	put("real-desktop-guardian-0.171.0", "archived_sessions", false)
	main, _ := filepath.Glob(filepath.Join(home, "sessions/2026/12/12/*000000000003.jsonl"))
	b, _ := os.ReadFile(main[0])
	// A copy under a name Codex never writes, and one whose name names
	// another thread.
	os.WriteFile(filepath.Join(home, "sessions/2026/12/12/rollout-my notes.jsonl"), b, 0o644)
	os.WriteFile(filepath.Join(home, "sessions/2026/12/12/rollout-2026-12-12T11-00-00-01a2aaaa-0000-7000-8000-00000000000f.jsonl"), b, 0o644)
	return home
}

func (h *hookEnv) backfill(home string) error {
	return codex.Backfill(context.Background(), codex.BackfillOptions{
		DataDir: h.data, Home: home, AgentVersion: "0.1.0", Now: func() time.Time { return h.now },
		HTTP: &http.Client{Timeout: 5 * time.Second},
	})
}

// bySession groups recorded events by session id, as event kinds.
func bySession(evs []map[string]any) map[string]string {
	out := map[string][]string{}
	for _, e := range evs {
		id := e["session_id"].(string)
		out[id] = append(out[id], strings.TrimPrefix(e["event_kind"].(string), "session."))
	}
	flat := map[string]string{}
	for id, k := range out {
		flat[id] = strings.Join(k, ",")
	}
	return flat
}

// @spec: codex-adapter#backfill-sessions
// @spec: codex-adapter#backfill-main-rollouts-only
// @spec: codex-adapter#backfill-no-close
// @spec: codex-adapter#compressed-rollouts-read
func TestBackfillSendsEveryMainRollout(t *testing.T) {
	h := newHookEnv(t, true)
	home := codexHome(t)
	if err := h.backfill(home); err != nil {
		t.Fatal(err)
	}
	got := bySession(h.recorded())
	want := map[string]string{
		"01a2aaaa-0000-7000-8000-000000000001": "opened,turn,turn,turn,turn", // with its guardian's turn
		"01a2aaaa-0000-7000-8000-000000000003": "opened,turn",
		"01a261c3-ba01-7ac2-84b4-6499aa3aa0ad": "opened,turn,turn,turn",
		"01a1c7fe-7e70-7731-bad2-036be1560f65": "opened,turn,turn,turn,turn,turn,turn",
		"01a25d36-8ed0-7330-ac4c-e3623a54989e": "opened" + strings.Repeat(",turn", 76),
	}
	var ids []string
	for id := range got {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if len(got) != len(want) {
		t.Fatalf("sessions %v", ids)
	}
	for id, k := range want {
		if got[id] != k {
			t.Errorf("%s: %s, want %s", id, got[id], k)
		}
	}
	// A second run finds every session read.
	n := len(h.recorded())
	if err := h.backfill(home); err != nil {
		t.Fatal(err)
	}
	if m := len(h.recorded()); m != n {
		t.Fatalf("second backfill sent %d more", m-n)
	}
}

// A session a hook already read is left to the hook.
// @spec: codex-adapter#backfill-sessions
func TestBackfillSkipsSessionsHooksRead(t *testing.T) {
	h := newHookEnv(t, true)
	home := codexHome(t)
	main, _ := filepath.Glob(filepath.Join(home, "sessions/2026/12/12/*000000000001.jsonl"))
	h.rollout = main[0]
	h.run("Stop", nil)
	before := len(h.recorded())
	if err := h.backfill(home); err != nil {
		t.Fatal(err)
	}
	if k := bySession(h.recorded()[before:])[h.session]; k != "" {
		t.Fatalf("backfill re-sent the hook's session: %s", k)
	}
}

// @spec: codex-adapter#backfill-opened-from-session-meta
func TestBackfillOpenedFromSessionMeta(t *testing.T) {
	h := newHookEnv(t, true)
	if err := h.backfill(codexHome(t)); err != nil {
		t.Fatal(err)
	}
	for _, e := range h.recorded() {
		if e["session_id"] != h.session {
			continue
		}
		if e["branch"] != "rollout-branch" || e["head_sha"] != "1111111111111111111111111111111111111111" {
			t.Errorf("%s: branch %v head %v", e["event_kind"], e["branch"], e["head_sha"])
		}
		if e["event_kind"] != "session.opened" {
			continue
		}
		want := map[string]any{"started_at": "2026-12-12T18:00:00Z", "entrypoint": "codex_exec", "source": nil, "harness_version": "0.177.3", "harness": "codex"}
		for k, v := range want {
			if e[k] != v {
				t.Errorf("%s = %v, want %v", k, e[k], v)
			}
		}
		if r, _ := e["repo"].(map[string]any); r["owner"] != "example-org" || r["name"] != "repo-1" {
			t.Errorf("repo %v", e["repo"])
		}
	}
}

// A fork's rollout records the thread it was forked from.
// @spec: codex-adapter#backfill-opened-from-session-meta
func TestBackfillOpensForkAsFork(t *testing.T) {
	h := newHookEnv(t, true)
	home := codexHome(t)
	main, _ := filepath.Glob(filepath.Join(home, "sessions/2026/12/12/*000000000003.jsonl"))
	b, _ := os.ReadFile(main[0])
	os.WriteFile(main[0], []byte(strings.Replace(string(b), `"source":"cli"`, `"source":"cli","forked_from_id":"01a2aaaa-0000-7000-8000-000000000001"`, 1)), 0o644)
	if err := h.backfill(home); err != nil {
		t.Fatal(err)
	}
	for _, e := range h.recorded() {
		if e["event_kind"] == "session.opened" && e["session_id"] == "01a2aaaa-0000-7000-8000-000000000003" && e["source"] != "fork" {
			t.Fatalf("source %v", e["source"])
		}
	}
}
