package main

import (
	"reflect"
	"testing"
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
