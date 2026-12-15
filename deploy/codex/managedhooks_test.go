// Package managedhooks_test checks the Codex managed hooks Neo.Tax gives
// admins: /etc/codex/hooks.json and the requirements.toml hooks block.
package managedhooks_test

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const (
	posixAgent   = "/usr/local/bin/neo-tax-agent"
	windowsAgent = `C:\ProgramData\Neo.Tax\neo-tax-agent.exe`
)

// handler is one hook as Codex reads it, with the agent path cut off the
// command so it can be compared with the plugin's.
type handler struct {
	Args, WindowsArgs string
	Timeout           int
}

func readJSON(t *testing.T, path, agent, windowsAgent string) map[string]handler {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Type           string
				Command        string
				CommandWindows string
				Async          bool
				Timeout        int
			}
		}
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	out := map[string]handler{}
	for name, groups := range f.Hooks {
		if len(groups) != 1 || len(groups[0].Hooks) != 1 {
			t.Fatalf("%s %s: want exactly one hook", path, name)
		}
		h := groups[0].Hooks[0]
		if h.Type != "command" || h.Async {
			t.Fatalf("%s %s: type %q async %v", path, name, h.Type, h.Async)
		}
		args, ok := strings.CutPrefix(h.Command, agent+" ")
		if !ok {
			t.Fatalf("%s %s: command %q does not run %s", path, name, h.Command, agent)
		}
		wargs := ""
		if windowsAgent != "" {
			if wargs, ok = strings.CutPrefix(h.CommandWindows, windowsAgent+" "); !ok {
				t.Fatalf("%s %s: commandWindows %q does not run %s", path, name, h.CommandWindows, windowsAgent)
			}
		}
		out[name] = handler{args, wargs, h.Timeout}
	}
	return out
}

// readTOML reads the hooks in requirements.toml, which is laid out one
// [[hooks.<Name>.hooks]] table per hook with single-quoted literal strings.
func readTOML(t *testing.T) (map[string]handler, string) {
	t.Helper()
	b, err := os.ReadFile("requirements.toml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	out := map[string]handler{}
	table := regexp.MustCompile(`(?m)^\[\[hooks\.(\w+)\.hooks\]\]\ntype = "command"\ncommand = '([^']*)'\ncommandWindows = '([^']*)'\ntimeout = (\d+)\n`)
	for _, m := range table.FindAllStringSubmatch(s, -1) {
		args, ok := strings.CutPrefix(m[2], posixAgent+" ")
		wargs, wok := strings.CutPrefix(m[3], windowsAgent+" ")
		if !ok || !wok {
			t.Fatalf("%s: %q / %q do not run the agent", m[1], m[2], m[3])
		}
		timeout, _ := strconv.Atoi(m[4])
		out[m[1]] = handler{args, wargs, timeout}
	}
	if n := strings.Count(s, ".hooks]]"); n != len(out) {
		t.Fatalf("requirements.toml has %d hook tables, %d in the expected layout", n, len(out))
	}
	return out, s
}

// The managed hooks run the agent at an absolute path, on macOS, Linux, and
// Windows, with the same hooks, arguments, and timeouts as the Codex
// plugin; the requirements.toml block and hooks.json agree.
// @spec: codex-adapter#managed-hooks-files
// @spec: codex-adapter#hook-set
// @spec: codex-adapter#hook-command-shape
func TestManagedHooksMatchThePlugin(t *testing.T) {
	plugin := readJSON(t, "../../plugins/codex/hooks/hooks.json", `"${PLUGIN_ROOT}/bin/neo-tax-agent"`, "")
	if len(plugin) == 0 {
		t.Fatal("no plugin hooks")
	}
	for name, h := range plugin {
		h.WindowsArgs = h.Args
		plugin[name] = h
	}
	managed := readJSON(t, "hooks.json", posixAgent, windowsAgent)
	if !reflect.DeepEqual(managed, plugin) {
		t.Errorf("hooks.json %+v\nplugin %+v", managed, plugin)
	}
	requirements, s := readTOML(t)
	if !reflect.DeepEqual(requirements, plugin) {
		t.Errorf("requirements.toml %+v\nplugin %+v", requirements, plugin)
	}
	// Codex runs commandWindows through the engineer's shell: cmd /C, or
	// PowerShell -Command when that is their shell. A quoted path is a
	// string expression to PowerShell and `&` is a syntax error to cmd, so
	// only a path with no spaces and no quotes runs in both.
	if strings.ContainsAny(windowsAgent, ` "'&`) {
		t.Errorf("Windows agent path %s does not run in both cmd and PowerShell", windowsAgent)
	}
	// Engineers cannot turn the hooks off.
	if !regexp.MustCompile(`(?m)^\[features\]\nhooks = true$`).MatchString(s) {
		t.Error("requirements.toml does not pin the hooks feature on")
	}
}
