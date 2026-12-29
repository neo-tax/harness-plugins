package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neo-tax/harness-plugins/internal/enroll"
	"github.com/neo-tax/harness-plugins/internal/fakeingest"
)

// @spec: device-enrollment#interactive-enrollment
func TestLoginCommand(t *testing.T) {
	var started string
	var restarted bool
	startBackfill = func(_, d string, restart bool) error { started, restarted = d, restart; return nil }
	srv := httptest.NewServer(fakeingest.New(fakeingest.Options{}))
	defer srv.Close()
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	if code := run([]string{"login", "--data-dir", dir, "--server", srv.URL, "--token-stdin", "--email", "e@example.com"}, strings.NewReader("t\n"), &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	out.Reset()
	if code := run([]string{"login", "--data-dir", dir, "--server", srv.URL, "--token-stdin", "--email", "e@example.com"}, strings.NewReader("t\n"), &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if _, err := enroll.Load(dir); err != nil {
		t.Fatal(err)
	}
	if started != dir || restarted {
		t.Fatalf("backfill started for %q (restart %v)", started, restarted)
	}
	// @spec: event-queue-and-backfill#backfill-command
	if code := run([]string{"backfill", "--data-dir", dir, "--background", "--restart"}, nil, &out, &errOut); code != 0 || !restarted {
		t.Fatalf("backfill --restart: exit %d, restart %v: %s", code, restarted, errOut.String())
	}
}

// Run by a harness, with no terminal, login collects the token in the
// browser form and names the terminal command as the alternative.
// @spec: device-enrollment#interactive-enrollment
// @spec: device-enrollment#browser-terminal-alternative
func TestLoginWithoutTerminalUsesTheBrowserForm(t *testing.T) {
	t.Setenv("NEO_TAX_NO_BROWSER", "")
	startBackfill = func(string, string, bool) error { return nil }
	srv := httptest.NewServer(fakeingest.New(fakeingest.Options{}))
	defer srv.Close()
	dir := t.TempDir()
	opened := make(chan string, 1)
	openURL = func(u string) error { opened <- u; return nil }
	defer func() { openURL = enroll.OpenBrowser }()
	go func() {
		u := <-opened
		resp, err := http.PostForm(u, url.Values{"token": {"t"}, "email": {"other"}, "email_other": {"e@example.com"}})
		if err == nil {
			resp.Body.Close()
		}
	}()
	var out, errOut bytes.Buffer
	if code := run([]string{"login", "--data-dir", dir, "--server", srv.URL}, strings.NewReader("t\n"), &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), " login --harness claude-code --data-dir ") || !strings.Contains(out.String(), " --server "+srv.URL) {
		t.Errorf("no terminal command for this server:\n%s", out.String())
	}
	if d, err := enroll.Load(dir); err != nil || d.Email != "e@example.com" {
		t.Fatalf("%+v %v", d, err)
	}
}

func TestVersion(t *testing.T) {
	var out bytes.Buffer
	if run([]string{"version"}, nil, &out, &out) != 0 || strings.TrimSpace(out.String()) != Version {
		t.Fatal(out.String())
	}
}

// The enrollment token is never an argument, where ps and shell history
// would keep it: --token does not exist, and --token-stdin reads it from a
// pipe.
// @spec: device-enrollment#token-never-on-argv
func TestLoginTakesTheTokenOnlyFromStdin(t *testing.T) {
	srv := httptest.NewServer(fakeingest.New(fakeingest.Options{}))
	defer srv.Close()
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	if code := run([]string{"login", "--data-dir", dir, "--server", srv.URL, "--token", "t", "--email", "e@example.com"}, strings.NewReader(""), &out, &errOut); code != 2 {
		t.Fatalf("--token accepted: exit %d", code)
	}
	if code := run([]string{"login", "--data-dir", dir, "--server", srv.URL, "--token-stdin", "--email", "e@example.com"}, strings.NewReader("\n"), &out, &errOut); code != 2 {
		t.Fatalf("empty piped token: exit %d", code)
	}
	if _, err := enroll.Load(dir); err == nil {
		t.Fatal("enrolled without a token")
	}
}

// @spec: session-list#sessions-command
func TestSessionsCommand(t *testing.T) {
	config, data := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	proj := filepath.Join(config, "projects", "-p")
	os.MkdirAll(proj, 0o700)
	id := "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	os.WriteFile(filepath.Join(proj, id+".jsonl"), []byte(`{"type":"user","timestamp":"2026-11-20T09:00:00Z","gitBranch":"feat-x","message":{"content":"hi"}}
{"type":"ai-title","aiTitle":"Fix the\tthing","sessionId":"`+id+`"}
`), 0o600)
	var out, errOut bytes.Buffer
	if code := run([]string{"sessions", "--data-dir", data}, nil, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "LAST ACTIVE") {
		t.Fatalf("output %q", out.String())
	}
	if f := strings.Fields(lines[1]); len(f) < 7 || f[2] != id || f[3] != "unread" || f[4] != "feat-x" || strings.Join(f[5:], " ") != "Fix the thing" {
		t.Errorf("row %q", lines[1])
	}
	if code := run([]string{"sessions", "--limit", "-1"}, nil, &out, &errOut); code != 2 {
		t.Errorf("--limit -1 exit %d", code)
	}
	os.RemoveAll(proj)
	out.Reset()
	run([]string{"sessions", "--data-dir", data}, nil, &out, &errOut)
	if !strings.Contains(out.String(), "No Claude Code sessions") {
		t.Errorf("empty output %q", out.String())
	}
}

// The harness reads stdout as the headers, so on success it holds exactly
// one JSON object, and on failure nothing at all.
// @spec: claude-code-telemetry-export#otel-headers-command
func TestOtelHeadersCommand(t *testing.T) {
	startBackfill = func(string, string, bool) error { return nil }
	srv := httptest.NewServer(fakeingest.New(fakeingest.Options{}))
	defer srv.Close()
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	if code := run([]string{"otel-headers", "--data-dir", dir}, nil, &out, &errOut); code != 1 || out.Len() != 0 {
		t.Fatalf("not enrolled: exit %d, stdout %q", code, out.String())
	}
	if !strings.Contains(errOut.String(), "not enrolled") {
		t.Fatalf("stderr %q", errOut.String())
	}
	if code := run([]string{"login", "--data-dir", dir, "--server", srv.URL, "--token-stdin", "--email", "e@example.com"}, strings.NewReader("t\n"), &out, &errOut); code != 0 {
		t.Fatalf("login: exit %d: %s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"otel-headers", "--data-dir", dir}, nil, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var h map[string]string
	if err := json.Unmarshal(out.Bytes(), &h); err != nil {
		t.Fatalf("stdout %q: %v", out.String(), err)
	}
	if len(h) != 1 || !strings.HasPrefix(h["Authorization"], "Bearer ntc_") {
		t.Fatalf("headers %v", h)
	}
	if errOut.Len() != 0 {
		t.Fatalf("stderr on success: %q", errOut.String())
	}
	log, _ := os.ReadFile(filepath.Join(dir, "agent.log"))
	if strings.Contains(string(log), strings.TrimPrefix(h["Authorization"], "Bearer ")) {
		t.Fatal("the credential reached agent.log")
	}
}

// @spec: managed-gateway-key#gateway-key-command
// @spec: managed-gateway-key#refusals-reported
// @spec: managed-gateway-key#terminal-enrollment
func TestGatewayKeyCommand(t *testing.T) {
	previousStartBackfill := startBackfill
	t.Cleanup(func() { startBackfill = previousStartBackfill })
	startBackfill = func(string, string, bool) error { return nil }
	fake := fakeingest.New(fakeingest.Options{})
	srv := httptest.NewServer(fake)
	defer srv.Close()
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	checkEnrollmentFailure := func(reason string) {
		t.Helper()
		out.Reset()
		errOut.Reset()
		if code := run([]string{"gateway-key", "--data-dir", dir}, nil, &out, &errOut); code != 1 || out.Len() != 0 {
			t.Fatalf("exit %d, stdout %q", code, out.String())
		}
		if !strings.Contains(errOut.String(), reason) || !strings.Contains(errOut.String(), "login --harness claude-code --data-dir ") {
			t.Fatalf("stderr %q", errOut.String())
		}
	}
	checkEnrollmentFailure("not enrolled")
	if code := run([]string{"login", "--data-dir", dir, "--server", srv.URL, "--token-stdin", "--email", "e@example.com"}, strings.NewReader("t\n"), &out, &errOut); code != 0 {
		t.Fatalf("login: exit %d: %s", code, errOut.String())
	}
	out.Reset()
	errOut.Reset()
	if code := run([]string{"gateway-key", "--data-dir", dir}, nil, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	key := out.String()
	if !strings.HasPrefix(key, "sk-or-v1-fake-") || strings.ContainsAny(key, " \n") {
		t.Fatalf("stdout %q, want the key alone", key)
	}
	if errOut.Len() != 0 {
		t.Fatalf("stderr on success: %q", errOut.String())
	}
	fake.DeleteGatewayKey(key)
	resp, err := http.Post(srv.URL+"/_fake/faults", "application/json", strings.NewReader(`{"mode":"unauthorized"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("setting fake ingest fault: HTTP %d", resp.StatusCode)
	}
	checkEnrollmentFailure("refused this device's key")
	checkEnrollmentFailure("must enroll again")
	log, err := os.ReadFile(filepath.Join(dir, "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), key) {
		t.Fatal("the Gateway key reached agent.log")
	}
	if strings.Contains(string(log), dir) || strings.Contains(string(log), "login --harness") {
		t.Fatal("the terminal command reached agent.log")
	}
}

// Only a launcher-named binary in a bin directory names a data directory;
// a go install or Homebrew bin does not.
// @spec: claude-code-telemetry-export#stable-helper-path
func TestLauncherDataDir(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	for exe, want := range map[string]string{
		filepath.Join(data, "bin", "neo-tax-agent-v1.2.3"):     data,
		filepath.Join(data, "bin", "neo-tax-agent-v1.2.3.exe"): data,
		filepath.Join(data, "bin", "neo-tax-agent"):            "",
		filepath.Join(data, "libexec", "neo-tax-agent-v1.2.3"): "",
		filepath.Join(data, "bin", "other-v1.2.3"):             "",
	} {
		if got := launcherDataDir(exe); got != want {
			t.Errorf("launcherDataDir(%q) = %q, want %q", exe, got, want)
		}
	}
}

// A Codex hook reduces its payload, hands it to a detached agent process,
// prints nothing, and exits 0, so Codex neither waits on the read and flush
// nor feeds any output to the model.
// @spec: codex-adapter#hook-command-shape
// @spec: codex-adapter#hooks-hand-off
// @spec: codex-adapter#payload-reduced-before-handoff
// @spec: codex-adapter#one-data-dir
func TestCodexHookHandsOff(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("NEO_TAX_DATA_DIR", "")
	t.Setenv("CLAUDE_PLUGIN_DATA", filepath.Join(t.TempDir(), "claude"))
	var gotDir, gotName string
	var gotPayload []byte
	orig := startHook
	startHook = func(harness, dataDir, name string, payload []byte) error {
		if harness != "codex" {
			t.Errorf("harness %q", harness)
		}
		gotDir, gotName, gotPayload = dataDir, name, payload
		return nil
	}
	t.Cleanup(func() { startHook = orig })
	var stdout, stderr bytes.Buffer
	in := `{"session_id":"s1","transcript_path":"/r.jsonl","cwd":"/w","hook_event_name":"Stop","last_assistant_message":"Acme"}`
	code := run([]string{"hook", "--harness", "codex", "Stop"}, strings.NewReader(in), &stdout, &stderr)
	if code != 0 || stdout.Len() != 0 || stderr.Len() != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
	if want := filepath.Join(home, "plugins", "data", "neo-tax-neo-tax-plugins"); gotDir != want {
		t.Errorf("data dir %q, want %q", gotDir, want)
	}
	if gotName != "Stop" || bytes.Contains(gotPayload, []byte("Acme")) || !bytes.Contains(gotPayload, []byte(`"session_id":"s1"`)) {
		t.Errorf("handed off %s %s", gotName, gotPayload)
	}

	// Garbage, an unknown hook, and a missing name hand nothing off and
	// still exit 0 silently.
	gotName = ""
	for _, args := range [][]string{{"hook", "--harness", "codex", "Stop"}, {"hook", "--harness", "codex", "PreCompact"}, {"hook", "--harness", "codex"}} {
		stdout.Reset()
		if code := run(args, strings.NewReader("garbage"), &stdout, &stderr); code != 0 || stdout.Len() != 0 || gotName != "" {
			t.Fatalf("%v: exit %d stdout %q handed off %q", args, code, stdout.String(), gotName)
		}
	}
}

// Without --harness, NEO_TAX_HARNESS picks the adapter, so a launcher can
// set it once for every command.
func TestHarnessFromEnvironment(t *testing.T) {
	t.Setenv("NEO_TAX_HARNESS", "codex")
	t.Setenv("NEO_TAX_DATA_DIR", t.TempDir())
	called := false
	orig := startHook
	startHook = func(harness, _, _ string, _ []byte) error { called = harness == "codex"; return nil }
	t.Cleanup(func() { startHook = orig })
	run([]string{"hook", "SessionStart"}, strings.NewReader(`{"session_id":"s1"}`), &bytes.Buffer{}, &bytes.Buffer{})
	if !called {
		t.Fatal("codex hook not handed off")
	}
}

// An unknown harness is refused, not run as Claude Code.
func TestUnknownHarnessDoesNothing(t *testing.T) {
	t.Setenv("NEO_TAX_DATA_DIR", t.TempDir())
	var stderr bytes.Buffer
	if code := run([]string{"hook", "--harness", "cursor", "Stop"}, strings.NewReader(`{"session_id":"s1"}`), &bytes.Buffer{}, &stderr); code != 0 {
		t.Fatalf("hook exit %d", code)
	}
	if code := run([]string{"login", "--harness", "cursor"}, strings.NewReader(""), &bytes.Buffer{}, &stderr); code != 2 {
		t.Fatalf("login exit %d", code)
	}
}

// login --harness codex enrolls the Codex data directory, which managed
// hooks and the plugin share, then starts a Codex backfill.
// @spec: codex-adapter#one-data-dir
func TestCodexLogin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("NEO_TAX_DATA_DIR", "")
	var started string
	orig := startBackfill
	startBackfill = func(harness, _ string, _ bool) error { started = harness; return nil }
	t.Cleanup(func() { startBackfill = orig })
	srv := httptest.NewServer(fakeingest.New(fakeingest.Options{}))
	defer srv.Close()
	var out, errOut bytes.Buffer
	if code := run([]string{"login", "--harness", "codex", "--server", srv.URL, "--token-stdin", "--email", "e@example.com"}, strings.NewReader("t\n"), &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if _, err := enroll.Load(filepath.Join(home, "plugins", "data", "neo-tax-neo-tax-plugins")); err != nil {
		t.Fatal(err)
	}
	// @spec: codex-adapter#backfill-after-login
	if started != "codex" {
		t.Fatalf("started a %q backfill", started)
	}
	// The form or prompt says beforehand what the backfill sends, for
	// Codex: rollouts record no pull requests, so the notice names none.
	h, _ := lookupHarness("codex")
	said := backfillNotice(h)
	if !strings.Contains(said, "every Codex session already on this machine") || strings.Contains(said, "pull requests") || !strings.Contains(said, "never sent") {
		t.Fatalf("notice %q", said)
	}
}

// On a device that has not enrolled, the Codex SessionStart hook prints the
// enrollment reminder, naming this binary's login command, and still hands
// off; other hooks print nothing.
// @spec: codex-adapter#enrollment-without-plugin
func TestCodexSessionStartRemindsToEnroll(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("NEO_TAX_DATA_DIR", "")
	var handedOff []string
	orig := startHook
	startHook = func(_, _, name string, _ []byte) error { handedOff = append(handedOff, name); return nil }
	t.Cleanup(func() { startHook = orig })
	in := `{"session_id":"s1","transcript_path":"/r.jsonl","cwd":"/w","hook_event_name":"SessionStart","source":"startup"}`

	var stdout, stderr bytes.Buffer
	if code := run([]string{"hook", "--harness", "codex", "Stop"}, strings.NewReader(in), &stdout, &stderr); code != 0 || stdout.Len() != 0 {
		t.Fatalf("Stop: exit %d stdout %q", code, stdout.String())
	}
	if code := run([]string{"hook", "--harness", "codex", "SessionStart"}, strings.NewReader(in), &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var out struct{ SystemMessage string }
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil || !strings.Contains(out.SystemMessage, " login --harness codex") {
		t.Fatalf("stdout %q: %v", stdout.String(), err)
	}
	if strings.Join(handedOff, ",") != "Stop,SessionStart" {
		t.Fatalf("handed off %v", handedOff)
	}
	stdout.Reset()
	run([]string{"hook", "--harness", "codex", "SessionStart"}, strings.NewReader(in), &stdout, &stderr)
	if stdout.Len() != 0 {
		t.Fatalf("reminded twice: %q", stdout.String())
	}
}

// The login command a Codex engineer is told to run in a terminal enrolls
// for Codex, not Claude Code.
// @spec: codex-adapter#enrollment-without-plugin
func TestCodexTerminalCommand(t *testing.T) {
	if c := terminalCommand("codex", "/d", ""); !strings.Contains(c, " login --harness codex --data-dir /d") {
		t.Fatalf("%q", c)
	}
	if c := terminalCommand("claude-code", "/d", ""); !strings.Contains(c, " login --harness claude-code --data-dir /d") {
		t.Fatalf("%q", c)
	}
	// It runs this binary the way the platform's terminal needs, like every
	// other command the agent tells an engineer to run (PowerShell's `& "..."`
	// on Windows).
	if c, self := terminalCommand("codex", "/d", ""), selfCommand(""); !strings.HasPrefix(c, self) {
		t.Fatalf("%q does not start with %q", c, self)
	}
}

// A Codex backfill on a device that has not enrolled names the command that
// enrolls it, which works with or without the plugin.
// @spec: codex-adapter#enrollment-without-plugin
func TestCodexBackfillBeforeEnrollingNamesLogin(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("NEO_TAX_DATA_DIR", "")
	var out, errOut bytes.Buffer
	if code := run([]string{"backfill", "--harness", "codex"}, strings.NewReader(""), &out, &errOut); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if s := errOut.String(); !strings.Contains(s, " login --harness codex") || strings.Contains(s, "neo-tax:login") {
		t.Fatalf("stderr %q", s)
	}
}
