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
			"name": rawJSON(`{"type":"string"}`),
		}},
		{Name: "CreativeWork", Parent: RootTypeName, Properties: map[string]json.RawMessage{
			"name":        rawJSON(`{"type":"string"}`),
			"author":      rawJSON(`{"type":"string"}`),
			"dateCreated": rawJSON(`{"type":"string","format":"date-time"}`),
		}},
		{Name: "Movie", Parent: "CreativeWork"},
	}
}

// rawJSON builds a fixture declaration. Every one in this file is a literal, so a
// malformed one shows up as a failed comparison rather than as a helper panic.
func rawJSON(s string) json.RawMessage {
	return json.RawMessage(s)
}

// legalChain returns a chain of n types below the reserved root, all installed:
// Level00 is a child of the root and each later level is a child of the previous
// one. spell rewrites a declared parent, which is how the case-variant fixtures
// are built.
func legalChain(n int, spell func(string) string) []TypeNode {
	if spell == nil {
		spell = func(s string) string { return s }
	}
	out := []TypeNode{{Name: RootTypeName}}
	for i := 0; i < n; i++ {
		parent := RootTypeName
		if i > 0 {
			parent = fmt.Sprintf("Level%02d", i-1)
		}
		out = append(out, TypeNode{Name: fmt.Sprintf("Level%02d", i), Parent: spell(parent)})
	}
	return out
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
			// The shape a client produces by echoing a case variant back: the write
			// names the type it updates, and the parent folds to the same row.
			name:     "self parent in another case",
			existing: installed,
			writes:   []TypeNode{{Name: "Note", Parent: "note"}},
			want:     []string{`"Note"`, "cycle"},
		},
		{
			name:     "two-type cycle",
			existing: []TypeNode{{Name: RootTypeName}, {Name: "A", Parent: "B"}, {Name: "B", Parent: RootTypeName}},
			writes:   []TypeNode{{Name: "B", Parent: "A"}},
			want:     []string{`"B"`, "cycle"},
		},
		{
			// A cycle the write creates entirely out of case-variant spellings: it
			// only reads as a cycle once each edge is resolved to the live spelling.
			name:     "two-type cycle written in other cases",
			existing: []TypeNode{{Name: RootTypeName}},
			writes:   []TypeNode{{Name: "Alpha", Parent: "BETA"}, {Name: "Beta", Parent: "alpha"}},
			want:     []string{"cycle"},
		},
		{
			// A stored cycle the write does not touch, on the type it updates: the
			// update cannot be proven safe without walking it.
			name: "stored cycle in other cases, update with no parent",
			existing: []TypeNode{
				{Name: RootTypeName},
				{Name: "Alpha", Parent: "beta"},
				{Name: "Beta", Parent: "ALPHA"},
			},
			writes: []TypeNode{{Name: "Beta", Properties: map[string]json.RawMessage{
				"note": rawJSON(`{"type":"string"}`),
			}}},
			want: []string{"cycle"},
		},
		{
			name:     "depth past the limit",
			existing: legalChain(MaxTypeTreeDepth, nil),
			writes:   []TypeNode{{Name: "TooDeep", Parent: fmt.Sprintf("Level%02d", MaxTypeTreeDepth-1)}},
			want:     []string{`"TooDeep"`, "deeper than", fmt.Sprint(MaxTypeTreeDepth)},
		},
		{
			// The same chain, every edge spelled in another case: if the walk did not
			// resolve edges to the live spelling it would see no chain at all and
			// accept this.
			name:     "depth past the limit through case-variant edges",
			existing: legalChain(MaxTypeTreeDepth, strings.ToUpper),
			writes:   []TypeNode{{Name: "TooDeep", Parent: strings.ToUpper(fmt.Sprintf("Level%02d", MaxTypeTreeDepth-1))}},
			want:     []string{`"TooDeep"`, "deeper than", fmt.Sprint(MaxTypeTreeDepth)},
		},
		{
			name:     "incompatible property override",
			existing: installed,
			writes: []TypeNode{{
				Name:   "Movie",
				Parent: "CreativeWork",
				Properties: map[string]json.RawMessage{
					"name": rawJSON(`{"type":"integer"}`),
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
					"dateCreated": rawJSON(`{"type":"string","format":"date"}`),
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
			_, err := ValidateTypeTree(tc.existing, catalogueTree(), tc.writes)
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
			name:   "a child of the catalogue root in another case",
			writes: []TypeNode{{Name: "Clip", Parent: strings.ToLower(RootTypeName)}},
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
					"name": rawJSON(`{"type":"string","description":"the title"}`),
				},
			}},
		},
		{
			name: "a property the ancestor does not declare",
			writes: []TypeNode{{
				Name:       "Movie",
				Parent:     "CreativeWork",
				Properties: map[string]json.RawMessage{"runtime": rawJSON(`{"type":"integer"}`)},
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
			name: "two writes that agree once their parents are canonicalised",
			writes: []TypeNode{
				{Name: "Report", Parent: "Note"},
				{Name: "report", Parent: "note"},
			},
		},
		{
			name:   "nothing to write",
			writes: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateTypeTree(installed, catalogueTree(), tc.writes); err != nil {
				t.Fatalf("ValidateTypeTree refused a valid write: %v", err)
			}
		})
	}
}

