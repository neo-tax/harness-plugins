// Package codex is the Codex adapter: it maps Codex's hook payloads and
// rollouts (its per-thread transcripts) into session events.
package codex

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/neo-tax/harness-plugins/contract"
	"github.com/neo-tax/harness-plugins/internal/cursor"
	"github.com/neo-tax/harness-plugins/internal/gitident"
)

// Harness is the harness name carried on every event from this adapter.
const Harness = "codex"

// Context is what a hook knows besides the rollout.
type Context struct {
	DeviceID     string
	AgentVersion string
	SessionID    string
	Now          time.Time
	// Git is the working directory's identity at hook time, which every
	// turn carries, since a rollout records git state only at its start.
	Git gitident.Identity
}

func (c Context) envelope(version string) contract.Envelope {
	var v *string
	if version != "" {
		v = &version
	}
	return contract.Envelope{
		ContractVersion: contract.Version, DeviceID: c.DeviceID, Harness: Harness, HarnessVersion: v,
		AgentVersion: c.AgentVersion, SessionID: c.SessionID, SentAt: c.Now.UTC(),
	}
}

// line is a rollout line's envelope; payload is decoded by type.
type line struct {
	Timestamp time.Time       `json:"timestamp"`
	Type      string          `json:"type"`
	Payload   json.RawMessage `json:"payload"`
}

// payload is the subset of every payload type the parser reads. Messages,
// reasoning, tool calls and their output, instructions, and the working
// directory have no field here, so they are never decoded into memory as
// values.
//
// @spec: codex-adapter#content-never-read-into-events
type payload struct {
	Type string `json:"type"`
	// session_meta
	ID         string `json:"id"`
	CLIVersion string `json:"cli_version"`
	// turn_context and token_usage_record
	Model string `json:"model"`
	// token_usage_record
	ThreadID   string      `json:"thread_id"`
	ResponseID string      `json:"response_id"`
	Usage      *tokenUsage `json:"usage"`
	// event_msg thread_settings_applied
	ThreadSettings *struct {
		ServiceTier string `json:"service_tier"`
	} `json:"thread_settings"`
}

type tokenUsage struct {
	InputTokens           int64 `json:"input_tokens"`
	CachedInputTokens     int64 `json:"cached_input_tokens"`
	CacheWriteInputTokens int64 `json:"cache_write_input_tokens"`
	OutputTokens          int64 `json:"output_tokens"`
}

// mapUsage maps a record's usage to the contract's. OpenAI's input_tokens
// includes cached input, which the contract's input does not, and reasoning
// tokens are inside output_tokens, which is how OpenAI bills them.
//
// @spec: codex-adapter#usage-mapping
func mapUsage(u *tokenUsage, tier string) contract.Usage {
	if u == nil {
		return contract.UnknownUsage()
	}
	n := func(v int64) *int64 { v = max(v, 0); return &v }
	out := contract.Usage{
		Input:        n(u.InputTokens - u.CachedInputTokens - u.CacheWriteInputTokens),
		Output:       n(u.OutputTokens),
		CacheWrite5m: n(u.CacheWriteInputTokens),
		CacheWrite1h: n(0),
		CacheRead:    n(u.CachedInputTokens),
		Source:       contract.UsageSourceTranscript,
	}
	if tier != "" {
		out.ServiceTier = &tier
	}
	return out
}

// tail is what one read of one rollout produced.
type tail struct {
	events   []any
	cursor   cursor.Cursor
	failures int
}

// openRollout opens a rollout by its logical path, the .jsonl it was
// written as. Once Codex has compressed it to .jsonl.zst, that is read
// instead, decompressed. The reader is positioned at the start; size is -1
// for a compressed rollout.
//
// @spec: codex-adapter#compressed-rollouts-read
func openRollout(path string) (r io.ReadCloser, size int64, err error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		zf, zerr := os.Open(path + ".zst")
		if zerr != nil {
			return nil, 0, err
		}
		d, derr := zstd.NewReader(zf, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
		if derr != nil {
			zf.Close()
			return nil, 0, derr
		}
		return zstdFile{d, zf}, -1, nil
	}
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, fi.Size(), nil
}

type zstdFile struct {
	d *zstd.Decoder
	f *os.File
}

func (z zstdFile) Read(p []byte) (int, error) { return z.d.Read(p) }
func (z zstdFile) Close() error               { z.d.Close(); return z.f.Close() }

