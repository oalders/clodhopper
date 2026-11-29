package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestScrubString_RedactsSecrets(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		absent  []string
		present []string
	}{
		{"env api key", "MYAPP_ANTHROPIC_API_KEY=sk-ant-supersecret123", []string{"supersecret123"}, []string{"MYAPP_ANTHROPIC_API_KEY", redacted}},
		{"hcloud token", "export HCLOUD_TOKEN=abcdef0123456789", []string{"abcdef0123456789"}, []string{"HCLOUD_TOKEN", redacted}},
		{"single-quoted value", "API_KEY='quotedsecretvalue'", []string{"quotedsecretvalue"}, []string{redacted}},
		{"double-quoted value", `API_KEY="dquotedsecret"`, []string{"dquotedsecret"}, []string{redacted}},
		{"password colon form", "db_password: hunter2hunter2", []string{"hunter2hunter2"}, []string{redacted}},
		{"authorization bearer", "Authorization: Bearer eyJabc.def.ghi", []string{"eyJabc.def.ghi"}, []string{"Authorization", redacted}},
		{"connection string", "postgres://user:supersecretpw@host:5432/db", []string{"supersecretpw"}, []string{"postgres://user:", redacted, "@host"}},
		{"anthropic key bare", "key is sk-ant-api03-ABCDEFGHIJ here", []string{"sk-ant-api03-ABCDEFGHIJ"}, []string{redacted}},
		{"slack token", "tok xoxb-123456789-abcdefABCDEF here", []string{"xoxb-123456789-abcdefABCDEF"}, []string{redacted}},
		{"slack webhook", "post to https://hooks.slack.com/services/T00/B00/XXXXsecret", []string{"XXXXsecret"}, []string{redacted}},
		{"github token", "token ghp_0123456789abcdefABCDEF0123456789zz", []string{"ghp_0123456789abcdefABCDEF0123456789zz"}, []string{redacted}},
		{"aws access key", "key AKIAIOSFODNN7EXAMPLE used", []string{"AKIAIOSFODNN7EXAMPLE"}, []string{redacted}},
		{"harmless text untouched", "git status && go test ./...", nil, []string{"git status && go test ./..."}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := scrubString(tc.in)
			for _, a := range tc.absent {
				if strings.Contains(got, a) {
					t.Errorf("secret survived: %q still in %q", a, got)
				}
			}
			for _, p := range tc.present {
				if !strings.Contains(got, p) {
					t.Errorf("expected %q to remain in %q", p, got)
				}
			}
		})
	}
}

// mustNotContain fails if any needle appears in s.
func mustNotContain(t *testing.T, s string, needles ...string) {
	t.Helper()
	for _, n := range needles {
		if strings.Contains(s, n) {
			t.Errorf("leaked %q in: %s", n, s)
		}
	}
}

func TestScrubPayload_DropsSecretsRegardlessOfType(t *testing.T) {
	raw := []byte(`{
		"hook_event_name": "PreToolUse",
		"tool_name": "Bash",
		"api_key": 1234567890123456,
		"AWS_SECRET_ACCESS_KEY": {"nested": "wJalrXUtnFEMIsupersecret"},
		"real_secret_num": 9876543210,
		"some_token": ["arr-secret-aaa", "arr-secret-bbb"]
	}`)
	out := scrubPayload(raw)
	// All dropped because these keys are not in payloadAllow — the allowlist,
	// not the value's type, is what protects them. (A number under an
	// allowlisted key like duration_ms would be retained verbatim.)
	mustNotContain(t, out,
		"1234567890123456",                 // numeric value under non-allowlisted key
		"wJalrXUtnFEMIsupersecret",         // nested object under non-allowlisted key
		"9876543210",                       // numeric value under non-allowlisted key
		"arr-secret-aaa", "arr-secret-bbb", // array under non-allowlisted key
	)
	// Allowlisted metadata is retained.
	if !strings.Contains(out, "PreToolUse") || !strings.Contains(out, "Bash") {
		t.Errorf("dropped allowlisted metadata: %s", out)
	}
	// Result is valid JSON.
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("not valid JSON: %v (%s)", err, out)
	}
}

