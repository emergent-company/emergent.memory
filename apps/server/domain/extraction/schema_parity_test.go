package extraction

// A pure test of CompareParityViews, the comparison CheckProjectSchemaParity,
// emergent-type-tree -parity and the startup sweep all run. No database: the two
// sides are projected views, so every rule is exercised directly and the fixture
// cannot drift from the production comparison. The DB path is covered by
// schema_provider_parity_db_test.go.

import (
	"fmt"
	"testing"
)

func TestCompareParityViewsIdenticalViewsReportNothing(t *testing.T) {
	extraction := &ParityViews{
		Parent:     map[string]string{"Movie": "CreativeWork"},
		Ancestors:  map[string][]string{"Movie": {"CreativeWork", "Thing"}},
		Properties: map[string]map[string]string{"Movie": {"duration": `{"type":"integer"}`}},
		Required:   map[string][]string{"Movie": {"name"}},
	}
	compiled := &ParityViews{
		Parent:     map[string]string{"Movie": "CreativeWork"},
		Ancestors:  map[string][]string{"Movie": {"CreativeWork", "Thing"}},
		Properties: map[string]map[string]string{"Movie": {"duration": `{"type":"integer"}`}},
		Required:   map[string][]string{"Movie": {"name"}},
	}

	if diffs := CompareParityViews(extraction, compiled); len(diffs) != 0 {
		t.Fatalf("identical views reported %d difference(s): %v", len(diffs), diffs)
	}
}

func TestCompareParityViewsReportsEveryDivergence(t *testing.T) {
	extraction := &ParityViews{
		Parent: map[string]string{
			"Movie":          "CreativeWork",
			"Show":           "CreativeWork",
			"Anchor":         "",
			"OnlyExtraction": "Thing",
		},
		Ancestors: map[string][]string{
			"Movie":          {"CreativeWork", "Thing"},
			"Show":           {"CreativeWork", "Thing"},
			"Anchor":         {"Thing"},
			"OnlyExtraction": {"Thing"},
		},
		Properties: map[string]map[string]string{
			"Movie":          {"duration": `{"type":"integer"}`, "age": `{"type":"integer"}`},
			"Show":           {"genre": `{"type":"string"}`},
			"Anchor":         {"age": `{"type":"integer"}`},
			"OnlyExtraction": {"note": `{"type":"string"}`},
		},
		Required: map[string][]string{
			"Movie":          {"name"},
			"Show":           {"name"},
			"OnlyExtraction": nil,
		},
	}
	compiled := &ParityViews{
		Parent: map[string]string{
			"Movie":        "CreativeWork",
			"Show":         "Series",
			"Anchor":       "",
			"OnlyCompiled": "Thing",
		},
		Ancestors: map[string][]string{
			"Movie":        {"CreativeWork", "Thing"},
			"Show":         {"Series", "Thing"},
			"Anchor":       {"Thing"},
			"OnlyCompiled": {"Thing"},
		},
		Properties: map[string]map[string]string{
			"Movie":        {"duration": `{"type":"integer"}`, "age": `{"type":"string"}`},
			"Show":         {"genre": `{"type":"string"}`},
			"Anchor":       {"url": `{"type":"string"}`},
			"OnlyCompiled": {"note": `{"type":"string"}`},
		},
		Required: map[string][]string{
			"Movie":        {"name"},
			"Show":         {"title"},
			"OnlyCompiled": nil,
		},
	}

	diffs := CompareParityViews(extraction, compiled)

	type key struct {
		kind  string
		name  string
		field string
		side  string
	}
	want := map[key]string{
		// One type offered by each view and not the other.
		{OfferedDiffKindSet, "OnlyExtraction", "", ParitySideExtraction}: "extraction-only type reported",
		{OfferedDiffKindSet, "OnlyCompiled", "", ParitySideCompiled}:     "compiled-only type reported",
		// A different parent, and the ancestor chain that follows from it.
		{OfferedDiffKindParent, "Show", "", ParitySideBoth}:    "parent change reported",
		{OfferedDiffKindAncestors, "Show", "", ParitySideBoth}: "ancestor change reported",
		// One property retyped, one present on only one side of each view.
		{OfferedDiffKindProperty, "Movie", "age", ParitySideBoth}:        "retyped property reported",
		{OfferedDiffKindProperty, "Anchor", "age", ParitySideExtraction}: "extraction-only property reported",
		{OfferedDiffKindProperty, "Anchor", "url", ParitySideCompiled}:   "compiled-only property reported",
		// A required set that differs.
		{OfferedDiffKindRequired, "Show", "", ParitySideBoth}: "required change reported",
	}

	got := map[key]bool{}
	for _, diff := range diffs {
		got[key{diff.Kind, diff.Name, diff.Field, diff.Side}] = true
	}
	for k, why := range want {
		if !got[k] {
			t.Errorf("%s: no diff {kind=%s name=%s field=%s side=%s} in %v", why, k.kind, k.name, k.field, k.side, diffStrings(diffs))
		}
	}
	if len(diffs) != len(want) {
		t.Errorf("reported %d difference(s), want %d: %v", len(diffs), len(want), diffStrings(diffs))
	}

	// The report's own verdict must agree with the comparison.
	report := ProjectParityReport{OfferedDiff: diffs}
	if !report.Differs() {
		t.Fatal("ProjectParityReport.Differs() = false for a report with offered-set differences")
	}
}

func diffStrings(diffs []OfferedDiff) []string {
	out := make([]string, 0, len(diffs))
	for _, diff := range diffs {
		out = append(out, fmt.Sprintf("%s/%s/%s/%s", diff.Kind, diff.Name, diff.Field, diff.Side))
	}
	return out
}