// readTail reads a rollout from its cursor to the last complete line and
// returns one session.turn per token_usage_record of the rollout's own
// thread not yet emitted.
//
// @spec: codex-adapter#turns-from-rollout-tail
// @spec: codex-adapter#turn-per-usage-record
// @spec: codex-adapter#copied-records-skipped
func readTail(ctx Context, path string, c cursor.Cursor, subagentID *string) (tail, error) {
	out := tail{cursor: c}
	f, size, err := openRollout(path)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 256<<10)
	first, _ := r.Peek(4 << 10)
	head := firstLineID(first)
	// A rollout shorter than the cursor, or whose first line changed, was
	// rewritten (Codex migrates old rollouts to a new layout); read it
	// again from the start and let the server's idempotency key discard
	// what it has already seen.
	if (size >= 0 && size < c.Offset) || (c.Offset > 0 && c.Head != head) {
		c = cursor.Cursor{}
	}
	c.Head = head
	if c.Thread == "" {
		c.Thread = threadFromName(path)
	}
	out.cursor = c
	if err := skip(f, r, c.Offset); errors.Is(err, io.EOF) {
		// A compressed rollout shorter than the cursor: nothing new, and
		// Codex compresses only rollouts it has stopped writing.
		return out, nil
	} else if err != nil {
		return out, err
	}
	offset := c.Offset
	seen := map[string]bool{}
	if c.MessageID != "" {
		seen[c.MessageID] = true
	}
	for {
		raw, err := r.ReadBytes('\n')
		if err == io.EOF {
			break // a partial last line is read again by the next hook
		}
		if err != nil {
			return out, err
		}
		offset += int64(len(raw))
		out.cursor.Offset = offset

		var l line
		var p payload
		if json.Unmarshal(raw, &l) != nil || json.Unmarshal(l.Payload, &p) != nil {
			out.failures++
			continue
		}
		switch l.Type {
		case "session_meta":
			// Only the rollout's first line is its own session_meta; one
			// copied from a parent names the parent.
			if offset == int64(len(raw)) {
				if p.ID != "" {
					out.cursor.Thread = p.ID
				}
				out.cursor.Version = p.CLIVersion
			}
		case "turn_context":
			if p.Model != "" {
				out.cursor.Model = p.Model
			}
		case "event_msg":
			// thread_settings is a snapshot of every setting, so one that
			// names no tier means the thread has none.
			if p.Type == "thread_settings_applied" && p.ThreadSettings != nil {
				out.cursor.ServiceTier = p.ThreadSettings.ServiceTier
			}
		case "token_usage_record":
			if p.ResponseID == "" || p.ThreadID != out.cursor.Thread || seen[p.ResponseID] {
				continue
			}
			seen[p.ResponseID] = true
			out.cursor.MessageID = p.ResponseID
			out.events = append(out.events, ctx.turn(l, p, subagentID, out.cursor))
		}
	}
	return out, nil
}

// skip moves r, which reads f through a buffer, offset bytes into the
// rollout: by seeking a plain file, or by reading through a compressed one.
// It returns io.EOF when the rollout is shorter than offset.
func skip(f io.Reader, r *bufio.Reader, offset int64) error {
	if file, ok := f.(*os.File); ok {
		if _, err := file.Seek(offset, io.SeekStart); err != nil {
			return err
		}
		r.Reset(file)
		return nil
	}
	if _, err := io.CopyN(io.Discard, r, offset); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) {
			return io.EOF
		}
		return err
	}
	return nil
}

// nameID matches the thread id that ends a rollout's file name.
var nameID = regexp.MustCompile(`([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})\.jsonl(\.zst)?$`)

// threadFromName is the thread id in a rollout's file name, which Codex
// names after the thread, so a rollout whose session_meta line is
// unreadable still recognizes its own records.
func threadFromName(path string) string {
	if m := nameID.FindStringSubmatch(filepath.Base(path)); m != nil {
		return m[1]
	}
	return ""
}

