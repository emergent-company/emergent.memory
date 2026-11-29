package schemaregistry_test

import (
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
)

// TestTreeReconcilerCutsANamedEdgeToBreakACycle is #1331's operator remedy: the
// startup assertion keeps failing construction for a tree it cannot prove (design
// D8), and the reconciliation leaves an already-set parent untouched, so a cycle
// that predates the write gate has no automatic repair. -cut names the edge, the
// cut is reported, the rest of the pass proves the tree, and startup serves.
func TestTreeReconcilerCutsANamedEdgeToBreakACycle(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Cut Cycle")
	catalogue := shippedCatalogue(t)

	seedRegistryRow(t, ctx, db, projectID, "A", "B", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "B", "A", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Child", "A", `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	// The state predates the pass, so the pass must refuse it: the cut is the
	// only way out, and nothing about the automatic reconciliation removes it.
	_, err = reconciler.ReconcileProject(ctx, projectID)
	var integrity *schemaregistry.TreeIntegrityError
	require.ErrorAs(t, err, &integrity)
	require.Error(t, schemaregistry.RegisterTreeReconcile(db, catalogue, slog.Default()))

	// The name is matched the way the tree matches a parent: case-insensitively,
	// and the live row's spelling is what is reported.
	cut, err := reconciler.CutParent(ctx, projectID, "a")
	require.NoError(t, err)
	require.True(t, cut.Changed)
	require.Equal(t, projectID, cut.ProjectID)
	require.Equal(t, "A", cut.Type)
	require.Equal(t, "B", cut.FromParent)
	require.Equal(t, "Thing", cut.ToParent)
	require.Empty(t, cut.Remaining, "one cut edge resolves the two-node cycle")

	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "A"))
	require.Equal(t, "A", parentOfType(t, ctx, db, projectID, "B"),
		"only the named edge is cut; the rest of the tree is untouched")
	require.Equal(t, "A", parentOfType(t, ctx, db, projectID, "Child"))

	reconciled, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err, "the pass can now prove the tree the cut left")
	require.False(t, reconciled.Changed(), "a cut tree needs no backfill")

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)

	require.NoError(t, schemaregistry.RegisterTreeReconcile(db, catalogue, slog.Default()),
		"startup must serve once the edge is cut")

	second, err := reconciler.CutParent(ctx, projectID, "A")
	require.NoError(t, err)
	require.False(t, second.Changed, "cutting an edge that already names the root is a no-op")
	require.Equal(t, "Thing", second.FromParent)
	require.Empty(t, second.Remaining)
}

// TestTreeReconcilerReportsACycleThatSurvivesAnUnrelatedCut pins the honesty of
// the repair: an operator can name an edge that is not in the cycle, and the cut
// must report the violation that remains rather than imply the tree is proved.
// The cut itself is committed; the caller's reconcile then still refuses.
func TestTreeReconcilerReportsACycleThatSurvivesAnUnrelatedCut(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Cut Unrelated")
	catalogue := shippedCatalogue(t)

	seedRegistryRow(t, ctx, db, projectID, "C", "D", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "D", "C", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "E", "C", `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	cut, err := reconciler.CutParent(ctx, projectID, "E")
	require.NoError(t, err)
	require.True(t, cut.Changed)
	require.Equal(t, "C", cut.FromParent)

	kinds := make(map[string]int, len(cut.Remaining))
	for _, violation := range cut.Remaining {
		kinds[violation.Kind]++
	}
	require.NotZero(t, kinds[schemaregistry.TreeViolationCycle],
		"cutting an edge outside the cycle must name the cycle it left behind")

	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "E"),
		"the explicit cut is committed even though the tree is still invalid")
	require.Equal(t, "D", parentOfType(t, ctx, db, projectID, "C"))

	_, err = reconciler.ReconcileProject(ctx, projectID)
	var integrity *schemaregistry.TreeIntegrityError
	require.ErrorAs(t, err, &integrity)
	require.Error(t, schemaregistry.RegisterTreeReconcile(db, catalogue, slog.Default()))

	// Cutting an edge that is actually in the cycle then completes the repair.
	_, err = reconciler.CutParent(ctx, projectID, "C")
	require.NoError(t, err)
	_, err = reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.NoError(t, schemaregistry.RegisterTreeReconcile(db, catalogue, slog.Default()))
}

// TestTreeReconcilerRefusesToCutTheRootOrAnEdgeThatIsNotThere keeps the flag's
// blast radius small: the reserved root is implicit and has no edge, an unknown
// name names nothing, and a row that already has no parent has nothing to cut.
// The exact spelling of the root is the root; a case variant row is a project
// type and is cuttable.
func TestTreeReconcilerRefusesToCutTheRootOrAnEdgeThatIsNotThere(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Cut Refusals")

	seedRegistryRow(t, ctx, db, projectID, "A", nil, `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Loner", nil, `{"type":"object"}`)
	// No row spelled Thing: the root is implicit. THING is a project type.
	seedRegistryRow(t, ctx, db, projectID, "THING", "A", `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	_, err = reconciler.CutParent(ctx, projectID, "Thing")
	require.Error(t, err)
	require.Contains(t, err.Error(), "reserved root")

	_, err = reconciler.CutParent(ctx, projectID, "Missing")
	require.Error(t, err)
	require.Contains(t, err.Error(), "no live object type")

	_, err = reconciler.CutParent(ctx, projectID, "Loner")
	require.Error(t, err)
	require.Contains(t, err.Error(), "no parent edge to cut")

	// A row spelled THING is a project type adopted by the root, not the root.
	_, err = reconciler.CutParent(ctx, projectID, "thing")
	require.NoError(t, err, "the case variant row is a project type, not the reserved root")
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "THING"))
}