// TestValidateTypeTreeReturnsCanonicalSpellings pins the half of the contract a
// caller persists: the parent the validator returns is the spelling the registry
// holds, so the stored edge is the one the resolver walks. Persisting the declared
// spelling instead stores an edge the resolver treats as an unknown ancestor.
func TestValidateTypeTreeReturnsCanonicalSpellings(t *testing.T) {
	installed := []TypeNode{{Name: RootTypeName}, {Name: "person", Parent: RootTypeName}}

	cases := []struct {
		name       string
		write      TypeNode
		wantParent string
	}{
		{
			name:       "a catalogue parent in another case becomes the catalogue spelling",
			write:      TypeNode{Name: "Clip", Parent: "creativework"},
			wantParent: "CreativeWork",
		},
		{
			name:       "a live parent in another case becomes the live spelling",
			write:      TypeNode{Name: "Report", Parent: "PERSON"},
			wantParent: "person",
		},
		{
			name:       "a case variant of the reserved root becomes the root",
			write:      TypeNode{Name: "Clip", Parent: "thing"},
			wantParent: RootTypeName,
		},
		{
			name:       "an update with no parent returns the stored one",
			write:      TypeNode{Name: "person", Parent: ""},
			wantParent: RootTypeName,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateTypeTree(installed, catalogueTree(), []TypeNode{tc.write})
			if err != nil {
				t.Fatalf("ValidateTypeTree refused a valid write: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("got %d writes back, want 1", len(got))
			}
			if got[0].Parent != tc.wantParent {
				t.Fatalf("parent = %q, want %q", got[0].Parent, tc.wantParent)
			}
		})
	}
}

// TestValidateTypeTreeCollapsesAnAgreeingDuplicate pins that a redundant write is
// collapsed in place rather than stored twice, and that the surviving definition is
// the last one (D10's precedence), while a contradictory parent is refused (the
// refusal table covers the second half).
func TestValidateTypeTreeCollapsesAnAgreeingDuplicate(t *testing.T) {
	got, err := ValidateTypeTree(
		[]TypeNode{{Name: RootTypeName}},
		catalogueTree(),
		[]TypeNode{{Name: "Report", Parent: "Note"}, {Name: "report", Parent: "note"}, {Name: "Note", Parent: RootTypeName}},
	)
	if err != nil {
		t.Fatalf("ValidateTypeTree refused agreeing writes: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d writes back, want 2 (the duplicate collapsed): %+v", len(got), got)
	}
	if got[0].Name != "report" {
		t.Fatalf("the surviving write is named %q, want the last spelling %q", got[0].Name, "report")
	}
	if got[0].Parent != "Note" {
		t.Fatalf("the surviving write has parent %q, want %q", got[0].Parent, "Note")
	}
}