func TestScrubPayload_NeverPersistsChatOrTranscript(t *testing.T) {
	raw := []byte(`{
		"hook_event_name": "Stop",
		"transcript_path": "/home/user/.claude/transcripts/secret.jsonl",
		"messages": [{"role": "user", "content": "my whole secret chat history"}],
		"last_assistant_message": "assistant said something private",
		"prompt": "a user prompt that must not be stored verbatim",
		"tool_response": {"stdout": "private file contents here"}
	}`)
	out := scrubPayload(raw)
	mustNotContain(t, out,
		"secret.jsonl",
		"my whole secret chat history",
		"assistant said something private",
		"a user prompt that must not be stored verbatim",
		"private file contents here",
	)
	if !strings.Contains(out, "Stop") {
		t.Errorf("dropped allowlisted event name: %s", out)
	}
}

func TestScrubPayload_ToolInputAllowlistAndScrub(t *testing.T) {
	raw := []byte(`{
		"hook_event_name": "PreToolUse",
		"tool_name": "Edit",
		"tool_input": {
			"file_path": "/repo/main.go",
			"command": "deploy HCLOUD_TOKEN=tok_leak_99",
			"old_string": "secret old content do not store",
			"content": "secret new content do not store"
		}
	}`)
	out := scrubPayload(raw)
	// Allowlisted tool_input fields retained...
	if !strings.Contains(out, "/repo/main.go") {
		t.Errorf("file_path dropped: %s", out)
	}
	// ...but free text within them is scrubbed...
	mustNotContain(t, out, "tok_leak_99")
	// ...and non-allowlisted (content-bearing) fields are dropped entirely.
	mustNotContain(t, out, "secret old content do not store", "secret new content do not store")
}

func TestScrubPayload_UnparseableDropped(t *testing.T) {
	out := scrubPayload([]byte(`not json: API_KEY=leakme123 messages "secret chat"`))
	mustNotContain(t, out, "leakme123", "secret chat")
	if !strings.Contains(out, "_note") {
		t.Errorf("expected omission note, got: %s", out)
	}
}

// A background shell's task id is the one piece of tool_response (and of a
// task-notification prompt) the roster needs; it is hoisted to its own key
// while the rest of both stays dropped, and a malformed id is refused.
func TestScrubPayload_HoistsBackgroundTaskIDs(t *testing.T) {
	for _, c := range []struct {
		name, raw, key, want string
	}{
		{
			"started", `{"hook_event_name":"PostToolUse","tool_name":"Bash",
				"tool_response":{"stdout":"private output","backgroundTaskId":"bmrjj0byy"}}`,
			"background_task_id", "bmrjj0byy",
		},
		{
			"finished", `{"hook_event_name":"UserPromptSubmit",
				"prompt":"<task-notification>\n<task-id>bmrjj0byy</task-id>\n<summary>private summary</summary>"}`,
			"task_notification_id", "bmrjj0byy",
		},
		{
			"malformed id", `{"tool_response":{"backgroundTaskId":"b x\"y"}}`,
			"background_task_id", "",
		},
		{
			"monitor started", `{"tool_name":"Monitor","tool_response":{"taskId":"bmrjj0byy","timeoutMs":300000}}`,
			"background_task_id", "bmrjj0byy",
		},
		{
			"not a monitor", `{"tool_name":"Bash","tool_response":{"taskId":"bmrjj0byy"}}`,
			"background_task_id", "",
		},
		{
			"malformed monitor id", `{"tool_name":"Monitor","tool_response":{"taskId":"b x\"y"}}`,
			"background_task_id", "",
		},
		{
			"not a notification", `{"prompt":"please read <task-notification><task-id>bmrjj0byy</task-id>"}`,
			"task_notification_id", "",
		},
	} {
		out := scrubPayload([]byte(c.raw))
		mustNotContain(t, out, "private output", "private summary", "stdout", "prompt")
		var p map[string]any
		if err := json.Unmarshal([]byte(out), &p); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got, _ := p[c.key].(string); got != c.want {
			t.Errorf("%s: %s = %q, want %q (payload %s)", c.name, c.key, got, c.want, out)
		}
	}
}

