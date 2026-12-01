package extraction

// Unit half of the project-authored type union (#1588): the merge of the
// project's live `source = 'custom', schema_id IS NULL` registry rows into the
// offered set, and the row → agents.ObjectSchema conversion. The database half —
// the query's liveness predicates and the end-to-end GetProjectSchemas read — is
// in schema_provider_authored_db_test.go.

import (
	"encoding/json"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
)

func TestMergeProjectAuthoredTypesOffersLiveRows(t *testing.T) {
	declared := map[string]agents.ObjectSchema{
		"Movie": {Name: "Movie"},
	}
	offered := map[string]struct{}{"Movie": {}}

	mergeProjectAuthoredTypes([]projectAuthoredType{{
		TypeName:   "Contract",
		ParentType: stringPtr("Thing"),
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"number"}},"required":["value"]}`),
	}}, declared, offered)

	if _, ok := offered["Contract"]; !ok {
		t.Fatal("a project-authored type must be offered to extraction")
	}
	got, ok := declared["Contract"]
	if !ok {
		t.Fatal("a project-authored type must enter the declaration universe")
	}
	if got.Parent != "Thing" {
		t.Errorf("Contract parent = %q, want the registry row's parent Thing", got.Parent)
	}
	if _, ok := got.Properties["value"]; !ok {
		t.Errorf("Contract properties = %v, want value", got.Properties)
	}
	if len(got.Required) != 1 || got.Required[0] != "value" {
		t.Errorf("Contract required = %v, want [value]", got.Required)
	}

	// The pack declaration is untouched: the union only adds.
	if _, ok := offered["Movie"]; !ok {
		t.Error("the pack's offered type was dropped by the union")
	}
}

func TestMergeProjectAuthoredTypesLeavesPackDeclarationPrecedence(t *testing.T) {
	// The compiled read gives a name its pack declaration, and the extraction
	// allowlist must name the same definition (design D10). The registry row is
	// matched case-insensitively because registry uniqueness folds case.
	declared := map[string]agents.ObjectSchema{
		"Contract": {Name: "Contract", Description: "the pack's definition"},
	}
	offered := map[string]struct{}{"Contract": {}}

	mergeProjectAuthoredTypes([]projectAuthoredType{{
		TypeName:   "contract",
		ParentType: stringPtr("Thing"),
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"authored":{"type":"string"}}}`),
	}}, declared, offered)

	if len(declared) != 1 {
		t.Fatalf("declared = %v, want only the pack's Contract", declared)
	}
	if got := declared["Contract"].Description; got != "the pack's definition" {
		t.Errorf("Contract definition = %q, want the pack's", got)
	}
	if _, ok := offered["contract"]; ok {
		t.Error("a registry row must not shadow a pack declaration the compiled read serves")
	}
}

func TestMergeProjectAuthoredTypesWiresTheParentWalk(t *testing.T) {
	declared := map[string]agents.ObjectSchema{}
	offered := map[string]struct{}{}

	mergeProjectAuthoredTypes([]projectAuthoredType{
		{
			TypeName:   "Agreement",
			ParentType: stringPtr("Thing"),
			JSONSchema: json.RawMessage(`{"type":"object","properties":{"signed_on":{"type":"string"}},"required":["signed_on"]}`),
		},
		{
			TypeName:   "Contract",
			ParentType: stringPtr("Agreement"),
			JSONSchema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"number"}}}`),
		},
	}, declared, offered)

	resolved := resolveOfferedSchemas(quietLogger(), "project", declared, offered)

	contract, ok := resolved["Contract"]
	if !ok {
		t.Fatal("Contract is not offered after resolution")
	}
	wantAncestors := []string{"Agreement", "Thing"}
	if len(contract.Ancestors) != len(wantAncestors) {
		t.Fatalf("Contract ancestors = %v, want %v", contract.Ancestors, wantAncestors)
	}
	for i, want := range wantAncestors {
		if contract.Ancestors[i] != want {
			t.Fatalf("Contract ancestors = %v, want %v", contract.Ancestors, wantAncestors)
		}
	}
	if _, ok := contract.Properties["signed_on"]; !ok {
		t.Errorf("Contract properties = %v, want the custom parent's inherited signed_on", contract.Properties)
	}
	if _, ok := contract.Properties["value"]; !ok {
		t.Errorf("Contract properties = %v, want its own value", contract.Properties)
	}
}

func TestProjectAuthoredObjectSchemaToleratesAnEmptyDefinition(t *testing.T) {
	got := projectAuthoredObjectSchema("Contract", nil, nil)
	if got.Name != "Contract" {
		t.Errorf("Name = %q, want Contract", got.Name)
	}
	if got.Parent != "" {
		t.Errorf("Parent = %q, want none", got.Parent)
	}
	if len(got.Properties) != 0 {
		t.Errorf("Properties = %v, want none", got.Properties)
	}
}
