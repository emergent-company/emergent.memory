package schemas

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// catalogueTree is the shipped-catalogue slice these tests validate against: the
// root, a mid-level type and a leaf, which is enough to exercise "resolves in the
// catalogue" and "inherits an uninstalled ancestor's declaration".
func catalogueTree() []TypeNode {
	return []TypeNode{
		{Name: RootTypeName, Properties: map[string]json.RawMessage{
			"name": json.RawMessage(`{"type":"string"}`),
		}},
		{Name: "CreativeWork", Parent: RootTypeName, Properties: map[string]json.RawMessage{
			"name":        json.RawMessage(`{"type":"string"}`),
			"author":      json.RawMessage(`{"type":"string"}`),
			"dateCreated": json.RawMessage(`{"type":"string","format":"date-time"}`),
		}},
		{Name: "Movie", Parent: "CreativeWork"},
	}
}

func rawJSON(t *testing.T, s string) json.RawMessage {
	t.Helper()
	if !json.Valid([]byte(s)) {
		t.Fatalf("test fixture is not valid JSON: %s", s)
	}
	return json.RawMessage(s)
}

// TestValidateTypeTreeRefusals is one case per D7 refusal: each must name the
// types involved, because the API, the CLI and the Schema page render that same
// message.
func TestValidateTypeTreeRefusals(t *testing.T) {
	installed := []TypeNode{
		{Name: RootTypeName},
		{Name: "Note", Parent: RootTypeName},
		{Name: "Person", Parent: RootTypeName},
	}

	// A legal chain of the maximum depth, all installed: the write below is what
	// pushes it past MaxTypeTreeDepth, so the refusal is about the write.
	deep := []TypeNode{{Name: RootTypeName}}
	for i := 0; i < MaxTypeTreeDepth; i++ {
		parent := RootTypeName
		if i > 0 {
			parent = fmt.Sprintf("Level%02d", i-1)
		}
		deep = append(deep, TypeNode{Name: fmt.Sprintf("Level%02d", i), Parent: parent})
	}

	cases := []struct {
		name     string
		existing []TypeNode
		writes   []TypeNode
		want     []string // substrings the error must name
	}{
		{
			name:     "unresolved parent",
			existing: installed,
			writes:   []TypeNode{{Name: "Report", Parent: "Nowhere"}},
			want:     []string{`"Report"`, `"Nowhere"`},
		},
		{
			name:     "second root",
			existing: installed,
			writes:   []TypeNode{{Name: "Loose", Parent: ""}},
			want:     []string{`"Loose"`, "no parent", RootTypeName},
		},
		{
			name:     "self parent",
			existing: installed,
			writes:   []TypeNode{{Name: "Note", Parent: "Note"}},
			want:     []string{`"Note"`, "cycle"},
		},
		{
			name:     "two-type cycle",
			existing: []TypeNode{{Name: RootTypeName}, {Name: "A", Parent: "B"}, {Name: "B", Parent: RootTypeName}},
			writes:   []TypeNode{{Name: "B", Parent: "A"}},
			want:     []string{`"B"`, "cycle"},
		},
		{
			name:     "depth past the limit",
			existing: deep,
			writes:   []TypeNode{{Name: "TooDeep", Parent: fmt.Sprintf("Level%02d", MaxTypeTreeDepth-1)}},
			want:     []string{`"TooDeep"`, "deeper than", fmt.Sprint(MaxTypeTreeDepth)},
		},
		{
			name:     "incompatible property override",
			existing: installed,
			writes: []TypeNode{{
				Name:   "Movie",
				Parent: "CreativeWork",
				Properties: map[string]json.RawMessage{
					"name": rawJSON(t, `{"type":"integer"}`),
				},
			}},
			want: []string{`"Movie"`, `"name"`, "integer", "string"},
		},
		{
			name:     "incompatible property format",
			existing: installed,
			writes: []TypeNode{{
				Name:   "Movie",
				Parent: "CreativeWork",
				Properties: map[string]json.RawMessage{
					"dateCreated": rawJSON(t, `{"type":"string","format":"date"}`),
				},
			}},
			want: []string{`"Movie"`, `"dateCreated"`, "date-time"},
		},
		{
			name:     "one type written twice with different parents",
			existing: installed,
			writes: []TypeNode{
				{Name: "Report", Parent: "Note"},
				{Name: "report", Parent: "Person"},
			},
			want: []string{`"Report"`, "twice", `"Note"`, `"Person"`},
		},
		{
			name:     "the reserved root declares a parent",
			existing: installed,
			writes:   []TypeNode{{Name: RootTypeName, Parent: "Note"}},
			want:     []string{RootTypeName, "may not declare a parent", `"Note"`},
		},
		{
			name:     "empty name",
			existing: installed,
			writes:   []TypeNode{{Name: "", Parent: RootTypeName}},
			want:     []string{"empty name"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateTypeTree(tc.existing, catalogueTree(), tc.writes)
			if err == nil {
				t.Fatal("ValidateTypeTree accepted the write, want a refusal")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not name %q", err.Error(), want)
				}
			}
		})
	}
}

