package discoveryjobs

import (
	"fmt"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
)

func TestGateApplyTypes(t *testing.T) {
	pol := pipeline.DefaultPolicy(pipeline.ModeAuto) // min_confidence 0.75

	types := []DiscoveredType{
		{TypeName: "Person", Confidence: 0.9, Frequency: 2},
		{TypeName: "Organization", Confidence: 0.8, Frequency: 1},
		{TypeName: "Relationship", Confidence: 0.9, Frequency: 2},    // relationship-like
		{TypeName: "Junk", Confidence: 0.4, Frequency: 1},            // below confidence
		{TypeName: "Mal)formed!Name", Confidence: 0.9, Frequency: 1}, // invalid type name
		{TypeName: "Phantom", Confidence: 0.9, Frequency: 0},         // no example instances
	}

	accepted, decisions := gateApplyTypes(pol, types)

	if len(accepted) != 2 || accepted[0] != "Person" || accepted[1] != "Organization" {
		t.Fatalf("accepted = %v, want [Person Organization]", accepted)
	}

	reasons := map[string]string{}
	for _, d := range decisions {
		if !d.Applied {
			reasons[d.Type] = d.Reason
		}
	}
	if reasons["Relationship"] != "relationship-like type" {
		t.Fatalf("Relationship reason = %q", reasons["Relationship"])
	}
	if reasons["Junk"] != "below min_confidence" {
		t.Fatalf("Junk reason = %q", reasons["Junk"])
	}
	if reasons["Mal)formed!Name"] != "invalid type name" {
		t.Fatalf("Malformed name reason = %q", reasons["Mal)formed!Name"])
	}
	if reasons["Phantom"] != "ungrounded (no example instances)" {
		t.Fatalf("Phantom reason = %q", reasons["Phantom"])
	}
}

func TestValidTypeName(t *testing.T) {
	valid := []string{"Person", "Meeting Series", "DecisionOption", "Org-2", "A"}
	for _, s := range valid {
		if !validTypeName(s) {
			t.Fatalf("validTypeName(%q) = false, want true", s)
		}
	}
	invalid := []string{"", "1st", "bad)name", "a;b", "😀", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
	for _, s := range invalid {
		if validTypeName(s) {
			t.Fatalf("validTypeName(%q) = true, want false", s)
		}
	}
}

// TestProjectTypeCountBudgetsOnlyTypesBeyondTheCatalogue is #1546's regression.
// A catalogue bigger than max_total_types must not make a full-catalogue accept
// exceed the budget, while types the project adds beyond the catalogue still
// count — including a catalogue spelling matched only case-insensitively.
func TestProjectTypeCountBudgetsOnlyTypesBeyondTheCatalogue(t *testing.T) {
	cat := &catalog.Catalog{}
	accepted := make([]string, 0, 250)
	for i := 0; i < 250; i++ {
		name := fmt.Sprintf("CatalogueType%03d", i)
		cat.Types = append(cat.Types, catalog.Type{Name: name})
		accepted = append(accepted, name)
	}
	budget := pipeline.DefaultPolicy(pipeline.ModeAuto).Discovery.MaxTotalTypes
	if len(cat.Types) <= budget {
		t.Fatalf("test catalogue has %d types, must exceed the %d budget to exercise the regression", len(cat.Types), budget)
	}
	if got := projectTypeCount(cat, accepted); got != 0 {
		t.Fatalf("a full-catalogue accept counted %d types against the budget, want 0", got)
	}
	if exceedsTypeBudget(cat, accepted, budget) {
		t.Fatalf("a full-catalogue accept of %d types exceeds the %d budget, want admitted", len(accepted), budget)
	}

	// A project-local type is outside the catalogue and does consume the budget.
	accepted = append(accepted, "ProjectOnly")
	if got := projectTypeCount(cat, accepted); got != 1 {
		t.Fatalf("one project-local type counted %d against the budget, want 1", got)
	}

	// The catalogue comparison folds case, as the registry's uniqueness does.
	accepted = append(accepted, "cataloguetype000")
	if got := projectTypeCount(cat, accepted); got != 1 {
		t.Fatalf("a case-different catalogue spelling counted %d, want the one project-local type", got)
	}

	// The budget itself still refuses a project-local set over the limit.
	local := make([]string, budget+1)
	for i := range local {
		local[i] = fmt.Sprintf("LocalType%03d", i)
	}
	if !exceedsTypeBudget(cat, local, budget) {
		t.Fatalf("%d project-local types must exceed the %d budget", len(local), budget)
	}

	// Without a loaded catalogue the count falls back to the whole accepted set.
	if got := projectTypeCount(nil, accepted); got != len(accepted) {
		t.Fatalf("nil catalogue counted %d, want all %d accepted types", got, len(accepted))
	}
}
