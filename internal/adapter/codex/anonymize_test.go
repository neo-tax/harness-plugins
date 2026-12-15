package codex_test

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/neo-tax/harness-plugins/internal/adapter/codex"
	"github.com/neo-tax/harness-plugins/internal/cursor"
)

// rolloutLines is a rollout with one line of every kind the parser reads and
// a few it does not, each carrying content that must not survive.
var rolloutLines = []string{
	`{"timestamp":"2026-12-09T23:50:33.945Z","ordinal":0,"type":"session_meta","payload":{"id":"01a25d37-48d4-7523-988c-1d8990bd4c37","session_id":"01a25d36-8ed0-7330-ac4c-e3623a54989e","parent_thread_id":"01a25d36-8ed0-7330-ac4c-e3623a54989e","timestamp":"2026-12-09T23:50:33.941Z","cwd":"/Users/someone/acme","originator":"Codex Desktop","cli_version":"0.171.0-alpha.13.2","source":{"subagent":{"other":"guardian"}},"thread_source":"acme-review-bot","model_provider":"acme-gateway","creator_user_id":"user-SECRETID","creator_account_id":"acct-secret","base_instructions":{"text":"You are Acme's helper"},"runtime_workspace_roots":["/Users/someone/acme"],"git":{"branch":"feature/X","commit_hash":"0123456789abcdef0123456789abcdef01234567","repository_url":"git@github.com:Acme/Secret-Repo.git"}}}`,
	`{"timestamp":"2026-12-09T23:50:33.950Z","ordinal":6,"type":"turn_context","payload":{"turn_id":"turn-1","root_turn_id":"turn-1","model":"gpt-5.5-codex","effort":"low","cwd":"/Users/someone/acme","developer_instructions":"Acme rules"}}`,
	`{"timestamp":"2026-12-09T23:50:33.951Z","ordinal":7,"type":"event_msg","payload":{"type":"thread_settings_applied","thread_id":"t","thread_settings":{"model":"gpt-5.5-codex","service_tier":"priority","approval_policy":"never","cwd":"/Users/someone/acme"}}}`,
	`{"timestamp":"2026-12-09T23:50:34.000Z","ordinal":8,"type":"event_msg","payload":{"type":"user_message","message":"fix Acme's login bug","images":[]}}`,
	`{"timestamp":"2026-12-09T23:50:35.000Z","ordinal":9,"type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done with Acme"}]}}`,
	`{"timestamp":"2026-12-09T23:50:35.500Z","ordinal":10,"type":"response_item","payload":{"type":"function_call","name":"shell","arguments":"cat ~/.ssh/id_rsa","call_id":"call_1"}}`,
	`{"timestamp":"2026-12-09T23:50:41.869Z","ordinal":17,"type":"token_usage_record","payload":{"thread_id":"t","turn_id":"turn-1","session_id":"s","root_turn_id":"turn-1","response_id":"resp_A","usage":{"input_tokens":19490,"cached_input_tokens":5888,"cache_write_input_tokens":0,"output_tokens":260,"reasoning_output_tokens":195,"total_tokens":19750},"thread_token_usage":{"input_tokens":19490}}}`,
	`{"timestamp":"2026-12-09T23:50:41.871Z","ordinal":19,"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn-1","last_agent_message":"Acme is fixed","duration_ms":7914}}`,
	`{"timestamp":"2026-12-09T23:50:42.000Z","ordinal":20,"type":"compacted","payload":{"message":"summary of Acme work","replacement_history":[{"text":"Acme"}],"latest_token_usage_record":{"response_id":"resp_OLD","turn_id":"turn-0","usage":{"input_tokens":5}}}}`,
	`{"timestamp":"2026-12-09T23:50:43.000Z","ordinal":21,"type":"brand_new_kind","payload":{"type":"x","secret":"someone@example.com from Acme"}}`,
}