// TestValidateTypeTreeAccepts covers the writes that must pass, so a refusal
// added later cannot make the validator refuse ordinary work.
func TestValidateTypeTreeAccepts(t *testing.T) {
	installed := []TypeNode{
		{Name: RootTypeName},
		{Name: "Note", Parent: RootTypeName},
		{Name: "person", Parent: RootTypeName}, // live spelling differs from the catalogue's
	}

	cases := []struct {
		name   string
		writes []TypeNode
	}{
		{
			name:   "a child of an installed type",
			writes: []TypeNode{{Name: "Report", Parent: "Note"}},
		},
		{
			name:   "a child of a catalogue type the project does not hold",
			writes: []TypeNode{{Name: "Clip", Parent: "CreativeWork"}},
		},
		{
			name:   "a child of the catalogue root",
			writes: []TypeNode{{Name: "Clip", Parent: RootTypeName}},
		},
		{
			name:   "a case-insensitive match of a live spelling",
			writes: []TypeNode{{Name: "Report", Parent: "Person"}},
		},
		{
			name:   "an update that proposes no parent keeps the stored one",
			writes: []TypeNode{{Name: "Note", Parent: ""}},
		},
		{
			name: "a compatible override of an inherited property",
			writes: []TypeNode{{
				Name:   "Movie",
				Parent: "CreativeWork",
				Properties: map[string]json.RawMessage{
					"name": rawJSON(t, `{"type":"string","description":"the title"}`),
				},
			}},
		},
		{
			name: "a property the ancestor does not declare",
			writes: []TypeNode{{
				Name:       "Movie",
				Parent:     "CreativeWork",
				Properties: map[string]json.RawMessage{"runtime": rawJSON(t, `{"type":"integer"}`)},
			}},
		},
		{
			name: "two writes for one type that agree on the parent",
			writes: []TypeNode{
				{Name: "Report", Parent: "Note"},
				{Name: "Report", Parent: "Note"},
			},
		},
		{
			name:   "nothing to write",
			writes: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateTypeTree(installed, catalogueTree(), tc.writes); err != nil {
				t.Fatalf("ValidateTypeTree refused a valid write: %v", err)
			}
		})
	}
}

// TestValidateTypeTreeIsCaseInsensitive pins that the validator resolves names
// the way the registry's unique index does, so a write for "Person" finds the
// project's "person" rather than looking past it into the catalogue.
func TestValidateTypeTreeIsCaseInsensitive(t *testing.T) {
	installed := []TypeNode{{Name: RootTypeName}, {Name: "person", Parent: RootTypeName}}
	if err := ValidateTypeTree(installed, catalogueTree(), []TypeNode{{Name: "Report", Parent: "PERSON"}}); err != nil {
		t.Fatalf("a parent resolving case-insensitively was refused: %v", err)
	}
	if err := ValidateTypeTree(installed, catalogueTree(), []TypeNode{{Name: "REPORT", Parent: "Person"}}); err != nil {
		t.Fatalf("a write whose name differs in case from a live row was refused: %v", err)
	}
}

// TestValidateTypeTreeRefusesAMultiHopCatalogueConflict is the regression test for
// a check-6 gap found in review: the ancestor walk stopped at the first
// uninstalled ancestor, so a property declared two catalogue hops up was invisible
// and an incompatible override was accepted. D5 projects the whole chain, so the
// read path does inherit it.
func TestValidateTypeTreeRefusesAMultiHopCatalogueConflict(t *testing.T) {
	catalogue := []TypeNode{
		{Name: RootTypeName, Properties: map[string]json.RawMessage{
			"name": rawJSON(t, `{"type":"string"}`),
		}},
		{Name: "CreativeWork", Parent: RootTypeName, Properties: map[string]json.RawMessage{
			"author_name": rawJSON(t, `{"type":"string"}`),
		}},
		{Name: "Article", Parent: "CreativeWork", Properties: map[string]json.RawMessage{
			"author_name": rawJSON(t, `{"type":"string"}`),
		}},
		{Name: "ScholarlyArticle", Parent: "Article"},
	}

	// Two hops above the written type's parent, and on the parent itself.
	for _, parent := range []string{"CreativeWork", "ScholarlyArticle"} {
		t.Run(parent, func(t *testing.T) {
			err := ValidateTypeTree(nil, catalogue, []TypeNode{{
				Name:   "Paper",
				Parent: parent,
				Properties: map[string]json.RawMessage{
					"author_name": rawJSON(t, `{"type":"integer"}`),
				},
			}})
			if err == nil {
				t.Fatal("an incompatible override of an ancestor two catalogue hops up was accepted")
			}
			for _, want := range []string{`"Paper"`, `"author_name"`, "integer", "string"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("error %q does not name %q", err.Error(), want)
				}
			}
		})
	}

	// The same property declared compatibly is accepted, so the check did not
	// simply become a refusal of inheritance.
	if err := ValidateTypeTree(nil, catalogue, []TypeNode{{
		Name:   "Paper",
		Parent: "ScholarlyArticle",
		Properties: map[string]json.RawMessage{
			"author_name": rawJSON(t, `{"type":"string","description":"the byline"}`),
		},
	}}); err != nil {
		t.Fatalf("a compatible override through the catalogue chain was refused: %v", err)
	}
}

