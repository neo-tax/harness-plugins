package e2e

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/neo-tax/harness-plugins/internal/fakeingest"
)

const releaseURL = "https://github.com/$repo/releases/download"

// fakeRelease serves one release's asset and checksums.txt the way GitHub's
// release download URLs do, and records what was requested.
type fakeRelease struct {
	mu        sync.Mutex
	requested []string
	asset     []byte
	sums      func(name string, sum string) string // checksums.txt body
	missing   bool                                 // 404 the asset
	name      string                               // the asset's name; this platform's when empty
}

func (f *fakeRelease) assetName() string {
	if f.name != "" {
		return f.name
	}
	return assetName()
}

func (f *fakeRelease) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requested = append(f.requested, r.URL.Path)
	f.mu.Unlock()
	dir, name := filepath.Split(r.URL.Path)
	if dir != "/v9.9.9/" {
		http.NotFound(w, r)
		return
	}
	if name == "checksums.txt" {
		fmt.Fprint(w, f.sums(f.assetName(), fmt.Sprintf("%x", sha256.Sum256(f.asset))))
		return
	}
	if name != f.assetName() || f.missing {
		http.NotFound(w, r)
		return
	}
	w.Write(f.asset)
}

func (f *fakeRelease) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requested)
}

// assetName is the name the release workflow gives this platform's binary.
func assetName() string {
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	return "neo-tax-agent_" + runtime.GOOS + "_" + runtime.GOARCH + ext
}