// TaskStop's task_id (and KillShell's shell_id) is only ever matched against a
// hoisted task id, so only an id-shaped value is kept.
func TestScrubPayload_ToolInputTaskIDMustBeIDShaped(t *testing.T) {
	for raw, want := range map[string]string{
		`{"tool_input":{"task_id":"bmrjj0byy"}}`:              "bmrjj0byy",
		`{"tool_input":{"shell_id":"bash_1"}}`:                "bash_1",
		`{"tool_input":{"task_id":"stop the deploy please"}}`: "",
		`{"tool_input":{"task_id":42}}`:                       "",
	} {
		var p struct {
			ToolInput map[string]any `json:"tool_input"`
		}
		if err := json.Unmarshal([]byte(scrubPayload([]byte(raw))), &p); err != nil {
			t.Fatal(err)
		}
		got, _ := p.ToolInput["task_id"].(string)
		if id, _ := p.ToolInput["shell_id"].(string); id != "" {
			got = id
		}
		if got != want {
			t.Errorf("%s: kept id %q, want %q", raw, got, want)
		}
	}
}

// A subagent that ends its turn with background work still running sends an
// interim notification; only that marker is kept, as a bool, never the text.
func TestScrubPayload_ParkedSubagentNotification(t *testing.T) {
	head := `<task-notification>\n<task-id>a39a6b9515678e114</task-id>\n<output-file>/x/tasks/a39a6b9515678e114.output</output-file>\n<status>completed</status>\n`
	for _, c := range []struct {
		name, prompt string
		want         bool
	}{
		{"parked", head + `<summary>Agent \"Shepherd rebase repair\" is waiting on its own background work</summary>\n<result>private result</result>`, true},
		{"finished", head + `<summary>Agent \"Shepherd rebase repair\" finished</summary>\n<result>private result</result>`, false},
		{"stopped", head + `<summary>Agent \"Shepherd rebase repair\" was stopped by the user</summary>`, false},
		{"phrase only in the result", head + `<summary>Agent \"x\" finished</summary>\n<result>private result: Agent \"y\" is waiting on its own background work</result>`, false},
		{"not a notification", `please read <task-notification><summary>Agent \"x\" is waiting on its own background work</summary>`, false},
	} {
		out := scrubPayload([]byte(`{"hook_event_name":"UserPromptSubmit","prompt":"` + c.prompt + `"}`))
		mustNotContain(t, out, "private result", "Shepherd", "waiting on its own")
		var p map[string]any
		if err := json.Unmarshal([]byte(out), &p); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got, _ := p["task_notification_parked"].(bool); got != c.want {
			t.Errorf("%s: task_notification_parked = %v, want %v (payload %s)", c.name, got, c.want, out)
		}
	}
}

func TestScrubPayload_KeepsModelKeys(t *testing.T) {
	raw := []byte(`{"hook_event_name":"PostModelSwitch","model":"claude-fable-5-2[1m]","to_model":"claude-opus-5-5","from_model":"claude-fable-5-2","transcript_path":"/x/secret.jsonl"}`)
	var got map[string]any
	if err := json.Unmarshal([]byte(scrubPayload(raw)), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"model": "claude-fable-5-2[1m]", "to_model": "claude-opus-5-5", "from_model": "claude-fable-5-2"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %q", k, got[k], v)
		}
	}
	if _, ok := got["transcript_path"]; ok {
		t.Error("transcript_path survived")
	}
}