// TestValidateTypeTreeKeepsTheLastDefinitionForOneName pins D10's precedence: one
// name written twice with the same parent keeps the last definition, as the
// compiled view and the install path do, so a write set passed through here cannot
// disagree with the definition an install of the same set would keep.
func TestValidateTypeTreeKeepsTheLastDefinitionForOneName(t *testing.T) {
	got, err := ValidateTypeTree([]TypeNode{{Name: RootTypeName}}, catalogueTree(), []TypeNode{
		{Name: "Report", Parent: "CreativeWork", Properties: map[string]json.RawMessage{
			"title": rawJSON(`{"type":"string"}`),
		}},
		{Name: "report", Parent: "creativework", Properties: map[string]json.RawMessage{
			"title": rawJSON(`{"type":"string","description":"the last definition"}`),
		}},
	})
	if err != nil {
		t.Fatalf("ValidateTypeTree refused two writes for one name with the same parent: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d writes back, want 1: %+v", len(got), got)
	}
	if !strings.Contains(string(got[0].Properties["title"]), "the last definition") {
		t.Fatalf("kept %s, want the last write's definition", got[0].Properties["title"])
	}
}

// TestValidateTypeTreeAllowsAnUpdateUnderADanglingParent pins that an edge the
// reconciliation has yet to repair does not make its row un-updatable: the read path
// treats an unknown parent as a terminal ancestor, so there is nothing to inherit
// and nothing to refuse, and the returned write leaves the stored edge alone.
func TestValidateTypeTreeAllowsAnUpdateUnderADanglingParent(t *testing.T) {
	installed := []TypeNode{{Name: RootTypeName}, {Name: "Clip", Parent: "Ghost"}}

	got, err := ValidateTypeTree(installed, catalogueTree(), []TypeNode{{
		Name:       "Clip",
		Properties: map[string]json.RawMessage{"runtime": rawJSON(`{"type":"integer"}`)},
	}})
	if err != nil {
		t.Fatalf("an update under a dangling parent was refused: %v", err)
	}
	if len(got) != 1 || got[0].Parent != "Ghost" {
		t.Fatalf("got %+v, want one write keeping the stored dangling parent %q", got, "Ghost")
	}
}

// TestValidateTypeTreeChecksAStoredParentAnUpdateDoesNotRestate is the check-6
// half of D7 that an update must not escape: a write that omits the parent inherits
// the stored edge, and the inherited declarations apply to it exactly as they would
// if the parent had been restated.
func TestValidateTypeTreeChecksAStoredParentAnUpdateDoesNotRestate(t *testing.T) {
	installed := []TypeNode{
		{Name: RootTypeName},
		{Name: "CreativeWork", Parent: RootTypeName, Properties: map[string]json.RawMessage{
			"license": rawJSON(`{"type":"string"}`),
		}},
		{Name: "Movie", Parent: "CreativeWork"},
	}

	_, err := ValidateTypeTree(installed, catalogueTree(), []TypeNode{{
		Name: "Movie",
		Properties: map[string]json.RawMessage{
			"license": rawJSON(`{"type":"integer"}`),
		},
	}})
	if err == nil {
		t.Fatal("an incompatible override of an inherited property was accepted because the update omitted the parent")
	}
	if !strings.Contains(err.Error(), "license") {
		t.Fatalf("error %q does not name the property", err.Error())
	}
}

// TestValidateTypeTreeIgnoresABreakElsewhere is the scoping rule: a project that
// already holds a cycle in one component must still be writable in another, or one
// bad row (a direct UPDATE can always create one) would freeze every type.
func TestValidateTypeTreeIgnoresABreakElsewhere(t *testing.T) {
	installed := []TypeNode{
		{Name: RootTypeName},
		{Name: "Note", Parent: RootTypeName},
		{Name: "Alpha", Parent: "Beta"},
		{Name: "Beta", Parent: "Alpha"},
	}

	if _, err := ValidateTypeTree(installed, catalogueTree(), []TypeNode{{Name: "Report", Parent: "Note"}}); err != nil {
		t.Fatalf("a write outside the broken component was refused: %v", err)
	}
}

