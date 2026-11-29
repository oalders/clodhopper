package main

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Model tiers, by how expensive the model family is to run. They pick the
// roster chip's tint and order the heading's per-model tally.
const (
	modelTierTop  = "top"  // fable, mythos
	modelTierHigh = "high" // opus
	modelTierStd  = "std"  // everything else
)

// modelIDRe matches a model id once its "claude-" prefix and "[1m]"-style
// suffix are gone: a family, an optional major and minor version, and an
// optional date stamp ("fable-5-2", "opus-5", "haiku-5-5-20261001").
var modelIDRe = regexp.MustCompile(`^([a-z]+)(?:-(\d{1,2})(?:-(\d{1,2}))?)?(?:-\d{8})?$`)

// modelAliasRe matches a bare family alias ("opus").
var modelAliasRe = regexp.MustCompile(`^[a-z]+$`)

// modelLabel turns a model id into the short label the roster shows ("Fable
// 5.2" for "claude-fable-5-2[1m]") and its tier. An id in a shape it does not
// know is shown as given, so nothing is ever hidden, but is still tiered by
// any family word in it: an expensive model must not pass as a cheap one
// because its id came from another provider. An empty id yields ("", "").
func modelLabel(id string) (label, tier string) {
	if id == "" {
		return "", ""
	}
	tier = modelTierStd
	words := strings.FieldsFunc(strings.ToLower(id), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for _, w := range words {
		switch w {
		case "fable", "mythos":
			return modelName(id), modelTierTop
		case "opus":
			tier = modelTierHigh
		}
	}
	return modelName(id), tier
}

// modelCount is one entry of the roster heading's per-model tally.
type modelCount struct {
	Label string // modelLabel's label, or "unknown" for sessions that reported no model
	Tier  string // modelTier* constant; "" for unknown
	Count int
}

// modelTally counts ids (one per counted roster row, see countedSessions) per
// model label, so the heading can say how many agents run each model. models
// maps a session id to its raw model id. Entries come most expensive tier
// first, then by count, then by label. Sessions with no known model are
// counted last as "unknown" rather than left out, so the counts always add up
// to len(ids) and a gap in what Claude Code reports cannot hide an agent.
func modelTally(ids []string, models map[string]string) []modelCount {
	byLabel := map[string]*modelCount{}
	unknown := 0
	for _, id := range ids {
		label, tier := modelLabel(models[id])
		if label == "" {
			unknown++
			continue
		}
		if byLabel[label] == nil {
			byLabel[label] = &modelCount{Label: label, Tier: tier}
		}
		byLabel[label].Count++
	}
	var out []modelCount
	for _, c := range byLabel {
		out = append(out, *c)
	}
	rank := map[string]int{modelTierTop: 0, modelTierHigh: 1, modelTierStd: 2}
	slices.SortFunc(out, func(a, b modelCount) int {
		return cmp.Or(cmp.Compare(rank[a.Tier], rank[b.Tier]), cmp.Compare(b.Count, a.Count), cmp.Compare(a.Label, b.Label))
	})
	if unknown > 0 {
		out = append(out, modelCount{Label: "unknown", Count: unknown})
	}
	return out
}

// modelName is modelLabel's label half.
func modelName(id string) string {
	rest := id
	if i := strings.IndexByte(rest, '['); i >= 0 && strings.HasSuffix(rest, "]") {
		rest = rest[:i]
	}
	bare, hadPrefix := strings.CutPrefix(rest, "claude-")
	if !hadPrefix && !modelAliasRe.MatchString(bare) {
		return id
	}
	m := modelIDRe.FindStringSubmatch(bare)
	if m == nil {
		return id
	}
	name := strings.ToUpper(m[1][:1]) + m[1][1:]
	if m[2] != "" {
		name += " " + m[2]
		if m[3] != "" {
			name += "." + m[3]
		}
	}
	return name
}

// modelChipPadCh is the room, in ch, the roster's session column leaves for a
// model chip beyond its label: the gap before it and its own side padding.
const modelChipPadCh = 3