// firstLineID is a short hash of a file's first line, or of its first 4 KB when
// the line is longer, or "" when the file has neither.
func firstLineID(b []byte) string {
	if i := bytes.IndexByte(b, '\n'); i >= 0 {
		b = b[:i+1]
	} else if len(b) < 4<<10 {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// turn builds a session.turn from a token_usage_record.
//
// @spec: codex-adapter#model-per-turn
// @spec: codex-adapter#service-tier-from-settings
// @spec: codex-adapter#branch-per-turn
// @spec: codex-adapter#rollout-version-recorded
func (ctx Context) turn(l line, p payload, subagentID *string, c cursor.Cursor) contract.Turn {
	f := contract.TurnFields{
		MessageID:  p.ResponseID,
		SubagentID: subagentID,
		Timestamp:  l.Timestamp.UTC(),
		HeadSHA:    ctx.Git.HeadSHA,
		Branch:     ctx.Git.Branch,
		Usage:      mapUsage(p.Usage, c.ServiceTier),
	}
	model := p.Model
	if model == "" {
		model = c.Model
	}
	if model != "" {
		f.Model = &model
	}
	return contract.NewTurn(ctx.envelope(c.Version), f)
}

// Result is what one read of a session's rollouts produced.
type Result struct {
	Events []any
	// ParseFailures counts lines that were not valid JSON, so a Codex
	// format change shows up in diagnostics.
	ParseFailures int
	// Commit advances the cursors past what was read. Call it only after
	// the events are queued.
	Commit func() error
}

// TailEvents reads the new tail of a session's main rollout and of each of
// its subagents' rollouts, from their cursors, and returns their events.
// Subagent turns carry the session's id and the subagent's thread id.
//
// @spec: codex-adapter#subagent-rollouts-scanned
func TailEvents(ctx Context, mainPath string, store *cursor.Store) (Result, error) {
	mainPath = strings.TrimSuffix(mainPath, ".zst")
	res, moves, err := tailWith(ctx, mainPath, store.All(), subagentRollouts(mainPath, ctx.SessionID))
	res.Commit = func() error { return store.Update(moves) }
	return res, err
}

// tailWith reads a session's main rollout and its subagents' from the given
// cursors and returns the cursors it would move to.
func tailWith(ctx Context, mainPath string, cursors map[string]cursor.Cursor, subagents []subagent) (Result, map[string]cursor.Cursor, error) {
	moves := map[string]cursor.Cursor{}
	var res Result
	var errs []error
	read := func(path string, sub *string) {
		t, err := readTail(ctx, path, cursors[path], sub)
		if err != nil {
			errs = append(errs, err)
			return
		}
		res.Events = append(res.Events, t.events...)
		res.ParseFailures += t.failures
		moves[path] = t.cursor
	}
	read(mainPath, nil)
	for _, s := range subagents {
		id := s.thread
		read(s.path, &id)
	}
	return res, moves, errors.Join(errs...)
}

// rolloutName is a rollout's file name, plain or compressed.
var rolloutName = regexp.MustCompile(`^rollout-.+\.jsonl(\.zst)?$`)

// dateDir matches the YYYY/MM/DD directories Codex files rollouts under.
var dateDir = regexp.MustCompile(`^\d{4}/\d{2}/\d{2}$`)

// subagent is a subagent's rollout, by its logical path, and its thread id.
type subagent struct{ path, thread string }

// subagentRollouts finds the rollouts of a session's subagents: those whose
// session_meta names the session under another thread id. A subagent's
// rollout is filed under the day it started, which is the main rollout's
// day or a later one, so the main rollout's directory and the date
// directories after it are scanned.
func subagentRollouts(mainPath, sessionID string) []subagent {
	dir := filepath.Dir(mainPath)
	dirs := []string{dir}
	root := filepath.Dir(filepath.Dir(filepath.Dir(dir)))
	if rel, err := filepath.Rel(root, dir); err == nil && dateDir.MatchString(filepath.ToSlash(rel)) {
		later, _ := filepath.Glob(filepath.Join(root, "[0-9]*", "[0-9]*", "[0-9]*"))
		sort.Strings(later)
		for _, d := range later {
			if d > dir {
				dirs = append(dirs, d)
			}
		}
	}
	var out []subagent
	seen := map[string]bool{mainPath: true}
	for _, d := range dirs {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if e.IsDir() || !rolloutName.MatchString(e.Name()) {
				continue
			}
			path := strings.TrimSuffix(filepath.Join(d, e.Name()), ".zst")
			if seen[path] {
				continue
			}
			seen[path] = true
			m, ok := readMeta(path)
			if ok && m.SessionID == sessionID && m.ID != "" && m.ID != sessionID {
				out = append(out, subagent{path: path, thread: m.ID})
			}
		}
	}
	return out
}

// meta is the session_meta a rollout opens with.
type meta struct {
	ID         string    `json:"id"`
	SessionID  string    `json:"session_id"`
	Timestamp  time.Time `json:"timestamp"`
	CLIVersion string    `json:"cli_version"`
	Originator string    `json:"originator"`
	ForkedFrom string    `json:"forked_from_id"`
	// Git is the working directory's state when the session started, which
	// a backfill, with no hook time, attributes the session to.
	Git struct {
		Branch        string `json:"branch"`
		CommitHash    string `json:"commit_hash"`
		RepositoryURL string `json:"repository_url"`
	} `json:"git"`
}

// readMeta reads a rollout's first line, its session_meta. Codex fills a
// missing session_id from the thread id, and so does this.
func readMeta(path string) (meta, bool) {
	f, _, err := openRollout(path)
	if err != nil {
		return meta{}, false
	}
	defer f.Close()
	raw, err := bufio.NewReaderSize(f, 64<<10).ReadBytes('\n')
	if err != nil {
		return meta{}, false
	}
	var l struct {
		Type    string `json:"type"`
		Payload meta   `json:"payload"`
	}
	if json.Unmarshal(raw, &l) != nil || l.Type != "session_meta" {
		return meta{}, false
	}
	if l.Payload.SessionID == "" {
		l.Payload.SessionID = l.Payload.ID
	}
	return l.Payload, true
}