// TestValidateTypeTreeAcceptsARepair pins that the write which breaks a cycle is
// the way out: the row at fault can be re-parented even though every other write to
// it is refused while the break stands.
func TestValidateTypeTreeAcceptsARepair(t *testing.T) {
	installed := []TypeNode{
		{Name: RootTypeName},
		{Name: "Note", Parent: RootTypeName},
		{Name: "Alpha", Parent: "Beta"},
		{Name: "Beta", Parent: "Alpha"},
	}

	if _, err := ValidateTypeTree(installed, catalogueTree(), []TypeNode{{Name: "Alpha", Parent: "Note"}}); err != nil {
		t.Fatalf("the repairing write was refused: %v", err)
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
			"name": rawJSON(`{"type":"string"}`),
		}},
		{Name: "CreativeWork", Parent: RootTypeName, Properties: map[string]json.RawMessage{
			"author_name": rawJSON(`{"type":"string"}`),
		}},
		{Name: "Article", Parent: "CreativeWork", Properties: map[string]json.RawMessage{
			"author_name": rawJSON(`{"type":"string"}`),
		}},
		{Name: "ScholarlyArticle", Parent: "Article"},
	}

	// Two hops above the written type's parent, and on the parent itself.
	for _, parent := range []string{"CreativeWork", "ScholarlyArticle"} {
		t.Run(parent, func(t *testing.T) {
			_, err := ValidateTypeTree(nil, catalogue, []TypeNode{{
				Name:   "Paper",
				Parent: parent,
				Properties: map[string]json.RawMessage{
					"author_name": rawJSON(`{"type":"integer"}`),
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
	if _, err := ValidateTypeTree(nil, catalogue, []TypeNode{{
		Name:   "Paper",
		Parent: "ScholarlyArticle",
		Properties: map[string]json.RawMessage{
			"author_name": rawJSON(`{"type":"string","description":"the byline"}`),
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
	existing := legalChain(MaxTypeTreeDepth-1, nil)
	existing = append(existing,
		TypeNode{Name: "S1", Parent: RootTypeName},
		TypeNode{Name: "S2", Parent: "S1"},
		TypeNode{Name: "S3", Parent: "S2"},
	)

	_, err := ValidateTypeTree(existing, catalogueTree(), []TypeNode{
		{Name: "S1", Parent: fmt.Sprintf("Level%02d", MaxTypeTreeDepth-2)},
	})
	if err == nil {
		t.Fatal("a re-parent that overflows its own descendants was accepted")
	}
	if !strings.Contains(err.Error(), "deeper than") {
		t.Fatalf("error %q does not report the depth overflow", err.Error())
	}
}

// TestValidateTypeTreeDepthBoundaryAgreesWithTheResolver pins the boundary the
// validator inherits: a chain of every length around MaxTypeTreeDepth must get the
// same verdict from the validator as from the resolver, because they are the same
// walk. An off-by-one here would accept a write the read path refuses.
func TestValidateTypeTreeDepthBoundaryAgreesWithTheResolver(t *testing.T) {
	for length := MaxTypeTreeDepth - 2; length <= MaxTypeTreeDepth+1; length++ {
		t.Run(fmt.Sprint(length), func(t *testing.T) {
			existing := legalChain(length, nil)
			existing = append(existing, TypeNode{Name: "Leaf", Parent: fmt.Sprintf("Level%02d", length-1)})

			_, resolverErr := NewTypeTreeResolver(existing)

			// A write that touches nothing structural must be refused exactly when
			// the resolver cannot build the same set.
			_, writeErr := ValidateTypeTree(existing, catalogueTree(), []TypeNode{
				{Name: "Leaf", Properties: map[string]json.RawMessage{"extra": rawJSON(`{"type":"string"}`)}},
			})

			if (resolverErr != nil) != (writeErr != nil) {
				t.Fatalf("resolver err = %v, validator err = %v", resolverErr, writeErr)
			}
		})
	}
}

// TestResolveTypeNamePinsTheOrder pins the name rule the validator, the resolver
// and the reconciliation share: live spelling first, then the reserved root by
// exact spelling and by fold, then the catalogue.
func TestResolveTypeNamePinsTheOrder(t *testing.T) {
	live := map[string]string{
		"person": "person",
		"thing":  "thing", // a project row whose name folds to the root's
	}
	catalogue := map[string]string{
		"thing":        RootTypeName,
		"creativework": "CreativeWork",
	}

	cases := []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{name: "the root by its exact spelling", in: RootTypeName, want: RootTypeName, wantOK: true},
		{name: "a live row wins over the catalogue", in: "Person", want: "person", wantOK: true},
		{name: "a catalogue spelling", in: "creativework", want: "CreativeWork", wantOK: true},
		{name: "unknown", in: "Nowhere", wantOK: false},
		{name: "empty", in: "  ", wantOK: false},
		{name: "a live row spelled like the root folds to the root's key", in: "thing", want: "thing", wantOK: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ResolveTypeName(tc.in, live, catalogue)
			if ok != tc.wantOK {
				t.Fatalf("ResolveTypeName(%q) ok = %v, want %v", tc.in, ok, tc.wantOK)
			}
			if ok && got != tc.want {
				t.Fatalf("ResolveTypeName(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	// With no live row for the folded key, a case variant of the root is the root.
	if got, ok := ResolveTypeName("THING", map[string]string{}, catalogue); !ok || got != RootTypeName {
		t.Fatalf("ResolveTypeName(%q) = %q, %v; want the reserved root", "THING", got, ok)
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

// TestValidateTypeTreePreservedDefinitionIsNotRevalidated pins the pack install's
// skip contract (#1325): a preserved write's stored definition is not re-validated
// — a pre-existing conflict must not refuse an install that writes no row — but
// its declared edge still has to resolve and the tree still has to stay acyclic.
func TestValidateTypeTreePreservedDefinitionIsNotRevalidated(t *testing.T) {
	installed := []TypeNode{
		{Name: RootTypeName},
		{Name: "Note", Parent: RootTypeName},
	}
	// A definition that redeclares CreativeWork's inherited "author" as an integer.
	conflicting := map[string]json.RawMessage{
		"author": rawJSON(`{"type":"integer"}`),
	}

	t.Run("a preserved definition is accepted", func(t *testing.T) {
		writes := []TypeNode{{Name: "Movie", Parent: "CreativeWork", Properties: conflicting}}
		if _, err := ValidateTypeTree(installed, catalogueTree(), writes); err == nil {
			t.Fatal("ValidateTypeTree accepted a conflicting write; the fixture no longer exercises the rule")
		}
		if _, err := validateTypeTree(installed, catalogueTree(), writes, map[string]bool{"movie": true}); err != nil {
			t.Fatalf("validateTypeTree refused a preserved definition nothing writes: %v", err)
		}
	})

	t.Run("a preserved write still needs a resolvable parent", func(t *testing.T) {
		writes := []TypeNode{{Name: "Movie", Parent: "Nowhere", Properties: conflicting}}
		_, err := validateTypeTree(installed, catalogueTree(), writes, map[string]bool{"movie": true})
		if err == nil {
			t.Fatal("validateTypeTree accepted a preserved write whose parent resolves nowhere")
		}
		for _, want := range []string{`"Movie"`, `"Nowhere"`} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not name %s", err, want)
			}
		}
	})

	t.Run("a preserved write still keeps the tree acyclic", func(t *testing.T) {
		existing := []TypeNode{
			{Name: RootTypeName},
			{Name: "A", Parent: "B"},
			{Name: "B", Parent: RootTypeName},
		}
		writes := []TypeNode{{Name: "B", Parent: "A"}}
		_, err := validateTypeTree(existing, catalogueTree(), writes, map[string]bool{"b": true})
		if err == nil {
			t.Fatal("validateTypeTree accepted a preserved write that makes the tree cyclic")
		}
		if !strings.Contains(err.Error(), "cycle") {
			t.Errorf("error %q does not report the cycle", err)
		}
	})
}
