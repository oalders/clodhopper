package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestModelTally(t *testing.T) {
	ids := []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7"}
	models := map[string]string{
		"s1": "claude-opus-5-5", "s2": "claude-opus-5-5",
		"s3": "claude-haiku-5-5", "s4": "claude-haiku-5-5", "s5": "claude-haiku-5-5",
		"s6": "claude-fable-5-2[1m]",
		// s7 never reported a model
	}
	got := modelTally(ids, models)
	// Most expensive tier first, whatever the counts; unknown last.
	want := []modelCount{
		{Label: "Fable 5.2", Tier: modelTierTop, Count: 1},
		{Label: "Opus 5.5", Tier: modelTierHigh, Count: 2},
		{Label: "Haiku 5.5", Tier: modelTierStd, Count: 3},
		{Label: "unknown", Tier: "", Count: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("modelTally = %+v\nwant %+v", got, want)
	}
	sum := 0
	for _, c := range got {
		sum += c.Count
	}
	if sum != len(ids) {
		t.Errorf("tally counts sum to %d, want every counted session (%d)", sum, len(ids))
	}
}

func TestModelTally_OrderWithinTier(t *testing.T) {
	got := modelTally([]string{"a", "b", "c", "d", "e"}, map[string]string{
		"a": "claude-sonnet-5-5",
		"b": "claude-haiku-5-5", "c": "claude-haiku-5-5",
		"d": "claude-fable-5-2", "e": "claude-fable-5-2[1m]", // one label, one entry
	})
	want := []modelCount{
		{Label: "Fable 5.2", Tier: modelTierTop, Count: 2},
		{Label: "Haiku 5.5", Tier: modelTierStd, Count: 2}, // higher count first
		{Label: "Sonnet 5.5", Tier: modelTierStd, Count: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("modelTally = %+v\nwant %+v", got, want)
	}

	tie := modelTally([]string{"a", "b"}, map[string]string{"a": "claude-sonnet-5-5", "b": "claude-haiku-5-5"})
	if len(tie) != 2 || tie[0].Label != "Haiku 5.5" || tie[1].Label != "Sonnet 5.5" {
		t.Errorf("equal counts should sort by label, got %+v", tie)
	}
	if got := modelTally(nil, nil); len(got) != 0 {
		t.Errorf("no sessions should tally to nothing, got %+v", got)
	}
}

// With the source filter on, the tally covers only the rows left and still
// adds up to the heading's agent count.
func TestModelTally_FollowsFilter(t *testing.T) {
	d := dashboardData{Agents: []Agent{
		{SessionID: "a1", SourceApp: "a", Branch: "x"},
		{SessionID: "a2", SourceApp: "a", Branch: "y"},
		{SessionID: "b1", SourceApp: "b", Branch: "z"},
	}}
	models := map[string]string{"a1": "claude-fable-5-2", "b1": "claude-opus-5-5"}
	d.filterRows("a", "")
	count, _ := agentTotals(d, nil, nil)
	tally := modelTally(countedSessions(d, nil), models)
	want := []modelCount{{Label: "Fable 5.2", Tier: modelTierTop, Count: 1}, {Label: "unknown", Count: 1}}
	if !reflect.DeepEqual(tally, want) {
		t.Errorf("filtered tally = %+v, want %+v", tally, want)
	}
	if count != 2 {
		t.Errorf("agentTotals counted %d, want the 2 rows the filter left", count)
	}
}

func TestViewSignature_TracksModel(t *testing.T) {
	row := Agent{SessionID: "s1", SourceApp: "a", Branch: "x", Status: statusWaiting}
	before := dashboardData{Agents: []Agent{row}}
	row.Model, row.ModelLabel, row.ModelTier = "claude-opus-5-5", "Opus 5.5", modelTierHigh
	after := dashboardData{Agents: []Agent{row}}
	if viewSignature(before) == viewSignature(after) {
		t.Error("a row's model changed but the signature did not, so the chip would never repaint")
	}

	a := dashboardData{ModelTally: []modelCount{{Label: "Opus 5.5", Tier: modelTierHigh, Count: 1}}}
	b := dashboardData{ModelTally: []modelCount{{Label: "Opus 5.5", Tier: modelTierHigh, Count: 2}}}
	if viewSignature(a) == viewSignature(b) {
		t.Error("the tally changed but the signature did not")
	}
}

// The roster shows each known model as a tinted chip in the session cell and
// tallies them in the heading; a row with no known model gets no chip but is
// still counted, as "unknown".
func TestDashboard_ModelChipAndTally(t *testing.T) {
	html := renderDashboard(t, dashboardData{
		AgentCount: 3,
		Agents: []Agent{
			{SessionID: "s1", SourceApp: "a", Branch: "x", TmuxSession: "one", Model: "claude-fable-5-2[1m]", ModelLabel: "Fable 5.2", ModelTier: modelTierTop},
			{SessionID: "s2", SourceApp: "a", Branch: "y", TmuxSession: "two", Model: "claude-haiku-5-5", ModelLabel: "Haiku 5.5", ModelTier: modelTierStd},
			{SessionID: "s3", SourceApp: "a", Branch: "z", TmuxSession: "three"},
		},
		ModelTally: []modelCount{
			{Label: "Fable 5.2", Tier: modelTierTop, Count: 1},
			{Label: "Haiku 5.5", Tier: modelTierStd, Count: 1},
			{Label: "unknown", Count: 1},
		},
	})
	for _, want := range []string{
		`class="modelchip tier-top" title="claude-fable-5-2[1m]">Fable 5.2<`,
		`class="modelchip tier-std" title="claude-haiku-5-5">Haiku 5.5<`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("dashboard is missing %s", want)
		}
	}
	if n := strings.Count(html, `class="modelchip`); n != 2 {
		t.Errorf("%d model chips rendered, want 2 (none for the row with no model)", n)
	}
	_, tally, ok := strings.Cut(html, `modeltally">`)
	if !ok {
		t.Fatal("heading has no modeltally element")
	}
	tally, _, _ = strings.Cut(tally, "</div>")
	at := 0
	for _, want := range []string{"1 Fable 5.2", "1 Haiku 5.5", "1 unknown"} {
		i := strings.Index(tally[at:], want)
		if i < 0 {
			t.Fatalf("tally lacks %q after offset %d: %s", want, at, tally)
		}
		at += i + len(want)
	}
	if !strings.Contains(tally, `class="tier-top">1 Fable 5.2<`) {
		t.Errorf("the tally's Fable entry is not tinted by tier: %s", tally)
	}
	if strings.Contains(tally, `class="tier-">`) {
		t.Errorf("the unknown entry carries an empty tier class: %s", tally)
	}
}

// With nothing to tally the heading carries no tally element at all.
func TestDashboard_NoModelTallyWhenEmpty(t *testing.T) {
	html := renderDashboard(t, dashboardData{})
	if strings.Contains(html, `modeltally">`) {
		t.Error("an empty tally still rendered a modeltally element")
	}
}

// The session column is sized to its longest name, so it has to leave room for
// the chip after it or the chip is the part that gets clipped.
func TestSessionCh_LeavesRoomForModelChip(t *testing.T) {
	plain := sessionCh([]Agent{{TmuxSession: "abcdef"}}, nil)
	chipped := sessionCh([]Agent{{TmuxSession: "abcdef", ModelLabel: "Fable 5.2"}}, nil)
	if want := plain + len("Fable 5.2") + modelChipPadCh; chipped != want {
		t.Errorf("sessionCh with a chip = %d, want %d (name %d + label + %d)", chipped, want, plain, modelChipPadCh)
	}
	if got := sessionCh(nil, []ledgerRow{{Agent: Agent{TmuxSession: "abcdef", ModelLabel: "Fable 5.2"}}}); got != plain {
		t.Errorf("ledger rows show no chip, so sessionCh = %d, want %d", got, plain)
	}
}

// buildDashboardData tallies the rows the heading counts: after the source
// filter, with a live queued row in and a ledger row whose pane is gone out.
func TestBuildDashboardData_ModelTallyMatchesCount(t *testing.T) {
	db := openTestDB(t)
	now := time.Now()
	ts := now.UTC().Format(time.RFC3339)
	ins := func(app, sess, cwd, pane, model string) {
		t.Helper()
		ev := Event{TS: ts, SourceApp: app, SessionID: sess, Cwd: cwd, TmuxPane: pane, EventType: "SessionStart", PayloadJSON: "{}"}
		if pane != "" {
			ev.TmuxSession = "work"
		}
		if model != "" {
			ev.PayloadJSON = `{"model":"` + model + `"}`
		}
		for _, etype := range []string{"SessionStart", "Stop"} {
			ev.EventType = etype
			if err := insertEvent(db, ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	ins("x", "fable", "", "%1", "claude-fable-5-2")
	ins("x", "plain", "", "", "")
	ins("x", "q", "/q", "%3", "claude-haiku-5-5")
	ins("x", "gone", "/g", "%4", "claude-opus-5-5")
	ins("y", "other", "", "", "claude-opus-5-5")
	// Every memo stamped an hour ahead, so neither tmux, /proc nor gh is ever run.
	cache := &paneCache{set: map[string]livePane{"%1": {session: "work", pid: 4242}, "%3": {session: "work", pid: 4243}}, at: now.Add(time.Hour)}
	cache.memo = paneMem{kb: map[string]int64{}, at: now.Add(time.Hour)}
	ci := newCICache(nil)
	ci.m["/q"] = cwdEntry[ciResult]{val: ciResult{Queue: "queued", QueuePos: 1}, at: now.Add(time.Hour)}
	l, _ := testLedger(nil)
	l.record([]Agent{queuedRow("gone")}, now) // %4 is not live: only the ledger keeps it

	r := httptest.NewRequest(http.MethodGet, "/?source_app=x", nil)
	data, err := buildDashboardData(r, db, ci, &peekConfig{cache: cache}, &actionConfig{ledger: l})
	if err != nil {
		t.Fatal(err)
	}
	want := []modelCount{
		{Label: "Fable 5.2", Tier: modelTierTop, Count: 1},
		{Label: "Haiku 5.5", Tier: modelTierStd, Count: 1},
		{Label: "unknown", Count: 1},
	}
	if !reflect.DeepEqual(data.ModelTally, want) {
		t.Errorf("ModelTally = %+v\nwant %+v", data.ModelTally, want)
	}
	if data.AgentCount != 3 {
		t.Errorf("AgentCount = %d, want 3, the rows the tally covers", data.AgentCount)
	}
}
