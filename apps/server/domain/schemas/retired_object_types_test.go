package schemas

import (
	"encoding/json"
	"testing"
)

func TestFilterRetiredObjectTypes(t *testing.T) {
	compiled := []ObjectTypeSchema{
		{Name: "Person"},
		{Name: "Gadget"},
		{Name: "Movie"},
	}
	hidden := map[string]string{"gadget": "Gadget~superseded-0123abcd"}

	got := filterRetiredObjectTypes(compiled, hidden)

	if len(got) != 2 {
		t.Fatalf("filterRetiredObjectTypes returned %d types, want 2: %+v", len(got), got)
	}
	if got[0].Name != "Person" || got[1].Name != "Movie" {
		t.Errorf("filtered types = %+v, want Person and Movie in order", got)
	}
}

func TestFilterRetiredObjectTypesKeepsEverythingWhenNothingIsRetired(t *testing.T) {
	compiled := []ObjectTypeSchema{{Name: "Person"}, {Name: "Gadget"}}

	got := filterRetiredObjectTypes(compiled, nil)

	if len(got) != 2 {
		t.Fatalf("filterRetiredObjectTypes returned %d types, want the input unchanged", len(got))
	}
}

func TestFilterRetiredObjectTypesFoldsCase(t *testing.T) {
	compiled := []ObjectTypeSchema{{Name: "PERSON"}}
	hidden := map[string]string{"person": "Person~superseded-0123abcd"}

	if got := filterRetiredObjectTypes(compiled, hidden); len(got) != 0 {
		t.Errorf("a case variant of a retired declaration must be filtered, got %+v", got)
	}
}

// TestPlannedInstallDeclarationsDropsRetiredNames pins the tree plan's input: a
// retired declaration must not be planned over, or the install would validate or
// project ancestors for a type the project stopped offering (#1327). A name the
// project declared live again is not in the hidden map, so it stays.
func TestPlannedInstallDeclarationsDropsRetiredNames(t *testing.T) {
	declarations := map[string]json.RawMessage{
		"Person": json.RawMessage(`{"name":"Person"}`),
		"Gadget": json.RawMessage(`{"name":"Gadget"}`),
	}
	hidden := map[string]string{"gadget": "Gadget~superseded-0123abcd"}

	planned := plannedInstallDeclarations(declarations, hidden)

	if len(planned) != 1 {
		t.Fatalf("plannedInstallDeclarations kept %d declarations, want 1: %+v", len(planned), planned)
	}
	if _, ok := planned["Person"]; !ok {
		t.Errorf("planned declarations = %+v, want Person kept", planned)
	}
	if _, ok := planned["Gadget"]; ok {
		t.Error("a retired declaration must not be planned over")
	}
}

func TestPlannedInstallDeclarationsKeepsEverythingWhenNothingIsRetired(t *testing.T) {
	declarations := map[string]json.RawMessage{"Person": json.RawMessage(`{"name":"Person"}`)}

	if planned := plannedInstallDeclarations(declarations, nil); len(planned) != 1 {
		t.Fatalf("plannedInstallDeclarations changed a tree with nothing retired: %+v", planned)
	}
}
