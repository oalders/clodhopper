package main

import "testing"

func TestModelLabel(t *testing.T) {
	cases := []struct {
		id, label, tier string
	}{
		{"", "", ""},
		{"claude-fable-5-2", "Fable 5.2", modelTierTop},
		{"claude-fable-5-2[1m]", "Fable 5.2", modelTierTop},
		{"claude-mythos-5-2", "Mythos 5.2", modelTierTop},
		{"claude-opus-5-5", "Opus 5.5", modelTierHigh},
		{"claude-opus-4-6", "Opus 4.6", modelTierHigh},
		{"claude-opus-5", "Opus 5", modelTierHigh},
		{"claude-sonnet-5-5", "Sonnet 5.5", modelTierStd},
		{"claude-haiku-5-5-20261001", "Haiku 5.5", modelTierStd},
		{"opus", "Opus", modelTierHigh},
		{"fable[1m]", "Fable", modelTierTop},
		// Shapes we do not parse are shown as given, but still tiered by family word.
		{"claude-3-5-sonnet-20241022", "claude-3-5-sonnet-20241022", modelTierStd},
		{"us.anthropic.claude-opus-5-5-v1:0", "us.anthropic.claude-opus-5-5-v1:0", modelTierHigh},
		{"gpt-9", "gpt-9", modelTierStd},
	}
	for _, tc := range cases {
		label, tier := modelLabel(tc.id)
		if label != tc.label || tier != tc.tier {
			t.Errorf("modelLabel(%q) = (%q, %q), want (%q, %q)", tc.id, label, tier, tc.label, tc.tier)
		}
	}
}
