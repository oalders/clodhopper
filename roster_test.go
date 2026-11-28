package main

import (
	"database/sql"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestClassifyRollup(t *testing.T) {
	run := func(status, conclusion string) rollupNode {
		return rollupNode{Typename: "CheckRun", Status: status, Conclusion: conclusion}
	}
	ctx := func(state string) rollupNode { return rollupNode{Typename: "StatusContext", State: state} }
	named := func(n rollupNode, name string) rollupNode { n.Name = name; return n }
	namedCtx := func(state, context string) rollupNode { n := ctx(state); n.Context = context; return n }
	at := func(n rollupNode, minute int) rollupNode {
		n.StartedAt = time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC)
		return n
	}
	wf := func(n rollupNode, workflow string) rollupNode { n.WorkflowName = workflow; return n }
	// attempt is one run of the Actions job ci/gate, started at minute (0: not started).
	attempt := func(status, conclusion string, minute int) rollupNode {
		n := wf(named(run(status, conclusion), "gate"), "ci")
		if minute > 0 {
			n = at(n, minute)
		}
		return n
	}
	cases := []struct {
		name  string
		nodes []rollupNode
		want  ciResult
	}{
		{"none", nil, ciResult{}},
		{"passes and skips are green", []rollupNode{run("COMPLETED", "SUCCESS"), run("COMPLETED", "NEUTRAL"), run("COMPLETED", "SKIPPED"), run("COMPLETED", "STALE"), ctx("SUCCESS")}, ciResult{State: "green", Passes: 3}},
		{"incomplete run is pending", []rollupNode{run("COMPLETED", "SUCCESS"), run("IN_PROGRESS", "")}, ciResult{State: "pending", Passes: 1}},
		{"expected context is pending", []rollupNode{ctx("EXPECTED")}, ciResult{State: "pending"}},
		{"pending context is pending", []rollupNode{ctx("PENDING")}, ciResult{State: "pending"}},
		{"every fail conclusion counts", []rollupNode{run("COMPLETED", "FAILURE"), run("COMPLETED", "TIMED_OUT"), run("COMPLETED", "ACTION_REQUIRED"), run("COMPLETED", "STARTUP_FAILURE"), run("COMPLETED", "CANCELLED"), run("QUEUED", "")}, ciResult{State: "failing", Fails: 5}},
		{"failed contexts count", []rollupNode{ctx("FAILURE"), ctx("ERROR"), ctx("SUCCESS")}, ciResult{State: "failing", Fails: 2, Passes: 1}},
		{"pending context named after a finished run is skipped", []rollupNode{namedCtx("PENDING", "ci"), namedCtx("EXPECTED", "ci"), named(run("COMPLETED", "SUCCESS"), "ci")}, ciResult{State: "green", Passes: 1}},
		{"unnamed context does not match an unnamed run", []rollupNode{run("COMPLETED", "SUCCESS"), ctx("PENDING")}, ciResult{State: "pending", Passes: 1}},
		{"pending context with another name stays pending", []rollupNode{named(run("COMPLETED", "SUCCESS"), "ci"), namedCtx("PENDING", "gate")}, ciResult{State: "pending", Passes: 1}},
		{"same-name run still in progress stays pending", []rollupNode{named(run("IN_PROGRESS", ""), "ci"), namedCtx("PENDING", "ci")}, ciResult{State: "pending"}},
		{"re-run in progress keeps a same-name gate pending", []rollupNode{named(run("COMPLETED", "SUCCESS"), "ci"), named(run("IN_PROGRESS", ""), "ci"), namedCtx("PENDING", "ci")}, ciResult{State: "pending", Passes: 1}},
		{"same-name failed run still fails", []rollupNode{named(run("COMPLETED", "FAILURE"), "ci"), namedCtx("PENDING", "ci")}, ciResult{State: "failing", Fails: 1}},
		{"cancelled run superseded by a re-run is dropped", []rollupNode{attempt("COMPLETED", "CANCELLED", 1), attempt("COMPLETED", "SUCCESS", 2)}, ciResult{State: "green", Passes: 1}},
		{"failed re-run of a passed run still fails", []rollupNode{attempt("COMPLETED", "SUCCESS", 1), attempt("COMPLETED", "FAILURE", 2)}, ciResult{State: "failing", Fails: 1}},
		{"queued re-run supersedes a failed run", []rollupNode{attempt("COMPLETED", "FAILURE", 1), attempt("QUEUED", "", 0)}, ciResult{State: "pending"}},
		{"same name in another workflow is not a re-run", []rollupNode{wf(attempt("COMPLETED", "FAILURE", 1), "a"), wf(attempt("COMPLETED", "SUCCESS", 2), "b")}, ciResult{State: "failing", Fails: 1, Passes: 1}},
		{"same name without a workflow is not a re-run", []rollupNode{wf(attempt("COMPLETED", "FAILURE", 1), ""), wf(attempt("COMPLETED", "SUCCESS", 2), "")}, ciResult{State: "failing", Fails: 1, Passes: 1}},
		{"equal start times keep both runs", []rollupNode{attempt("COMPLETED", "FAILURE", 1), attempt("COMPLETED", "SUCCESS", 1)}, ciResult{State: "failing", Fails: 1, Passes: 1}},
		{"run cancelled before it started yields to its re-run", []rollupNode{attempt("COMPLETED", "CANCELLED", 0), attempt("COMPLETED", "SUCCESS", 2)}, ciResult{State: "green", Passes: 1}},
		{"run cancelled before it started does not hide a started failure", []rollupNode{attempt("COMPLETED", "FAILURE", 1), attempt("COMPLETED", "CANCELLED", 0)}, ciResult{State: "failing", Fails: 1}},
		{"run cancelled before it started yields to a queued re-run", []rollupNode{attempt("COMPLETED", "CANCELLED", 0), attempt("QUEUED", "", 0)}, ciResult{State: "pending"}},
		{"runs that never started are all kept", []rollupNode{attempt("COMPLETED", "CANCELLED", 0), attempt("COMPLETED", "STARTUP_FAILURE", 0)}, ciResult{State: "failing", Fails: 2}},
		{"stuck queued attempt masks a finished success", []rollupNode{attempt("QUEUED", "", 0), attempt("COMPLETED", "SUCCESS", 2)}, ciResult{State: "pending"}},
		{"in-progress re-run supersedes a failed run", []rollupNode{attempt("COMPLETED", "FAILURE", 1), attempt("IN_PROGRESS", "", 2)}, ciResult{State: "pending"}},
		{"queued re-run in another workflow supersedes nothing", []rollupNode{wf(attempt("COMPLETED", "FAILURE", 1), "a"), wf(attempt("QUEUED", "", 0), "b")}, ciResult{State: "failing", Fails: 1}},
		{"stale in-progress run superseded by a finished re-run", []rollupNode{attempt("IN_PROGRESS", "", 1), attempt("COMPLETED", "SUCCESS", 2)}, ciResult{State: "green", Passes: 1}},
		{"only the newest of three attempts counts", []rollupNode{attempt("COMPLETED", "FAILURE", 1), attempt("COMPLETED", "CANCELLED", 2), attempt("COMPLETED", "SUCCESS", 3)}, ciResult{State: "green", Passes: 1}},
		{"unnamed runs are never deduped", []rollupNode{at(wf(run("COMPLETED", "FAILURE"), "ci"), 1), at(wf(run("COMPLETED", "SUCCESS"), "ci"), 2)}, ciResult{State: "failing", Fails: 1, Passes: 1}},
		{"unknown values fail closed", []rollupNode{run("COMPLETED", "NEW"), ctx("NEW"), {Typename: "NewNode"}}, ciResult{State: "failing", Fails: 3}},
	}
	for _, c := range cases {
		if got := classifyRollup(c.nodes); got != c.want {
			t.Errorf("%s: classifyRollup = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// mergeStateStatus only refines the rollup's verdict: UNSTABLE softens a red,
// DIRTY (and only DIRTY) flags a conflict, isDraft passes through, a finished PR
// yields only Done (its rollup is stale), and junk output yields no CI.
func TestParsePRView(t *testing.T) {
	const failed = `{"__typename":"CheckRun","status":"COMPLETED","conclusion":"FAILURE"}`
	const passed = `{"__typename":"CheckRun","status":"COMPLETED","conclusion":"SUCCESS"}`
	cases := []struct {
		name string
		out  string
		want ciResult
	}{
		{"unstable softens failing", `{"mergeStateStatus":"UNSTABLE","statusCheckRollup":[` + failed + `]}`, ciResult{State: "soft-failing", Fails: 1}},
		{"blocked stays failing", `{"mergeStateStatus":"BLOCKED","statusCheckRollup":[` + failed + `]}`, ciResult{State: "failing", Fails: 1}},
		{"blocked with green checks stays green", `{"mergeStateStatus":"BLOCKED","statusCheckRollup":[` + passed + `]}`, ciResult{State: "green", Passes: 1}},
		{"dirty is a conflict", `{"mergeStateStatus":"DIRTY","statusCheckRollup":[` + passed + `]}`, ciResult{State: "green", Passes: 1, Conflict: true}},
		{"conflict without checks", `{"mergeStateStatus":"DIRTY","statusCheckRollup":[]}`, ciResult{Conflict: true}},
		{"unknown is no conflict", `{"mergeStateStatus":"UNKNOWN","statusCheckRollup":[` + failed + `]}`, ciResult{State: "failing", Fails: 1}},
		{"draft", `{"isDraft":true,"statusCheckRollup":[` + passed + `]}`, ciResult{State: "green", Passes: 1, Draft: true}},
		{"draft gate named after a finished job is green", `{"isDraft":true,"statusCheckRollup":[{"__typename":"CheckRun","name":"ci","status":"COMPLETED","conclusion":"SUCCESS"},{"__typename":"StatusContext","context":"ci","state":"PENDING"}]}`, ciResult{State: "green", Passes: 1, Draft: true}},
		{"merged drops the stale verdict", `{"state":"MERGED","isDraft":true,"mergeStateStatus":"DIRTY","statusCheckRollup":[` + failed + `]}`, ciResult{Done: "merged"}},
		{"closed drops the stale verdict", `{"state":"CLOSED","isDraft":true,"mergeStateStatus":"DIRTY","statusCheckRollup":[` + failed + `]}`, ciResult{Done: "closed"}},
		{"open keeps its number and repo", `{"number":7,"url":"https://github.com/o/r/pull/7","state":"OPEN","statusCheckRollup":[` + passed + `]}`, ciResult{State: "green", Passes: 1, PRNumber: 7, PRRepo: "o/r"}},
		{"merged keeps its number, repo and merge time", `{"number":7,"url":"https://github.com/o/r/pull/7","state":"MERGED","mergedAt":"2026-10-21T11:00:00Z"}`, ciResult{Done: "merged", PRNumber: 7, PRRepo: "o/r", MergedAt: time.Date(2026, 10, 21, 11, 0, 0, 0, time.UTC)}},
		{"a non-github url yields no repo", `{"number":7,"url":"https://ghe.example/o/r/pull/7","state":"CLOSED"}`, ciResult{Done: "closed", PRNumber: 7}},
		{"rollup since is the newest check start", `{"statusCheckRollup":[{"__typename":"CheckRun","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-10-18T11:30:00Z"},{"__typename":"StatusContext","state":"SUCCESS","startedAt":"2026-10-18T11:40:00Z"},{"__typename":"CheckRun","status":"QUEUED","startedAt":"0001-01-01T00:00:00Z"}]}`, ciResult{State: "pending", Passes: 2, RollupSince: time.Date(2026, 10, 18, 11, 40, 0, 0, time.UTC)}},
		{"a re-run supersedes by workflowName and startedAt", `{"statusCheckRollup":[{"__typename":"CheckRun","name":"gate","workflowName":"ci","status":"COMPLETED","conclusion":"CANCELLED","startedAt":"2026-10-18T11:30:00Z"},{"__typename":"CheckRun","name":"gate","workflowName":"ci","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-10-18T11:31:00Z"},{"__typename":"CheckRun","name":"gate","workflowName":"other","status":"COMPLETED","conclusion":"FAILURE","startedAt":"2026-10-18T11:29:00Z"}]}`, ciResult{State: "failing", Fails: 1, Passes: 1, RollupSince: time.Date(2026, 10, 18, 11, 31, 0, 0, time.UTC)}},
		{"malformed", `not json`, ciResult{}},
	}
	for _, c := range cases {
		if got, _ := parsePRView([]byte(c.out)); got != c.want {
			t.Errorf("%s: parsePRView = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// An open PR's node id is returned for its queue entry, a merged one's for
// whether it merged through the queue; a closed PR needs neither.
func TestParsePRViewIDWhenOpenOrMerged(t *testing.T) {
	for state, want := range map[string]string{"OPEN": "PR_1", "MERGED": "PR_1", "CLOSED": ""} {
		if _, got := parsePRView([]byte(`{"id":"PR_1","state":"` + state + `","statusCheckRollup":[]}`)); got != want {
			t.Errorf("%s: id = %q, want %q", state, got, want)
		}
	}
}

// A live entry marks the row queued; with none, a removal as the newest event
// is an ejection that overrides the head commit's green until a check starts
// after it.
func TestApplyMergeQueue(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	green := ciResult{State: "green", Passes: 4, RollupSince: now.Add(-30 * time.Minute)}
	const added = `{"__typename":"AddedToMergeQueueEvent"}`
	const removed = `{"__typename":"RemovedFromMergeQueueEvent","reason":"merge\n conflict\u0007","createdAt":"2026-10-18T11:45:00Z"}`
	const removedBeforeChecks = `{"__typename":"RemovedFromMergeQueueEvent","reason":"x","createdAt":"2026-10-18T11:15:00Z"}`
	const removedNoTime = `{"__typename":"RemovedFromMergeQueueEvent","reason":"x"}`
	const removedBadTime = `{"__typename":"RemovedFromMergeQueueEvent","reason":"x","createdAt":"yesterday"}`
	out := func(entry, nodes string) string {
		return `{"data":{"node":{"mergeQueueEntry":` + entry + `,"timelineItems":{"nodes":[` + nodes + `]}}}}`
	}
	cases := []struct {
		name string
		out  string
		want ciResult
	}{
		{"queued", out(`{"state":"QUEUED","position":2,"estimatedTimeToMerge":360,"enqueuedAt":"2026-10-18T11:48:00Z"}`, added), ciResult{State: "green", Passes: 4, Queue: "queued", QueuePos: 2, QueueETA: now.Add(6 * time.Minute), QueueSince: now.Add(-12 * time.Minute), RollupSince: green.RollupSince}},
		{"queued, no estimate", out(`{"state":"QUEUED","position":1,"estimatedTimeToMerge":null,"enqueuedAt":"2026-10-18T11:48:00Z"}`, added), ciResult{State: "green", Passes: 4, Queue: "queued", QueuePos: 1, QueueSince: now.Add(-12 * time.Minute), RollupSince: green.RollupSince}},
		{"queued but unmergeable", out(`{"state":"UNMERGEABLE"}`, added), ciResult{State: "green", Passes: 4, Queue: "queue-failing", RollupSince: green.RollupSince}},
		{"ejected after every check, reason stripped of controls", out(`null`, added+","+removed), ciResult{State: "ejected", Passes: 4, QueueReason: "merge conflict", RollupSince: green.RollupSince}},
		{"checks started since the ejection keep the rollup", out(`null`, added+","+removedBeforeChecks), green},
		{"ejected, removal time missing", out(`null`, removedNoTime), ciResult{State: "ejected", Passes: 4, QueueReason: "x", RollupSince: green.RollupSince}},
		{"ejected, removal time unparseable", out(`null`, removedBadTime), ciResult{State: "ejected", Passes: 4, QueueReason: "x", RollupSince: green.RollupSince}},
		{"ejected then re-queued", out(`{"state":"AWAITING_CHECKS"}`, removed+","+added), ciResult{State: "green", Passes: 4, Queue: "queued", RollupSince: green.RollupSince}},
		{"never queued", out(`null`, ``), green},
		{"added with no live entry", out(`null`, added), green},
		{"malformed", `not json`, green},
	}
	for _, c := range cases {
		if got := applyMergeQueue(green, []byte(c.out), now); got != c.want {
			t.Errorf("%s: applyMergeQueue = %+v, want %+v", c.name, got, c.want)
		}
	}
	// no check started yet (all QUEUED after a re-push): the ejection stands
	queued := ciResult{State: "pending"}
	if got, want := applyMergeQueue(queued, []byte(out(`null`, removed)), now), (ciResult{State: "ejected", QueueReason: "merge conflict"}); got != want {
		t.Errorf("zero rollup since: applyMergeQueue = %+v, want %+v", got, want)
	}
}

// A merged PR only learns whether it was ever queued: its last removal is the
// merge, never an ejection.
func TestApplyMergeQueueMerged(t *testing.T) {
	merged := ciResult{Done: "merged", PRNumber: 7}
	viaQueue := merged
	viaQueue.ViaQueue = true
	for _, c := range []struct {
		name, out string
		want      ciResult
	}{
		{"through the queue", `{"data":{"node":{"mergeQueueEntry":null,"timelineItems":{"nodes":[{"__typename":"AddedToMergeQueueEvent"},{"__typename":"RemovedFromMergeQueueEvent","reason":"merged","createdAt":"2026-10-18T11:45:00Z"}]}}}}`, viaQueue},
		{"ejected, then merged by hand", `{"data":{"node":{"mergeQueueEntry":null,"timelineItems":{"nodes":[{"__typename":"AddedToMergeQueueEvent"},{"__typename":"RemovedFromMergeQueueEvent","reason":"CI failed","createdAt":"2026-10-18T11:45:00Z"}]}}}}`, merged},
		{"merged as the queue's head, no removal yet", `{"data":{"node":{"mergeQueueEntry":null,"timelineItems":{"nodes":[{"__typename":"AddedToMergeQueueEvent"}]}}}}`, viaQueue},
		{"never queued", `{"data":{"node":{"mergeQueueEntry":null,"timelineItems":{"nodes":[]}}}}`, merged},
		{"malformed", `not json`, merged},
	} {
		if got := applyMergeQueue(merged, []byte(c.out), time.Now()); got != c.want {
			t.Errorf("%s: applyMergeQueue = %+v, want %+v", c.name, got, c.want)
		}
	}
}

// #215: once a fix is pushed and CI re-runs green after an ejection, the board
// shows the green pass count again, not a stale eject.
func TestEjectionExpiresWhenCIReruns(t *testing.T) {
	pr := `{"id":"PR_1","state":"OPEN","statusCheckRollup":[{"__typename":"CheckRun","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-10-18T11:50:00Z"},{"__typename":"CheckRun","status":"COMPLETED","conclusion":"SUCCESS","startedAt":"2026-10-18T11:52:00Z"}]}`
	queue := `{"data":{"node":{"mergeQueueEntry":null,"timelineItems":{"nodes":[{"__typename":"AddedToMergeQueueEvent"},{"__typename":"RemovedFromMergeQueueEvent","reason":"CI failed","createdAt":"2026-10-18T11:40:00Z"}]}}}}`
	r, _ := parsePRView([]byte(pr))
	if got := applyMergeQueue(r, []byte(queue), time.Time{}); got.State != "green" || got.Passes != 2 {
		t.Errorf("applyMergeQueue = %+v, want green with 2 passes", got)
	}
}

func TestDeriveStatus(t *testing.T) {
	cases := []struct {
		name       string
		event      string
		notifType  string
		lastTool   string
		idleSecs   int
		wantLabel  string
		wantActive bool
	}{
		{"stop waits", "Stop", "", "", 0, statusWaiting, true},
		{"stop stays waiting not idle", "Stop", "", "", 6 * 60, statusWaiting, true},
		// Notification is overloaded; notification_type disambiguates it.
		{"permission prompt needs approval", "Notification", "permission_prompt", "", 0, statusApproval, true},
		{"AskUserQuestion prompt needs input not approval", "Notification", "permission_prompt", "AskUserQuestion", 0, statusInput, true},
		{"AskUserQuestion request needs input not approval", "PermissionRequest", "", "AskUserQuestion", 0, statusInput, true},
		{"idle reminder is not urgent", "Notification", "idle_prompt", "Read", 0, statusWaiting, true},
		{"idle reminder while parked on a wakeup", "Notification", "idle_prompt", "ScheduleWakeup", 0, statusBackground, true},
		{"unknown notification stays conservative", "Notification", "", "Bash", 0, statusNeedsYou, true},
		{"permission request needs approval", "PermissionRequest", "", "", 0, statusApproval, true},
		{"working", "PreToolUse", "", "", 0, statusWorking, true},
		{"working just under threshold", "PreToolUse", "", "", staleWorkingSecs - 1, statusWorking, true},
		{"silent past threshold goes idle", "PostToolUse", "", "", staleWorkingSecs, statusIdle, true},
		// A trailing PreToolUse is a tool call still in flight (a long test run):
		// it stays working past staleWorkingSecs, up to staleInFlightSecs.
		{"prompt silent past threshold goes idle", "UserPromptSubmit", "", "", staleWorkingSecs, statusIdle, true},
		{"in-flight tool call past threshold stays working", "PreToolUse", "", "", staleWorkingSecs, statusWorking, true},
		{"in-flight tool call just under cap", "PreToolUse", "", "", staleInFlightSecs - 1, statusWorking, true},
		{"in-flight tool call past cap goes idle", "PreToolUse", "", "", staleInFlightSecs, statusIdle, true},
		{"session end drops off", "SessionEnd", "", "", 0, statusEnded, false},
	}
	for _, c := range cases {
		label, rank, active := deriveStatus(c.event, c.notifType, c.lastTool, c.idleSecs)
		if label != c.wantLabel || active != c.wantActive {
			t.Errorf("%s: deriveStatus(%q,%q,%q,%d) = (%q,%v), want (%q,%v)", c.name, c.event, c.notifType, c.lastTool, c.idleSecs, label, active, c.wantLabel, c.wantActive)
		}
		// The parked-on-background status must never trip the alert styling
		// (StatusRank <= 1); that is the whole point of issue #31.
		if label == statusBackground && rank <= 1 {
			t.Errorf("%s: statusBackground must rank above the alert threshold, got rank %d", c.name, rank)
		}
	}
}

func TestAgentRoster_DerivesStateAndSorts(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, sess, branch, etype, tool, summary string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: branch, SessionID: sess, EventType: etype, ToolName: tool, Summary: summary, PayloadJSON: "{}"})
	}

	// busy: knows its phase from a Skill event, then a later tool call.
	ins(at(10), "s-busy", "fix-2480", "PreToolUse", "Skill", "Skill: monitor-ci")
	ins(at(2), "s-busy", "fix-2480", "PreToolUse", "Bash", "Bash: gh pr checks")
	// waiting: last event is Stop, idle a while.
	ins(at(9), "s-wait", "fix-2499", "PreToolUse", "Skill", "Skill: address-gh-review")
	ins(at(4), "s-wait", "fix-2499", "Stop", "", "Stop")
	// idle: between tool calls but silent past the staleness threshold (no Stop arrived).
	ins(at(8), "s-idle", "fix-3000", "PostToolUse", "Bash", "Bash: go build")
	// ended: should be excluded.
	ins(at(3), "s-done", "fix-1111", "SessionEnd", "", "SessionEnd")

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 3 {
		t.Fatalf("want 3 live agents (ended excluded), got %d: %+v", len(agents), agents)
	}
	// Each session is on a distinct branch, so each is its own singleton group;
	// group freshness therefore equals idle time and the roster orders exactly as
	// a raw idle sort would: most recently active first, longest-idle last.
	// s-busy (2m) < s-wait (4m) < s-idle (8m), regardless of status.
	if agents[0].SessionID != "s-busy" || agents[0].Status != statusWorking {
		t.Errorf("expected s-busy/working first (least idle), got %+v", agents[0])
	}
	if agents[0].Doing != "monitor-ci" {
		t.Errorf("busy agent phase should persist from skill: want monitor-ci, got %q", agents[0].Doing)
	}
	if !agents[0].DoingActive {
		t.Errorf("working agent's phase should be active (in progress), got DoingActive=false")
	}
	if agents[1].SessionID != "s-wait" || agents[1].Status != statusWaiting {
		t.Errorf("expected s-wait/waiting second, got %+v", agents[1])
	}
	if agents[1].Doing != "address-gh-review" {
		t.Errorf("waiting agent phase: want address-gh-review, got %q", agents[1].Doing)
	}
	if agents[1].DoingActive {
		t.Errorf("waiting agent's phase is the last completed thing, not active; want DoingActive=false")
	}
	if agents[2].SessionID != "s-idle" || agents[2].Status != statusIdle {
		t.Errorf("expected s-idle/idle last (longest idle), got %+v", agents[2])
	}
	if agents[0].Idle == "" {
		t.Errorf("idle label not set")
	}
	// Each session is on its own branch, so none form a 2+ cluster: no left bar.
	for _, a := range agents {
		if a.Grouped {
			t.Errorf("session %s is a lone session on its branch; Grouped should be false", a.SessionID)
		}
	}
}

func TestAgentRoster_GroupsSameBranch(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, sess, branch, etype, tool string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: branch, SessionID: sess, EventType: etype, ToolName: tool, PayloadJSON: "{}"})
	}

	// Two branches, two sessions each, with INTERLEAVED idle times so a pure-idle
	// sort would scatter them: a1(1), n1(2), b1(3), b2(4), n2(5), a2(8).
	// Grouped, branch fix-A wins (freshest member a1=1m < b1=3m); within each group
	// the least-idle session comes first -> a1, a2, b1, b2.
	ins(at(1), "a1", "fix-A", "Stop", "")
	ins(at(8), "a2", "fix-A", "Stop", "")
	ins(at(3), "b1", "fix-B", "Stop", "")
	ins(at(4), "b2", "fix-B", "Stop", "")
	// Two branchless sessions: must each be their own group, ordered purely by
	// idle, NOT clumped together. n1(2m) sorts between branch A and branch B, and
	// n2(5m) sorts after branch B — so branch group fix-B lands BETWEEN them,
	// proving branchless sessions are not forced into one contiguous pseudo-group.
	ins(at(2), "n1", "", "Stop", "")
	ins(at(5), "n2", "", "Stop", "")

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}

	pos := map[string]int{}
	for i, a := range agents {
		pos[a.SessionID] = i
	}

	// The four branch sessions keep grouped order a1, a2, b1, b2.
	branchOrder := []string{"a1", "a2", "b1", "b2"}
	for i := 1; i < len(branchOrder); i++ {
		if pos[branchOrder[i-1]] > pos[branchOrder[i]] {
			t.Errorf("branch group order wrong: %s should precede %s; got positions %v", branchOrder[i-1], branchOrder[i], pos)
		}
	}
	// a2 (same branch as a1, idle 8m) must sit right after a1, not after b1/b2,
	// proving the grouping rather than a coincidental idle order.
	if pos["a2"] != pos["a1"]+1 {
		t.Errorf("a2 should immediately follow a1 (same-branch group), got pos a1=%d a2=%d", pos["a1"], pos["a2"])
	}

	byID := map[string]Agent{}
	for _, a := range agents {
		byID[a.SessionID] = a
	}
	// GroupStart: first row of each branch group except the very first row overall.
	if byID["a1"].GroupStart {
		t.Errorf("a1 is the first row of its group; but GroupStart should reflect overall ordering (false if first row overall)")
	}
	if byID["a2"].GroupStart {
		t.Errorf("a2 is in the same group as a1, GroupStart should be false")
	}
	if !byID["b1"].GroupStart {
		t.Errorf("b1 starts a new branch group, GroupStart should be true")
	}
	if byID["b2"].GroupStart {
		t.Errorf("b2 is in the same group as b1, GroupStart should be false")
	}
	// The very first row overall must never carry GroupStart.
	if agents[0].GroupStart {
		t.Errorf("first roster row must have GroupStart=false, got %+v", agents[0])
	}

	// Branchless sessions are NOT clumped: each is its own group ordered by idle.
	// n1 (2m) is fresher than n2 (5m), so n1 precedes n2; and they are not forced
	// adjacent as a single pseudo-group — other groups may interleave around them
	// by group freshness. Assert the idle ordering holds.
	if pos["n1"] > pos["n2"] {
		t.Errorf("branchless sessions should order by idle (n1 fresher than n2), got pos n1=%d n2=%d", pos["n1"], pos["n2"])
	}
	// They must NOT be forced into one contiguous pseudo-group: a real branch group
	// sits between them, so they are non-adjacent in the output.
	if d := pos["n1"] - pos["n2"]; d == 1 || d == -1 {
		t.Errorf("branchless sessions must not be adjacent (each is its own group); got pos n1=%d n2=%d", pos["n1"], pos["n2"])
	}
	// Concretely, at least one branch-group row sits between n1 and n2.
	lo, hi := pos["n1"], pos["n2"]
	if lo > hi {
		lo, hi = hi, lo
	}
	between := false
	for _, s := range []string{"a1", "a2", "b1", "b2"} {
		if pos[s] > lo && pos[s] < hi {
			between = true
		}
	}
	if !between {
		t.Errorf("a branch-group row should sit between the two branchless sessions; got pos %v", pos)
	}
	// Each branchless session forms its own group boundary: whatever precedes it is
	// a different group, so its GroupStart is true unless it is row 0.
	for _, s := range []string{"n1", "n2"} {
		if pos[s] > 0 && !byID[s].GroupStart {
			t.Errorf("branchless session %s is its own group; GroupStart should be true when not row 0 (pos=%d)", s, pos[s])
		}
	}

	// Grouped marks every member of a 2+ session group (drives the left accent bar).
	// Branches fix-A and fix-B each have two sessions, so all four are Grouped; the
	// branchless singletons are not.
	for _, s := range []string{"a1", "a2", "b1", "b2"} {
		if !byID[s].Grouped {
			t.Errorf("%s is in a 2-session branch group; Grouped should be true", s)
		}
	}
	for _, s := range []string{"n1", "n2"} {
		if byID[s].Grouped {
			t.Errorf("branchless singleton %s should not be Grouped", s)
		}
	}
}

// GroupKey identifies each roster row's group for the dashboard "pin order"
// toggle: same (app, branch) share a key; branchless rows are each their own
// group (distinct keys); the value is always valid hex. It must track the same
// grouping GroupStart/Grouped already express, so pinning holds clusters intact.
func TestAgentRoster_GroupKeyTracksGrouping(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, app, sess, branch string) {
		insertEvent(db, Event{TS: ts, SourceApp: app, Branch: branch, SessionID: sess, EventType: "Stop", PayloadJSON: "{}"})
	}

	// fix-A on myapp has two sessions (one group); two branchless sessions share
	// the same app but must NOT share a group.
	ins(at(1), "myapp", "a1", "fix-A")
	ins(at(2), "myapp", "a2", "fix-A")
	ins(at(3), "myapp", "n1", "")
	ins(at(4), "myapp", "n2", "")

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	key := map[string]string{}
	for _, a := range agents {
		if a.GroupKey == "" {
			t.Errorf("%s has empty GroupKey", a.SessionID)
		}
		if _, err := hex.DecodeString(a.GroupKey); err != nil {
			t.Errorf("%s GroupKey %q is not valid hex: %v", a.SessionID, a.GroupKey, err)
		}
		key[a.SessionID] = a.GroupKey
	}

	// Same branch cluster shares one key (so pinning moves the block as a unit).
	if key["a1"] != key["a2"] {
		t.Errorf("same-branch sessions must share GroupKey: a1=%q a2=%q", key["a1"], key["a2"])
	}
	// Grouped rows share their key.
	if key["a1"] == key["n1"] {
		t.Errorf("branched and branchless rows must not share GroupKey")
	}
	// Two branchless sessions on the same app are distinct groups, so their keys
	// differ — else the client would clump them into one block.
	if key["n1"] == key["n2"] {
		t.Errorf("branchless sessions must have distinct GroupKeys: n1=%q n2=%q", key["n1"], key["n2"])
	}
}

