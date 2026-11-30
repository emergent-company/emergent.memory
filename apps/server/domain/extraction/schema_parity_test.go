package extraction

// A pure test of CompareParityViews, the comparison CheckProjectSchemaParity,
// emergent-type-tree -parity and the startup sweep all run. No database: the two
// sides are projected views, so every rule is exercised directly and the fixture
// cannot drift from the production comparison. The DB path is covered by
// schema_provider_parity_db_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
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

// A project installed before the bare-scalar `items` guard (#726) still stores
// a declaration like `{"type":"array","items":"string"}`. The compiled parity
// view decodes every property through agents.PropertyDef's JSON unmarshaller
// while the extraction view builds through agents.PropertyDefFromMap; the two
// must canonicalise that legacy row identically, or the gate reports a
// divergence on a declaration neither side is actually enforcing (#1655).
func TestLegacyBareScalarItemsDoNotDiverge(t *testing.T) {
	const stored = `{"type":"array","items":"string","description":"One or more THEN clauses."}`

	var asMap map[string]any
	if err := json.Unmarshal([]byte(stored), &asMap); err != nil {
		t.Fatalf("decode stored declaration as a map: %v", err)
	}
	extractionDef := agents.PropertyDefFromMap(asMap)

	var compiledDef agents.PropertyDef
	if err := json.Unmarshal([]byte(stored), &compiledDef); err != nil {
		t.Fatalf("decode stored declaration as a PropertyDef: %v", err)
	}

	extractionRaw, err := json.Marshal(extractionDef)
	if err != nil {
		t.Fatalf("canonicalise extraction declaration: %v", err)
	}
	compiledRaw, err := json.Marshal(compiledDef)
	if err != nil {
		t.Fatalf("canonicalise compiled declaration: %v", err)
	}

	extraction := &ParityViews{
		Parent:     map[string]string{"Scenario": ""},
		Properties: map[string]map[string]string{"Scenario": {"then": string(extractionRaw)}},
	}
	compiled := &ParityViews{
		Parent:     map[string]string{"Scenario": ""},
		Properties: map[string]map[string]string{"Scenario": {"then": string(compiledRaw)}},
	}

	if diffs := CompareParityViews(extraction, compiled); len(diffs) != 0 {
		t.Fatalf("legacy bare-scalar items diverged: %v (extraction %s, compiled %s)",
			diffStrings(diffs), extractionRaw, compiledRaw)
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

// The sweep fans one check out per live project on a goroutine of its own
// (#1660). A panic inside one project's check would otherwise take the whole
// server process down at startup. It must instead be that project's unverified
// result: the panic is logged with the alert marker, and the sweep still reports
// the other projects.
func TestSchemaParitySweepRecoversOneProjectPanic(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, nil))

	differing := ProjectParityReport{
		ProjectID:   "differing",
		Extraction:  &ParityViews{Parent: map[string]string{"Movie": "CreativeWork"}},
		Compiled:    &ParityViews{Parent: map[string]string{}},
		OfferedDiff: []OfferedDiff{{Name: "Movie", Kind: OfferedDiffKindSet, Side: ParitySideExtraction}},
	}

	result := sweepSchemaParityProjects(context.Background(), log, []string{"clean", "poisoned", "differing"},
		func(_ context.Context, projectID string) (ProjectParityReport, error) {
			switch projectID {
			case "poisoned":
				panic("unexpected type assertion while comparing property declarations")
			case "differing":
				return differing, nil
			default:
				return ProjectParityReport{ProjectID: projectID, Extraction: &ParityViews{}, Compiled: &ParityViews{}}, nil
			}
		})

	if result.Checked != 3 {
		t.Fatalf("Checked = %d, want 3", result.Checked)
	}
	if result.Unverified != 1 {
		t.Fatalf("Unverified = %d, want 1 (the panicking project)", result.Unverified)
	}
	if result.Differing != 1 {
		t.Fatalf("Differing = %d, want 1: a panic on one project must not hide the others' results", result.Differing)
	}
	logged := logs.String()
	for _, want := range []string{SchemaParityAlertMarker, "poisoned", "panicked"} {
		if !strings.Contains(logged, want) {
			t.Fatalf("panic was not logged with %q; log:\n%s", want, logged)
		}
	}
}

// A recovered panic is an unverified project, not a divergence and not a clean
// result: a partially built report must never read as either.
func TestCheckParityProjectRecoveringPanicIsUnverified(t *testing.T) {
	var logs bytes.Buffer
	report := checkParityProjectRecovering("poisoned", slog.New(slog.NewTextHandler(&logs, nil)), func() (ProjectParityReport, error) {
		panic("nil map in property comparison")
	})

	if report.Verified() {
		t.Fatalf("a panicking check read as verified: %+v", report)
	}
	if report.ProjectID != "poisoned" {
		t.Fatalf("ProjectID = %q, want the panicking project", report.ProjectID)
	}
	if report.ExtractionErr == nil || !strings.Contains(report.ExtractionErr.Error(), "panicked") {
		t.Fatalf("ExtractionErr = %v, want a panic error", report.ExtractionErr)
	}
	if report.Differs() {
		t.Fatal("a panic must not be reported as a divergence")
	}
	if report.Extraction != nil || report.Compiled != nil || len(report.OfferedDiff) != 0 {
		t.Fatalf("partial report survived the panic: %+v", report)
	}
	if !strings.Contains(logs.String(), SchemaParityAlertMarker) {
		t.Fatalf("panic log lacks the alert marker: %s", logs.String())
	}
}

// Without a panic, the worker keeps the behaviour it always had: the check's
// own report comes back, a returned error marks it unverified, and a report that
// names no project is attributed to the one it was run for.
func TestCheckParityProjectRecoveringKeepsCheckResult(t *testing.T) {
	readErr := errors.New("read failed")
	var logs bytes.Buffer
	report := checkParityProjectRecovering("p1", slog.New(slog.NewTextHandler(&logs, nil)), func() (ProjectParityReport, error) {
		return ProjectParityReport{Extraction: &ParityViews{Parent: map[string]string{}}}, readErr
	})

	if report.ProjectID != "p1" {
		t.Fatalf("ProjectID = %q, want p1", report.ProjectID)
	}
	if report.Verified() {
		t.Fatal("a check that returned an error read as verified")
	}
	if !errors.Is(report.ExtractionErr, readErr) {
		t.Fatalf("ExtractionErr = %v, want %v", report.ExtractionErr, readErr)
	}
}
