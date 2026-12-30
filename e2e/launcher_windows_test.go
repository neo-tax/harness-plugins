//go:build windows

package e2e

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/neo-tax/harness-plugins/internal/fakeingest"
)

// gitBash is Git for Windows' bash, which Claude Code runs hooks in on
// Windows. The bash first on PATH may be WSL's, which cannot run the
// launcher against Windows paths.
func gitBash(t *testing.T) string {
	t.Helper()
	for _, p := range []string{
		filepath.Join(os.Getenv("ProgramFiles"), "Git", "bin", "bash.exe"),
		`C:\Program Files\Git\bin\bash.exe`,
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if os.Getenv("CI") != "" {
		t.Fatal("Git for Windows is not installed; CI must run this test, not skip it")
	}
	t.Skip("Git for Windows is not installed")
	return ""
}

// scratchDir is a directory removed after the test on a best-effort basis:
// login starts a detached backfill, and Windows refuses to delete a file it
// still has open, which would fail a t.TempDir cleanup.
func scratchDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "neo-tax-windows")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

// windowsEnv is the least environment a Windows process needs, so nothing
// from the runner's own environment names a data directory.
func windowsEnv(home string) []string {
	return []string{
		"SystemRoot=" + os.Getenv("SystemRoot"),
		"ComSpec=" + os.Getenv("ComSpec"),
		"PATHEXT=" + os.Getenv("PATHEXT"),
		"PATH=" + os.Getenv("PATH"),
		"USERPROFILE=" + home,
		"HOME=" + filepath.ToSlash(home),
		"TEMP=" + os.Getenv("TEMP"),
		"TMP=" + os.Getenv("TMP"),
	}
}

// The whole Windows path a fleet machine takes: the launcher, run by Git
// Bash as a hook would be, downloads and verifies the real agent .exe and
// writes the .cmd shim; after login, cmd.exe runs the shim the way a
// headers helper would, with no data directory and no plugin environment,
// and gets a telemetry credential or a Gateway key.
//
// @spec: claude-code-telemetry-export#stable-helper-path
// @spec: claude-code-telemetry-export#otel-headers-command
// @spec: managed-gateway-key#stable-helper-path-for-gateway-key
// @spec: test-and-release#launcher-download-verified
// @spec: test-and-release#windows-helper-path-in-ci
func TestWindowsLauncherShimServesCredentialHelpers(t *testing.T) {
	bash := gitBash(t)
	agent, err := os.ReadFile(agentBin)
	if err != nil {
		t.Fatal(err)
	}
	rel := &fakeRelease{asset: agent, sums: func(n, s string) string { return s + "  " + n + "\n" }}
	relSrv := httptest.NewServer(rel)
	defer relSrv.Close()
	ingest := httptest.NewServer(fakeingest.New(fakeingest.Options{}))
	defer ingest.Close()
	scratch := scratchDir(t)
	home, data := filepath.Join(scratch, "home"), filepath.Join(scratch, "data")
	for _, d := range []string{home, data} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	launch := exec.Command(bash, filepath.ToSlash(installLauncher(t, relSrv.URL)), "version")
	launch.Env = append(windowsEnv(home), "NEO_TAX_DATA_DIR="+filepath.ToSlash(data))
	out, err := launch.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "dev" {
		t.Fatalf("launcher: %q, %v", out, err)
	}
	shim := filepath.Join(data, "bin", "neo-tax-agent.cmd")
	if _, err := os.Stat(shim); err != nil {
		t.Fatalf("no shim: %v", err)
	}

	helper := func(command string) (stdout string, code int) {
		cmd := exec.Command("cmd.exe", "/c", shim, command)
		cmd.Env = windowsEnv(home)
		b, err := cmd.Output()
		if ee, ok := err.(*exec.ExitError); ok {
			return string(b), ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return string(b), 0
	}

	// Before enrollment the shim passes the agent's failure through: no
	// headers and a non-zero exit.
	for _, command := range []string{"otel-headers", "gateway-key"} {
		if got, code := helper(command); code == 0 || strings.TrimSpace(got) != "" {
			t.Fatalf("%s without enrollment: exit %d, stdout %q", command, code, got)
		}
	}

	login := exec.Command(agentBin, "login", "--data-dir", data, "--server", ingest.URL, "--token-stdin", "--email", "e@example.com")
	login.Env = append(windowsEnv(home), "NEO_TAX_NO_BROWSER=1")
	login.Stdin = strings.NewReader("t\n")
	if out, err := login.CombinedOutput(); err != nil {
		t.Fatalf("login: %v: %s", err, out)
	}

	got, code := helper("otel-headers")
	if code != 0 {
		t.Fatalf("enrolled: exit %d, stdout %q", code, got)
	}
	var h map[string]string
	if err := json.Unmarshal([]byte(got), &h); err != nil || !strings.HasPrefix(h["Authorization"], "Bearer ntc_") || len(h) != 1 {
		t.Fatalf("stdout %q: %v", got, err)
	}

	if key, code := helper("gateway-key"); code != 0 || !strings.HasPrefix(key, "sk-or-v1-fake-") || strings.ContainsAny(key, " \r\n") {
		t.Fatalf("gateway-key: exit %d, expected the key alone on stdout", code)
	}
}
