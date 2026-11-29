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

	// Projected is the ancestor subsequence of Types: both lists are emitted in
	// the catalog's own order, so the order does not depend on the request order.
	var inTypesOrder []string
	for _, tp := range cat.Types {
		for _, name := range proj.Projected {
			if tp.Name == name {
				inTypesOrder = append(inTypesOrder, tp.Name)
			}
		}
	}
	require.Equal(t, inTypesOrder, proj.Projected)

	// The closure does not widen the relationship gate: endpoints are still the
	// requested set, so Movie's edge to an unrequested Person stays deferred.
	require.Empty(t, proj.Relationships)
	require.True(t, hasPair(proj.Deferred, "directed_by", "Movie", "Person"))
}

// TestProjectDoesNotDuplicateAHeldAncestor pins the spec's "already-held ancestor
// is not duplicated" scenario: a chain the caller already names is not projected
// again, so only the genuinely missing ancestors are added.
func TestProjectDoesNotDuplicateAHeldAncestor(t *testing.T) {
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