// installLauncher copies the plugin's launcher into a plugin root whose
// manifest says version 9.9.9, with the release URL pointed at srv. That one
// URL is the only change to the shipped script.
func installLauncher(t *testing.T, srv string) string {
	t.Helper()
	b, err := os.ReadFile(pluginDir + "/bin/neo-tax-agent")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), releaseURL); n != 1 {
		t.Fatalf("launcher names the release URL %d times, want 1", n)
	}
	root := t.TempDir()
	for _, d := range []string{"bin", ".claude-plugin"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := strings.Replace(string(b), releaseURL, srv, 1)
	if err := os.WriteFile(filepath.Join(root, "bin/neo-tax-agent"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// The shipped manifest with only its version changed, since the launcher
	// reads the version line by line.
	manifest, err := os.ReadFile(pluginDir + "/.claude-plugin/plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`("version":\s*")[^"]*"`)
	if n := len(version.FindAll(manifest, -1)); n != 1 {
		t.Fatalf("plugin.json has %d version fields, want 1", n)
	}
	manifest = version.ReplaceAll(manifest, []byte(`${1}9.9.9"`))
	if err := os.WriteFile(filepath.Join(root, ".claude-plugin/plugin.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(root, "bin/neo-tax-agent")
}

func runLauncher(t *testing.T, launcher, data string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command(launcher, "hook", "Stop")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "NEO_TAX_DATA_DIR=" + data}
	cmd.Stdin = strings.NewReader("{}")
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	return out.String(), errOut.String(), err
}

// The launcher a fleet runs: no NEO_TAX_AGENT_BIN, so it downloads the binary
// for the plugin's version from the release, checks it against the release's
// checksums.txt, caches it, and execs it with the same arguments.
// @spec: test-and-release#launcher-download-verified
func TestLauncherDownloadsVerifiesAndExecs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the launcher is a POSIX shell script")
	}
	cases := []struct {
		name string
		sums func(name, sum string) string
	}{
		{"text", func(n, s string) string { return "0000  other_file\n" + s + "  " + n + "\n" }},
		{"binary", func(n, s string) string { return s + " *" + n + "\n" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rel := &fakeRelease{asset: []byte("#!/bin/sh\necho \"ran $*\"\n"), sums: c.sums}
			srv := httptest.NewServer(rel)
			defer srv.Close()
			launcher := installLauncher(t, srv.URL)
			data := t.TempDir()

			out, errOut, err := runLauncher(t, launcher, data)
			if err != nil || strings.TrimSpace(out) != "ran hook Stop" {
				t.Fatalf("out %q stderr %q err %v", out, errOut, err)
			}
			want := []string{"/v9.9.9/" + assetName(), "/v9.9.9/checksums.txt"}
			if strings.Join(rel.requested, " ") != strings.Join(want, " ") {
				t.Fatalf("requested %v, want %v", rel.requested, want)
			}
			if _, err := os.Stat(filepath.Join(data, "bin/neo-tax-agent-v9.9.9")); err != nil {
				t.Fatal(err)
			}
			// @spec: claude-code-telemetry-export#stable-helper-path
			if target, err := os.Readlink(filepath.Join(data, "bin/neo-tax-agent")); err != nil || target != "neo-tax-agent-v9.9.9" {
				t.Fatalf("stable link: %q, %v", target, err)
			}
			if out, err := exec.Command(filepath.Join(data, "bin/neo-tax-agent"), "otel-headers").Output(); err != nil || strings.TrimSpace(string(out)) != "ran otel-headers" {
				t.Fatalf("running the stable link: %q, %v", out, err)
			}

			// The cached binary is reused without another download.
			if out, _, err := runLauncher(t, launcher, data); err != nil || strings.TrimSpace(out) != "ran hook Stop" || rel.count() != 2 {
				t.Fatalf("second run: out %q err %v requests %d", out, err, rel.count())
			}
		})
	}
}

// A binary that does not match checksums.txt, or a release missing the asset,
// is never cached or run, and the hook still exits 0 so the harness is never
// blocked.
// @spec: test-and-release#launcher-download-verified
func TestLauncherRejectsUnverifiedBinary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the launcher is a POSIX shell script")
	}
	cases := []struct {
		name    string
		rel     *fakeRelease
		message string
	}{
		{"checksum mismatch", &fakeRelease{
			asset: []byte("#!/bin/sh\necho ran\n"),
			sums:  func(n, _ string) string { return strings.Repeat("ab", 32) + "  " + n + "\n" },
		}, "checksum mismatch"},
		{"not listed", &fakeRelease{
			asset: []byte("#!/bin/sh\necho ran\n"),
			sums:  func(_, s string) string { return s + "  neo-tax-agent_plan9_386\n" },
		}, "checksum mismatch"},
		{"asset missing", &fakeRelease{
			asset:   []byte("#!/bin/sh\necho ran\n"),
			sums:    func(n, s string) string { return s + "  " + n + "\n" },
			missing: true,
		}, "could not download"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(c.rel)
			defer srv.Close()
			data := t.TempDir()
			out, errOut, err := runLauncher(t, installLauncher(t, srv.URL), data)
			if err != nil || out != "" || !strings.Contains(errOut, c.message) {
				t.Fatalf("out %q stderr %q err %v", out, errOut, err)
			}
			entries, _ := os.ReadDir(filepath.Join(data, "bin"))
			if len(entries) != 0 {
				t.Fatalf("left %d files in the cache", len(entries))
			}
		})
	}
}

