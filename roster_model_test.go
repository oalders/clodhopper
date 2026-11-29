package main

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// modelRosterDB opens a scratch database and returns it with an inserter that
// takes each event's age in minutes and its raw payload.
func modelRosterDB(t *testing.T, now time.Time) (*sql.DB, func(mins int, sess, etype, payload string)) {
	t.Helper()
	db, err := openDB(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, func(mins int, sess, etype, payload string) {
		t.Helper()
		ts := now.Add(time.Duration(-mins) * time.Minute).Format(time.RFC3339)
		if err := insertEvent(db, Event{TS: ts, SourceApp: "myapp", Branch: "b-" + sess, SessionID: sess, EventType: etype, Summary: etype, PayloadJSON: payload}); err != nil {
			t.Fatal(err)
		}
	}
}

func rosterBySession(t *testing.T, db *sql.DB, now time.Time) map[string]Agent {
	t.Helper()
	agents, err := agentRoster(db, 16*time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Agent{}
	for _, a := range agents {
		out[a.SessionID] = a
	}
	return out
}

func TestAgentRoster_Model(t *testing.T) {
	now := time.Now().UTC()
	db, ins := modelRosterDB(t, now)

	// The model its SessionStart reported.
	ins(9, "s-start", "SessionStart", `{"model":"claude-fable-5-2[1m]"}`)
	ins(2, "s-start", "PreToolUse", `{}`)
	// A later switch replaces it.
	ins(9, "s-switch", "SessionStart", `{"model":"claude-fable-5-2"}`)
	ins(5, "s-switch", "PreToolUse", `{}`)
	ins(2, "s-switch", "PostModelSwitch", `{"from_model":"claude-fable-5-2","to_model":"claude-haiku-5-5"}`)
	// A model-less SessionStart (compaction, /clear, recovery) keeps the earlier one.
	ins(9, "s-resume", "SessionStart", `{"model":"claude-opus-5-5"}`)
	ins(2, "s-resume", "SessionStart", `{"source":"compact"}`)
	// Never reported: unknown, not guessed.
	ins(9, "s-none", "SessionStart", `{}`)
	ins(2, "s-none", "PreToolUse", `{}`)
	// A subagent's model is not the row's model.
	ins(9, "s-sub", "SessionStart", `{"model":"claude-opus-5-5"}`)
	ins(5, "s-sub", "SubagentStart", `{"agent_id":"a1","model":"claude-haiku-5-5"}`)
	ins(2, "s-sub", "PostModelSwitch", `{"agent_id":"a1","to_model":"claude-haiku-5-5"}`)
	// A switch that is the session's first event in the window still counts.
	ins(9, "s-first", "PostModelSwitch", `{"to_model":"claude-sonnet-5-5"}`)
	ins(2, "s-first", "PreToolUse", `{}`)
	// A switch alone is not a session.
	ins(2, "s-only", "PostModelSwitch", `{"to_model":"claude-sonnet-5-5"}`)

	got := rosterBySession(t, db, now)
	cases := []struct{ sess, model, label, tier string }{
		{"s-start", "claude-fable-5-2[1m]", "Fable 5.2", modelTierTop},
		{"s-switch", "claude-haiku-5-5", "Haiku 5.5", modelTierStd},
		{"s-resume", "claude-opus-5-5", "Opus 5.5", modelTierHigh},
		{"s-none", "", "", ""},
		{"s-sub", "claude-opus-5-5", "Opus 5.5", modelTierHigh},
		{"s-first", "claude-sonnet-5-5", "Sonnet 5.5", modelTierStd},
	}
	for _, tc := range cases {
		a, ok := got[tc.sess]
		if !ok {
			t.Errorf("%s: no roster row", tc.sess)
			continue
		}
		if a.Model != tc.model || a.ModelLabel != tc.label || a.ModelTier != tc.tier {
			t.Errorf("%s: model (%q, %q, %q), want (%q, %q, %q)", tc.sess, a.Model, a.ModelLabel, a.ModelTier, tc.model, tc.label, tc.tier)
		}
	}
	if a, ok := got["s-only"]; ok {
		t.Errorf("a lone PostModelSwitch made a roster row: %+v", a)
	}
}

// Running /model while an agent waits must change its chip and nothing else:
// the switch is not activity, so the row stays waiting with its idle time.
func TestAgentRoster_ModelSwitchDoesNotTouchStatus(t *testing.T) {
	now := time.Now().UTC()
	db, ins := modelRosterDB(t, now)
	for _, sess := range []string{"s-plain", "s-switched"} {
		ins(9, sess, "PreToolUse", `{}`)
		ins(4, sess, "Stop", `{}`)
	}
	ins(1, "s-switched", "PostModelSwitch", `{"to_model":"claude-opus-5-5"}`)

	got := rosterBySession(t, db, now)
	plain, switched := got["s-plain"], got["s-switched"]
	if switched.ModelLabel != "Opus 5.5" {
		t.Errorf("switched row's model label = %q, want Opus 5.5", switched.ModelLabel)
	}
	if plain.Status != statusWaiting {
		t.Fatalf("baseline row should be waiting, got %q", plain.Status)
	}
	if switched.Status != plain.Status || switched.IdleSecs != plain.IdleSecs || switched.IdleSince != plain.IdleSince ||
		switched.Doing != plain.Doing || switched.DoingActive != plain.DoingActive || switched.LastEvent != plain.LastEvent {
		t.Errorf("a model switch changed the row:\n plain    %+v\n switched %+v", plain, switched)
	}
}