// TestValidateTypeTreeRefusesAReparentThatOverflowsADescendant is the other review
// gap: check 5 measured only the written type's own chain, so re-parenting a type
// that has descendants could push them past MaxTypeTreeDepth and the validator
// accepted it. The write is refused here; the resolver would otherwise fail to
// build and the whole project's derived fields would be left unset.
func TestValidateTypeTreeRefusesAReparentThatOverflowsADescendant(t *testing.T) {
	// The longest legal chain, so the new parent's own edge is legal and only the
	// descendants overflow: that is the shape the review found accepted.
	existing := []TypeNode{{Name: RootTypeName}}
	for i := 1; i < MaxTypeTreeDepth; i++ {
		parent := RootTypeName
		if i > 1 {
			parent = fmt.Sprintf("Level%02d", i-1)
		}
		existing = append(existing, TypeNode{Name: fmt.Sprintf("Level%02d", i), Parent: parent})
	}
	existing = append(existing,
		TypeNode{Name: "S1", Parent: RootTypeName},
		TypeNode{Name: "S2", Parent: "S1"},
		TypeNode{Name: "S3", Parent: "S2"},
	)

	err := ValidateTypeTree(existing, catalogueTree(), []TypeNode{
		{Name: "S1", Parent: fmt.Sprintf("Level%02d", MaxTypeTreeDepth-1)},
	})
	if err == nil {
		t.Fatal("a re-parent that overflows its own descendants was accepted")
	}
	if !strings.Contains(err.Error(), "deeper than") {
		t.Fatalf("error %q does not report the depth overflow", err.Error())
	}
}

// TestValidateTypeTreeDepthBoundaryAgreesWithTheResolver pins the boundary the
// validator inherits: one chain of every length around MaxTypeTreeDepth must get
// the same verdict from the validator as from the resolver, because they are the
// same walk. An off-by-one here would accept a write the read path refuses.
func TestValidateTypeTreeDepthBoundaryAgreesWithTheResolver(t *testing.T) {
	for length := MaxTypeTreeDepth - 2; length <= MaxTypeTreeDepth+1; length++ {
		t.Run(fmt.Sprint(length), func(t *testing.T) {
			existing := []TypeNode{{Name: RootTypeName}}
			for i := 0; i < length; i++ {
				parent := RootTypeName
				if i > 0 {
					parent = fmt.Sprintf("Level%02d", i-1)
				}
				existing = append(existing, TypeNode{Name: fmt.Sprintf("Level%02d", i), Parent: parent})
			}
			existing = append(existing, TypeNode{Name: "Leaf", Parent: fmt.Sprintf("Level%02d", length-1)})

			_, resolverErr := NewTypeTreeResolver(existing)

			// A write that touches nothing structural must be refused exactly when
			// the resolver cannot build the same set.
			writeErr := ValidateTypeTree(existing, catalogueTree(), []TypeNode{
				{Name: "Leaf", Properties: map[string]json.RawMessage{"extra": rawJSON(t, `{"type":"string"}`)}},
			})

			if (resolverErr != nil) != (writeErr != nil) {
				t.Fatalf("resolver err = %v, validator err = %v", resolverErr, writeErr)
			}
		})
	}
}

// TestDeclarationsCompatible pins the rule the validator and the collision merge
// share: type and format must agree, a field only one side declares is not a
// conflict, and anything that is not a JSON object is accepted (the read path must
// not fail for a shape another writer stored).
func TestDeclarationsCompatible(t *testing.T) {
	cases := []struct {
		name string
		a, b string
		want bool
	}{
		{"same type", `{"type":"string"}`, `{"type":"string"}`, true},
		{"different type", `{"type":"string"}`, `{"type":"integer"}`, false},
		{"same format", `{"type":"string","format":"date"}`, `{"type":"string","format":"date"}`, true},
		{"different format", `{"type":"string","format":"date"}`, `{"type":"string","format":"date-time"}`, false},
		{"one declares format", `{"type":"string"}`, `{"type":"string","format":"date"}`, true},
		{"one declares type", `{"format":"date"}`, `{"type":"string","format":"date"}`, true},
		{"extra keywords only", `{"type":"string","description":"x"}`, `{"type":"string"}`, true},
		{"not an object", `"string"`, `{"type":"string"}`, true},
		{"empty", ``, `{"type":"string"}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := DeclarationsCompatible(json.RawMessage(tc.a), json.RawMessage(tc.b)); got != tc.want {
				t.Fatalf("DeclarationsCompatible(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}
