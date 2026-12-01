package schemaregistry

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// TestResolveAncestorFoldsACaseVariantOfTheReservedRoot is the #1268 fix for the
// first shape, without a database: a name that only folds to the reserved root
// resolves to its spelling and returns before the catalogue lookup, so the root's
// catalogue entry is never projected as a row — the insert that used to write
// `Thing` parented to itself and refuse the tree on the next assertion.
func TestResolveAncestorFoldsACaseVariantOfTheReservedRoot(t *testing.T) {
	r := &TreeReconciler{
		byFolded: map[string]catalogType{
			"thing": {spelling: catalog.RootTypeName, definition: []byte(`{"type":"object"}`)},
		},
	}
	live := map[string]string{}
	result := &TreeReconcileResult{}

	got, err := r.resolveAncestor(context.Background(), bun.Tx{}, "11111111-1111-4111-8111-111111111111", "THING", live, 0, result)
	require.NoError(t, err)
	require.Equal(t, catalog.RootTypeName, got)
	require.Empty(t, live, "the root stays implicit: nothing is projected")
	require.Empty(t, result.Projected, "the root is never reported as a projection")
}

// TestResolveAncestorPrefersALiveSpellingOverFoldingTheRoot pins the other half:
// a name the project holds a row for resolves to that row's spelling, so folding
// the root never steals a live spelling it did not have to.
func TestResolveAncestorPrefersALiveSpellingOverFoldingTheRoot(t *testing.T) {
	r := &TreeReconciler{}
	live := map[string]string{"thing": "THING"}

	got, err := r.resolveAncestor(context.Background(), bun.Tx{}, "11111111-1111-4111-8111-111111111111", "thing", live, 0, &TreeReconcileResult{})
	require.NoError(t, err)
	require.Equal(t, "THING", got)
}

// TestCheckTreeTreatsAWhitespaceOnlyParentAsUnset documents the state #1268's
// second shape starts from: parent() trims, so `'   '` reads as "no parent" and a
// second unparented row is reported as a second root. That is why the pass must
// rewrite the stored value rather than only report it.
func TestCheckTreeTreatsAWhitespaceOnlyParentAsUnset(t *testing.T) {
	whitespace := "   "
	rows := []treeRow{
		{ID: "1", TypeName: "Child", Folded: "child", ParentType: &whitespace},
		{ID: "2", TypeName: "Other", Folded: "other"},
	}

	violations := checkTree(rows)
	require.NotEmpty(t, violations)
	for _, violation := range violations {
		require.Equal(t, TreeViolationSecondRoot, violation.Kind)
	}

	// A whitespace parent on the reserved root is invisible to parent() and so is
	// not reported as a root that declares one; the pass still clears it.
	rootRows := []treeRow{{ID: "3", TypeName: catalog.RootTypeName, Folded: "thing", ParentType: &whitespace}}
	require.Empty(t, checkTree(rootRows))
}

// TestCaseMatchReportsALoneSpellingDifference is the reporting half of issue
// #1664 without a database: a row spelled `person` where the catalogue spells
// `Person` is reported as a case match, not renamed and not a violation. The
// migration cannot raise this notice (SQL cannot read the embedded catalogue),
// so the reconciliation is the reporter the archived scenario should name.
func TestCaseMatchReportsALoneSpellingDifference(t *testing.T) {
	r := &TreeReconciler{
		byFolded: map[string]catalogType{
			"person": {spelling: "Person"},
			"thing":  {spelling: catalog.RootTypeName},
			"movie":  {spelling: "Movie"},
		},
	}

	match, ok := r.caseMatch(treeRow{TypeName: "person", Folded: "person"})
	require.True(t, ok, "a lone case-matching spelling must be reported")
	require.Contains(t, match, "person:")
	require.Contains(t, match, `catalogue "Person"`)
	require.Contains(t, match, "left unchanged")

	// The exact catalogue spelling is not a finding.
	_, ok = r.caseMatch(treeRow{TypeName: "Movie", Folded: "movie"})
	require.False(t, ok)

	// A project-only type is not compared with the catalogue at all.
	_, ok = r.caseMatch(treeRow{TypeName: "Loner", Folded: "loner"})
	require.False(t, ok)

	// A case variant of the reserved root is a project type, so it is reported
	// like any other below-catalogue spelling difference.
	match, ok = r.caseMatch(treeRow{TypeName: "thing", Folded: "thing"})
	require.True(t, ok)
	require.Contains(t, match, `catalogue "Thing"`)
}
