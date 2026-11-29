package schemas

import (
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
