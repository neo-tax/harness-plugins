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
	startBackfill = func(d string, restart bool) error { started, restarted = d, restart; return nil }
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
	startBackfill = func(string, bool) error { return nil }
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
	if !strings.Contains(out.String(), " login --data-dir ") || !strings.Contains(out.String(), " --server "+srv.URL) {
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
	startBackfill = func(string, bool) error { return nil }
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
func TestGatewayKeyCommand(t *testing.T) {
	startBackfill = func(string, bool) error { return nil }
	srv := httptest.NewServer(fakeingest.New(fakeingest.Options{}))
	defer srv.Close()
	dir := t.TempDir()
	var out, errOut bytes.Buffer
	if code := run([]string{"gateway-key", "--data-dir", dir}, nil, &out, &errOut); code != 1 || out.Len() != 0 {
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
	log, _ := os.ReadFile(filepath.Join(dir, "agent.log"))
	if strings.Contains(string(log), key) {
		t.Fatal("the Gateway key reached agent.log")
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