// Two sessions on the SAME branch but DIFFERENT source apps must NOT group:
// worktrees are per-project, so groupKey folds SourceApp into the branched key.
// Guards that invariant against a future refactor of the key structure.
func TestAgentRoster_SameBranchDifferentAppNotGrouped(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, app, sess string) {
		insertEvent(db, Event{TS: ts, SourceApp: app, Branch: "main", SessionID: sess, EventType: "Stop", PayloadJSON: "{}"})
	}

	// Same branch ("main"), two different apps, one session each.
	ins(at(1), "app-a", "sa")
	ins(at(2), "app-b", "sb")

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}

	byID := map[string]Agent{}
	for _, a := range agents {
		byID[a.SessionID] = a
	}
	// Each is a singleton in its own (app, branch) group: no binding bar.
	for _, s := range []string{"sa", "sb"} {
		if byID[s].Grouped {
			t.Errorf("%s shares a branch but not an app; it must not be Grouped", s)
		}
	}
}

func TestAgentRoster_LastCommandLatestPerSession(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, sess, etype, slash string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-45", SessionID: sess, EventType: etype, SlashCommand: slash, PayloadJSON: "{}"})
	}

	// s-cmd: ran /foo early, then a non-command event, then /bar — latest wins,
	// and the empty event in between must not clobber LastCommand.
	ins(at(10), "s-cmd", "UserPromptSubmit", "/foo")
	ins(at(8), "s-cmd", "PreToolUse", "")
	ins(at(6), "s-cmd", "UserPromptSubmit", "/bar")
	ins(at(2), "s-cmd", "PreToolUse", "")
	// s-none: never ran a slash command.
	ins(at(5), "s-none", "PreToolUse", "")

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Agent{}
	for _, a := range agents {
		byID[a.SessionID] = a
	}
	if got := byID["s-cmd"].LastCommand; got != "/bar" {
		t.Errorf("s-cmd LastCommand = %q, want /bar (last non-empty wins)", got)
	}
	if got := byID["s-none"].LastCommand; got != "" {
		t.Errorf("s-none LastCommand = %q, want empty", got)
	}
}