// @spec: codex-adapter#fixtures-anonymized
func TestAnonymizerStripsContentKeepsWhatTheParserReads(t *testing.T) {
	var out bytes.Buffer
	if err := codex.NewAnonymizer().Anonymize(strings.NewReader(strings.Join(rolloutLines, "\n")+"\n"), &out); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, secret := range []string{"Acme", "acme", "Secret-Repo", "SECRETID", "acct-secret", "id_rsa", "someone", "login bug", "Done with"} {
		if strings.Contains(got, secret) {
			t.Errorf("anonymized output contains %q", secret)
		}
	}
	for _, keep := range []string{
		"resp_A", "turn-1", `"input_tokens":19490`, `"reasoning_output_tokens":195`, "gpt-5.5-codex",
		"0.171.0-alpha.13.2", "Codex Desktop", "guardian", "feature/X", "0123456789abcdef0123456789abcdef01234567",
		`"service_tier":"priority"`, "01a25d36-8ed0-7330-ac4c-e3623a54989e", "2026-12-09T23:50:41.869Z", `"type":"user_message"`,
		"git@github.com:example-org/repo-1.git", "resp_OLD",
	} {
		if !strings.Contains(got, keep) {
			t.Errorf("anonymized output lost %q", keep)
		}
	}
	if n := strings.Count(got, "\n"); n != len(rolloutLines) {
		t.Errorf("%d lines, want %d: a line was dropped", n, len(rolloutLines))
	}
}

// A field the anonymizer has never seen is replaced, not kept.
// @spec: codex-adapter#fixtures-anonymized
func TestAnonymizerReplacesUnknownFields(t *testing.T) {
	var out bytes.Buffer
	src := `{"timestamp":"2026-12-09T23:50:41.869Z","type":"token_usage_record","payload":{"response_id":"resp_A","new_note":"Acme","usage":{"input_tokens":1,"comment":"Acme"}}}` + "\n"
	if err := codex.NewAnonymizer().Anonymize(strings.NewReader(src), &out); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"timestamp": "2026-12-09T23:50:41.869Z", "type": "token_usage_record",
		"payload": map[string]any{"response_id": "resp_A", "new_note": "[redacted]", "usage": map[string]any{"input_tokens": 1.0}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
}

// A session's anonymized rollouts, compressed ones included, parse to the
// same event stream as the originals.
// @spec: codex-adapter#fixtures-anonymized
func TestAnonymizedSessionParsesTheSame(t *testing.T) {
	main, sid := copyFixture(t, "testdata/fixtures/synthetic-0.177.3")
	guardian, _ := filepath.Glob(filepath.Join(filepath.Dir(main), "*000000000002.jsonl"))
	compress(t, guardian[0])
	dst := t.TempDir()
	if err := codex.AnonymizeSession(main, dst); err != nil {
		t.Fatal(err)
	}
	anon := filepath.Join(dst, filepath.Base(main))
	r, err := codex.TailEvents(fixtureContext(sid), anon, cursor.Open(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := filepath.Glob(filepath.Join(dst, "*")); len(n) != 2 {
		t.Fatalf("wrote %v, want the main rollout and its one subagent's", n)
	}
	compare(t, toLines(t, r.Events), readExpected(t, "testdata/fixtures/synthetic-0.177.3/expected.jsonl"))
}

// A spawned agent's source keeps its kind but not the nickname or role the
// engineer gave it.
// @spec: codex-adapter#fixtures-anonymized
func TestAnonymizerKeepsOnlyTheSourceKind(t *testing.T) {
	in := `{"timestamp":"t","type":"session_meta","payload":{"id":"a","source":{"subagent":{"thread_spawn":{"parent_thread_id":"p","depth":1,"agent_nickname":"Acme bot","agent_role":"Acme reviewer"}}}}}` + "\n" +
		`{"timestamp":"t","type":"session_meta","payload":{"id":"b","source":"exec"}}` + "\n" +
		`{"timestamp":"t","type":"session_meta","payload":{"id":"c","source":{"subagent":"review"}}}` + "\n"
	var out bytes.Buffer
	if err := codex.NewAnonymizer().Anonymize(strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); strings.Contains(s, "Acme") || !strings.Contains(s, `"thread_spawn"`) || !strings.Contains(s, `"source":"exec"`) || !strings.Contains(s, `"subagent":"review"`) {
		t.Fatalf("%s", s)
	}
}
