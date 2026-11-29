package main

import (
	"encoding/json"
	"regexp"
)

const redacted = "«redacted»"

// promptPreviewLen caps how much of a user prompt is ever stored.
const promptPreviewLen = 80

// maxFieldLen caps any retained free-text payload field.
const maxFieldLen = 300

// maxPathLen caps a retained filesystem path. Paths get their own, far larger
// cap because cwd is the one retained field that is used FUNCTIONALLY rather
// than just displayed: the dashboard hands it to the operator to paste into a
// terminal, and lookupCI runs `gh pr view` in that literal path. A
// value cut at maxFieldLen (and given a trailing "…") names a directory that
// does not exist, so the cap has to sit above any real path instead of near it.
// The cap counts RUNES, not bytes (truncate slices []rune), so 4096 admits up
// to ~16 KiB of UTF-8 for a maximally multi-byte value. That is deliberate
// slack, not an oversight: PATH_MAX on Linux is 4096 bytes, so no genuine path
// reaches even the rune count, and the field still cannot grow without bound.
const maxPathLen = 4096

// maxSessionIDLen bounds session_id, the roster grouping key. Real ids are
// 36-char UUIDs; longer ones are refused, not truncated, so ids never collide.
// Counted in bytes, unlike maxPathLen: it bounds page weight, and ids are ASCII.
const maxSessionIDLen = 128

// payloadAllow is the set of top-level hook-payload keys we are willing to
// persist. Everything else — notably transcript/chat content (messages,
// content, tool_response, last_assistant_message, transcript_path) — is dropped.
// An allowlist is the only design that can honour "never persist chat content".
var payloadAllow = map[string]bool{
	"hook_event_name":   true,
	"event_type":        true,
	"session_id":        true,
	"tool_use_id":       true,
	"tool_name":         true,
	"agent_id":          true,
	"agent_type":        true,
	"permission_mode":   true,
	"cwd":               true,
	"source":            true,
	"trigger":           true,
	"notification_type": true,
	"matcher":           true,
	"stop_hook_active":  true,
	"duration_ms":       true,
	"model":             true, // SessionStart: the main agent's model id
	"to_model":          true, // PostModelSwitch: the model the session switched to
	"from_model":        true, // PostModelSwitch: the model it left
	"tool_input":        true, // recursed into via toolInputAllow
}

// toolInputAllow is the set of tool_input fields we persist. Fields that can
// carry large or sensitive content (content, old_string, new_string, …) are
// intentionally excluded.
var toolInputAllow = map[string]bool{
	"command":       true,
	"file_path":     true,
	"notebook_path": true,
	"path":          true,
	"pattern":       true,
	"glob":          true,
	"url":           true,
	"description":   true,
	"skill":         true, // names the running /command (fix-gh-issue, code-review, …)
	"limit":         true,
	"offset":        true,
	"timeout":       true,
	"task_id":       true, // TaskStop's target: ends a tracked background shell
	"shell_id":      true, // the same, from KillShell (older Claude Code)
}

// taskNotificationRe matches the prompt Claude Code submits when a background
// task finishes and captures its id. Anchored: the id must open the prompt, so
// a user merely quoting the markup is not read as a notification.
var taskNotificationRe = regexp.MustCompile(`^\s*<task-notification>\s*<task-id>([A-Za-z0-9_-]{1,64})</task-id>`)

// parkedNotificationRe matches a task notification whose summary says the
// subagent ended its turn with background work of its own still running: an
// interim reply, so the subagent is parked, not finished. Only the fixed header
// tags may precede the summary, so the phrase quoted in a free-text <result>
// (which follows it) never matches. Only the resulting bool is stored.
var parkedNotificationRe = regexp.MustCompile(`^\s*<task-notification>\s*<task-id>[A-Za-z0-9_-]{1,64}</task-id>` +
	`(?:\s*<(?:tool-use-id|output-file|status)>[^<]*</(?:tool-use-id|output-file|status)>)*` +
	`\s*<summary>Agent "[^<\n]*" is waiting on its own background work</summary>`)

