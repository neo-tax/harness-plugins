package codex_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/neo-tax/harness-plugins/internal/adapter/codex"
	"github.com/neo-tax/harness-plugins/internal/enroll"
	"github.com/neo-tax/harness-plugins/internal/fakeingest"
)

type hookEnv struct {
	t       *testing.T
	data    string
	repo    string
	rollout string
	session string
	srv     *httptest.Server
	now     time.Time
}

func newHookEnv(t *testing.T, enrolled bool) *hookEnv {
	t.Helper()
	h := &hookEnv{t: t, data: t.TempDir(), repo: t.TempDir(), now: time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC)}
	h.srv = httptest.NewServer(fakeingest.New(fakeingest.Options{}))
	t.Cleanup(h.srv.Close)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "none"))
	for _, args := range [][]string{
		{"init", "-q", "-b", "hook-branch"},
		{"remote", "add", "origin", "git@github.com:Neo-Tax/Harness-Plugins.git"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = h.repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	h.rollout, h.session = copyFixture(t, syntheticDir)
	if enrolled {
		err := enroll.Login(context.Background(), enroll.Options{DataDir: h.data, Server: h.srv.URL, Token: "t", Email: "e@example.com", Harness: codex.Harness, AgentVersion: "v"})
		if err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func (h *hookEnv) payload(name string, extra map[string]any) []byte {
	base := map[string]any{"session_id": h.session, "transcript_path": h.rollout, "cwd": h.repo, "hook_event_name": name}
	for k, v := range extra {
		base[k] = v
	}
	b, _ := json.Marshal(base)
	return b
}

func (h *hookEnv) run(name string, extra map[string]any) error {
	h.t.Helper()
	return codex.RunHook(context.Background(), name, bytes.NewReader(h.payload(name, extra)), codex.HookOptions{
		DataDir: h.data, AgentVersion: "0.1.0", Now: func() time.Time { return h.now },
		HTTP: &http.Client{Timeout: 5 * time.Second},
	})
}

func (h *hookEnv) recorded() []map[string]any {
	resp, err := http.Get(h.srv.URL + "/_fake/events")
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out []map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return out
}

func kinds(evs []map[string]any) []string {
	var out []string
	for _, e := range evs {
		out = append(out, e["event_kind"].(string))
	}
	return out
}

// @spec: codex-adapter#hook-set
func TestHookSet(t *testing.T) {
	if got := strings.Join(codex.Hooks, ","); got != "SessionStart,Stop,SessionEnd" {
		t.Fatalf("hooks %s", got)
	}
}

// @spec: codex-adapter#opened-on-session-start
// @spec: codex-adapter#rollout-version-recorded
func TestSessionStartEmitsOpened(t *testing.T) {
	h := newHookEnv(t, true)
	if err := h.run("SessionStart", map[string]any{"source": "resume", "model": "gpt-5.5"}); err != nil {
		t.Fatal(err)
	}
	got := h.recorded()
	if len(got) != 1 {
		t.Fatalf("recorded %v", kinds(got))
	}
	o := got[0]
	dev, _ := enroll.Load(h.data)
	want := map[string]any{
		"event_kind": "session.opened", "source": "resume", "entrypoint": "codex_exec", "branch": "hook-branch",
		"session_id": h.session, "device_id": dev.DeviceID,
		"harness": "codex", "harness_version": "0.177.3", "started_at": "2026-12-12T20:00:00Z", "dropped_events": float64(0),
	}
	for k, v := range want {
		if o[k] != v {
			t.Errorf("%s = %v, want %v", k, o[k], v)
		}
	}
	if r, _ := o["repo"].(map[string]any); r["owner"] != "neo-tax" || r["name"] != "harness-plugins" {
		t.Errorf("repo %v", o["repo"])
	}
}

// An ephemeral thread has no rollout: its hooks still open and close it.
// @spec: codex-adapter#no-rollout-no-turns
func TestNoRolloutStillOpensAndCloses(t *testing.T) {
	h := newHookEnv(t, true)
	h.run("SessionStart", map[string]any{"source": "startup", "transcript_path": nil})
	h.run("Stop", map[string]any{"transcript_path": nil})
	h.run("SessionEnd", map[string]any{"reason": "other", "transcript_path": nil})
	got := h.recorded()
	if k := strings.Join(kinds(got), ","); k != "session.opened,session.closed" {
		t.Fatalf("%s", k)
	}
	if got[0]["harness_version"] != nil || got[0]["entrypoint"] != nil {
		t.Fatalf("%v", got[0])
	}
}

// @spec: codex-adapter#turns-from-rollout-tail
// @spec: codex-adapter#subagent-rollouts-scanned
func TestStopEmitsNewTurns(t *testing.T) {
	h := newHookEnv(t, true)
	h.run("Stop", map[string]any{"turn_id": "turn-2", "stop_hook_active": false})
	if got := kinds(h.recorded()); len(got) != 4 {
		t.Fatalf("after Stop: %v", got)
	}
	f, _ := os.OpenFile(h.rollout, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"timestamp":"2026-12-12T18:05:00.000Z","type":"token_usage_record","payload":{"thread_id":"` + h.session + `","turn_id":"turn-3","response_id":"resp_4","usage":{"input_tokens":5,"cached_input_tokens":0,"output_tokens":1}}}` + "\n")
	f.Close()
	h.run("Stop", nil)
	got := h.recorded()
	if len(got) != 5 || got[4]["message_id"] != "resp_4" || got[4]["model"] != "gpt-5.5" {
		t.Fatalf("after second Stop: %v", got)
	}
}

// @spec: codex-adapter#closed-on-session-end
func TestSessionEndEmitsTurnsThenClosed(t *testing.T) {
	h := newHookEnv(t, true)
	h.run("SessionEnd", map[string]any{"reason": "other"})
	got := h.recorded()
	k := kinds(got)
	if len(k) != 5 || k[4] != "session.closed" {
		t.Fatalf("%v", k)
	}
	c := got[4]
	if c["reason"] != "other" || c["ended_at"] != "2026-12-12T20:00:00Z" || c["side_usage"] != nil || c["harness_version"] != "0.177.3" {
		t.Fatalf("%v", c)
	}
}

// @spec: codex-adapter#payload-reduced-before-handoff
// @spec: codex-adapter#content-never-read-into-events
func TestPayloadContentNeverWrittenOrSent(t *testing.T) {
	h := newHookEnv(t, true)
	http.Post(h.srv.URL+"/_fake/faults", "application/json", strings.NewReader(`{"mode":"server_error","count":10}`))
	h.run("Stop", map[string]any{"last_assistant_message": "the Acme secret plan", "permission_mode": "default"})
	h.run("SessionEnd", map[string]any{"reason": "other"})
	filepath.WalkDir(h.data, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(p)
		for _, s := range []string{"Acme", h.repo, filepath.Dir(h.rollout)} {
			if bytes.Contains(b, []byte(s)) && !(strings.HasSuffix(p, "cursors.json") && s == filepath.Dir(h.rollout)) {
				t.Errorf("%s contains %q", filepath.Base(p), s)
			}
		}
		return nil
	})
}

// The hook's own process passes on only the fields the detached process
// reads.
// @spec: codex-adapter#payload-reduced-before-handoff
func TestReducePayload(t *testing.T) {
	h := newHookEnv(t, false)
	in := h.payload("Stop", map[string]any{"last_assistant_message": "Acme", "model": "gpt-5.5", "turn_id": "t", "source": "startup", "reason": "other"})
	out, ok := codex.ReducePayload(bytes.NewReader(in))
	if !ok {
		t.Fatal("not reduced")
	}
	var got map[string]any
	json.Unmarshal(out, &got)
	want := map[string]any{"session_id": h.session, "transcript_path": h.rollout, "cwd": h.repo, "source": "startup", "reason": "other"}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if _, ok := codex.ReducePayload(strings.NewReader(`{"cwd":"/x"}`)); ok {
		t.Error("a payload without a session id was reduced")
	}
}

// Before enrollment, hooks queue events and make no request.
func TestNotEnrolledQueuesWithoutFlushing(t *testing.T) {
	h := newHookEnv(t, false)
	if err := h.run("SessionStart", map[string]any{"source": "startup"}); err != nil {
		t.Fatal(err)
	}
	if got := h.recorded(); len(got) != 0 {
		t.Fatalf("sent before enrollment: %v", kinds(got))
	}
}
