package e2e

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/neo-tax/harness-plugins/internal/adapter/codex"
)

const codexPluginDir = "../plugins/codex"

// The Codex plugin registers each Codex hook once, synchronously, as the
// agent's hook command, within the time Codex allows it.
// @spec: codex-adapter#hook-set
// @spec: codex-adapter#hook-command-shape
// @spec: codex-adapter#hooks-hand-off
// @spec: codex-adapter#codex-plugin
func TestCodexHookRegistrations(t *testing.T) {
	b, err := os.ReadFile(codexPluginDir + "/hooks/hooks.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Async   bool   `json:"async"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&f); err != nil {
		t.Fatal(err)
	}
	var names []string
	for name := range f.Hooks {
		names = append(names, name)
	}
	sort.Strings(names)
	want := append([]string{}, codex.Hooks...)
	sort.Strings(want)
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("registered %v, want %v", names, want)
	}
	for name, groups := range f.Hooks {
		if len(groups) != 1 || len(groups[0].Hooks) != 1 {
			t.Fatalf("%s: want exactly one hook", name)
		}
		h := groups[0].Hooks[0]
		// Codex clamps SessionEnd to 3 seconds; the others hand off at once.
		limit := 10
		if name == "SessionEnd" {
			limit = 3
		}
		if h.Type != "command" || h.Async || h.Timeout < 1 || h.Timeout > limit {
			t.Errorf("%s: type %q async %v timeout %d", name, h.Type, h.Async, h.Timeout)
		}
		if h.Command != `"${PLUGIN_ROOT}/bin/neo-tax-agent" hook --harness codex `+name {
			t.Errorf("%s: command %q", name, h.Command)
		}
	}
}

// Both plugins ship the same launcher, which tells them apart by manifest.
// @spec: codex-adapter#codex-plugin
func TestLaunchersIdentical(t *testing.T) {
	a, _ := os.ReadFile(pluginDir + "/bin/neo-tax-agent")
	b, _ := os.ReadFile(codexPluginDir + "/bin/neo-tax-agent")
	if len(a) == 0 || !bytes.Equal(a, b) {
		t.Fatal("plugins/codex/bin/neo-tax-agent differs from plugins/claude-code/bin/neo-tax-agent; copy it")
	}
	if fi, err := os.Stat(codexPluginDir + "/bin/neo-tax-agent"); err != nil || (runtime.GOOS != "windows" && fi.Mode()&0o111 == 0) {
		t.Fatalf("Codex launcher not executable: %v", err)
	}
}

// Each Codex skill holds no logic: its only command is the launcher beside
// it with the agent command of the same name.
// @spec: codex-adapter#codex-plugin
func TestCodexSkillsDelegateToAgent(t *testing.T) {
	for name, want := range map[string]string{"login": "login", "backfill": "backfill --background"} {
		b, err := os.ReadFile(codexPluginDir + "/skills/" + name + "/SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		if !strings.Contains(s, "\nname: "+name+"\n") {
			t.Errorf("skill is not named %s", name)
		}
		blocks := regexp.MustCompile("(?s)```bash\n(.*?)```").FindAllStringSubmatch(s, -1)
		if len(blocks) != 1 || strings.TrimSpace(blocks[0][1]) != `"<plugin root>/bin/neo-tax-agent" `+want {
			t.Fatalf("%s code blocks %q", name, blocks)
		}
	}
	b, _ := os.ReadFile(codexPluginDir + "/skills/login/SKILL.md")
	if !strings.Contains(string(b), "Never ask the engineer for the enrollment token") {
		t.Error("login skill lacks the token rule")
	}
}

