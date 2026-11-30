package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestProjectProjectsTheAncestorClosure is the type-catalog spec's scenario: a
// project that installs Movie gets Movie, CreativeWork and Thing, and the added
// ancestors are reported as projected rather than as requested types.
func TestProjectProjectsTheAncestorClosure(t *testing.T) {
	cat := loadCat(t)
	proj := Project(cat, []string{"Movie"})

	require.True(t, hasType(proj.Types, "Movie"))
	require.True(t, hasType(proj.Types, "CreativeWork"))
	require.True(t, hasType(proj.Types, "Thing"))
	require.Equal(t, []string{"Thing", "CreativeWork"}, proj.Projected)
	require.Empty(t, proj.Unknown)
	require.Empty(t, proj.Problems)

	// Projected is in catalogue declaration order — deterministic and the
	// ancestor subsequence of Types, but not topologically sorted — and does not
	// depend on the order the caller named its types in. Equipment is the proof
	// it is not "root first": its own parent Product is declared after it in the
	// catalogue, so the ancestor precedes its parent.
	forward := Project(cat, []string{"Movie", "Person"})
	backward := Project(cat, []string{"Person", "Movie"})
	require.Equal(t, []string{"Thing", "CreativeWork"}, forward.Projected)
	require.Equal(t, []string{"Thing", "CreativeWork"}, backward.Projected)
	require.Equal(t, []string{"Product", "Thing", "Device"}, Project(cat, []string{"Equipment"}).Projected,
		"declaration order, not root-first: Equipment's chain is Product, Thing, Device")

	// The closure does not widen the relationship gate: endpoints are still the
	// requested set, so Movie's edge to an unrequested Person stays deferred.
	require.Empty(t, proj.Relationships)
	require.True(t, hasPair(proj.Deferred, "directed_by", "Movie", "Person"))
}

// TestProjectDoesNotDuplicateARequestedAncestor pins the "already-held ancestor
// is not duplicated" scenario at the projection layer: a chain the caller
// already names is not projected again, so only the genuinely missing ancestors
// are added. Project cannot see what the project holds — the install computes
// the union it passes in — so the request is the thing this test varies.
func TestProjectDoesNotDuplicateARequestedAncestor(t *testing.T) {
	cat := loadCat(t)
	proj := Project(cat, []string{"Movie", "CreativeWork"})

	require.True(t, hasType(proj.Types, "Movie"))
	require.True(t, hasType(proj.Types, "CreativeWork"))
	require.Equal(t, []string{"Thing"}, proj.Projected, "only the missing ancestor is projected")

	count := 0
	for _, tp := range proj.Types {
		if tp.Name == "CreativeWork" {
			count++
		}
	}
	require.Equal(t, 1, count, "a requested ancestor appears in Types exactly once")
	require.Empty(t, proj.Unknown)
}

// TestProjectClosureLeavesUnknownAlone pins that an unknown requested name keeps
// its Unknown entry (deduped, in request order) and contributes no ancestor walk.
func TestProjectClosureLeavesUnknownAlone(t *testing.T) {
	cat := loadCat(t)
	proj := Project(cat, []string{"NotAType", "Movie", "NotAType"})

	require.Equal(t, []string{"NotAType"}, proj.Unknown)
	require.Equal(t, []string{"Thing", "CreativeWork"}, proj.Projected)
	require.False(t, hasType(proj.Types, "NotAType"))
	for _, tp := range proj.Types {
		require.NotEqual(t, "NotAType", tp.Name)
	}
}

