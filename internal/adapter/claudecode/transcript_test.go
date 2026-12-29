package claudecode_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/neo-tax/harness-plugins/contract"
	"github.com/neo-tax/harness-plugins/internal/adapter"
	"github.com/neo-tax/harness-plugins/internal/adapter/claudecode"
	"github.com/neo-tax/harness-plugins/internal/cursor"
	"github.com/neo-tax/harness-plugins/internal/gitident"
)

var update = flag.Bool("update", false, "rewrite expected.jsonl of anonymized fixtures (never synthetic ones)")

func fixtureContext(sessionID string) claudecode.Context {
	branch, head := "hook-branch", "0123456789abcdef0123456789abcdef01234567"
	return claudecode.Context{Context: adapter.Context{
		DeviceID: "dev_fixture", AgentVersion: "0.0.0-fixture", SessionID: sessionID,
		Now: time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC),
		Git: gitident.Identity{Branch: &branch, HeadSHA: &head},
	}}
}

// copyFixture copies a fixture directory into a temp dir, returning the
// main transcript path and the session id.
func copyFixture(t *testing.T, dir string) (string, string) {
	t.Helper()
	dst := t.TempDir()
	var main string
	filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || fi.Name() == "expected.jsonl" {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		out := filepath.Join(dst, rel)
		os.MkdirAll(filepath.Dir(out), 0o755)
		b, _ := os.ReadFile(p)
		os.WriteFile(out, b, 0o644)
		if filepath.Dir(rel) == "." && strings.HasSuffix(rel, ".jsonl") {
			main = out
		}
		return nil
	})
	if main == "" {
		t.Fatalf("%s: no main transcript", dir)
	}
	return main, strings.TrimSuffix(filepath.Base(main), ".jsonl")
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

// Every fixture's transcript must produce exactly its expected event stream.
// @spec: claude-code-transcript-parser#fixture-driven
// @spec: test-and-release#fixture-pairs-expected-stream
// @spec: test-and-release#contract-test
// @spec: claude-code-transcript-parser#dedupe-by-message-id
// @spec: claude-code-transcript-parser#usage-mapping
// @spec: claude-code-transcript-parser#usage-source-transcript
// @spec: claude-code-transcript-parser#usage-unknown-when-absent
// @spec: claude-code-transcript-parser#request-id-from-transcript
// @spec: claude-code-transcript-parser#message-id-is-provider-id
// @spec: claude-code-transcript-parser#subagent-transcripts-scanned
// @spec: claude-code-transcript-parser#subagent-usage-counted
// @spec: claude-code-transcript-parser#pr-link-lines
// @spec: claude-code-transcript-parser#branch-per-turn
// @spec: claude-code-transcript-parser#transcript-version-recorded
// @spec: session-event-wire-contract#subagent-turns-belong-to-parent
func TestFixtures(t *testing.T) {
	dirs, _ := filepath.Glob("testdata/fixtures/*")
	if len(dirs) == 0 {
		t.Fatal("no fixtures")
	}
	for _, dir := range dirs {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			main, sid := copyFixture(t, dir)
			r, err := claudecode.TailEvents(fixtureContext(sid), main, cursor.Open(t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			r.Commit()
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
			want := readExpected(t, expPath)
			if len(got) != len(want) {
				t.Fatalf("%d events, want %d", len(got), len(want))
			}
			for i := range want {
				if !reflect.DeepEqual(got[i], want[i]) {
					g, _ := json.Marshal(got[i])
					w, _ := json.Marshal(want[i])
					t.Errorf("event %d:\n got  %s\n want %s", i, g, w)
				}
			}
		})
	}
}