// Codex reads .agents/plugins/marketplace.json, which lists the Codex
// plugin as neo-tax in neo-tax-plugins, at the same version as the Claude
// Code plugin.
// @spec: codex-adapter#codex-marketplace
// @spec: codex-adapter#codex-plugin
func TestCodexManifestsNameThePluginNeoTax(t *testing.T) {
	var p, cp struct{ Name, Version string }
	b, _ := os.ReadFile(codexPluginDir + "/.codex-plugin/plugin.json")
	json.Unmarshal(b, &p)
	b, _ = os.ReadFile(pluginDir + "/.claude-plugin/plugin.json")
	json.Unmarshal(b, &cp)
	var m struct {
		Name    string
		Plugins []struct {
			Name, Version string
			Source        struct{ Source, Path string }
		}
	}
	b, _ = os.ReadFile("../.agents/plugins/marketplace.json")
	json.Unmarshal(b, &m)
	if p.Name != "neo-tax" || m.Name != "neo-tax-plugins" || len(m.Plugins) != 1 || m.Plugins[0].Name != "neo-tax" ||
		m.Plugins[0].Source.Source != "git-subdir" || m.Plugins[0].Source.Path != "plugins/codex" {
		t.Fatalf("plugin %q marketplace %q %+v", p.Name, m.Name, m.Plugins)
	}
	if p.Version == "" || p.Version != cp.Version || m.Plugins[0].Version != p.Version {
		t.Fatalf("versions: codex %q claude code %q marketplace %q", p.Version, cp.Version, m.Plugins[0].Version)
	}
	if _, err := os.Stat(codexPluginDir + "/.claude-plugin"); err == nil {
		t.Fatal("the Codex plugin has a .claude-plugin manifest, which Claude Code would load")
	}
}

// In the Codex plugin, the launcher reads the version from the Codex
// manifest, runs the agent for Codex, and keeps to Codex's data directory
// even though Codex also sets CLAUDE_PLUGIN_DATA.
// @spec: codex-adapter#launcher-detects-harness
// @spec: codex-adapter#one-data-dir
func TestCodexLauncher(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the launcher is a POSIX shell script")
	}
	rel := &fakeRelease{asset: []byte("#!/bin/sh\necho \"ran $* harness=$NEO_TAX_HARNESS data=$NEO_TAX_DATA_DIR\"\n"), sums: func(n, s string) string { return s + "  " + n + "\n" }}
	srv := httptest.NewServer(rel)
	defer srv.Close()
	launcher := installLauncher(t, srv.URL)
	root := filepath.Dir(filepath.Dir(launcher))
	// The Codex plugin has only the Codex manifest.
	os.MkdirAll(filepath.Join(root, ".codex-plugin"), 0o755)
	if err := os.Rename(filepath.Join(root, ".claude-plugin/plugin.json"), filepath.Join(root, ".codex-plugin/plugin.json")); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(root, ".claude-plugin"))
	home := t.TempDir()
	cmd := exec.Command(launcher, "hook", "--harness", "codex", "Stop")
	// A harness inherited from a parent process never overrides the manifest.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "CODEX_HOME=" + home, "CLAUDE_PLUGIN_DATA=" + t.TempDir(), "NEO_TAX_HARNESS=claude-code"}
	cmd.Stdin = strings.NewReader("{}")
	out, err := cmd.Output()
	data := filepath.Join(home, "plugins/data/neo-tax-neo-tax-plugins")
	if want := "ran hook --harness codex Stop harness=codex data=" + data; err != nil || strings.TrimSpace(string(out)) != want {
		t.Fatalf("out %q err %v, want %q", out, err, want)
	}
	if _, err := os.Stat(filepath.Join(data, "bin/neo-tax-agent-v9.9.9")); err != nil {
		t.Fatal(err)
	}
}

// The Claude Code plugin's launcher runs the agent for Claude Code even
// when a Codex session it was started from set NEO_TAX_HARNESS.
// @spec: codex-adapter#launcher-detects-harness
func TestClaudeCodeLauncherIgnoresInheritedHarness(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the launcher is a POSIX shell script")
	}
	rel := &fakeRelease{asset: []byte("#!/bin/sh\necho \"harness=$NEO_TAX_HARNESS\"\n"), sums: func(n, s string) string { return s + "  " + n + "\n" }}
	srv := httptest.NewServer(rel)
	defer srv.Close()
	launcher := installLauncher(t, srv.URL)
	cmd := exec.Command(launcher, "version")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "CLAUDE_PLUGIN_DATA=" + t.TempDir(), "NEO_TAX_HARNESS=codex"}
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != "harness=claude-code" {
		t.Fatalf("out %q err %v", out, err)
	}
}
