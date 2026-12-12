package codex

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/neo-tax/harness-plugins/internal/gitident"
)

// Anonymizer turns a real Codex rollout into a fixture. It keeps an explicit
// set of fields per line type (ids, usage numbers, timestamps, versions, the
// model, the branch and commit) and replaces every other value with a
// placeholder, so a field it has never seen is replaced by default.
// Repository names become consistent placeholders.
//
// @spec: codex-adapter#fixtures-anonymized
type Anonymizer struct {
	repos map[string]string
}

// NewAnonymizer returns an anonymizer with an empty repository mapping.
// Reuse one across a session's main and subagent rollouts so their
// placeholders agree.
func NewAnonymizer() *Anonymizer { return &Anonymizer{repos: map[string]string{}} }

const redacted = "[redacted]"

// rule says what to keep of one field's value.
type rule int

const (
	keep    rule = iota // the value as it is, with email addresses replaced
	numbers             // an object's numeric values, at any depth
	cwd                 // a working directory, replaced by a fixed path
	repoURL             // a git remote URL, with the repository replaced
	nested              // an object kept by the schema under the same key
	source              // a thread's source: its kind, never a subagent's name or role
)

// schema is the fields kept of an object, by name; any other field's value
// is replaced.
type schema map[string]rule

var usageRecord = schema{
	"thread_id": keep, "turn_id": keep, "session_id": keep, "root_turn_id": keep, "response_id": keep, "model": keep,
	"usage": numbers, "turn_token_usage": numbers, "thread_token_usage": numbers,
}

// payloads are the payload fields kept for each line type.
var payloads = map[string]schema{
	"session_meta": {
		"id": keep, "session_id": keep, "parent_thread_id": keep, "timestamp": keep, "originator": keep,
		"cli_version": keep, "source": source, "thread_source": keep, "model_provider": keep, "forked_from_id": keep,
		"cwd": cwd, "git": nested,
	},
	"turn_context":       {"turn_id": keep, "root_turn_id": keep, "model": keep, "effort": keep},
	"token_usage_record": usageRecord,
	"event_msg": {
		"type": keep, "turn_id": keep, "root_turn_id": keep, "thread_id": keep, "started_at": keep,
		"completed_at": keep, "duration_ms": keep, "thread_settings": nested, "info": numbers,
	},
	"compacted":     {"latest_token_usage_record": nested},
	"response_item": {"type": keep},
}

// nestedSchemas are the schemas for fields kept as nested.
var nestedSchemas = map[string]schema{
	"git":                       {"branch": keep, "commit_hash": keep, "repository_url": repoURL},
	"thread_settings":           {"model": keep, "service_tier": keep},
	"latest_token_usage_record": usageRecord,
}

var email = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)

// Anonymize copies r to w line by line. Lines that are not JSON objects are
// dropped.
func (a *Anonymizer) Anonymize(r io.Reader, w io.Writer) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	bw := bufio.NewWriter(w)
	for sc.Scan() {
		var m map[string]json.RawMessage
		if json.Unmarshal(sc.Bytes(), &m) != nil || m == nil {
			continue
		}
		var typ string
		json.Unmarshal(m["type"], &typ)
		out := map[string]any{}
		for k, v := range m {
			switch k {
			case "timestamp", "ordinal", "type":
				out[k] = scrub(v)
			case "payload":
				out[k] = a.object(v, payloads[typ])
			default:
				out[k] = redacted
			}
		}
		b, err := json.Marshal(out)
		if err != nil {
			return err
		}
		bw.Write(b)
		bw.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return bw.Flush()
}

// object keeps the fields of raw that s names, by their rules, and replaces
// the value of every other field. A payload of a line type with no schema
// keeps only its type.
func (a *Anonymizer) object(raw json.RawMessage, s schema) any {
	if s == nil {
		s = schema{"type": keep}
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return redacted
	}
	out := map[string]any{}
	for k, v := range m {
		r, ok := s[k]
		if !ok {
			out[k] = redacted
			continue
		}
		switch r {
		case keep:
			out[k] = scrub(v)
		case numbers:
			out[k] = numbersOnly(v)
		case cwd:
			out[k] = "/anonymized/cwd"
		case repoURL:
			var u string
			json.Unmarshal(v, &u)
			out[k] = a.repoURL(u)
		case nested:
			out[k] = a.object(v, nestedSchemas[k])
		case source:
			out[k] = threadSource(v)
		}
	}
	return out
}

