package codex_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/neo-tax/harness-plugins/contract"
	"github.com/neo-tax/harness-plugins/internal/adapter"
	"github.com/neo-tax/harness-plugins/internal/adapter/codex"
	"github.com/neo-tax/harness-plugins/internal/cursor"
	"github.com/neo-tax/harness-plugins/internal/gitident"
)

var update = flag.Bool("update", false, "rewrite expected.jsonl of anonymized fixtures (never synthetic ones)")

func fixtureContext(sessionID string) codex.Context {
	branch, head := "hook-branch", "0123456789abcdef0123456789abcdef01234567"
	return codex.Context{Context: adapter.Context{
		DeviceID: "dev_fixture", AgentVersion: "0.0.0-fixture", SessionID: sessionID,
		Now: time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC),
		Git: gitident.Identity{Branch: &branch, HeadSHA: &head},
	}}
}

// meta is the part of a rollout's first line a test needs.
type meta struct {
	ID        string `json:"id"`
	SessionID string `json:"session_id"`
}

func readMeta(t *testing.T, path string) meta {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	line, _ := r.ReadBytes('\n')
	var l struct {
		Payload meta `json:"payload"`
	}
	json.Unmarshal(line, &l)
	return l.Payload
}

// copyFixture copies a fixture's rollouts into a temp dir and returns the
// main rollout, the first by name whose thread is its own session, and its
// session id.
func copyFixture(t *testing.T, dir string) (string, string) {
	t.Helper()
	dst := t.TempDir()
	names, _ := filepath.Glob(filepath.Join(dir, "rollout-*"))
	sort.Strings(names)
	var main, sid string
	for _, p := range names {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dst, filepath.Base(p))
		if err := os.WriteFile(out, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if m := readMeta(t, p); main == "" && m.ID != "" && m.ID == m.SessionID {
			main, sid = out, m.ID
		}
	}
	if main == "" {
		t.Fatalf("%s: no main rollout", dir)
	}
	return main, sid
}

func toLines(t *testing.T, events []any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if err := contract.ValidateEvent(b); err != nil {
			t.Errorf("event violates contract: %v\n%s", err, b)
		}
		var m map[string]any
		json.Unmarshal(b, &m)
		out = append(out, m)
	}
	return out
}

func readExpected(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func compare(t *testing.T, got, want []map[string]any) {
	t.Helper()
	if len(got) != len(want) {
		for _, g := range got {
			b, _ := json.Marshal(g)
			t.Logf("got %s", b)
		}
		t.Fatalf("%d events, want %d", len(got), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			g, _ := json.Marshal(got[i])
			w, _ := json.Marshal(want[i])
			t.Errorf("event %d:\n got  %s\n want %s", i, g, w)
		}
	}
}

// Every fixture's rollouts must produce exactly its expected event stream.
// @spec: codex-adapter#fixture-driven
// @spec: codex-adapter#turn-per-usage-record
// @spec: codex-adapter#copied-records-skipped
// @spec: codex-adapter#usage-mapping
// @spec: codex-adapter#service-tier-from-settings
// @spec: codex-adapter#fast-mode-speed
// @spec: codex-adapter#model-per-turn
// @spec: codex-adapter#branch-per-turn
// @spec: codex-adapter#rollout-version-recorded
// @spec: codex-adapter#subagent-rollouts-scanned
// @spec: codex-adapter#content-never-read-into-events
func TestFixtures(t *testing.T) {
	dirs, _ := filepath.Glob("testdata/fixtures/*")
	if len(dirs) == 0 {
		t.Fatal("no fixtures")
	}
	for _, dir := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			main, sid := copyFixture(t, dir)
			r, err := codex.TailEvents(fixtureContext(sid), main, cursor.Open(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Commit(); err != nil {
				t.Fatal(err)
			}
			got := toLines(t, r.Events)
			expPath := filepath.Join(dir, "expected.jsonl")
			if *update && !strings.HasPrefix(filepath.Base(dir), "synthetic") {
				var buf bytes.Buffer
				for _, m := range got {
					b, _ := json.Marshal(m)
					buf.Write(append(b, '\n'))
				}
				os.WriteFile(expPath, buf.Bytes(), 0o644)
			}
			compare(t, got, readExpected(t, expPath))
		})
	}
}