func TestAgentRoster_NotificationTypeDisambiguates(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, sess, etype, tool, payload string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-31", SessionID: sess, EventType: etype, ToolName: tool, PayloadJSON: payload})
	}
	const idle = `{"notification_type":"idle_prompt"}`
	const perm = `{"notification_type":"permission_prompt"}`

	// Parked on background work: scheduled a wakeup, then got the idle reminder.
	// It will resume itself — must read as the non-urgent "waiting", not "needs you".
	ins(at(4), "s-parked", "PostToolUse", "ScheduleWakeup", "{}")
	ins(at(3), "s-parked", "Notification", "", idle)
	// Idle reminder with no parking signal: the turn genuinely ended → waiting for you.
	ins(at(6), "s-done", "PostToolUse", "Read", "{}")
	ins(at(5), "s-done", "Notification", "", idle)
	// A real permission prompt → needs approval.
	ins(at(2), "s-perm", "Notification", "", perm)
	// A Notification with no type (older Claude Code) → stays conservatively "needs you".
	ins(at(1), "s-bare", "Notification", "", "{}")

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Agent{}
	for _, a := range agents {
		got[a.SessionID] = a
	}
	if s := got["s-parked"]; s.Status != statusBackground || s.StatusRank <= 1 {
		t.Errorf("parked agent should be non-urgent %q (rank>1), got %q rank %d", statusBackground, s.Status, s.StatusRank)
	}
	if s := got["s-done"].Status; s != statusWaiting {
		t.Errorf("plain idle reminder should be %q, got %q", statusWaiting, s)
	}
	if s := got["s-perm"].Status; s != statusApproval {
		t.Errorf("permission prompt should be %q, got %q", statusApproval, s)
	}
	if s := got["s-bare"].Status; s != statusNeedsYou {
		t.Errorf("untyped notification should stay %q, got %q", statusNeedsYou, s)
	}
}