// TestProjectingAnAncestorDoesNotActivateItsEdge pins the second spec scenario:
// a projected ancestor is an endpoint, not a requested activation, so an edge
// that needs it stays deferred until the caller requests that type too.
func TestProjectingAnAncestorDoesNotActivateItsEdge(t *testing.T) {
	cat := &Catalog{
		Types: []Type{
			{Name: "Thing"},
			{Name: "CreativeWork", Parent: "Thing"},
			{Name: "Movie", Parent: "CreativeWork"},
			{Name: "Person", Parent: "Thing"},
		},
		Relationships: []Relationship{
			{Name: "creator", SourceType: "CreativeWork", TargetType: "Person"},
			{Name: "directed_by", SourceType: "Movie", TargetType: "Person"},
		},
	}

	proj := Project(cat, []string{"Movie"})
	require.True(t, hasType(proj.Types, "CreativeWork"), "the ancestor is projected")
	require.Empty(t, proj.Relationships, "a projected ancestor activates no edge")
	require.True(t, hasPair(proj.Deferred, "creator", "CreativeWork", "Person"))
	require.True(t, hasPair(proj.Deferred, "directed_by", "Movie", "Person"))

	// A mixed selection is the case that distinguishes "requested" from
	// "present": Person is requested, CreativeWork is only projected. The gate
	// must still read the requested set, so creator(CreativeWork->Person) stays
	// deferred even though both endpoints are now present. Mutating the gate to
	// test membership of the closure instead makes this assertion fail.
	mixed := Project(cat, []string{"Movie", "Person"})
	require.True(t, hasType(mixed.Types, "CreativeWork"), "CreativeWork is projected, not requested")
	require.True(t, hasType(mixed.Types, "Person"), "Person is requested")
	require.False(t, hasPair(mixed.Relationships, "creator", "CreativeWork", "Person"),
		"a projected endpoint must not activate its edge")
	require.True(t, hasPair(mixed.Deferred, "creator", "CreativeWork", "Person"))
	require.True(t, hasPair(mixed.Relationships, "directed_by", "Movie", "Person"),
		"the edge between two requested types is active")

	// Requesting the ancestor explicitly is what activates its edge.
	requested := Project(cat, []string{"Movie", "CreativeWork", "Person", "Thing"})
	require.True(t, hasPair(requested.Relationships, "creator", "CreativeWork", "Person"))
	require.True(t, hasPair(requested.Relationships, "directed_by", "Movie", "Person"))
	require.Empty(t, requested.Projected, "every ancestor was requested")
}

// TestProjectClosureCycleGuard pins that a hand-built cyclic catalog cannot hang
// the closure. load() refuses a cyclic dataset, but Catalog's fields are exported,
// so Project must not assume its input came from load (the same reason Detail
// keeps its bound).
func TestProjectClosureCycleGuard(t *testing.T) {
	cat := &Catalog{Types: []Type{
		{Name: "A", Parent: "B"},
		{Name: "B", Parent: "A"},
	}}

	proj := Project(cat, []string{"A"})
	require.True(t, hasType(proj.Types, "A"))
	require.True(t, hasType(proj.Types, "B"))
	require.Equal(t, []string{"B"}, proj.Projected)
	require.Empty(t, proj.Unknown)
	require.Empty(t, proj.Problems)
}

// TestProjectClosureStopsAtTheCatalogEdge pins that a parent the catalog does not
// define ends the walk without inventing a type and without becoming an Unknown
// name or a Problem: those report the request and the catalog's own defects, and
// this is neither.
func TestProjectClosureStopsAtTheCatalogEdge(t *testing.T) {
	cat := &Catalog{Types: []Type{
		{Name: "A", Parent: "Ghost"},
		{Name: "B", Parent: "A"},
	}}

	proj := Project(cat, []string{"B"})
	require.True(t, hasType(proj.Types, "A"))
	require.False(t, hasType(proj.Types, "Ghost"))
	require.Equal(t, []string{"A"}, proj.Projected)
	require.Empty(t, proj.Unknown)
	require.Empty(t, proj.Problems)
}

// TestProjectRootOnlyRequestProjectsNothing pins the boundary case: requesting the
// root itself adds no ancestor, so an install of Thing alone declares no chain.
func TestProjectRootOnlyRequestProjectsNothing(t *testing.T) {
	cat := loadCat(t)
	proj := Project(cat, []string{"Thing"})
	require.True(t, hasType(proj.Types, "Thing"))
	require.Empty(t, proj.Projected)
	require.Empty(t, proj.Unknown)
}
