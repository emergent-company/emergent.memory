package graph_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// TestSuggestedPairCountAgreesWithQueue is the contract behind a scheduled
// decider's `pending_work_min` gate: the count must equal what the queue read
// would serve. A pair whose side no longer has a live head is not work, and
// counting it would open the trigger for ever on a pair that can never be
// decided.
func TestSuggestedPairCountAgreesWithQueue(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_queue_count")

	// One exact same-type pair.
	seedObject(t, ctx, svc, pid, "Site", "plant-7-a", "Plant 7", nil)
	plantB := seedObject(t, ctx, svc, pid, "Site", "plant-7-b", "Plant 7", nil)

	_, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)

	count, err := svc.SuggestedPairCount(ctx, pid)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, page.Pairs, 1)
	require.Equal(t, len(page.Pairs), count, "the gate count must equal the queue it gates")

	// Retire one side of the pair. The pair row stays `proposed`, but it is no
	// longer servable work, so both the queue and the count must drop it.
	_, err = db.NewRaw(`
		UPDATE kb.graph_objects
		SET deleted_at = now()
		WHERE project_id = ? AND canonical_id = ? AND branch_id IS NULL`,
		pid, plantB).Exec(ctx)
	require.NoError(t, err)

	count, err = svc.SuggestedPairCount(ctx, pid)
	require.NoError(t, err)
	require.Zero(t, count)

	page, err = svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Empty(t, page.Pairs)
	require.Equal(t, len(page.Pairs), count)
}
