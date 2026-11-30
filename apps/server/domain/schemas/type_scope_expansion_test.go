package schemas

import (
	"reflect"
	"strings"
	"testing"
)

// expansionFixture is the resolved tree the expansion rules are pinned against:
//
//	Thing
//	├── CreativeWork
//	│   ├── Movie
//	│   └── Novel
//	├── Person
//	└── Organization
func expansionFixture() TypeTreeState {
	nodes := []TypeNode{
		{Name: "Thing"},
		{Name: "CreativeWork", Parent: "Thing"},
		{Name: "Movie", Parent: "CreativeWork"},
		{Name: "Novel", Parent: "CreativeWork"},
		{Name: "Person", Parent: "Thing"},
		{Name: "Organization", Parent: "Thing"},
	}
	live := make(map[string]string, len(nodes))
	for _, n := range nodes {
		live[strings.ToLower(n.Name)] = n.Name
	}
	return TypeTreeState{Nodes: nodes, Live: live}
}

// TestExpandTypeNames pins the expansion rules at the pure seam: down-only,
// sibling-safe, ancestors not implied, unknown names verbatim, live spelling
// used, and the result a flat sorted exact-name set.
func TestExpandTypeNames(t *testing.T) {
	state := expansionFixture()

	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "a parent allows its children", in: []string{"CreativeWork"}, want: []string{"CreativeWork", "Movie", "Novel"}},
		{name: "a sibling stays excluded", in: []string{"Person"}, want: []string{"Person"}},
		{name: "ancestors are not implied", in: []string{"Movie"}, want: []string{"Movie"}},
		{name: "an unknown name is kept verbatim", in: []string{"Widget"}, want: []string{"Widget"}},
		{name: "the live spelling wins over casing", in: []string{"creativework"}, want: []string{"CreativeWork", "Movie", "Novel"}},
		{name: "blanks and duplicates collapse", in: []string{"Movie", " ", "movie", "Novel"}, want: []string{"Movie", "Novel"}},
		{name: "multiple names union their subtrees", in: []string{"Person", "CreativeWork"}, want: []string{"CreativeWork", "Movie", "Novel", "Person"}},
		{name: "empty allowlist stays empty", in: nil, want: nil},
		// The reserved root expands to every non-root type, which is exactly why
		// it is refused as an allowlist entry instead of stored.
		{name: "the root expands to everything", in: []string{"Thing"}, want: []string{"CreativeWork", "Movie", "Novel", "Organization", "Person", "Thing"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := expandTypeNames(state, tc.in)
			if err != nil {
				t.Fatalf("expandTypeNames(%v): %v", tc.in, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("expandTypeNames(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// TestExpandTypeNamesCaseVariantOfRootIsNotTheRoot pins the case rule: a name
// that differs from the reserved root only by letter case is never resolved to
// the root. It resolves to a live project type whose exact spelling the caller
// wrote (and that type's descendants), or it is kept verbatim as an unknown
// name. Folding it onto a live "Thing" row would silently make the allowlist
// mean "every type" — the widening the root refusal exists to prevent.
func TestExpandTypeNamesCaseVariantOfRootIsNotTheRoot(t *testing.T) {
	// The project holds a type adopted by the root, spelled "thing" (task 2.10).
	liveLower := TypeTreeState{
		Nodes: []TypeNode{
			{Name: "thing"},
			{Name: "thingChild", Parent: "thing"},
			{Name: "Other"},
		},
		Live: map[string]string{"thing": "thing", "thingchild": "thingChild", "other": "Other"},
	}
	got, err := expandTypeNames(liveLower, []string{"thing"})
	if err != nil {
		t.Fatalf("expandTypeNames: %v", err)
	}
	if want := []string{"thing", "thingChild"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("a live project type spelled %q must expand to %v, got %v", "thing", want, got)
	}

	// The project holds the materialized root "Thing" and no "thing" row. The
	// value must stay verbatim (unknown), never become the root's tree.
	rootOnly := TypeTreeState{
		Nodes: []TypeNode{
			{Name: "Thing"},
			{Name: "CreativeWork", Parent: "Thing"},
			{Name: "Movie", Parent: "CreativeWork"},
		},
		Live: map[string]string{"thing": "Thing", "creativework": "CreativeWork", "movie": "Movie"},
	}
	for _, name := range []string{"thing", "THING"} {
		got, err := expandTypeNames(rootOnly, []string{name})
		if err != nil {
			t.Fatalf("expandTypeNames(%q): %v", name, err)
		}
		if want := []string{name}; !reflect.DeepEqual(got, want) {
			t.Fatalf("case variant %q under a materialized root = %v, want %v (verbatim, denied)", name, got, want)
		}
	}
}

// TestExpandTypeNamesRefusesBrokenTree pins the error half: a tree the resolver
// refuses is reported, because the caller must degrade to the declared names
// rather than silently answer from a tree it could not resolve.
func TestExpandTypeNamesRefusesBrokenTree(t *testing.T) {
	cyclic := TypeTreeState{
		Nodes: []TypeNode{
			{Name: "A", Parent: "B"},
			{Name: "B", Parent: "A"},
		},
		Live: map[string]string{"a": "A", "b": "B"},
	}
	if _, err := expandTypeNames(cyclic, []string{"A"}); err == nil {
		t.Fatal("a cyclic type tree must be refused, not expanded")
	}

	// An empty allowlist needs no tree, so it must not fail on a broken one either.
	if got, err := expandTypeNames(cyclic, nil); err != nil || got != nil {
		t.Fatalf("empty allowlist on a broken tree = %v, %v; want nil, nil", got, err)
	}
}
