package extraction

import "testing"

func TestDropHiddenTypeNames(t *testing.T) {
	names := []string{"Person", "Gadget", "Movie"}
	hidden := map[string]string{"gadget": "Gadget~superseded-0123abcd"}

	got := dropHiddenTypeNames(names, hidden)

	if len(got) != 2 || got[0] != "Person" || got[1] != "Movie" {
		t.Fatalf("dropHiddenTypeNames = %v, want [Person Movie]", got)
	}
}

func TestDropHiddenTypeNamesKeepsEverythingWhenNothingIsRetired(t *testing.T) {
	names := []string{"Person", "Gadget"}

	got := dropHiddenTypeNames(names, nil)

	if len(got) != 2 || got[0] != "Person" || got[1] != "Gadget" {
		t.Fatalf("dropHiddenTypeNames = %v, want the input unchanged", got)
	}
}