// Subagent events share the parent's session_id and carry $.agent_id; a turn
// that ended while subagents still run is waiting on them, not on the user.
func TestAgentRoster_WaitingOnSubagents(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, sess, etype, agentID, payload string) {
		if agentID != "" {
			payload = `{"agent_id":"` + agentID + `"}`
		}
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-127", SessionID: sess, EventType: etype, PayloadJSON: payload})
	}

	// Two subagents outstanding when the turn ended: count both, earliest start.
	// Their starts are stale; their later tool events keep them fresh.
	ins(at(9), "s-two", "SubagentStart", "a1", "")
	ins(at(8), "s-two", "SubagentStart", "a2", "")
	ins(at(4), "s-two", "PreToolUse", "a2", "")
	ins(at(4), "s-two", "PreToolUse", "a1", "")
	ins(at(3), "s-two", "Stop", "", "{}")
	// The idle reminder reads the same way as a Stop.
	ins(at(4), "s-idle", "SubagentStart", "a1", "")
	ins(at(1), "s-idle", "Notification", "", `{"notification_type":"idle_prompt"}`)
	// Its last subagent stopping (the latest event) returns it to waiting for you.
	ins(at(4), "s-done", "SubagentStart", "a1", "")
	ins(at(3), "s-done", "Stop", "", "{}")
	ins(at(1), "s-done", "SubagentStop", "a1", "")
	// An orphan stop (no start) is a no-op.
	ins(at(3), "s-orphan", "Stop", "", "{}")
	ins(at(1), "s-orphan", "SubagentStop", "a9", "")
	// A subagent silent past staleWorkingSecs no longer holds the session.
	ins(at(20), "s-stale", "SubagentStart", "a1", "")
	ins(at(1), "s-stale", "Stop", "", "{}")
	// A subagent mid tool call gets staleInFlightSecs, like the main agent: it
	// still holds the session after 10 quiet minutes, but not after 12.
	ins(at(20), "s-inflight", "SubagentStart", "a1", "")
	ins(at(10), "s-inflight", "PreToolUse", "a1", "")
	ins(at(5), "s-inflight", "Stop", "", "{}")
	ins(at(20), "s-inflight-stale", "SubagentStart", "a1", "")
	ins(at(12), "s-inflight-stale", "PreToolUse", "a1", "")
	ins(at(5), "s-inflight-stale", "Stop", "", "{}")
	// Only a trailing PreToolUse earns that: once the call returns, 5m applies.
	ins(at(20), "s-returned", "SubagentStart", "a1", "")
	ins(at(8), "s-returned", "PreToolUse", "a1", "")
	ins(at(7), "s-returned", "PostToolUse", "a1", "")
	ins(at(5), "s-returned", "Stop", "", "{}")
	// Only the fresh one of a fresh/stale pair counts, and sets SubagentSince.
	ins(at(20), "s-mixed", "SubagentStart", "a1", "")
	ins(at(3), "s-mixed", "SubagentStart", "a2", "")
	ins(at(1), "s-mixed", "Stop", "", "{}")
	// A subagent's tool events after Stop must not flip the session to working.
	ins(at(4), "s-late", "SubagentStart", "a1", "")
	ins(at(3), "s-late", "Stop", "", "{}")
	ins(at(1), "s-late", "PreToolUse", "a1", "")
	ins(at(1), "s-late", "PostToolUse", "a1", "")
	// A main agent blocked on a foreground subagent stays working while the
	// subagent is active, even though the main agent itself has been quiet.
	ins(at(10), "s-fg", "PreToolUse", "", `{}`)
	ins(at(10), "s-fg", "SubagentStart", "a1", "")
	ins(at(1), "s-fg", "PreToolUse", "a1", "")
	// A subagent asking permission is urgent, outranking the outstanding subagent.
	ins(at(4), "s-perm", "SubagentStart", "a1", "")
	ins(at(3), "s-perm", "Stop", "", "{}")
	ins(at(1), "s-perm", "PermissionRequest", "a1", "")
	// Once answered, the subagent's next event clears the request: the session
	// is back to waiting on that subagent, not stuck on "needs approval".
	ins(at(4), "s-perm-done", "SubagentStart", "a1", "")
	ins(at(3), "s-perm-done", "Stop", "", "{}")
	ins(at(2), "s-perm-done", "PermissionRequest", "a1", "")
	ins(at(1), "s-perm-done", "PreToolUse", "a1", "")
	// A main-agent event does not answer a subagent's pending request.
	ins(at(4), "s-perm-main", "SubagentStart", "a1", "")
	ins(at(3), "s-perm-main", "PermissionRequest", "a1", "")
	ins(at(1), "s-perm-main", "Stop", "", "{}")
	// A subagent's permission_prompt Notification blocks on the user too.
	ins(at(4), "s-perm-notif", "SubagentStart", "a1", "")
	ins(at(3), "s-perm-notif", "Stop", "", "{}")
	insertEvent(db, Event{TS: at(1), SourceApp: "myapp", Branch: "fix-127", SessionID: "s-perm-notif", EventType: "Notification",
		PayloadJSON: `{"agent_id":"a1","notification_type":"permission_prompt"}`})
	// The held request keeps its tool across the trailing tool-less
	// permission_prompt Notification, so AskUserQuestion still reads "needs input".
	ins(at(4), "s-ask", "SubagentStart", "a1", "")
	ins(at(3), "s-ask", "Stop", "", "{}")
	insertEvent(db, Event{TS: at(2), SourceApp: "myapp", Branch: "fix-127", SessionID: "s-ask", EventType: "PermissionRequest",
		ToolName: "AskUserQuestion", PayloadJSON: `{"agent_id":"a1"}`})
	insertEvent(db, Event{TS: at(1), SourceApp: "myapp", Branch: "fix-127", SessionID: "s-ask", EventType: "Notification",
		PayloadJSON: `{"agent_id":"a1","notification_type":"permission_prompt"}`})
	// A subagent stopped while its request is pending clears it.
	ins(at(4), "s-perm-killed", "SubagentStart", "a1", "")
	ins(at(3), "s-perm-killed", "Stop", "", "{}")
	ins(at(2), "s-perm-killed", "PermissionRequest", "a1", "")
	ins(at(1), "s-perm-killed", "SubagentStop", "a1", "")
	// A main-agent prompt does not clear it either: a finished background task
	// re-invokes the main agent as UserPromptSubmit while the dialog is open.
	ins(at(4), "s-perm-notified", "SubagentStart", "a1", "")
	ins(at(3), "s-perm-notified", "PermissionRequest", "a1", "")
	ins(at(2), "s-perm-notified", "UserPromptSubmit", "", "{}")
	ins(at(1), "s-perm-notified", "Stop", "", "{}")
	// An approval pending on one subagent outranks a question on another.
	ins(at(4), "s-perm-mixed", "SubagentStart", "a1", "")
	ins(at(4), "s-perm-mixed", "SubagentStart", "a2", "")
	ins(at(3), "s-perm-mixed", "Stop", "", "{}")
	insertEvent(db, Event{TS: at(2), SourceApp: "myapp", Branch: "fix-127", SessionID: "s-perm-mixed", EventType: "PermissionRequest",
		ToolName: "AskUserQuestion", PayloadJSON: `{"agent_id":"a1"}`})
	insertEvent(db, Event{TS: at(1), SourceApp: "myapp", Branch: "fix-127", SessionID: "s-perm-mixed", EventType: "PermissionRequest",
		ToolName: "Bash", PayloadJSON: `{"agent_id":"a2"}`})

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Agent{}
	for _, a := range agents {
		got[a.SessionID] = a
	}
	for _, c := range []struct {
		sess   string
		status string
		count  int
		since  int    // minutes ago of the earliest fresh start; checked only for statusSubagents
		age    string // humanised since
	}{
		{"s-two", statusSubagents, 2, 9, "9m"},
		{"s-idle", statusSubagents, 1, 4, "4m"},
		{"s-mixed", statusSubagents, 1, 3, "3m"},
		{"s-done", statusWaiting, 0, 0, ""},
		{"s-orphan", statusWaiting, 0, 0, ""},
		{"s-stale", statusWaiting, 0, 0, ""},
		{"s-inflight", statusSubagents, 1, 20, "20m"},
		{"s-inflight-stale", statusWaiting, 0, 0, ""},
		{"s-returned", statusWaiting, 0, 0, ""},
		{"s-late", statusSubagents, 1, 4, "4m"},
		{"s-fg", statusWorking, 0, 0, ""},
		{"s-perm", statusApproval, 0, 0, ""},
		{"s-perm-done", statusSubagents, 1, 4, "4m"},
		{"s-perm-main", statusApproval, 0, 0, ""},
		{"s-perm-notif", statusApproval, 0, 0, ""},
		{"s-ask", statusInput, 0, 0, ""},
		{"s-perm-killed", statusWaiting, 0, 0, ""},
		{"s-perm-notified", statusApproval, 0, 0, ""},
		{"s-perm-mixed", statusApproval, 0, 0, ""},
	} {
		a := got[c.sess]
		if a.Status != c.status || a.Subagents != c.count {
			t.Errorf("%s: want %q with %d subagents, got %q with %d", c.sess, c.status, c.count, a.Status, a.Subagents)
		}
		if c.status == statusSubagents {
			if a.StatusRank <= 1 {
				t.Errorf("%s: waiting on subagents must not rank as urgent, got rank %d", c.sess, a.StatusRank)
			}
			if want := now.Add(time.Duration(-c.since) * time.Minute).Unix(); a.SubagentSince != want || a.SubagentAge != c.age {
				t.Errorf("%s: want SubagentSince %d (%s), got %d (%s)", c.sess, want, c.age, a.SubagentSince, a.SubagentAge)
			}
		}
		if c.status == statusApproval && a.StatusRank != 1 {
			t.Errorf("%s: a subagent permission request must rank urgent (1), got %d", c.sess, a.StatusRank)
		}
	}
	// Map iteration order is randomised; re-fold so a lucky order cannot mask an
	// order-dependent pick between the pending approval and question.
	for range 20 {
		agents, err := agentRoster(db, 16*time.Hour, 0, now)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range agents {
			if a.SessionID == "s-perm-mixed" && a.Status != statusApproval {
				t.Fatalf("s-perm-mixed: want %q regardless of map order, got %q", statusApproval, a.Status)
			}
		}
	}
}

// A background shell (run_in_background, or a Bash call that timed out into
// the background) re-invokes the main agent when it finishes, so a turn that
// ended with one still running is waiting on it, not on the user. Shells emit
// no events while they run, so unlike subagents they are not aged out.
func TestAgentRoster_WaitingOnShells(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, sess, etype, tool, payload string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-1323", SessionID: sess, EventType: etype, ToolName: tool, PayloadJSON: payload})
	}
	started := func(ts, sess, id string) { ins(ts, sess, "PostToolUse", "Bash", `{"background_task_id":"`+id+`"}`) }
	notified := func(ts, sess, id string) { ins(ts, sess, "UserPromptSubmit", "", `{"task_notification_id":"`+id+`"}`) }

	// One shell outstanding, started well past staleWorkingSecs: still counts.
	started(at(30), "s-one", "b1")
	ins(at(29), "s-one", "Stop", "", "{}")
	ins(at(28), "s-one", "Notification", "", `{"notification_type":"idle_prompt"}`)
	// Its notification re-invoked the agent, which then stopped: waiting for you.
	started(at(9), "s-done", "b1")
	ins(at(8), "s-done", "Stop", "", "{}")
	notified(at(3), "s-done", "b1")
	ins(at(2), "s-done", "Stop", "", "{}")
	// Two shells, one finished: the other still holds it, from its own start.
	started(at(9), "s-two", "b1")
	started(at(7), "s-two", "b2")
	notified(at(3), "s-two", "b1")
	ins(at(2), "s-two", "Stop", "", "{}")
	// TaskStop sends no notification; its task_id ends the shell.
	started(at(9), "s-killed", "b1")
	ins(at(3), "s-killed", "PostToolUse", "TaskStop", `{"tool_input":{"task_id":"b1"}}`)
	ins(at(2), "s-killed", "Stop", "", "{}")
	// So does KillShell's shell_id, from older Claude Code.
	started(at(9), "s-killshell", "b1")
	ins(at(3), "s-killshell", "PostToolUse", "KillShell", `{"tool_input":{"shell_id":"b1"}}`)
	ins(at(2), "s-killshell", "Stop", "", "{}")
	// A restarted session (nn --resume keeps the id) lost its shells.
	started(at(9), "s-resumed", "b1")
	ins(at(4), "s-resumed", "SessionStart", "", `{"source":"resume"}`)
	ins(at(2), "s-resumed", "Stop", "", "{}")
	// A compaction does not kill them.
	started(at(9), "s-compact", "b1")
	ins(at(4), "s-compact", "SessionStart", "", `{"source":"compact"}`)
	ins(at(2), "s-compact", "Stop", "", "{}")
	// A shell and a subagent together: both count, the earliest start wins.
	started(at(6), "s-both", "b1")
	insertEvent(db, Event{TS: at(5), SourceApp: "myapp", SessionID: "s-both", EventType: "SubagentStart", PayloadJSON: `{"agent_id":"a1"}`})
	insertEvent(db, Event{TS: at(1), SourceApp: "myapp", SessionID: "s-both", EventType: "PreToolUse", PayloadJSON: `{"agent_id":"a1"}`})
	ins(at(2), "s-both", "Stop", "", "{}")
	// A working agent stays working: the shell only matters once the turn ends.
	started(at(2), "s-working", "b1")
	ins(at(1), "s-working", "PreToolUse", "Bash", "{}")

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Agent{}
	for _, a := range agents {
		got[a.SessionID] = a
	}
	for _, c := range []struct {
		sess         string
		status       string
		shells, subs int
		since        int // minutes ago of the earliest start; checked only for statusSubagents
		waitingOn    string
	}{
		{"s-one", statusSubagents, 1, 0, 30, "1 shell"},
		{"s-done", statusWaiting, 0, 0, 0, ""},
		{"s-two", statusSubagents, 1, 0, 7, "1 shell"},
		{"s-killed", statusWaiting, 0, 0, 0, ""},
		{"s-killshell", statusWaiting, 0, 0, 0, ""},
		{"s-resumed", statusWaiting, 0, 0, 0, ""},
		{"s-compact", statusSubagents, 1, 0, 9, "1 shell"},
		{"s-both", statusSubagents, 1, 1, 6, "2 tasks"},
		{"s-working", statusWorking, 0, 0, 0, ""},
	} {
		a := got[c.sess]
		if a.Status != c.status || a.Shells != c.shells || a.Subagents != c.subs || a.WaitingOn != c.waitingOn {
			t.Errorf("%s: want %q with %d shells, %d subagents, %q; got %q with %d, %d, %q",
				c.sess, c.status, c.shells, c.subs, c.waitingOn, a.Status, a.Shells, a.Subagents, a.WaitingOn)
		}
		if c.status == statusSubagents {
			if want := now.Add(time.Duration(-c.since) * time.Minute).Unix(); a.SubagentSince != want {
				t.Errorf("%s: want SubagentSince %d, got %d", c.sess, want, a.SubagentSince)
			}
		}
	}
	// Only the mixed count spells out its parts; a plain one needs no breakdown.
	if d := got["s-both"].WaitingOnDetail; d != "1 agent, 1 shell" {
		t.Errorf("s-both: WaitingOnDetail = %q, want %q", d, "1 agent, 1 shell")
	}
	if d := got["s-one"].WaitingOnDetail; d != "" {
		t.Errorf("s-one: WaitingOnDetail = %q, want none", d)
	}
}