// taskIDRe bounds a background-task id ("bmrjj0byy") lifted out of a field we
// otherwise drop; anything else is refused rather than stored.
var taskIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Secret-shaped patterns applied to any free-text we retain (summaries and
// allowlisted free-text fields). Each keeps enough context to stay readable.
var scrubPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	// NAME=value / NAME: value where NAME looks like a credential. Handles
	// single- and double-quoted values. This fails closed: prose like
	// "the secret: foo" may over-redact the next word, but it never leaks. We
	// prefer that to tightening the pattern and risking under-redaction of real
	// config (e.g. "password: hunter2").
	{
		regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:TOKEN|SECRET|PASSWORD|PASSWD|API[_-]?KEY|APIKEY|[_-]KEY)[A-Z0-9_]*)(\s*[=:]\s*)(['"]?)([^\s'"]+)(['"]?)`),
		`${1}${2}${3}` + redacted + `${5}`,
	},
	// Authorization: Bearer/Basic <token>
	{
		regexp.MustCompile(`(?i)(authorization\s*:\s*(?:bearer|basic)\s+)(\S+)`),
		`${1}` + redacted,
	},
	// scheme://user:password@host — redact the password segment.
	{
		regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.\-]*://[^:/\s@]+:)([^@/\s]+)(@)`),
		`${1}` + redacted + `${3}`,
	},
	// Anthropic / OpenAI-style provider keys.
	{
		regexp.MustCompile(`\b(sk-ant-[A-Za-z0-9_\-]{8,}|sk-[A-Za-z0-9]{16,})\b`),
		redacted,
	},
	// Slack tokens.
	{
		regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{8,}\b`),
		redacted,
	},
	// Slack / Discord webhook URLs.
	{
		regexp.MustCompile(`https://hooks\.slack\.com/services/\S+`),
		redacted,
	},
	{
		regexp.MustCompile(`https://discord(?:app)?\.com/api/webhooks/\S+`),
		redacted,
	},
	// AWS access key IDs.
	{
		regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
		redacted,
	},
	// GitHub-style tokens.
	{
		regexp.MustCompile(`\b(gh[posu]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`),
		redacted,
	},
	// PEM private key blocks.
	{
		regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`),
		redacted,
	},
}

// scrubString redacts secret-shaped substrings from s.
func scrubString(s string) string {
	for _, p := range scrubPatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

// scrubPayload reduces a raw hook payload to an allowlisted, scrubbed JSON
// object safe to persist. Unparseable input is dropped entirely rather than
// risk a regex-only leak.
func scrubPayload(raw []byte) string {
	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		return `{"_note":"payload omitted (unparseable)"}`
	}
	out := make(map[string]any, len(p))
	for k, v := range p {
		if !payloadAllow[k] {
			continue
		}
		if k == "tool_input" {
			if ti, ok := v.(map[string]any); ok {
				out[k] = filterToolInput(ti)
			}
			continue
		}
		if sv, keep := sanitizeScalar(v); keep {
			out[k] = sv
		}
	}
	// Two opaque ids pair a background shell's (or Monitor's) start with its end
	// for the roster. Each lives inside a field that is otherwise dropped whole
	// (the tool's output; the prompt), so it alone is hoisted to its own key.
	// Monitor names its id taskId; only Monitor's is taken, so no other tool's
	// taskId field is mistaken for a background start.
	if tr, ok := p["tool_response"].(map[string]any); ok {
		if id, ok := tr["backgroundTaskId"].(string); ok && taskIDRe.MatchString(id) {
			out["background_task_id"] = id
		}
		if id, ok := tr["taskId"].(string); ok && p["tool_name"] == "Monitor" && taskIDRe.MatchString(id) {
			out["background_task_id"] = id
		}
	}
	if prompt, ok := p["prompt"].(string); ok {
		if m := taskNotificationRe.FindStringSubmatch(prompt); m != nil {
			out["task_notification_id"] = m[1]
			if parkedNotificationRe.MatchString(prompt) {
				out["task_notification_parked"] = true
			}
		}
	}
	b, err := json.Marshal(out)
	if err != nil {
		return `{"_note":"payload omitted (marshal error)"}`
	}
	return string(b)
}

// filterToolInput keeps only allowlisted tool_input fields, scrubbing strings.
func filterToolInput(ti map[string]any) map[string]any {
	out := make(map[string]any)
	for k, v := range ti {
		if !toolInputAllow[k] {
			continue
		}
		// These two are only ever matched against a hoisted task id, so a value
		// of any other shape is refused rather than stored as free text.
		if k == "task_id" || k == "shell_id" {
			if id, ok := v.(string); !ok || !taskIDRe.MatchString(id) {
				continue
			}
		}
		if sv, keep := sanitizeScalar(v); keep {
			out[k] = sv
		}
	}
	return out
}

// sanitizeScalar returns a persistable form of a value: scrubbed+truncated for
// strings, as-is for numbers/bools, and dropped for objects/arrays (keep=false).
func sanitizeScalar(v any) (any, bool) {
	switch t := v.(type) {
	case string:
		return truncate(scrubString(t), maxFieldLen), true
	case float64, bool, nil:
		return t, true
	default:
		return nil, false
	}
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