// Reading a transcript as it grows, one line per hook, yields the same
// stream as reading it whole: no turn is lost or repeated.
// @spec: claude-code-transcript-parser#turns-from-transcript-tail
// @spec: claude-code-transcript-parser#dedupe-by-message-id
func TestIncrementalReadsMatchWholeRead(t *testing.T) {
	src := "testdata/fixtures/synthetic-2.1.310/fixture-session.jsonl"
	whole, _ := os.ReadFile(src)
	lines := strings.SplitAfter(string(whole), "\n")
	dir := t.TempDir()
	main := filepath.Join(dir, "fixture-session.jsonl")
	store := cursor.Open(t.TempDir())
	var got []any
	for _, line := range lines {
		f, _ := os.OpenFile(main, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		// Write each line in two halves with a hook in between, so a hook
		// sometimes sees a partial last line.
		half := len(line) / 2
		f.WriteString(line[:half])
		r, err := claudecode.TailEvents(fixtureContext("fixture-session"), main, store)
		if err != nil {
			t.Fatal(err)
		}
		r.Commit()
		got = append(got, r.Events...)
		f.WriteString(line[half:])
		f.Close()
		r, _ = claudecode.TailEvents(fixtureContext("fixture-session"), main, store)
		r.Commit()
		got = append(got, r.Events...)
	}
	want := readExpected(t, "testdata/fixtures/synthetic-2.1.310/expected.jsonl")
	var mainWant []map[string]any
	for _, w := range want {
		if w["subagent_id"] == nil {
			mainWant = append(mainWant, w)
		}
	}
	if g := toLines(t, got); !reflect.DeepEqual(g, mainWant) {
		t.Fatalf("incremental stream differs:\n got %d events\n want %d", len(g), len(mainWant))
	}
}

// Without commit the cursor does not move, so events are re-read until the
// caller has queued them.
func TestCursorAdvancesOnlyOnCommit(t *testing.T) {
	main, sid := copyFixture(t, "testdata/fixtures/synthetic-2.1.310")
	store := cursor.Open(t.TempDir())
	first, _ := claudecode.TailEvents(fixtureContext(sid), main, store)
	again, _ := claudecode.TailEvents(fixtureContext(sid), main, store)
	if len(first.Events) == 0 || len(again.Events) != len(first.Events) {
		t.Fatalf("%d then %d", len(first.Events), len(again.Events))
	}
	again.Commit()
	if after, _ := claudecode.TailEvents(fixtureContext(sid), main, store); len(after.Events) != 0 {
		t.Fatalf("%d events after commit", len(after.Events))
	}
}

// A transcript rewritten shorter (compaction) is read again from the start.
func TestShrunkTranscriptRereadFromStart(t *testing.T) {
	main, sid := copyFixture(t, "testdata/fixtures/synthetic-2.1.310")
	store := cursor.Open(t.TempDir())
	r, _ := claudecode.TailEvents(fixtureContext(sid), main, store)
	r.Commit()
	b, _ := os.ReadFile(main)
	lines := strings.SplitAfter(string(b), "\n")
	os.WriteFile(main, []byte(lines[len(lines)-2]), 0o644) // only msg_C remains
	again, _ := claudecode.TailEvents(fixtureContext(sid), main, store)
	if len(again.Events) != 1 {
		t.Fatalf("%d events", len(again.Events))
	}
}

// Malformed lines are skipped and counted, never fatal.
func TestMalformedLinesSkipped(t *testing.T) {
	main, sid := copyFixture(t, "testdata/fixtures/synthetic-2.1.310")
	f, _ := os.OpenFile(main, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("{not json\n")
	f.WriteString(`{"type":"assistant","timestamp":"2026-10-25T10:00:12Z","message":{"id":"msg_D","usage":"weird"}}` + "\n")
	f.Close()
	r, err := claudecode.TailEvents(fixtureContext(sid), main, cursor.Open(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if n := len(r.Events); n != 6 { // five expected + msg_D with unknown usage
		t.Fatalf("%d events", n)
	}
}

func TestMissingTranscriptIsEmpty(t *testing.T) {
	r, err := claudecode.TailEvents(fixtureContext("s"), filepath.Join(t.TempDir(), "nope.jsonl"), cursor.Open(t.TempDir()))
	if err != nil || len(r.Events) != 0 {
		t.Fatalf("%v %d", err, len(r.Events))
	}
}

// @spec: claude-code-transcript-parser#content-never-read-into-events
func TestNoContentInEvents(t *testing.T) {
	main, sid := copyFixture(t, "testdata/fixtures/synthetic-2.1.310")
	r, _ := claudecode.TailEvents(fixtureContext(sid), main, cursor.Open(t.TempDir()))
	b, _ := json.Marshal(r.Events)
	for _, secret := range []string{"Acme", "acme", "secret reasoning", "id_rsa", "PRIVATE KEY", "Done", "found it", "/Users/someone", "explore the repo"} {
		if bytes.Contains(b, []byte(secret)) {
			t.Errorf("event stream contains %q", secret)
		}
	}
}

// @spec: test-and-release#fixture-per-harness-version
func TestEverySupportedVersionHasAFixture(t *testing.T) {
	for _, v := range claudecode.SupportedVersions {
		m, _ := filepath.Glob("testdata/fixtures/*-" + v)
		if len(m) == 0 {
			t.Errorf("no fixture for Claude Code %s", v)
		}
	}
}

// A transcript rewritten to at least its old length is detected by its
// changed first line and read again from the start.
func TestRewrittenTranscriptOfSameLengthRereadFromStart(t *testing.T) {
	main, sid := copyFixture(t, "testdata/fixtures/synthetic-2.1.310")
	store := cursor.Open(t.TempDir())
	r, _ := claudecode.TailEvents(fixtureContext(sid), main, store)
	r.Commit()
	b, _ := os.ReadFile(main)
	lines := strings.SplitAfter(string(b), "\n")
	rewritten := `{"type":"system","subtype":"compact_boundary","timestamp":"2026-10-25T11:00:00Z"}` + "\n" + strings.Join(lines[1:], "") + lines[1]
	os.WriteFile(main, []byte(rewritten), 0o644)
	again, _ := claudecode.TailEvents(fixtureContext(sid), main, store)
	// Every main-transcript turn, re-read; the pull request link was
	// already reported, so it is not sent again.
	if k := kindsOf(again.Events); k != "session.turn,session.turn,session.turn" {
		t.Fatalf("events %s", k)
	}
}

func TestMalformedLinesAreCounted(t *testing.T) {
	main, sid := copyFixture(t, "testdata/fixtures/synthetic-2.1.310")
	f, _ := os.OpenFile(main, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("{not json\n{\"also\": broken\n")
	f.Close()
	r, _ := claudecode.TailEvents(fixtureContext(sid), main, cursor.Open(t.TempDir()))
	if r.ParseFailures != 2 {
		t.Fatalf("%d failures", r.ParseFailures)
	}
}

// Cursors for transcripts that no longer exist are dropped on commit.
func TestCommitPrunesVanishedTranscripts(t *testing.T) {
	main, sid := copyFixture(t, "testdata/fixtures/synthetic-2.1.310")
	dir := t.TempDir()
	store := cursor.Open(dir)
	store.Put("/gone/session.jsonl", cursor.Cursor{Offset: 9})
	r, _ := claudecode.TailEvents(fixtureContext(sid), main, store)
	r.Commit()
	b, _ := os.ReadFile(filepath.Join(dir, "cursors.json"))
	if strings.Contains(string(b), "/gone/") {
		t.Fatalf("stale cursor kept: %s", b)
	}
}

// Rewrite detection works when the first line is very long.
func TestRewriteDetectedWithLongFirstLine(t *testing.T) {
	main, sid := copyFixture(t, "testdata/fixtures/synthetic-2.1.310")
	b, _ := os.ReadFile(main)
	long := `{"type":"user","message":{"content":"` + strings.Repeat("a", 2<<20) + `"}}` + "\n"
	os.WriteFile(main, append([]byte(long), b...), 0o644)
	store := cursor.Open(t.TempDir())
	r, _ := claudecode.TailEvents(fixtureContext(sid), main, store)
	r.Commit()
	other := `{"type":"user","message":{"content":"` + strings.Repeat("b", 2<<20) + `"}}` + "\n"
	os.WriteFile(main, append([]byte(other), b...), 0o644)
	again, _ := claudecode.TailEvents(fixtureContext(sid), main, store)
	if k := kindsOf(again.Events); k != "session.turn,session.turn,session.turn" {
		t.Fatalf("events %s", k)
	}
}

func kindsOf(events []any) string {
	var ks []string
	for _, e := range events {
		b, _ := json.Marshal(e)
		var m map[string]any
		json.Unmarshal(b, &m)
		ks = append(ks, fmt.Sprint(m["event_kind"]))
	}
	return strings.Join(ks, ",")
}

// Claude Code appends a pull request's link line again and again. Each pull
// request is reported once per session, across hook runs and transcripts,
// with the earliest time a copy was seen.
// @spec: claude-code-transcript-parser#pr-link-once-per-session
func TestPRLinkedOncePerSession(t *testing.T) {
	main, sid := copyFixture(t, "testdata/fixtures/synthetic-2.1.310")
	cursors := t.TempDir()
	store := cursor.Open(cursors)
	link := func(n int, at string) string {
		return fmt.Sprintf(`{"type":"pr-link","timestamp":%q,"prNumber":%d,"prRepository":"neo-tax/harness-plugins","prUrl":"https://github.com/neo-tax/harness-plugins/pull/%d"}`+"\n", at, n, n)
	}
	appendLines := func(path string, lines ...string) {
		os.MkdirAll(filepath.Dir(path), 0o755)
		f, _ := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		for _, l := range lines {
			f.WriteString(l)
		}
		f.Close()
	}
	appendLines(main, link(42, "2026-10-25T11:00:00Z"), link(43, "2026-10-25T11:00:01Z"), link(43, "2026-10-25T11:00:02Z"))
	sub := filepath.Join(strings.TrimSuffix(main, ".jsonl"), "subagents", "agent-sub9.jsonl")
	appendLines(sub, link(44, "2026-10-25T11:00:03Z"), link(44, "2026-10-25T10:59:00Z"))
	r, err := claudecode.TailEvents(fixtureContext(sid), main, store)
	if err != nil {
		t.Fatal(err)
	}
	r.Commit()
	got := map[float64]string{}
	for _, e := range toLines(t, r.Events) {
		if e["event_kind"] == "session.pr_linked" {
			n := e["number"].(float64)
			if _, dup := got[n]; dup {
				t.Fatalf("pull request %v reported twice", n)
			}
			got[n] = e["first_seen_at"].(string)
		}
	}
	want := map[float64]string{42: "2026-10-25T10:00:10Z", 43: "2026-10-25T11:00:01Z", 44: "2026-10-25T10:59:00Z"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("links %v, want %v", got, want)
	}
	appendLines(main, link(42, "2026-10-25T12:00:00Z"), link(45, "2026-10-25T12:00:01Z"))
	r, _ = claudecode.TailEvents(fixtureContext(sid), main, store)
	r.Commit()
	if k := kindsOf(r.Events); k != "session.pr_linked" {
		t.Fatalf("next hook sent %s", k)
	}
	if e := toLines(t, r.Events)[0]; e["number"] != float64(45) {
		t.Fatalf("next hook sent %v", e)
	}
	b, _ := os.ReadFile(filepath.Join(cursors, "cursors.json"))
	if strings.Contains(string(b), "harness-plugins") {
		t.Fatalf("cursor file names a repository: %s", b)
	}
}