// A shell that has run past staleShell while the main agent stayed silent as
// long has likely hung (a --watch on a check that never finishes): the row is
// escalated to an alert, with its counts kept, rather than the shell forgotten.
func TestAgentRoster_StuckShell(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, sess, etype, tool, summary, payload string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-214", SessionID: sess, EventType: etype, ToolName: tool, Summary: summary, PayloadJSON: payload})
	}
	startedCmd := func(ts, sess, id, cmd string) {
		ins(ts, sess, "PostToolUse", "Bash", cmd, `{"background_task_id":"`+id+`"}`)
	}
	started := func(ts, sess, id string) { startedCmd(ts, sess, id, "Bash: gh pr checks 1 --watch") }
	stop := func(ts, sess string) { ins(ts, sess, "Stop", "", "", "{}") }
	sub := func(ts, sess, etype string) { ins(ts, sess, etype, "", "", `{"agent_id":"a1"}`) }

	// Old shell, main agent quiet since: stuck.
	started(at(19*60), "s-stuck", "b1")
	stop(at(18*60), "s-stuck")
	// Young shell: still just waiting on it.
	started(at(30), "s-young", "b1")
	stop(at(29), "s-young")
	// Old shell, but the main agent spoke recently: not stuck.
	started(at(5*60), "s-main-active", "b1")
	stop(at(5*60-1), "s-main-active")
	ins(at(31), "s-main-active", "UserPromptSubmit", "", "", "{}")
	stop(at(30), "s-main-active")
	// TaskStop still ends an old shell, leaving nothing to be stuck on.
	started(at(5*60), "s-stopped", "b1")
	ins(at(3*60), "s-stopped", "PostToolUse", "TaskStop", "", `{"tool_input":{"task_id":"b1"}}`)
	stop(at(3*60-1), "s-stopped")
	// A busy subagent beside the old shell does not vouch for the main agent.
	started(at(5*60), "s-mixed", "b1")
	stop(at(5*60-1), "s-mixed")
	sub(at(4*60), "s-mixed", "SubagentStart")
	sub(at(1), "s-mixed", "PreToolUse")
	// An old subagent beside a young shell: only shells decide.
	sub(at(5*60), "s-old-sub", "SubagentStart")
	started(at(30), "s-old-sub", "b1")
	stop(at(29), "s-old-sub")
	sub(at(1), "s-old-sub", "PreToolUse")
	// Two shells: the older one's command names the row.
	startedCmd(at(5*60), "s-two", "b2", "Bash: older")
	startedCmd(at(4*60), "s-two", "b1", "Bash: newer")
	stop(at(4*60-1), "s-two")
	// Two shells started the same second: the lower task id wins.
	startedCmd(at(5*60), "s-tie", "b2", "Bash: b2")
	startedCmd(at(5*60), "s-tie", "b1", "Bash: b1")
	stop(at(4*60), "s-tie")
	// The main agent's last event exactly at the threshold, and a minute short of it.
	started(at(5*60), "s-at-threshold", "b1")
	stop(at(2*60), "s-at-threshold")
	started(at(5*60), "s-under-threshold", "b1")
	stop(at(2*60-1), "s-under-threshold")
	// A sub-second threshold: the main agent stopped just now, and a second ago.
	started(at(5*60), "s-now", "b1")
	stop(at(0), "s-now")
	started(at(5*60), "s-1s", "b1")
	stop(now.Add(-time.Second).Format(time.RFC3339), "s-1s")
	// A subagent's kept shell: stuck once it and the main agent's silence are old,
	// unless its subagent is still live. lastSeenMin 0 means SubagentStop at
	// launch (parked); any other value means its last PreToolUse N minutes ago.
	subShell := func(ts, sess string) {
		ins(ts, sess, "PostToolUse", "Bash", "Bash: sub watch", `{"agent_id":"a1","background_task_id":"b1"}`)
	}
	for _, c := range []struct {
		sess        string
		launch      int
		lastSeenMin int
	}{{"s-sub-kept", 3 * 60, 0}, {"s-sub-young", 30, 0}, {"s-sub-live", 3 * 60, 1}, {"s-sub-silent", 3 * 60, 12}} {
		stop(at(4*60), c.sess)
		sub(at(c.launch+1), c.sess, "SubagentStart")
		subShell(at(c.launch), c.sess)
		if c.lastSeenMin == 0 {
			sub(at(c.launch), c.sess, "SubagentStop")
		} else {
			sub(at(c.lastSeenMin), c.sess, "PreToolUse")
		}
	}
	// An old main-agent shell is stuck even beside a live subagent's older
	// shell, which the tooltip skips because its subagent attends to it.
	sub(at(6*60+1), "s-main-beside-sub", "SubagentStart")
	subShell(at(6*60), "s-main-beside-sub")
	startedCmd(at(5*60), "s-main-beside-sub", "b2", "Bash: main watch")
	stop(at(4*60), "s-main-beside-sub")
	sub(at(1), "s-main-beside-sub", "PreToolUse")

	for _, c := range []struct {
		name       string
		staleShell time.Duration
		sess       string
		status     string
		waitingOn  string
		cmd        string
	}{
		{"stuck", 2 * time.Hour, "s-stuck", statusShellStuck, "1 shell", "Bash: gh pr checks 1 --watch"},
		{"disabled", 0, "s-stuck", statusSubagents, "1 shell", ""},
		{"young", 2 * time.Hour, "s-young", statusSubagents, "1 shell", ""},
		{"main active", 2 * time.Hour, "s-main-active", statusSubagents, "1 shell", ""},
		{"stopped", 2 * time.Hour, "s-stopped", statusWaiting, "", ""},
		{"mixed", 2 * time.Hour, "s-mixed", statusShellStuck, "2 tasks", "Bash: gh pr checks 1 --watch"},
		{"old subagent", 2 * time.Hour, "s-old-sub", statusSubagents, "2 tasks", ""},
		{"oldest shell", 2 * time.Hour, "s-two", statusShellStuck, "2 shells", "Bash: older"},
		{"same-second tie", 2 * time.Hour, "s-tie", statusShellStuck, "2 shells", "Bash: b1"},
		{"at threshold", 2 * time.Hour, "s-at-threshold", statusShellStuck, "1 shell", "Bash: gh pr checks 1 --watch"},
		{"under threshold", 2 * time.Hour, "s-under-threshold", statusSubagents, "1 shell", ""},
		{"sub-second, main just spoke", 500 * time.Millisecond, "s-now", statusSubagents, "1 shell", ""},
		{"sub-second, main quiet 1s", 500 * time.Millisecond, "s-1s", statusShellStuck, "1 shell", "Bash: gh pr checks 1 --watch"},
		{"kept subagent shell", 2 * time.Hour, "s-sub-kept", statusShellStuck, "1 shell", "Bash: sub watch"},
		{"young subagent shell", 2 * time.Hour, "s-sub-young", statusSubagents, "1 shell", ""},
		{"live subagent's shell", 2 * time.Hour, "s-sub-live", statusSubagents, "2 tasks", ""},
		{"silent subagent's shell", 2 * time.Hour, "s-sub-silent", statusShellStuck, "1 shell", "Bash: sub watch"},
		{"main shell beside live subagent's", 2 * time.Hour, "s-main-beside-sub", statusShellStuck, "3 tasks", "Bash: main watch"},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Map iteration order is randomised; re-fold so a lucky order cannot mask an unstable oldest-shell pick.
			for range 20 {
				agents, err := agentRoster(db, 30*time.Hour, c.staleShell, now)
				if err != nil {
					t.Fatal(err)
				}
				var a Agent
				for _, r := range agents {
					if r.SessionID == c.sess {
						a = r
					}
				}
				if a.Status != c.status || a.WaitingOn != c.waitingOn || a.ShellCmd != c.cmd {
					t.Fatalf("want %q, %q, cmd %q; got %q, %q, cmd %q", c.status, c.waitingOn, c.cmd, a.Status, a.WaitingOn, a.ShellCmd)
				}
				if a.Status == statusShellStuck && a.StatusRank != 1 || a.Status == statusSubagents && a.StatusRank != rankBackground {
					t.Fatalf("status %q has rank %d; only a stuck shell should alert", a.Status, a.StatusRank)
				}
			}
		})
	}
}

// No hook carries a subagent-owned task's id when it ends, so its shells live
// only as long as the subagent, unless it stopped right after launching one
// (parked on it, to be woken by its notification).
func TestAgentRoster_SubagentShells(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	ins := func(ts, sess, etype, tool, payload string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-238", SessionID: sess, EventType: etype, ToolName: tool, PayloadJSON: payload})
	}
	sub := func(ts, sess, etype string) { ins(ts, sess, etype, "", `{"agent_id":"a1"}`) }
	launch := func(ts, sess, tool, id string) {
		ins(ts, sess, "PostToolUse", tool, `{"agent_id":"a1","background_task_id":"`+id+`"}`)
	}
	stop := func(ts, sess string) { ins(ts, sess, "Stop", "", "{}") }

	// Stopped 5s after launching: parked on the shell, which still counts.
	for _, sess := range []string{"s-parked", "s-woken"} {
		sub(at(10*time.Minute), sess, "SubagentStart")
		launch(at(9*time.Minute), sess, "Bash", "b1")
		sub(at(9*time.Minute-5*time.Second), sess, "SubagentStop")
		stop(at(8*time.Minute), sess)
	}
	// Its later stop has no launch since the park to be near, so it drops the shell.
	sub(at(3*time.Minute), "s-woken", "SubagentStart")
	sub(at(3*time.Minute-10*time.Second), "s-woken", "PreToolUse")
	sub(at(2*time.Minute), "s-woken", "SubagentStop")
	// Stopped exactly at the grace (kept), a second past it, or at an unparseable ts (both dropped).
	for _, c := range []struct{ sess, stopTS string }{
		{"s-at-grace", at(9*time.Minute - subagentLaunchGrace)},
		{"s-past-grace", at(9*time.Minute - subagentLaunchGrace - time.Second)},
		{"s-bad-ts", "not-a-time"},
	} {
		sub(at(10*time.Minute), c.sess, "SubagentStart")
		launch(at(9*time.Minute), c.sess, "Bash", "b1")
		sub(c.stopTS, c.sess, "SubagentStop")
		stop(at(8*time.Minute), c.sess)
	}
	// An id-less SubagentStop names no owner, so the main agent's shell stays.
	ins(at(9*time.Minute), "s-idless", "PostToolUse", "Bash", `{"background_task_id":"b1"}`)
	ins(at(8*time.Minute), "s-idless", "SubagentStop", "", "{}")
	stop(at(7*time.Minute), "s-idless")
	// A subagent's stop past the grace drops only its own shell, not the main agent's.
	ins(at(10*time.Minute), "s-owner", "PostToolUse", "Bash", `{"background_task_id":"b2"}`)
	sub(at(10*time.Minute), "s-owner", "SubagentStart")
	launch(at(9*time.Minute), "s-owner", "Bash", "b1")
	sub(at(8*time.Minute), "s-owner", "SubagentStop")
	stop(at(7*time.Minute), "s-owner")
	// The subagent's own TaskStop ends its parked shell like any other.
	sub(at(10*time.Minute), "s-taskstop", "SubagentStart")
	launch(at(9*time.Minute), "s-taskstop", "Bash", "b1")
	sub(at(9*time.Minute-5*time.Second), "s-taskstop", "SubagentStop")
	ins(at(4*time.Minute), "s-taskstop", "PostToolUse", "TaskStop", `{"agent_id":"a1","tool_input":{"task_id":"b1"}}`)
	stop(at(3*time.Minute), "s-taskstop")

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Agent{}
	for _, a := range agents {
		got[a.SessionID] = a
	}
	for sess, want := range map[string]struct {
		status string
		shells int
	}{
		"s-parked":     {statusSubagents, 1},
		"s-woken":      {statusWaiting, 0},
		"s-idless":     {statusSubagents, 1},
		"s-taskstop":   {statusWaiting, 0},
		"s-owner":      {statusSubagents, 1},
		"s-at-grace":   {statusSubagents, 1},
		"s-past-grace": {statusWaiting, 0},
		"s-bad-ts":     {statusWaiting, 0},
	} {
		if a := got[sess]; a.Status != want.status || a.Shells != want.shells {
			t.Errorf("%s: want %q with %d shells, got %q with %d", sess, want.status, want.shells, a.Status, a.Shells)
		}
	}
}

