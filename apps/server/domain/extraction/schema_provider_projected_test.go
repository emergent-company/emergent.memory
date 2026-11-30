package extraction

// Unit half of the projected-ancestor union (task 6.2): a live projected
// registry row is not offered, but it is declared, so a child whose only
// ancestor is that projection inherits the ancestor's properties. The database
// half — the query's liveness predicates and the end-to-end parity with the
// compiled read — is in schema_provider_projected_db_test.go.

import (
	"encoding/json"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
)

func TestMergeProjectedAncestorTypesDeclaresButDoesNotOffer(t *testing.T) {
	declared := map[string]agents.ObjectSchema{
		"Movie": {Name: "Movie", Parent: "CreativeWork", Properties: map[string]agents.PropertyDef{
			"duration": {Type: "integer"},
		}},
	}
	offered := map[string]struct{}{"Movie": {}}

	mergeProjectedAncestorTypes([]projectAuthoredType{{
		TypeName:   "CreativeWork",
		ParentType: stringPtr("Thing"),
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"headline":{"type":"string"}}}`),
	}}, declared)

	if _, ok := offered["CreativeWork"]; ok {
		t.Fatal("a projected ancestor must not be offered to extraction")
	}
	if _, ok := declared["CreativeWork"]; !ok {
		t.Fatal("a projected ancestor must enter the declaration universe")
	}

	resolved := resolveOfferedSchemas(quietLogger(), "project", declared, offered)

	movie, ok := resolved["Movie"]
	if !ok {
		t.Fatal("Movie is not offered after resolution")
	}
	if _, ok := resolved["CreativeWork"]; ok {
		t.Error("the projected ancestor must stay out of the offered set")
	}
	if _, ok := movie.Properties["duration"]; !ok {
		t.Errorf("Movie properties = %v, want its own duration", movie.Properties)
	}
	if _, ok := movie.Properties["headline"]; !ok {
		t.Errorf("Movie properties = %v, want the projected ancestor's inherited headline", movie.Properties)
	}
	wantAncestors := []string{"CreativeWork", "Thing"}
	if len(movie.Ancestors) != len(wantAncestors) {
		t.Fatalf("Movie ancestors = %v, want %v", movie.Ancestors, wantAncestors)
	}
	for i, want := range wantAncestors {
		if movie.Ancestors[i] != want {
			t.Fatalf("Movie ancestors = %v, want %v", movie.Ancestors, wantAncestors)
		}
	}
}

func TestMergeProjectedAncestorTypesLeavesADeclarationPrecedence(t *testing.T) {
	// The compiled read skips a projected copy of a declared name so the
	// declaration answers for it; extraction must make the same choice.
	declared := map[string]agents.ObjectSchema{
		"CreativeWork": {Name: "CreativeWork", Description: "the pack's definition", Properties: map[string]agents.PropertyDef{
			"name": {Type: "string"},
		}},
	}

	mergeProjectedAncestorTypes([]projectAuthoredType{{
		TypeName:   "creativework",
		ParentType: stringPtr("Thing"),
		JSONSchema: json.RawMessage(`{"type":"object","properties":{"projected_only":{"type":"string"}}}`),
	}}, declared)

	if len(declared) != 1 {
		t.Fatalf("declared = %v, want only the pack's CreativeWork", declared)
	}
	got := declared["CreativeWork"]
	if got.Description != "the pack's definition" {
		t.Errorf("CreativeWork definition = %q, want the pack's", got.Description)
	}
	if _, ok := got.Properties["projected_only"]; ok {
		t.Error("the projected copy shadowed a declared name the compiled read serves")
	}
}