// A telemetry headers helper runs the stable link outside any hook, with no
// plugin environment: the agent finds its data directory from where it is
// installed.
// @spec: claude-code-telemetry-export#stable-helper-path
// @spec: claude-code-telemetry-export#otel-headers-command
func TestOtelHeadersThroughStableLink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stable link is not made on Windows")
	}
	srv := httptest.NewServer(fakeingest.New(fakeingest.Options{}))
	defer srv.Close()
	data := t.TempDir()
	bin := filepath.Join(data, "bin")
	os.MkdirAll(bin, 0o700)
	b, err := os.ReadFile(agentBin)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(bin, "neo-tax-agent-v9.9.9"), b, 0o755)
	os.Symlink("neo-tax-agent-v9.9.9", filepath.Join(bin, "neo-tax-agent"))

	login := exec.Command(agentBin, "login", "--data-dir", data, "--server", srv.URL, "--token-stdin", "--email", "e@example.com")
	login.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "NEO_TAX_NO_BROWSER=1"}
	login.Stdin = strings.NewReader("t\n")
	if out, err := login.CombinedOutput(); err != nil {
		t.Fatalf("login: %v: %s", err, out)
	}

	helper := exec.Command(filepath.Join(bin, "neo-tax-agent"), "otel-headers")
	helper.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	out, err := helper.Output()
	if err != nil {
		t.Fatalf("otel-headers: %v", err)
	}
	if !strings.HasPrefix(string(out), `{"Authorization":"Bearer ntc_`) {
		t.Fatalf("stdout %q", out)
	}

	// apiKeyHelper runs gateway-key through the same stable link, even
	// when Claude Code inherits another plugin's data directory.
	// @spec: managed-gateway-key#stable-helper-path-for-gateway-key
	keyHelper := exec.Command(filepath.Join(bin, "neo-tax-agent"), "gateway-key")
	otherPlugin := t.TempDir()
	keyHelper.Env = append(helper.Env, "CLAUDE_PLUGIN_DATA="+otherPlugin)
	key, err := keyHelper.Output()
	if err != nil {
		t.Fatalf("gateway-key: %v", err)
	}
	if !strings.HasPrefix(string(key), "sk-or-v1-fake-") {
		t.Fatalf("stdout %q", key)
	}
	if entries, err := os.ReadDir(otherPlugin); err != nil || len(entries) != 0 {
		t.Fatalf("unexpected writes to the other plugin's data directory: %v %v", entries, err)
	}
}

// Under Git Bash on Windows the launcher downloads the .exe and keeps a
// .cmd shim beside it instead of a link, rewriting it when the version
// changes. Windows itself is simulated by a uname that answers as Git Bash
// does; running the shim needs a Windows runner.
// @spec: claude-code-telemetry-export#stable-helper-path
func TestLauncherWritesCmdShimUnderGitBash(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("simulates Windows on a POSIX shell")
	}
	stub := t.TempDir()
	uname := "#!/bin/sh\ncase \"$1\" in -s) echo MINGW64_NT-10.0-26100 ;; -m) echo x86_64 ;; esac\n"
	if err := os.WriteFile(filepath.Join(stub, "uname"), []byte(uname), 0o755); err != nil {
		t.Fatal(err)
	}
	rel := &fakeRelease{
		asset: []byte("#!/bin/sh\necho \"ran $*\"\n"),
		sums:  func(n, s string) string { return s + "  " + n + "\n" },
		name:  "neo-tax-agent_windows_amd64.exe",
	}
	srv := httptest.NewServer(rel)
	defer srv.Close()
	launcher := installLauncher(t, srv.URL)
	data := t.TempDir()
	// A shim left by the previous version, which the launcher must replace.
	if err := os.MkdirAll(filepath.Join(data, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "bin/neo-tax-agent.cmd"), []byte("@\"%~dp0neo-tax-agent-v9.9.8.exe\" %* && exit /b 0 || exit /b 1\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(launcher, "hook", "Stop")
	cmd.Env = []string{"PATH=" + stub + ":" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "NEO_TAX_DATA_DIR=" + data}
	cmd.Stdin = strings.NewReader("{}")
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ran hook Stop" {
		t.Fatalf("out %q err %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(data, "bin/neo-tax-agent-v9.9.9.exe")); err != nil {
		t.Fatal(err)
	}
	shim, err := os.ReadFile(filepath.Join(data, "bin/neo-tax-agent.cmd"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "@\"%~dp0neo-tax-agent-v9.9.9.exe\" %* && exit /b 0 || exit /b 1\r\n"; string(shim) != want {
		t.Fatalf("shim %q, want %q", shim, want)
	}
	if left, _ := filepath.Glob(filepath.Join(data, "bin/.shim.*")); len(left) != 0 {
		t.Fatalf("temporary shim left behind: %v", left)
	}
	if _, err := os.Lstat(filepath.Join(data, "bin/neo-tax-agent")); !os.IsNotExist(err) {
		t.Fatalf("made a link on Windows: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(data, "bin"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("left %s behind", e.Name())
		}
	}
}
