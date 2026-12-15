// Command neo-tax-agent is the single binary every adapter execs. A hook
// runs it with the hook name on the command line and the harness payload on
// standard input; engineers reach its other commands through the harness's
// neo-tax:* entry points.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/neo-tax/harness-plugins/internal/adapter/claudecode"
	"github.com/neo-tax/harness-plugins/internal/adapter/codex"
	"github.com/neo-tax/harness-plugins/internal/agent"
	"github.com/neo-tax/harness-plugins/internal/backfill"
	"github.com/neo-tax/harness-plugins/internal/cursor"
	"github.com/neo-tax/harness-plugins/internal/enroll"
	"github.com/neo-tax/harness-plugins/internal/telemetry"
)

// Version is set at release time with -ldflags "-X main.Version=1.2.3", the
// tag without its leading v, matching the plugin manifest's version.
var Version = "dev"

const usage = `usage: neo-tax-agent <command> [flags]

commands:
  hook <name>  handle a harness hook; the payload is read from standard input
               (--harness codex for Codex; default $NEO_TAX_HARNESS or claude-code)
  login        enroll this device with an enrollment token, then start a backfill
  backfill     send events for transcripts not yet read, continuing a paused
               backfill where it stopped (--restart resends every transcript)
  sessions     list recent sessions with their titles and whether they were
               reported; titles are shown here only and never sent
  otel-headers print the headers a harness's OTLP exporter sends, with a
               telemetry credential for this device (for otelHeadersHelper)
  version      print the agent version
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	switch args[0] {
	case "version", "--version":
		fmt.Fprintln(stdout, Version)
		return 0
	case "login":
		return login(args[1:], stdin, stdout, stderr)
	case "hook":
		return hook(args[1:], stdin, stdout)
	case "backfill":
		return backfillCommand(args[1:], stdout, stderr)
	case "sessions":
		return sessions(args[1:], stdout, stderr)
	case "otel-headers":
		return otelHeaders(args[1:], stdout, stderr)
	default:
		fmt.Fprint(stderr, usage)
		return 2
	}
}

// dataDir is the harness-provided plugin data directory.
func dataDir(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if d := os.Getenv("NEO_TAX_DATA_DIR"); d != "" {
		return d
	}
	return os.Getenv("CLAUDE_PLUGIN_DATA")
}

// executableDataDir is the plugin data directory a binary the launcher
// installed lives under (<data dir>/bin/neo-tax-agent-v<version>, or the
// stable bin/neo-tax-agent link to it), or "" for a binary elsewhere. A
// harness runs a telemetry headers helper outside any plugin hook, so no
// plugin environment names the directory.
func executableDataDir() string {
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(self); err == nil {
		self = resolved
	}
	return launcherDataDir(self)
}

// launcherDataDir is the data directory for a binary at exe, with links
// resolved, when it has the launcher's name and sits in a bin directory.
// Any other bin, such as ~/go/bin or /opt/homebrew/bin, is not a plugin
// data directory, and treating it as one would put agent.log beside it.
//
// @spec: claude-code-telemetry-export#stable-helper-path
func launcherDataDir(exe string) string {
	bin := filepath.Dir(exe)
	if filepath.Base(bin) != "bin" || !strings.HasPrefix(filepath.Base(exe), "neo-tax-agent-v") {
		return ""
	}
	return filepath.Dir(bin)
}

// otelHeaders prints the headers a harness's OTLP exporter sends, as one
// JSON object, for Claude Code's otelHeadersHelper. On failure it prints
// nothing and exits 1, so the harness exports nothing rather than sending
// telemetry no device vouches for.
//
// @spec: claude-code-telemetry-export#otel-headers-command
// @spec: claude-code-telemetry-export#stable-helper-path
func otelHeaders(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("otel-headers", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("data-dir", "", "plugin data directory (default $CLAUDE_PLUGIN_DATA, else the one this binary is installed in)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	d := dataDir(*dir)
	if d == "" {
		d = executableDataDir()
	}
	if d == "" {
		fmt.Fprintln(stderr, "neo-tax-agent: no agent data directory; pass --data-dir")
		return 1
	}
	// The harness waits on this command, so a hung server must not stall it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	headers, err := telemetry.Headers(ctx, telemetry.Options{DataDir: d, HTTP: &http.Client{Timeout: 10 * time.Second}})
	if err != nil {
		reason := otelHeadersFailure(err)
		agent.Logf(d, "otel-headers failed: %s", reason)
		fmt.Fprintln(stderr, "neo-tax-agent:", reason)
		return 1
	}
	b, err := json.Marshal(headers)
	if err != nil {
		return 1
	}
	stdout.Write(append(b, '\n'))
	return 0
}

// otelHeadersFailure is the reason otel-headers failed, in words that carry
// no path, key, or credential, for the log and the harness's warning.
func otelHeadersFailure(err error) string {
	switch {
	case errors.Is(err, enroll.ErrNotEnrolled), errors.Is(err, telemetry.ErrNeedsEnrollment),
		errors.Is(err, telemetry.ErrKeyRejected), errors.Is(err, telemetry.ErrUnavailable):
		return err.Error()
	default:
		return "could not read this device's enrollment"
	}
}

// harnessNames are the harnesses the agent has an adapter for, by the name
// --harness or NEO_TAX_HARNESS selects, with the name engineers know them by.
var harnessNames = map[string]string{claudecode.Harness: "Claude Code", codex.Harness: "Codex"}

// harnessFlag registers --harness on fs, defaulting to NEO_TAX_HARNESS and
// then to Claude Code, whose plugin predates the flag.
func harnessFlag(fs *flag.FlagSet) *string {
	def := os.Getenv("NEO_TAX_HARNESS")
	if def == "" {
		def = claudecode.Harness
	}
	return fs.String("harness", def, "the harness this command runs for: claude-code or codex")
}

// hook handles one harness hook. It always exits 0, since a hook must never
// fail the engineer's session. The only thing it writes to standard output,
// which Codex reads as hook output, is the enrollment reminder.
func hook(args []string, stdin io.Reader, stdout io.Writer) int {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	harness := harnessFlag(fs)
	dir := fs.String("data-dir", "", "agent data directory")
	detached := fs.Bool("detached", false, "run a Codex hook's work; set only by the hook's own process")
	if fs.Parse(args) != nil || fs.NArg() < 1 {
		return 0
	}
	name := fs.Arg(0)
	switch *harness {
	case codex.Harness:
		d := harnessDataDir(*harness, *dir)
		if d == "" || !codex.IsHook(name) {
			return 0
		}
		if *detached {
			codex.RunHook(context.Background(), name, stdin, codex.HookOptions{DataDir: d, AgentVersion: Version})
			return 0
		}
		// @spec: codex-adapter#hooks-hand-off
		// @spec: codex-adapter#payload-reduced-before-handoff
		reduced, ok := codex.ReducePayload(stdin)
		if !ok {
			agent.Logf(d, "hook=%s harness=codex unreadable payload", name)
			return 0
		}
		if err := startHook(codex.Harness, d, name, reduced); err != nil {
			agent.Logf(d, "hook=%s harness=codex could not start the agent", name)
		}
		if name == "SessionStart" {
			// @spec: codex-adapter#enrollment-without-plugin
			stdout.Write(codex.EnrollmentReminder(d, loginCommand(codex.Harness), time.Now()))
		}
		return 0
	case claudecode.Harness:
		d := dataDir(*dir)
		if d == "" {
			return 0
		}
		claudecode.RunHook(context.Background(), name, stdin, claudecode.HookOptions{
			DataDir: d, AgentVersion: Version, Entrypoint: os.Getenv("CLAUDE_CODE_ENTRYPOINT"),
		})
	}
	return 0
}

// startHook runs "neo-tax-agent hook --detached" for a hook, detached from
// this process, with the reduced payload on its standard input, so the
// hook's own process returns at once. Its output goes nowhere, so the
// harness never waits on it.
var startHook = func(harness, dataDir, name string, payload []byte) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	cmd := exec.Command(self, "hook", "--harness", harness, "--detached", "--data-dir", dataDir, name)
	cmd.Stdin = r
	detach(cmd)
	if err := cmd.Start(); err != nil {
		w.Close()
		return err
	}
	// The payload is a few hundred bytes, well under a pipe's buffer, so
	// the write returns without waiting for the child to read.
	_, werr := w.Write(payload)
	return errors.Join(werr, w.Close(), cmd.Process.Release())
}

// harnessDataDir is the agent's data directory for a harness.
func harnessDataDir(harness, flagValue string) string {
	if harness == codex.Harness {
		return codexDataDir(flagValue)
	}
	return dataDir(flagValue)
}

// codexDataDir is the agent's data directory under Codex: the one Codex
// gives the neo-tax@neo-tax-plugins plugin, whether the hooks come from the
// plugin or from an admin, so both share one device and one queue. The
// CLAUDE_PLUGIN_DATA Codex also sets is ignored, so a Codex device never
// shares Claude Code's.
//
// @spec: codex-adapter#one-data-dir
func codexDataDir(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if d := os.Getenv("NEO_TAX_DATA_DIR"); d != "" {
		return d
	}
	home := os.Getenv("CODEX_HOME")
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		home = filepath.Join(h, ".codex")
	}
	return filepath.Join(home, "plugins", "data", "neo-tax-neo-tax-plugins")
}

func login(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stderr)
	harness := harnessFlag(fs)
	dir := fs.String("data-dir", "", "agent data directory (default: the harness's plugin data directory)")
	server := fs.String("server", os.Getenv("NEO_TAX_SERVER"), "enrollment server base URL")
	tokenStdin := fs.Bool("token-stdin", false, "read the enrollment token from stdin (for scripts; never on the command line)")
	email := fs.String("email", "", "the engineer's confirmed work email")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	_, ok := harnessNames[*harness]
	if !ok {
		fmt.Fprintf(stderr, "neo-tax-agent: unknown harness %q; use claude-code or codex\n", *harness)
		return 2
	}
	d := harnessDataDir(*harness, *dir)
	accountEmail := claudecode.AccountEmail
	if *harness == codex.Harness {
		accountEmail = nil // Codex keeps no account email on disk
	}
	if d == "" {
		fmt.Fprintln(stderr, "neo-tax-agent: no agent data directory; pass --data-dir")
		return 2
	}
	// The token is never taken as an argument, where ps and shell history
	// would keep it; a script pipes it in.
	// @spec: device-enrollment#token-never-on-argv
	var token string
	stdinTerminal := false
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		stdinTerminal = true
	}
	if *tokenStdin {
		if stdinTerminal {
			fmt.Fprintln(stderr, "neo-tax-agent: --token-stdin reads a piped token; on a terminal, run login without it to be prompted")
			return 2
		}
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		token = strings.TrimSpace(line)
		if token == "" {
			fmt.Fprintln(stderr, "neo-tax-agent: --token-stdin read no token")
			return 2
		}
	}
	interactive := false
	var readSecret func() (string, error)
	if f, ok := stdin.(*os.File); ok && stdinTerminal {
		interactive = true
		readSecret = func() (string, error) {
			// Restore echo if the engineer interrupts at the prompt.
			if st, err := term.GetState(int(f.Fd())); err == nil {
				sig := make(chan os.Signal, 1)
				signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
				done := make(chan struct{})
				defer func() { signal.Stop(sig); close(done) }()
				go func() {
					select {
					case <-sig:
						term.Restore(int(f.Fd()), st)
						fmt.Fprintln(stderr)
						os.Exit(130)
					case <-done:
					}
				}()
			}
			b, err := term.ReadPassword(int(f.Fd()))
			return string(b), err
		}
	}
	// No overall deadline: the engineer may take a while at the prompts.
	// The HTTP client bounds the request itself, and the browser form has
	// its own bound. Without a terminal, the form collects the token so it
	// never passes through the harness conversation.
	err := enroll.Login(context.Background(), enroll.Options{
		DataDir: d, Server: *server, Token: token, Email: *email,
		Harness: *harness, HarnessName: harnessNames[*harness], Retry: loginRetry(*harness), AgentVersion: Version,
		AccountEmail: accountEmail,
		Interactive:  interactive, In: stdin, Out: stdout, ReadSecret: readSecret,
		Browser: !interactive, OpenURL: browserOpener(), TerminalCommand: terminalCommand(*harness, d, *server),
		Notice: backfillNotice(*harness),
		HTTP:   &http.Client{Timeout: 30 * time.Second},
	})
	switch {
	case errors.Is(err, enroll.ErrNeedInput):
		return 3
	case errors.Is(err, enroll.ErrLoginNotCompleted):
		return 1 // already reported on stdout
	case err != nil:
		fmt.Fprintln(stderr, "neo-tax-agent:", err)
		return 1
	}
	// @spec: event-queue-and-backfill#backfill-after-login
	// @spec: device-enrollment#backfill-after-interactive-login
	// @spec: codex-adapter#backfill-after-login
	if err := startBackfill(*harness, d, false); err != nil {
		again := "neo-tax:backfill"
		if *harness == codex.Harness {
			again = selfCommand("backfill --harness codex")
		}
		fmt.Fprintf(stderr, "neo-tax-agent: could not start the backfill; run %s: %v\n", again, err)
		return 0
	}
	fmt.Fprintln(stdout, "Sending Neo.Tax the usage metadata of your past "+harnessNames[*harness]+" sessions in the background. "+neverSent)
	return 0
}

// backfillNotice tells the engineer, before they enroll, that enrolling
// also sends their past sessions, which the backfill after login does.
//
// @spec: device-enrollment#backfill-disclosed-before-enrolling
func backfillNotice(harness string) string {
	what := "its repository, branches, and commit, and the pull requests it linked"
	if harness == codex.Harness {
		what = "its repository, branches, and commit" // rollouts record no pull requests
	}
	return "Enrolling also sends Neo.Tax the metadata of every " + harnessNames[harness] + " session already on this machine, from every project: when each ran, its models and token counts, " + what + ". " + neverSent
}

// neverSent closes every message that says session metadata is being sent,
// so an engineer never reads "sending your sessions" as sending their
// conversations.
const neverSent = "Prompts, responses, code, and file paths are never sent."

// openURL opens the login form in the engineer's browser.
var openURL = enroll.OpenBrowser

// browserOpener is openURL, or nil when NEO_TAX_NO_BROWSER is set (tests and
// headless machines), in which case only the form's address is printed.
func browserOpener() func(string) error {
	if os.Getenv("NEO_TAX_NO_BROWSER") != "" {
		return nil
	}
	return openURL
}

// terminalCommand is this login command as an engineer would type it in a
// terminal: this binary, with the data directory the harness would use and
// the server this login was pointed at, which their shell may not set.
func terminalCommand(harness, dataDir, server string) string {
	self, err := os.Executable()
	if err != nil {
		self = "neo-tax-agent"
	}
	c := shellQuote(self) + " login --harness " + harness + " --data-dir " + shellQuote(dataDir)
	if server != "" && server != enroll.DefaultServer {
		c += " --server " + shellQuote(server)
	}
	return c
}

// loginRetry is how an engineer logs in again, completing "Run ... again":
// Claude Code's login skill, or for Codex, whose engineer may have no
// plugin and so no skill, this binary's login command.
func loginRetry(harness string) string {
	if harness == codex.Harness {
		return loginCommand(harness) + " in a terminal"
	}
	return ""
}

// loginHint is how an engineer enrolls: Claude Code's login skill, or this
// binary's login command for Codex.
func loginHint(harness string) string {
	if harness == codex.Harness {
		return loginCommand(harness)
	}
	return "neo-tax:login"
}

// loginCommand is the command that enrolls this device for harness, as an
// engineer would type it in a terminal: this binary, wherever an admin or
// the plugin put it.
func loginCommand(harness string) string {
	return selfCommand("login --harness " + harness)
}

// selfCommand is this binary run with args, as an engineer would type it in
// a terminal. On Windows it is written for PowerShell, the default terminal
// there.
func selfCommand(args string) string {
	self, err := os.Executable()
	if err != nil {
		self = "neo-tax-agent"
	}
	if runtime.GOOS == "windows" {
		return `& "` + self + `" ` + args
	}
	return shellQuote(self) + " " + args
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r == '/' || r == '-' || r == '_' || r == '.' || r == ':' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// startBackfill runs "neo-tax-agent backfill" detached from this process,
// so login returns while the backfill runs under its own command.
var startBackfill = func(harness, dataDir string, restart bool) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"backfill", "--harness", harness, "--data-dir", dataDir}
	if restart {
		args = append(args, "--restart")
	}
	cmd := exec.Command(self, args...)
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

func backfillCommand(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backfill", flag.ContinueOnError)
	fs.SetOutput(stderr)
	harness := harnessFlag(fs)
	dir := fs.String("data-dir", "", "agent data directory (default: the harness's plugin data directory)")
	background := fs.Bool("background", false, "start the backfill detached and return")
	restart := fs.Bool("restart", false, "ignore a paused backfill and start over from the newest transcript")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	name, ok := harnessNames[*harness]
	if !ok {
		fmt.Fprintf(stderr, "neo-tax-agent: unknown harness %q; use claude-code or codex\n", *harness)
		return 2
	}
	d := harnessDataDir(*harness, *dir)
	if d == "" {
		fmt.Fprintln(stderr, "neo-tax-agent: no agent data directory; pass --data-dir")
		return 2
	}
	if *background {
		switch err := backfill.Check(d); {
		case errors.Is(err, backfill.ErrRunning):
			fmt.Fprintln(stdout, "A backfill is already running.")
			return 0
		case errors.Is(err, backfill.ErrCannotSend):
			fmt.Fprintf(stderr, "neo-tax-agent: %v: run %s\n", err, loginHint(*harness))
			return 1
		case err != nil:
			fmt.Fprintln(stderr, "neo-tax-agent:", err)
			return 1
		}
		if err := startBackfill(*harness, d, *restart); err != nil {
			fmt.Fprintln(stderr, "neo-tax-agent: could not start the backfill:", err)
			return 1
		}
		fmt.Fprintln(stdout, "Started sending Neo.Tax the usage metadata of your "+name+" sessions in the background. "+neverSent)
		return 0
	}
	var err error
	if *harness == codex.Harness {
		err = codex.Backfill(context.Background(), codex.BackfillOptions{DataDir: d, AgentVersion: Version, Out: stdout, Restart: *restart, Again: selfCommand("backfill --harness codex")})
	} else {
		err = claudecode.Backfill(context.Background(), claudecode.BackfillOptions{DataDir: d, AgentVersion: Version, Out: stdout, Restart: *restart})
	}
	if errors.Is(err, backfill.ErrRunning) {
		fmt.Fprintln(stdout, "A backfill is already running.")
		return 0
	}
	if err != nil {
		// Login runs the backfill detached, with no terminal to report to.
		reason := "error"
		switch {
		case errors.Is(err, backfill.ErrCannotSend):
			reason = "device cannot send"
		case errors.Is(err, cursor.ErrBusy):
			reason = "cursor lock busy"
		}
		agent.Logf(d, "backfill failed: %s", reason)
		if errors.Is(err, backfill.ErrCannotSend) {
			fmt.Fprintf(stderr, "neo-tax-agent: %v: run %s\n", err, loginHint(*harness))
			return 1
		}
		fmt.Fprintln(stderr, "neo-tax-agent:", err)
		return 1
	}
	return 0
}

// sessions prints the engineer's recent sessions with their titles, so they
// can match what Neo.Tax shows to conversations they remember. Titles go to
// stdout only, never to a log line.
//
// @spec: session-list#sessions-command
// @spec: session-list#title-local-only
func sessions(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("data-dir", "", "plugin data directory (default $CLAUDE_PLUGIN_DATA)")
	limit := fs.Int("limit", 20, "how many sessions to list; 0 lists every session")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *limit < 0 {
		fmt.Fprintln(stderr, "neo-tax-agent: --limit must be 0 or more")
		return 2
	}
	list := claudecode.ListSessions(claudecode.ListOptions{DataDir: dataDir(*dir), Limit: *limit})
	if len(list) == 0 {
		fmt.Fprintln(stdout, "No Claude Code sessions found on this machine.")
		return 0
	}
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "LAST ACTIVE\tSESSION\tSTATUS\tBRANCH\tTITLE")
	for _, s := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", s.LastActive.Local().Format("2006-01-02 15:04"), s.SessionID, s.Status,
			truncate(oneLine(s.Branch), 30), truncate(oneLine(s.Title), 70))
	}
	w.Flush()
	return 0
}

// oneLine replaces tabs and line breaks, which would break the table.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return ' '
		}
		return r
	}, s)
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