// A subagent that stops with background work of its own still running sends
// the main agent an interim ("parked") notification. It is still running, so
// the session is waiting on it, not on the user, until its final notification,
// however long it stays quiet and however its shells were tracked.
func TestAgentRoster_ParkedSubagent(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Date(2026, 11, 22, 18, 46, 0, 0, time.UTC)
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	ins := func(ts, sess, etype, tool, payload string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-2687", SessionID: sess, EventType: etype, ToolName: tool, PayloadJSON: payload})
	}
	sub := func(ts, sess, etype string) { ins(ts, sess, etype, "", `{"agent_id":"a1"}`) }
	notify := func(ts, sess string, parked bool) {
		p := `{"task_notification_id":"a1"}`
		if parked {
			p = `{"task_notification_id":"a1","task_notification_parked":true}`
		}
		ins(ts, sess, "UserPromptSubmit", "", p)
	}
	stop := func(ts, sess string) { ins(ts, sess, "Stop", "", "{}") }
	// parkAfter: the subagent starts, launches a shell a minute later, stops
	// stopAfter after its start, then reports parked.
	parkAfter := func(sess string, startAgo, stopAfter time.Duration) {
		sub(at(startAgo), sess, "SubagentStart")
		ins(at(startAgo-time.Minute), sess, "PostToolUse", "Bash", `{"agent_id":"a1","background_task_id":"b1"}`)
		sub(at(startAgo-stopAfter), sess, "SubagentStop")
		notify(at(startAgo-stopAfter), sess, true)
		stop(at(startAgo-stopAfter), sess)
	}
	// park stops past subagentLaunchGrace, so its shell is dropped.
	park := func(sess string, startAgo time.Duration) { parkAfter(sess, startAgo, 2*time.Minute) }
	// parkKept stops 5s after the launch, within the grace, so its shell is kept.
	parkKept := func(sess string) { parkAfter(sess, 10*time.Minute, time.Minute+5*time.Second) }

	park("s-parked", 10*time.Minute)
	// Parked hours ago and silent since: no freshness timeout applies.
	park("s-quiet", 3*time.Hour)
	// Woken, checks on its work, and parks again (the fix-2687 incident).
	park("s-reparked", 10*time.Minute)
	sub(at(5*time.Minute), "s-reparked", "SubagentStart")
	sub(at(5*time.Minute-time.Second), "s-reparked", "PreToolUse")
	sub(at(4*time.Minute), "s-reparked", "SubagentStop")
	notify(at(4*time.Minute), "s-reparked", true)
	stop(at(4*time.Minute), "s-reparked")
	// Woken and finished: the final notification releases the session.
	park("s-finished", 10*time.Minute)
	sub(at(5*time.Minute), "s-finished", "SubagentStart")
	sub(at(4*time.Minute), "s-finished", "SubagentStop")
	notify(at(4*time.Minute), "s-finished", false)
	stop(at(4*time.Minute), "s-finished")
	// A restart kills the subagent with the session.
	park("s-restarted", 10*time.Minute)
	ins(at(4*time.Minute), "s-restarted", "SessionStart", "", `{"source":"resume"}`)
	stop(at(3*time.Minute), "s-restarted")
	// Resumed and running again: counted once, not as both live and parked.
	park("s-resumed", 10*time.Minute)
	sub(at(time.Minute), "s-resumed", "SubagentStart")
	// Parked on a kept shell: a TaskStop or KillShell naming it ends it and its
	// shell; one naming another id leaves both counted.
	for _, c := range []struct{ sess, tool, payload string }{
		{"s-taskstopped", "TaskStop", `{"tool_input":{"task_id":"a1"}}`},
		{"s-killshelled", "KillShell", `{"tool_input":{"shell_id":"a1"}}`},
		{"s-otherstop", "TaskStop", `{"tool_input":{"task_id":"zzz"}}`},
	} {
		parkKept(c.sess)
		ins(at(4*time.Minute), c.sess, "PostToolUse", c.tool, c.payload)
		stop(at(3*time.Minute), c.sess)
	}
	// Resumed (so live, not only parked) and blocked on a permission request,
	// then stopped: its live entry, pending request and kept shell all go.
	parkKept("s-resumedstop")
	sub(at(time.Minute), "s-resumedstop", "SubagentStart")
	sub(at(50*time.Second), "s-resumedstop", "PermissionRequest")
	ins(at(40*time.Second), "s-resumedstop", "PostToolUse", "TaskStop", `{"tool_input":{"task_id":"a1"}}`)
	stop(at(30*time.Second), "s-resumedstop")

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]Agent{}
	for _, a := range agents {
		got[a.SessionID] = a
	}
	for sess, want := range map[string]struct {
		status    string
		subagents int
		shells    int
		since     time.Duration // ago; 0 = not checked
	}{
		"s-parked":      {statusSubagents, 1, 0, 10 * time.Minute},
		"s-quiet":       {statusSubagents, 1, 0, 3 * time.Hour},
		"s-reparked":    {statusSubagents, 1, 0, 10 * time.Minute},
		"s-finished":    {statusWaiting, 0, 0, 0},
		"s-restarted":   {statusWaiting, 0, 0, 0},
		"s-resumed":     {statusSubagents, 1, 0, 10 * time.Minute},
		"s-taskstopped": {statusWaiting, 0, 0, 0},
		"s-killshelled": {statusWaiting, 0, 0, 0},
		"s-otherstop":   {statusSubagents, 1, 1, 10 * time.Minute},
		"s-resumedstop": {statusWaiting, 0, 0, 0},
	} {
		a := got[sess]
		if a.Status != want.status || a.Subagents != want.subagents || a.Shells != want.shells {
			t.Errorf("%s: want %q with %d subagents, %d shells, got %q with %d, %d", sess, want.status, want.subagents, want.shells, a.Status, a.Subagents, a.Shells)
		}
		if want.since != 0 && a.SubagentSince != now.Add(-want.since).Unix() {
			t.Errorf("%s: SubagentSince %d, want %d", sess, a.SubagentSince, now.Add(-want.since).Unix())
		}
	}
}

func TestAgentRoster_StaleWorkingBecomesIdle(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, sess, etype, tool string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "fix-1", SessionID: sess, EventType: etype, ToolName: tool, PayloadJSON: "{}"})
	}

	// Mid-flight (no Stop), between tool calls, silent for 6 min: stale → idle.
	ins(at(6), "s-stale", "PostToolUse", "Bash")
	// Mid-flight and recent: genuinely working.
	ins(at(1), "s-busy", "PreToolUse", "Bash")
	// A tool call still open after 6 min (a long test run): still working.
	ins(at(6), "s-inflight", "PreToolUse", "Bash")
	// A tool call open past any foreground timeout: killed or interrupted → idle.
	ins(at(12), "s-hung", "PreToolUse", "Bash")

	agents, err := agentRoster(db, 30*time.Minute, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Agent{}
	for _, a := range agents {
		byID[a.SessionID] = a
	}
	if got := byID["s-stale"].Status; got != statusIdle {
		t.Errorf("silent working session should read %q, got %q", statusIdle, got)
	}
	if got := byID["s-busy"].Status; got != statusWorking {
		t.Errorf("recently-active session should read %q, got %q", statusWorking, got)
	}
	if got := byID["s-inflight"].Status; got != statusWorking {
		t.Errorf("session mid tool call should read %q, got %q", statusWorking, got)
	}
	if got := byID["s-hung"].Status; got != statusIdle {
		t.Errorf("tool call open past staleInFlightSecs should read %q, got %q", statusIdle, got)
	}
}

// broadcast-restart's /exit fires SessionEnd, and the resumed process sends
// SessionStart under the SAME id: the row must come back live, not stay ended.
func TestAgentRoster_ResumeAfterEndIsLive(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	for _, e := range []struct {
		mins  int
		etype string
	}{{3, "Stop"}, {2, "SessionEnd"}, {1, "SessionStart"}} {
		insertEvent(db, Event{TS: at(e.mins), SourceApp: "myapp", Branch: "fix-1", SessionID: "s-resumed", EventType: e.etype, PayloadJSON: "{}"})
	}

	agents, err := agentRoster(db, 30*time.Minute, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].SessionID != "s-resumed" || agents[0].Status == statusEnded {
		t.Fatalf("roster = %+v, want s-resumed live after SessionEnd then SessionStart", agents)
	}
}

// The hook cwd follows a `cd`, but `claude --resume` looks a session up by
// where it was launched: LaunchCwd keeps the earliest cwd while Cwd moves on.
func TestAgentRoster_LaunchCwdKeepsFirstCwd(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	for _, e := range []struct {
		mins int
		cwd  string
	}{{3, ""}, {2, "/work/repo"}, {1, "/work/repo/.tmp/scratch"}} {
		insertEvent(db, Event{TS: at(e.mins), SourceApp: "myapp", Branch: "fix-1", Cwd: e.cwd, SessionID: "s-cd", EventType: "PreToolUse", PayloadJSON: "{}"})
	}

	agents, err := agentRoster(db, 30*time.Minute, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].LaunchCwd != "/work/repo" || agents[0].Cwd != "/work/repo/.tmp/scratch" {
		t.Fatalf("roster = %+v, want LaunchCwd /work/repo and Cwd the later scratch dir", agents)
	}
}

func TestAgentRoster_SurfacesRebasing(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, sess, branch string, rebasing bool) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: branch, Rebasing: rebasing, SessionID: sess, EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})
	}

	// agentRoster folds events by id ASC (insertion order), so for each session
	// the last ins() call wins — these timestamps are only for idle/sorting.
	// Mid-rebase: the latest event carries the recovered branch + rebasing signal.
	ins(at(3), "s-rebasing", "fix-7", true)
	// Was rebasing, but the latest event is back to a normal checkout — last write
	// wins, so this session is NOT flagged.
	ins(at(4), "s-finished", "fix-8", true)
	ins(at(2), "s-finished", "fix-8", false)
	// Never rebasing.
	ins(at(1), "s-normal", "fix-9", false)

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Agent{}
	for _, a := range agents {
		byID[a.SessionID] = a
	}
	if a := byID["s-rebasing"]; !a.Rebasing {
		t.Errorf("mid-rebase session should surface Rebasing=true, got %+v", a)
	}
	if a := byID["s-finished"]; a.Rebasing {
		t.Errorf("session whose latest event is not rebasing should be Rebasing=false (last write wins), got %+v", a)
	}
	if a := byID["s-normal"]; a.Rebasing {
		t.Errorf("never-rebasing session should be Rebasing=false, got %+v", a)
	}
}

