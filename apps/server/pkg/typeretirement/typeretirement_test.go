package typeretirement

import "testing"

func TestDeclaredName(t *testing.T) {
	cases := []struct {
		archived string
		want     string
		ok       bool
	}{
		{"Gadget~superseded-0123abcd", "Gadget", true},
		{"gadget~superseded-0123abcd-1", "gadget", true},
		{"Creative Work~superseded-deadbeef", "Creative Work", true},
		{"Gadget", "", false},
		{"~superseded-0123abcd", "", false},
		{" Gadget~superseded-0123abcd", "", false},
		{"Gadget~superseded-0123abcd~superseded-cafe", "Gadget", true},
	}
	for _, tc := range cases {
		got, ok := DeclaredName(tc.archived)
		if got != tc.want || ok != tc.ok {
			t.Errorf("DeclaredName(%q) = %q, %v; want %q, %v", tc.archived, got, ok, tc.want, tc.ok)
		}
	}
}

func TestHiddenNamesFromSpellings(t *testing.T) {
	retired := []string{
		"Gadget~superseded-0123abcd",
		"gadget~superseded-deadbeef",
		"Person~superseded-cafebabe",
	}
	live := []string{"GADGET"}

	hidden := hiddenNamesFromSpellings(retired, live)

	if len(hidden) != 1 {
		t.Fatalf("hidden = %v, want only Person", hidden)
	}
	if archived, ok := hidden["person"]; !ok || archived != "Person~superseded-cafebabe" {
		t.Errorf("hidden[person] = %q, %v; want the Person archive", archived, ok)
	}
	if _, ok := hidden["gadget"]; ok {
		t.Error("a declared name that is live again must not be hidden")
	}
}

func TestHiddenNamesFromSpellingsIgnoresMalformedAndFoldsCase(t *testing.T) {
	hidden := hiddenNamesFromSpellings(
		[]string{"", "~superseded-aaaa", "Movie", "Song~superseded-1234abcd"},
		nil,
	)
	if len(hidden) != 1 {
		t.Fatalf("hidden = %v, want only Song", hidden)
	}
	if _, ok := hidden["song"]; !ok {
		t.Errorf("hidden = %v, want a folded song entry", hidden)
	}
}