// threadSource keeps a session_meta source's kind: a plain string such as
// "cli" or "exec", the subagent kind under "subagent", and a "guardian"-like
// name under "other". A spawned agent's source also names its nickname and
// role, which are replaced.
func threadSource(raw json.RawMessage) any {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return scrub(raw)
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return redacted
	}
	out := map[string]any{}
	for k, v := range m {
		var inner map[string]json.RawMessage
		switch {
		case json.Unmarshal(v, &str) == nil && (k == "other" || k == "subagent"):
			out[k] = scrub(v)
		case json.Unmarshal(v, &inner) == nil:
			out[k] = threadSource(v)
		default:
			out[k] = redacted
		}
	}
	return out
}

// numbersOnly keeps an object's numeric values and nested objects of them,
// and drops everything else; a value that is not an object is replaced.
func numbersOnly(raw json.RawMessage) any {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return redacted
	}
	out := map[string]any{}
	for k, v := range m {
		var n json.Number
		if json.Unmarshal(v, &n) == nil {
			out[k] = n
			continue
		}
		if len(v) > 0 && v[0] == '{' {
			out[k] = numbersOnly(v)
		}
	}
	return out
}

// scrub keeps a JSON value but replaces any email address inside it.
func scrub(raw json.RawMessage) json.RawMessage {
	if !email.Match(raw) {
		return raw
	}
	return email.ReplaceAll(raw, []byte("someone@example.invalid"))
}

// repoURL replaces the repository in a git remote URL with a placeholder,
// keeping its form (SSH or HTTPS) and a well-known public host.
func (a *Anonymizer) repoURL(raw string) string {
	r := gitident.ParseRemoteURL(raw)
	if r == nil {
		return redacted
	}
	name := a.repo(r.Owner + "/" + r.Name)
	host := publicHost(r.Host)
	if strings.HasPrefix(raw, "http") {
		return fmt.Sprintf("https://%s/%s.git", host, name)
	}
	return fmt.Sprintf("git@%s:%s.git", host, name)
}

func (a *Anonymizer) repo(name string) string {
	key := strings.ToLower(name)
	if p, ok := a.repos[key]; ok {
		return p
	}
	p := fmt.Sprintf("example-org/repo-%d", len(a.repos)+1)
	a.repos[key] = p
	return p
}

// publicHost keeps well-known public git hosts; any other host could name
// an organization and becomes a placeholder.
func publicHost(h string) string {
	switch strings.ToLower(h) {
	case "github.com", "gitlab.com", "bitbucket.org":
		return strings.ToLower(h)
	}
	return "git.example.invalid"
}

// AnonymizeSession writes an anonymized copy of a session's main rollout
// and of each of its subagents' rollouts into dst, under their own names,
// decompressing any Codex has compressed. One anonymizer covers them all,
// so their repository placeholders agree.
func AnonymizeSession(mainPath, dst string) error {
	mainPath = strings.TrimSuffix(mainPath, ".zst")
	m, ok := readMeta(mainPath)
	if !ok {
		return fmt.Errorf("%s: no session_meta line", filepath.Base(mainPath))
	}
	paths := []string{mainPath}
	for _, s := range subagentRollouts(mainPath, m.SessionID) {
		paths = append(paths, s.path)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	a := NewAnonymizer()
	for _, p := range paths {
		if err := a.anonymizeFile(p, filepath.Join(dst, filepath.Base(p))); err != nil {
			return err
		}
	}
	return nil
}

func (a *Anonymizer) anonymizeFile(src, dst string) error {
	in, _, err := openRollout(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if err := a.Anonymize(in, out); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