func TestHandleDashboard_RendersAgentBoard(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC()
	recent := now.Add(-2 * time.Minute).Format(time.RFC3339)
	insertEvent(db, Event{TS: now.Add(-5 * time.Minute).Format(time.RFC3339), SourceApp: "myapp", Branch: "fix-2499", SessionID: "sess-deadbeef-1", EventType: "PreToolUse", ToolName: "Skill", Summary: "Skill: address-gh-review", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: recent, SourceApp: "myapp", Branch: "fix-2499", SessionID: "sess-deadbeef-1", EventType: "Stop", Summary: "Stop", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	for _, want := range []string{agentHeading(1), "fix-2499", "waiting for you", "address-gh-review", `class="alert"`} {
		if !strings.Contains(body, want) {
			t.Errorf("board missing %q in:\n%s", want, body)
		}
	}
	// The session has stopped, so its phase is the last *completed* thing and
	// renders italicised rather than as work in progress.
	if !strings.Contains(body, `<em title="last completed">address-gh-review</em>`) {
		t.Errorf("a stopped agent's phase should render italicised in:\n%s", body)
	}
}

// TestHandleDashboard_GroupClusterClasses verifies the grouping flags reach the
// rendered HTML as the right CSS classes — the gap between the logic (unit-tested
// in TestAgentRoster_GroupsSameBranch) and the template that consumes it. It
// mirrors the real-world case that motivated the left accent bar: a two-session
// branch cluster where one member is in an alert state and the other is idle, plus
// a separate singleton branch.
func TestHandleDashboard_GroupClusterClasses(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	// Cluster "shared": a freshly-stopped member (waiting for you -> alert) and an
	// idle member (last tool call 30m ago, past the 5m staleness threshold).
	insertEvent(db, Event{TS: at(1), SourceApp: "myapp", Branch: "shared", SessionID: "g-hot", EventType: "Stop", Summary: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: at(30), SourceApp: "myapp", Branch: "shared", SessionID: "g-cold", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})
	// A singleton branch, so it must NOT get the cluster bar.
	insertEvent(db, Event{TS: at(5), SourceApp: "myapp", Branch: "solo", SessionID: "g-solo", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})

	body := getBody(t, db, "/")

	// The alert member of the cluster carries BOTH classes: the row tint and the
	// binding bar coexist (the live case where a thin divider alone read poorly).
	if !strings.Contains(body, `class="alert grouped"`) {
		t.Errorf(`expected the alert cluster member to render class="alert grouped", in:\n%s`, body)
	}
	// Its idle sibling carries the bar alone.
	if !strings.Contains(body, `class="grouped"`) {
		t.Errorf(`expected the idle cluster member to render class="grouped", in:\n%s`, body)
	}
	// Each roster row carries data-group (the hex group key) so the "pin order"
	// toggle can hold each group's rows together. The two cluster members share
	// one value; the singleton differs; there are three distinct rows total.
	groups := regexp.MustCompile(`data-group="([0-9a-f]*)"`).FindAllStringSubmatch(body, -1)
	if len(groups) != 3 {
		t.Fatalf("expected 3 roster rows carrying data-group, got %d, in:\n%s", len(groups), body)
	}
	if groups[0][1] != groups[1][1] {
		t.Errorf("the two cluster members must share one data-group, got %q and %q", groups[0][1], groups[1][1])
	}
	if groups[2][1] == groups[0][1] {
		t.Errorf("the singleton must have a distinct data-group from the cluster, got %q", groups[2][1])
	}
	// Exactly the two cluster members are marked grouped; the singleton is not.
	// Count the class-attribute terminator `grouped"` rather than the bare word, so
	// the `tr.grouped` rules in the <style> block don't inflate the tally.
	if n := strings.Count(body, `grouped"`); n != 2 {
		t.Errorf("expected exactly 2 grouped rows (the cluster), got %d, in:\n%s", n, body)
	}
	// The visual binding bar has a screen-reader equivalent: grouped rows' branch
	// cell ends in a visually-hidden " (cluster)" so assistive tech announces the
	// cluster the bar conveys visually. It is a span inside the cell, not an
	// aria-label on it, so it composes with the cell's contents (the branch name,
	// and the copy button where there is a cwd) instead of replacing them. Both
	// cluster members get it; the singleton (no bar) gets none — with three rows
	// rendered, a count of 2 is what pins that.
	if n := strings.Count(body, `<span class="ck-sr"> (cluster)</span>`); n != 2 {
		t.Errorf("expected exactly 2 cluster suffixes, got %d, in:\n%s", n, body)
	}
	if strings.Contains(body, `aria-label="shared (cluster)"`) {
		t.Errorf("cluster suffix must not be an aria-label on the cell, in:\n%s", body)
	}
	// The singleton starts a new group, so it draws the inter-cluster divider.
	// Match the class-attribute terminator `group-start"` rather than the bare
	// word, so the `tr.group-start` rules in the <style> block don't make this
	// pass vacuously (same idiom as the `grouped"` count above).
	if !strings.Contains(body, `group-start"`) {
		t.Errorf("expected a group-start divider for the singleton branch, in:\n%s", body)
	}
	// Adjacency: both "shared" branch cells sit together above the "solo" one —
	// nothing splits the cluster. (The cluster floats on its freshest member at
	// 1m < the singleton's 5m.) Scope to the roster <table> only: the same branch
	// names also appear in the filter dropdown and the Recent-events table lower on
	// the page, which would pollute a whole-document search.
	roster := body
	if i := strings.Index(roster, `<table class="roster`); i >= 0 {
		if j := strings.Index(roster[i:], "</table>"); j >= 0 {
			roster = roster[i : i+j]
		}
	}
	// Match on the branch cell's opening tag plus its first text: a grouped cell no
	// longer ends in `>name</td>` (the visually-hidden cluster suffix follows the
	// name), while the <td> itself is now attribute-identical for every row. These
	// rows have no cwd, so no copy button intervenes either.
	soloCell := strings.Index(roster, `data-label="branch">solo`)
	lastSharedCell := strings.LastIndex(roster, `data-label="branch">shared`)
	if soloCell < 0 || lastSharedCell < 0 || soloCell < lastSharedCell {
		t.Errorf("the two shared-branch rows should be adjacent, above the singleton; order wrong in:\n%s", body)
	}
}

func TestHandleDashboard_FlagsRebasingSession(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC()
	recent := now.Add(-2 * time.Minute).Format(time.RFC3339)
	// A mid-rebase session: branch recovered, rebasing flag set.
	insertEvent(db, Event{TS: recent, SourceApp: "myapp", Branch: "fix-7", Rebasing: true, SessionID: "sess-rebasing-1", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})
	// A normal session on a plain branch, for contrast.
	insertEvent(db, Event{TS: recent, SourceApp: "myapp", Branch: "fix-8", SessionID: "sess-normal-1", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	// Rebasing branch renders italicised with a 🚧 marker so it is scannable as
	// "mid-rebase, not steady state". The 🚧 carries an aria-label so screen
	// readers announce "mid-rebase", not "construction sign"; the italics are a
	// visual-only .rebase-branch class, not <em>, so they add no announcement noise.
	if !strings.Contains(body, `<span role="img" aria-label="mid-rebase" title="mid-rebase">🚧</span> <span class="rebase-branch">fix-7</span>`) {
		t.Errorf("rebasing session should render branch italic + accessible 🚧 in:\n%s", body)
	}
	// A non-rebasing branch stays plain (no .rebase-branch styling, no 🚧 on its name).
	if strings.Contains(body, `<span class="rebase-branch">fix-8</span>`) || strings.Contains(body, `aria-label="mid-rebase">🚧</span> <span class="rebase-branch">fix-8`) {
		t.Errorf("non-rebasing branch should render plain, not italic/🚧 in:\n%s", body)
	}
}

// TestHandleDashboard_FlagsRebasingEverywhere verifies the rebase marker reaches
// all three branch-rendering tables — the roster, the Activity tally, and the
// Recent events feed — not just the roster. A single mid-rebase session produces
// exactly one marker in each, so the whole dashboard reads consistently.
func TestHandleDashboard_FlagsRebasingEverywhere(t *testing.T) {
	db := openTestDB(t)
	now := time.Now().UTC()
	recent := now.Add(-2 * time.Minute).Format(time.RFC3339)
	// One mid-rebase session and one plain one, each its own tmux session so they
	// form distinct roster rows and activity groups.
	insertEvent(db, Event{TS: recent, SourceApp: "myapp", Branch: "fix-7", Rebasing: true, SessionID: "sess-rebasing-1", TmuxSession: "tmux-r", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: recent, SourceApp: "myapp", Branch: "fix-8", SessionID: "sess-normal-1", TmuxSession: "tmux-n", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})

	body := getBody(t, db, "/?debug=1")
	// Roster row + Activity tally + Recent events row = three markers for the one
	// rebasing branch; fix-8 contributes none.
	if n := strings.Count(body, `aria-label="mid-rebase"`); n != 3 {
		t.Errorf("want the rebase marker in all 3 tables (roster + activity + events), got %d markers in:\n%s", n, body)
	}
}

func TestHandleDashboard_RefreshConfigurable(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()

	// The cadence now drives the JS poller (read from data-refresh), not a
	// meta-refresh tag.
	on := getBody(t, db, "/")
	if !strings.Contains(on, `data-refresh="5"`) {
		t.Errorf("default cadence should be 5s:\n%s", on)
	}
	custom := getBody(t, db, "/?refresh=30")
	if !strings.Contains(custom, `data-refresh="30"`) {
		t.Errorf("refresh=30 must set the poll interval:\n%s", custom)
	}
	off := getBody(t, db, "/?refresh=0")
	// A hard meta-refresh is gone entirely; off means the poller never starts.
	if strings.Contains(off, `http-equiv="refresh"`) {
		t.Errorf("the dashboard must never use a meta-refresh tag:\n%s", off)
	}
	if !strings.Contains(off, `data-refresh="0"`) {
		t.Errorf("refresh=0 must disable the poller:\n%s", off)
	}
	if !strings.Contains(off, "auto-refresh off") {
		t.Errorf("off state not shown in meta line")
	}
}

func TestRefreshOptions_IncludesCustomValue(t *testing.T) {
	opts := refreshOptions(15) // 15 is not a preset
	var has15, sel15 bool
	for _, o := range opts {
		if o.Secs == 15 {
			has15 = true
			sel15 = o.Selected
		}
	}
	if !has15 || !sel15 {
		t.Errorf("custom value 15 should be present and selected: %+v", opts)
	}
}

func TestWindowOptions_DefaultAndCustom(t *testing.T) {
	// Default (0) renders as "all" and is selected.
	def := windowOptions(0)
	if def[0].Days != 0 || def[0].Label != "all" || !def[0].Selected {
		t.Errorf("window 0 should be the selected \"all\" option, got %+v", def[0])
	}
	// Singular vs plural labels.
	var got1, gotN string
	for _, o := range windowOptions(0) {
		switch o.Days {
		case 1:
			got1 = o.Label
		case 7:
			gotN = o.Label
		}
	}
	if got1 != "1 day" {
		t.Errorf("1-day label = %q, want \"1 day\"", got1)
	}
	if gotN != "7 days" {
		t.Errorf("7-day label = %q, want \"7 days\"", gotN)
	}
	// A hand-typed value outside the presets stays selectable.
	opts := windowOptions(3)
	var has3, sel3 bool
	for _, o := range opts {
		if o.Days == 3 {
			has3, sel3 = true, o.Selected
		}
	}
	if !has3 || !sel3 {
		t.Errorf("custom value 3 should be present and selected: %+v", opts)
	}
}

func TestHandleDashboard_WindowNarrowsRoster(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC()
	at := func(h int) string { return now.Add(time.Duration(-h) * time.Hour).Format(time.RFC3339) }
	// A waiter idle 2h and another idle 5 days.
	insertEvent(db, Event{TS: at(2), SourceApp: "myapp", Branch: "recent-br", SessionID: "s-recent", EventType: "Stop", Summary: "Stop", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: at(120), SourceApp: "myapp", Branch: "longidle-br", SessionID: "s-old", EventType: "Stop", Summary: "Stop", PayloadJSON: "{}"})

	// rosterIDs returns the set of session ids on the roster for a given URL.
	rosterIDs := func(target string) map[string]bool {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		data, err := buildDashboardData(req, db, newCICache(nil), &peekConfig{cache: newPaneCache()}, &actionConfig{})
		if err != nil {
			t.Fatal(err)
		}
		ids := map[string]bool{}
		for _, a := range data.Agents {
			ids[a.SessionID] = true
		}
		return ids
	}

	// Default view (full cap) keeps both sessions on the roster.
	if full := rosterIDs("/"); !full["s-recent"] || !full["s-old"] {
		t.Errorf("default window should show both agents, got %v", full)
	}
	// window=1 narrows the roster to the last day: the 5-day-idle session drops,
	// the recent one stays. (The narrowing is roster-only; the events table and
	// branch filter intentionally still see every branch.)
	if narrow := rosterIDs("/?window=1"); !narrow["s-recent"] || narrow["s-old"] {
		t.Errorf("window=1 should keep only the 2h-idle agent, got %v", narrow)
	}

	// The selector renders and the chosen window round-trips as the selected option.
	body := getBody(t, db, "/?window=1")
	if !strings.Contains(body, `name="window"`) {
		t.Errorf("roster-window selector missing from controls:\n%s", body)
	}
	if !strings.Contains(body, `<option value="1" selected>1 day</option>`) {
		t.Errorf("window=1 should be the selected option:\n%s", body)
	}
}

// A window that meets or exceeds the configured cap narrows nothing, so it must
// collapse back to "all" (WindowDays 0) rather than presenting a preset that is
// a silent no-op. The default cap is 30 days, so ?window=30 is the boundary case.
func TestHandleDashboard_WindowAtCapTreatedAsAll(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC()
	at := func(h int) string { return now.Add(time.Duration(-h) * time.Hour).Format(time.RFC3339) }
	insertEvent(db, Event{TS: at(2), SourceApp: "myapp", Branch: "br", SessionID: "s1", EventType: "Stop", Summary: "Stop", PayloadJSON: "{}"})

	req := httptest.NewRequest(http.MethodGet, "/?window=30", nil)
	data, err := buildDashboardData(req, db, newCICache(nil), &peekConfig{cache: newPaneCache()}, &actionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if data.WindowDays != 0 {
		t.Errorf("window=30 at the 30-day default cap should collapse to 0 (all), got %d", data.WindowDays)
	}

	body := getBody(t, db, "/?window=30")
	if !strings.Contains(body, `<option value="0" selected>all</option>`) {
		t.Errorf("window=30 at the cap should select the 'all' option:\n%s", body)
	}
}

func TestBuildSummary_Skill(t *testing.T) {
	p := map[string]any{"tool_input": map[string]any{"skill": "fix-gh-issue"}}
	if got := buildSummary("PreToolUse", "Skill", p); got != "Skill: fix-gh-issue" {
		t.Errorf("skill summary = %q, want Skill: fix-gh-issue", got)
	}
}

func TestShortTS(t *testing.T) {
	now := time.Date(2026, 5, 31, 20, 0, 0, 0, time.UTC)
	// Same UTC day: time only, no redundant date.
	if got := shortTS("2026-05-31T14:14:28Z", now); got != "14:14:28" {
		t.Errorf("shortTS same-day = %q, want 14:14:28", got)
	}
	// An earlier day keeps MM-DD so it is not mistaken for today.
	if got := shortTS("2026-05-30T14:14:28Z", now); got != "05-30 14:14:28" {
		t.Errorf("shortTS other-day = %q, want 05-30 14:14:28", got)
	}
	if got := shortTS("not-a-time", now); got != "not-a-time" {
		t.Errorf("shortTS passthrough = %q, want not-a-time", got)
	}
}

func TestShortID(t *testing.T) {
	if got := shortID("abcdef0123456789"); got != "abcdef01" {
		t.Errorf("shortID = %q, want abcdef01", got)
	}
	if got := shortID("short"); got != "short" {
		t.Errorf("shortID passthrough = %q, want short", got)
	}
}

func TestAgentRoster_RetainsUntilCapAndRelabelsStale(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(ts, sess, branch, etype, tool, summary string) {
		insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: branch, SessionID: sess, EventType: etype, ToolName: tool, Summary: summary, PayloadJSON: "{}"})
	}

	// Every live session within waitingCap is kept: a worker that goes quiet is
	// relabeled idle rather than dropped, so only the cap (via the query window)
	// removes a session.
	// Waiting 90m ago: within the 2h cap -> stays, still waiting for you.
	ins(at(90), "s-wait", "b1", "Stop", "", "Stop")
	// Working 2m ago: recent -> still working.
	ins(at(2), "s-work-live", "b2", "PreToolUse", "Bash", "Bash: go test")
	// Working 45m ago: silent past staleWorkingSecs -> idle, but kept on the board.
	ins(at(45), "s-work-stale", "b3", "PreToolUse", "Bash", "Bash: go test")
	// Waiting 200m ago: beyond the 2h cap -> not even fetched -> drops.
	ins(at(200), "s-old", "b4", "Stop", "", "Stop")

	agents, err := agentRoster(db, 2*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 3 {
		t.Fatalf("want the in-cap waiter plus both workers (stale relabeled, not dropped), got %d: %+v", len(agents), agents)
	}
	survived := map[string]string{}
	for _, a := range agents {
		survived[a.SessionID] = a.Status
	}
	if survived["s-wait"] != statusWaiting {
		t.Errorf("expected s-wait/waiting to survive, got %+v", agents)
	}
	if survived["s-work-live"] != statusWorking {
		t.Errorf("expected recent worker to stay working, got %+v", agents)
	}
	if survived["s-work-stale"] != statusIdle {
		t.Errorf("expected stale worker to be relabeled idle and kept, got %+v", agents)
	}
	if _, ok := survived["s-old"]; ok {
		t.Errorf("expected s-old beyond the cap to drop, got %+v", agents)
	}
}

// Regression for #49: a genuinely alive agent waiting on you but idle longer
// than the old 16h cap must still appear on the roster under the default cap.
// Driven through waitingRetainHours() so it pins the default, not a literal.
func TestAgentRoster_DefaultCapKeepsLongIdleWaiter(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(hrs int) string { return now.Add(time.Duration(-hrs) * time.Hour).Format(time.RFC3339) }
	// Waiting 20h ago: beyond the old 16h cap, well within the 720h default.
	insertEvent(db, Event{TS: at(20), SourceApp: "myapp", Branch: "b1", SessionID: "s-longidle", EventType: "Stop", Summary: "Stop", PayloadJSON: "{}"})

	capDur := time.Duration(waitingRetainHours()) * time.Hour
	agents, err := agentRoster(db, capDur, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].SessionID != "s-longidle" {
		t.Fatalf("20h-idle live waiter should survive the default cap, got %+v", agents)
	}
	if agents[0].Status != statusWaiting {
		t.Errorf("expected long-idle waiter to stay waiting, got %q", agents[0].Status)
	}
}

func TestHandleDashboard_FoldsToolEvents(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: now, SourceApp: "app", SessionID: "s", EventType: "PreToolUse",
		ToolName: "Bash", Summary: "Bash: go build", ToolUseID: "t1", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: now, SourceApp: "app", SessionID: "s", EventType: "PostToolUse",
		ToolName: "Bash", Summary: "Bash: go build", ToolUseID: "t1",
		DurationMs: sql.NullInt64{Int64: 3100, Valid: true}, PayloadJSON: "{}"})

	body := getBody(t, db, "/?debug=1")
	if !strings.Contains(body, "+3.1s") {
		t.Errorf("expected duration suffix +3.1s in:\n%s", body)
	}
	if !strings.Contains(body, "✓") {
		t.Errorf("expected success glyph in:\n%s", body)
	}
	if n := strings.Count(body, "Bash: go build"); n != 1 {
		t.Errorf("tool call should fold to ONE row, summary appeared %d times:\n%s", n, body)
	}
}

func TestHandleDashboard_FailedToolCallIsTinted(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	insertEvent(db, Event{TS: now, SourceApp: "app", SessionID: "s", EventType: "PreToolUse",
		ToolName: "Bash", Summary: "Bash: false", ToolUseID: "tf", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: now, SourceApp: "app", SessionID: "s", EventType: "PostToolUseFailure",
		ToolName: "Bash", Summary: "Bash: false", ToolUseID: "tf",
		DurationMs: sql.NullInt64{Int64: 74, Valid: true}, PayloadJSON: "{}"})

	body := getBody(t, db, "/?debug=1")
	// A failed call folds to a ✗ row carrying the fail tint and its duration.
	if !strings.Contains(body, "✗") {
		t.Errorf("expected failure glyph in:\n%s", body)
	}
	if !strings.Contains(body, `class="fail"`) {
		t.Errorf("a failed tool call should render with class=\"fail\" in:\n%s", body)
	}
	if !strings.Contains(body, "+74ms") {
		t.Errorf("expected duration suffix +74ms in:\n%s", body)
	}
}

// A worktree's branch is a stable property of the session, but gitBranch is a
// best-effort shell-out that transiently returns "" under concurrent-worktree
// load (a timed-out `git symbolic-ref`). When the latest event for a session is
// one of those empty captures, the roster row must not lose the branch it has
// recorded on every other event — a last-write-wins fold would blank a live
// agent's branch intermittently. The last known non-empty branch is carried
// forward, matching how the same fold already protects slash_command and tool.
func TestRosterBranchSurvivesTransientEmptyCapture(t *testing.T) {
	db, err := openDB(testDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }

	// One session captures its branch on the first event, then the most recent
	// event comes back branchless (the transient git failure). The row should
	// still show "fix-3653".
	insertEvent(db, Event{TS: at(3), SourceApp: "mmir", Branch: "fix-3653", Cwd: "/w/fix-3653", SessionID: "s1", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: at(1), SourceApp: "mmir", Branch: "", Cwd: "/w/fix-3653", SessionID: "s1", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 {
		t.Fatalf("want 1 roster row, got %d", len(agents))
	}
	if agents[0].Branch != "fix-3653" {
		t.Errorf("branch lost to transient empty capture: got %q, want %q", agents[0].Branch, "fix-3653")
	}
}

// When a session's branch is unknown (a detached HEAD that is not a rebase, so
// gitBranch legitimately reports ""), the roster still needs to help the operator
// find the worktree / tmux session. BranchGuess carries the cwd's basename for
// that — the last path segment, which under the worktree layout is usually the
// branch — and stays empty when the branch is known.
func TestRosterBranchGuessFromCwd(t *testing.T) {
	db, err := openDB(testDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	ts := now.Add(-time.Minute).Format(time.RFC3339)
	// s1: branch never captured, cwd present -> guess is the basename.
	insertEvent(db, Event{TS: ts, SourceApp: "mmir", Branch: "", Cwd: "/home/olaf/.worktree/mmir/2026-08-11/fix-3655", SessionID: "s1", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})
	// s2: branch known -> no guess, even though cwd is present.
	insertEvent(db, Event{TS: ts, SourceApp: "mmir", Branch: "fix-3652", Cwd: "/home/olaf/.worktree/mmir/2026-08-11/fix-3652", SessionID: "s2", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Agent{}
	for _, a := range agents {
		byID[a.SessionID] = a
	}
	if got := byID["s1"].BranchGuess; got != "fix-3655" {
		t.Errorf("branchless session: BranchGuess = %q, want %q", got, "fix-3655")
	}
	if got := byID["s2"].BranchGuess; got != "" {
		t.Errorf("branch known: BranchGuess should be empty, got %q", got)
	}
}

// A session whose branch git never resolved (detached HEAD, not a rebase) still
// needs to be locatable, so the roster falls back to the cwd's basename, rendered
// italic via a .branch-guess span with a title that says it is a directory hint
// rather than a confirmed branch. A session with a real branch shows no such span.
func TestHandleDashboard_BranchGuessWhenBranchUnknown(t *testing.T) {
	db, _ := openDB(filepath.Join(t.TempDir(), "events.db"))
	defer db.Close()
	now := time.Now().UTC()
	recent := now.Add(-2 * time.Minute).Format(time.RFC3339)
	// Branchless session with a worktree cwd -> basename shown as a guess.
	insertEvent(db, Event{TS: recent, SourceApp: "mmir", Branch: "", Cwd: "/home/olaf/.worktree/mmir/2026-08-11/fix-3655", SessionID: "sess-detached-1", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})
	// A session with a real branch, for contrast.
	insertEvent(db, Event{TS: recent, SourceApp: "mmir", Branch: "fix-3652", Cwd: "/home/olaf/.worktree/mmir/2026-08-11/fix-3652", SessionID: "sess-branch-1", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})

	body := getBody(t, db, "/")
	if !strings.Contains(body, `<span class="branch-guess"`) || !strings.Contains(body, `>fix-3655</span>`) {
		t.Errorf("branchless session should render the cwd basename as an italic .branch-guess hint in:\n%s", body)
	}
	// A known branch must NOT be dressed up as a guess.
	if strings.Contains(body, `<span class="branch-guess" title="worktree directory">fix-3652`) {
		t.Errorf("a known branch should render plain, not as a .branch-guess hint in:\n%s", body)
	}
}

// TmuxSession is captured by the same best-effort tmuxContext shell-out as
// TmuxPane, so it transiently comes back "" (an unreachable or timed-out
// `tmux display-message`). When the latest event for a session carries one of
// those empty captures, the roster row must keep the name an earlier event
// recorded rather than rendering an unlabelled row — the same
// keep-the-last-non-empty rule the fold already applies to TmuxPane and Branch.
func TestRosterTmuxSessionSurvivesTransientEmptyCapture(t *testing.T) {
	db, err := openDB(testDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }

	insertEvent(db, Event{TS: at(3), SourceApp: "mmir", TmuxSession: "fix-113", Cwd: "/w/fix-113", SessionID: "s1", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})
	insertEvent(db, Event{TS: at(1), SourceApp: "mmir", TmuxSession: "", Cwd: "/w/fix-113", SessionID: "s1", EventType: "PreToolUse", ToolName: "Bash", PayloadJSON: "{}"})

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 {
		t.Fatalf("want 1 roster row, got %d", len(agents))
	}
	if agents[0].TmuxSession != "fix-113" {
		t.Errorf("tmux session lost to transient empty capture: got %q, want %q", agents[0].TmuxSession, "fix-113")
	}
}

// LastCommandSince carries the instant of the slash-command event (not the
// session's most recent event) out of the roster, so the server layer can
// time-box a CI-watch suppression window against it.
func TestAgentRoster_LastCommandSince(t *testing.T) {
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) time.Time { return now.Add(time.Duration(-mins) * time.Minute).Truncate(time.Second) }
	ins := func(ts time.Time, sess, etype, slash string) {
		insertEvent(db, Event{TS: ts.Format(time.RFC3339), SourceApp: "myapp", Branch: "fix-111", SessionID: sess, EventType: etype, SlashCommand: slash, PayloadJSON: "{}"})
	}

	// s-cmd: the command landed at -6m; later non-command events must not move
	// LastCommandSince, and the earlier /foo must be superseded.
	ins(at(10), "s-cmd", "UserPromptSubmit", "/foo")
	ins(at(6), "s-cmd", "UserPromptSubmit", "/poll-ci")
	ins(at(2), "s-cmd", "PreToolUse", "")
	// s-none: never ran a slash command.
	ins(at(5), "s-none", "PreToolUse", "")
	// s-bad: a slash command whose timestamp cannot be parsed. It must leave
	// LastCommandSince at 0 (an age of now.Unix(), i.e. far outside any window)
	// rather than reading as "just now" to an age-bounded consumer.
	insertEvent(db, Event{TS: "not-a-timestamp", SourceApp: "myapp", Branch: "fix-111", SessionID: "s-bad", EventType: "UserPromptSubmit", SlashCommand: "/poll-ci", PayloadJSON: "{}"})

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]Agent{}
	for _, a := range agents {
		byID[a.SessionID] = a
	}
	if got, want := byID["s-cmd"].LastCommandSince, at(6).Unix(); got != want {
		t.Errorf("s-cmd LastCommandSince = %d, want %d (the /poll-ci event, not the latest event)", got, want)
	}
	if got := byID["s-cmd"].LastCommand; got != "/poll-ci" {
		t.Errorf("s-cmd LastCommand = %q, want /poll-ci", got)
	}
	if got := byID["s-none"].LastCommandSince; got != 0 {
		t.Errorf("s-none LastCommandSince = %d, want 0", got)
	}
	if _, ok := byID["s-bad"]; !ok {
		t.Fatalf("s-bad row missing from roster: %+v", agents)
	}
	if got := byID["s-bad"].LastCommandSince; got != 0 {
		t.Errorf("s-bad LastCommandSince = %d, want 0 (unparseable ts must not read as now)", got)
	}
}

// The roster's launcher comes from the latest event that recorded one: a resume
// under a different launcher updates it, and a legacy row with no launcher
// column value does not clobber it.
func TestAgentRoster_LauncherLatestNonEmptyWins(t *testing.T) {
	db, err := openDB(testDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	now := time.Now().UTC()
	at := func(mins int) string { return now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339) }
	ins := func(mins int, launcher string) {
		insertEvent(db, Event{TS: at(mins), SourceApp: "myapp", Launcher: launcher, SessionID: "s1", EventType: "PreToolUse", PayloadJSON: "{}"})
	}
	ins(5, "claude")
	ins(3, "nono")
	ins(1, "")

	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 || agents[0].Launcher != "nono" {
		t.Fatalf("want 1 agent with launcher nono (newer wins, empty does not clobber), got %+v", agents)
	}
}