const syntheticDir = "testdata/fixtures/synthetic-0.177.3"

// mainOnly is the expected stream without subagent turns.
func mainOnly(want []map[string]any) []map[string]any {
	var out []map[string]any
	for _, w := range want {
		if w["subagent_id"] == nil {
			out = append(out, w)
		}
	}
	return out
}

// Reading a rollout as it grows, one line per hook and sometimes mid-line,
// yields the same stream as reading it whole: no turn is lost or repeated,
// and the model and service tier set before the cursor still apply.
// @spec: codex-adapter#turns-from-rollout-tail
// @spec: codex-adapter#service-tier-from-settings
// @spec: codex-adapter#model-per-turn
func TestIncrementalReadsMatchWholeRead(t *testing.T) {
	src, sid := copyFixture(t, syntheticDir)
	whole, _ := os.ReadFile(src)
	lines := strings.SplitAfter(string(whole), "\n")
	main := filepath.Join(t.TempDir(), filepath.Base(src))
	store := cursor.Open(t.TempDir())
	var got []any
	read := func() {
		r, err := codex.TailEvents(fixtureContext(sid), main, store)
		if err != nil {
			t.Fatal(err)
		}
		r.Commit()
		got = append(got, r.Events...)
	}
	for _, line := range lines {
		f, _ := os.OpenFile(main, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		half := len(line) / 2
		f.WriteString(line[:half])
		read()
		f.WriteString(line[half:])
		f.Close()
		read()
	}
	compare(t, toLines(t, got), mainOnly(readExpected(t, filepath.Join(syntheticDir, "expected.jsonl"))))
}

// A line that is not JSON is skipped and counted.
func TestParseFailuresCounted(t *testing.T) {
	main, sid := copyFixture(t, syntheticDir)
	r, err := codex.TailEvents(fixtureContext(sid), main, cursor.Open(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if r.ParseFailures != 1 {
		t.Fatalf("parse failures %d, want 1", r.ParseFailures)
	}
}

// Without commit the cursors do not move, so events are re-read until the
// caller has queued them; after commit nothing is read again.
// @spec: codex-adapter#turns-from-rollout-tail
func TestCursorAdvancesOnlyOnCommit(t *testing.T) {
	main, sid := copyFixture(t, syntheticDir)
	store := cursor.Open(t.TempDir())
	first, _ := codex.TailEvents(fixtureContext(sid), main, store)
	again, _ := codex.TailEvents(fixtureContext(sid), main, store)
	if len(first.Events) == 0 || len(again.Events) != len(first.Events) {
		t.Fatalf("%d then %d", len(first.Events), len(again.Events))
	}
	again.Commit()
	if after, _ := codex.TailEvents(fixtureContext(sid), main, store); len(after.Events) != 0 {
		t.Fatalf("%d events after commit", len(after.Events))
	}
}

// A rollout Codex has compressed reads as the .jsonl it was, under that path.
// @spec: codex-adapter#compressed-rollouts-read
func TestCompressedRolloutsRead(t *testing.T) {
	main, sid := copyFixture(t, syntheticDir)
	dir := filepath.Dir(main)
	paths, _ := filepath.Glob(filepath.Join(dir, "rollout-*.jsonl"))
	for _, p := range paths {
		compress(t, p)
	}
	r, err := codex.TailEvents(fixtureContext(sid), main, cursor.Open(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	compare(t, toLines(t, r.Events), readExpected(t, filepath.Join(syntheticDir, "expected.jsonl")))
}

// compress replaces a file with its .zst, as Codex does a week after a
// rollout was last written.
func compress(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	enc, _ := zstd.NewWriter(nil)
	if err := os.WriteFile(path+".zst", enc.EncodeAll(b, nil), 0o644); err != nil {
		t.Fatal(err)
	}
	os.Remove(path)
}

// Each fixture's directory name ends with the Codex version that wrote its
// main rollout, since OpenAI says the format may change between versions.
// @spec: codex-adapter#fixture-driven
func TestFixtureNamesRecordVersion(t *testing.T) {
	dirs, _ := filepath.Glob("testdata/fixtures/*")
	for _, dir := range dirs {
		main, _ := copyFixture(t, dir)
		f, _ := os.Open(main)
		line, _ := bufio.NewReaderSize(f, 1<<20).ReadBytes('\n')
		f.Close()
		var l struct {
			Payload struct {
				CLIVersion string `json:"cli_version"`
			} `json:"payload"`
		}
		json.Unmarshal(line, &l)
		if v := l.Payload.CLIVersion; v == "" || !strings.HasSuffix(dir, "-"+strings.SplitN(v, "-", 2)[0]) {
			t.Errorf("%s: main rollout is Codex %q", dir, v)
		}
	}
}

// tail runs one hook's read and commits it.
func tail(t *testing.T, sid, main string, store *cursor.Store) []map[string]any {
	t.Helper()
	r, err := codex.TailEvents(fixtureContext(sid), main, store)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Commit(); err != nil {
		t.Fatal(err)
	}
	return toLines(t, r.Events)
}

// Once Codex compresses a rollout, its cursor still holds: the next read
// starts where the last stopped, compressed or not, and sends nothing twice.
// @spec: codex-adapter#compressed-rollouts-read
func TestCompressedRolloutKeepsItsCursor(t *testing.T) {
	main, sid := copyFixture(t, syntheticDir)
	store := cursor.Open(t.TempDir())
	whole, _ := os.ReadFile(main)
	lines := strings.SplitAfter(string(whole), "\n")
	os.WriteFile(main, []byte(strings.Join(lines[:7], "")), 0o644)
	first := tail(t, sid, main, store)
	// Codex appends the rest, then compresses every rollout of the session.
	os.WriteFile(main, whole, 0o644)
	paths, _ := filepath.Glob(filepath.Join(filepath.Dir(main), "rollout-*.jsonl"))
	for _, p := range paths {
		compress(t, p)
	}
	rest := tail(t, sid, main, store)
	again := tail(t, sid, main, store)
	var got, want []string
	for _, e := range append(first, rest...) {
		got = append(got, e["message_id"].(string))
	}
	for _, e := range readExpected(t, filepath.Join(syntheticDir, "expected.jsonl")) {
		want = append(want, e["message_id"].(string))
	}
	sort.Strings(got)
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("sent %v, want %v once each", got, want)
	}
	if len(again) != 0 {
		t.Fatalf("%d events re-sent after compression", len(again))
	}
}

// A subagent that started on a later day has its rollout filed under that
// day's directory, which is scanned; earlier days' are not.
// @spec: codex-adapter#subagent-rollouts-scanned
func TestSubagentRolloutsInLaterDateDirectories(t *testing.T) {
	src, sid := copyFixture(t, syntheticDir)
	sessions := t.TempDir()
	day := func(d string) string {
		dir := filepath.Join(sessions, "2026", "12", d)
		os.MkdirAll(dir, 0o755)
		return dir
	}
	main := filepath.Join(day("12"), filepath.Base(src))
	b, _ := os.ReadFile(src)
	os.WriteFile(main, b, 0o644)
	guardian, _ := filepath.Glob(filepath.Join(filepath.Dir(src), "*000000000002.jsonl"))
	g, _ := os.ReadFile(guardian[0])
	os.WriteFile(filepath.Join(day("13"), filepath.Base(guardian[0])), g, 0o644)
	// An earlier day's rollout naming the session is not one of its
	// subagents' (Codex files a rollout under the day it started).
	os.WriteFile(filepath.Join(day("11"), "rollout-2026-12-11T10-00-00-01a2aaaa-0000-7000-8000-000000000004.jsonl"),
		[]byte(strings.ReplaceAll(string(g), "000000000002", "000000000004")), 0o644)
	compare(t, tail(t, sid, main, cursor.Open(t.TempDir())), readExpected(t, filepath.Join(syntheticDir, "expected.jsonl")))
}

// A rollout rewritten shorter, or rewritten from its first line, is read
// again from its start; the server's idempotency key discards repeats.
// @spec: codex-adapter#turns-from-rollout-tail
func TestRewrittenRolloutRereadFromStart(t *testing.T) {
	for name, rewrite := range map[string]func(string) string{
		"shorter": func(s string) string {
			return strings.SplitAfter(s, "\n")[0] + strings.Join(strings.SplitAfter(s, "\n")[5:6], "")
		},
		"new first line": func(s string) string { return strings.Replace(s, `"ordinal":0`, `"ordinal":9`, 1) },
	} {
		t.Run(name, func(t *testing.T) {
			main, sid := copyFixture(t, syntheticDir)
			store := cursor.Open(t.TempDir())
			tail(t, sid, main, store)
			b, _ := os.ReadFile(main)
			os.WriteFile(main, []byte(rewrite(string(b))), 0o644)
			if got := tail(t, sid, main, store); len(got) == 0 || got[0]["message_id"] != "resp_1" {
				t.Fatalf("%v", got)
			}
		})
	}
}

// A rollout that does not exist yet reads as empty.
func TestMissingRolloutIsEmpty(t *testing.T) {
	got := tail(t, "s", filepath.Join(t.TempDir(), "rollout-x.jsonl"), cursor.Open(t.TempDir()))
	if len(got) != 0 {
		t.Fatalf("%v", got)
	}
}

// Content planted in every content-bearing field reaches no event.
// @spec: codex-adapter#content-never-read-into-events
func TestNoContentInEvents(t *testing.T) {
	main, sid := copyFixture(t, syntheticDir)
	b, _ := os.ReadFile(main)
	s := strings.ReplaceAll(string(b), `"[redacted]"`, `"Acme secret"`)
	s = strings.ReplaceAll(s, `/anonymized/cwd`, `/Users/acme/secret-repo`)
	s = strings.ReplaceAll(s, `example-org/repo-1`, `acme/secret-repo`)
	os.WriteFile(main, []byte(s), 0o644)
	r, err := codex.TailEvents(fixtureContext(sid), main, cursor.Open(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(r.Events)
	if len(r.Events) == 0 || bytes.Contains(bytes.ToLower(out), []byte("acme")) || bytes.Contains(out, []byte("secret")) {
		t.Fatalf("content in events: %s", out)
	}
}

// Each turn carries the Codex version of the rollout it was read from, even
// when a subagent's rollout was written by another version, or a rollout
// carries a copied session_meta further down.
// @spec: codex-adapter#rollout-version-recorded
func TestVersionPerRollout(t *testing.T) {
	main, sid := copyFixture(t, syntheticDir)
	guardian, _ := filepath.Glob(filepath.Join(filepath.Dir(main), "*000000000002.jsonl"))
	g, _ := os.ReadFile(guardian[0])
	os.WriteFile(guardian[0], []byte(strings.Replace(string(g), `"cli_version":"0.177.3"`, `"cli_version":"0.178.0"`, 1)), 0o644)
	b, _ := os.ReadFile(main)
	lines := strings.SplitAfter(string(b), "\n")
	copied := strings.Replace(strings.Replace(lines[0], `"cli_version":"0.177.3"`, `"cli_version":"0.100.0"`, 1), `"id":"`+sid, `"id":"01a2aaaa-0000-7000-8000-000000000009`, 1)
	os.WriteFile(main, []byte(lines[0]+copied+strings.Join(lines[1:], "")), 0o644)
	for _, e := range tail(t, sid, main, cursor.Open(t.TempDir())) {
		want := "0.177.3"
		if e["subagent_id"] != nil {
			want = "0.178.0"
		}
		if e["harness_version"] != want {
			t.Errorf("%s: harness_version %v, want %s", e["message_id"], e["harness_version"], want)
		}
	}
}

// A rollout whose session_meta line is unreadable still knows its own
// thread from its file name, so its records are not taken for copies.
// @spec: codex-adapter#copied-records-skipped
func TestUnreadableSessionMetaKeepsOwnTurns(t *testing.T) {
	main, sid := copyFixture(t, syntheticDir)
	b, _ := os.ReadFile(main)
	lines := strings.SplitAfter(string(b), "\n")
	os.WriteFile(main, []byte("{not json\n"+strings.Join(lines[1:], "")), 0o644)
	r, err := codex.TailEvents(fixtureContext(sid), main, cursor.Open(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if mainOnly := mainOnly(toLines(t, r.Events)); len(mainOnly) != 3 || r.ParseFailures != 2 {
		t.Fatalf("%d main turns, %d parse failures", len(mainOnly), r.ParseFailures)
	}
}
