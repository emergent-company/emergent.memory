package graph_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// seedObject creates one main-graph object and returns its canonical id.
func seedObject(t *testing.T, ctx context.Context, svc *graph.Service, pid uuid.UUID, typ, key, name string, props map[string]any) uuid.UUID {
	t.Helper()
	if props == nil {
		props = map[string]any{}
	}
	resp, err := svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{
		Type: typ, Key: strPtr(key), Name: strPtr(name), Properties: props,
	}, nil)
	require.NoError(t, err)
	return resp.CanonicalID
}

// consolidationPairRow reads a pair's status and survivor for assertions.
func consolidationPairRow(t *testing.T, ctx context.Context, db bun.IDB, pid, a, b uuid.UUID) (string, *uuid.UUID) {
	t.Helper()
	lo, hi := a, b
	if lo.String() > hi.String() {
		lo, hi = hi, lo
	}
	var status string
	var mergedTo *uuid.UUID
	require.NoError(t, db.NewRaw(`
		SELECT status, merge_canonical_id FROM kb.consolidation_pairs
		WHERE project_id = ? AND a_canonical_id = ? AND b_canonical_id = ?`,
		pid, lo, hi).Scan(ctx, &status, &mergedTo))
	return status, mergedTo
}

// TestConsolidationDiscoveryIsDeterministicAndIdempotent pins the queue side:
// exact duplicate names materialise as pairs (one anchor per name group, so a
// group of three yields two pairs), the band distinguishes same-type from
// cross-type, and a second run changes nothing.
func TestConsolidationDiscoveryIsDeterministicAndIdempotent(t *testing.T) {
	ctx, _, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_discover")

	// One name, three types: the fragmentation this queue exists for.
	seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", nil)
	seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)
	seedObject(t, ctx, svc, pid, "ProductLine", "ignis-line", "Ignis", nil)
	// Same type, same name, different keys: violates the write key, so it is the
	// band-1 defect rather than the band-2 fragmentation.
	seedObject(t, ctx, svc, pid, "Site", "plant-7-a", "Plant 7", nil)
	seedObject(t, ctx, svc, pid, "Site", "plant-7-b", "Plant 7", nil)
	// A name that appears once must never be proposed.
	seedObject(t, ctx, svc, pid, "Site", "plant-9", "Plant 9", nil)

	res, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Equal(t, 3, res.PairsProposed, "3 Ignis objects yield 2 pairs, 2 Plant 7 objects yield 1")

	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, page.Pairs, 3)

	bands := map[string]int{}
	for _, p := range page.Pairs {
		bands[p.Band]++
		require.NotEqual(t, "Plant 9", p.AName)
		require.NotEqual(t, "Plant 9", p.BName)
	}
	require.Equal(t, 2, bands[graph.ConsolidationBandExactCrossType], "the Ignis pairs are cross-type")
	require.Equal(t, 1, bands[graph.ConsolidationBandExactSameType], "the Plant 7 pair is same-type")

	// Idempotent: a second discovery changes no rows.
	res2, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Zero(t, res2.PairsProposed, "discovery must be idempotent")

	page2, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, page2.Pairs, 3, "no pair may be duplicated by a second run")
}

// TestConsolidationDistinctSuppressesUntilEvidenceChanges pins the negative-verdict
// lifecycle: a `distinct` pair leaves the queue and stays out while both heads are
// unchanged, and reopens when one of them gains a version — because that is new
// evidence, and only then.
func TestConsolidationDistinctSuppressesUntilEvidenceChanges(t *testing.T) {
	ctx, _, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_distinct")

	// An exact same-type pair, so the fixture does not depend on band-2 chaining.
	seedObject(t, ctx, svc, pid, "Site", "plant-7-a", "Plant 7", nil)
	plantB := seedObject(t, ctx, svc, pid, "Site", "plant-7-b", "Plant 7", nil)

	_, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, page.Pairs, 1)
	pairID := page.Pairs[0].ID

	_, err = svc.DecideConsolidationPair(ctx, pid, pairID, graph.ConsolidationStatusDistinct, "two different plants", "test")
	require.NoError(t, err)

	// Still proposed before, distinct now: the queue is empty.
	empty, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Empty(t, empty.Pairs, "a distinct pair must leave the queue")

	// Re-discovery with unchanged heads must not reopen it.
	res, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Zero(t, res.PairsProposed, "unchanged heads must not reopen a distinct verdict")
	empty, err = svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Empty(t, empty.Pairs)

	// Advancing one head is new evidence, so the pair reopens.
	_, err = svc.Patch(ctx, pid, plantB, &graph.PatchGraphObjectRequest{
		Properties: map[string]any{"described_by": "a second document"},
	}, nil)
	require.NoError(t, err)

	res, err = svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, res.PairsProposed, "a new version must reopen a distinct pair")
	reopened, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, reopened.Pairs, 1)
	require.Equal(t, pairID, reopened.Pairs[0].ID, "the reopened pair keeps its identity")
}

// TestConsolidationMergeAbsorbsCrossTypeDuplicate is the whole point of the
// feature end to end: preview reports the plan, merge absorbs the loser, and the
// graph is left with one entity, no dangling edges, no duplicate edge and no
// self-loop.
func TestConsolidationMergeAbsorbsCrossTypeDuplicate(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_merge")

	brand := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis",
		map[string]any{"description": "Ignis burner brand", "country": "DE"})
	burner := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis",
		map[string]any{"description": "A gas burner", "rated_output": "20 kW"})
	factory := seedObject(t, ctx, svc, pid, "Site", "plant-9", "Plant 9", nil)

	// The survivor already has the edge the absorbed object is about to be
	// repointed onto: that is the collapse case.
	for _, src := range []uuid.UUID{brand, burner} {
		_, err := svc.CreateRelationship(ctx, pid, &graph.CreateGraphRelationshipRequest{
			Type: "manufactured_at", SrcID: src, DstID: factory,
		}, nil)
		require.NoError(t, err)
	}
	// An edge from the absorbed object to the survivor becomes a self-loop once
	// its endpoint moves; it is true of one burner, not of the brand.
	_, err := svc.CreateRelationship(ctx, pid, &graph.CreateGraphRelationshipRequest{
		Type: "part_of", SrcID: burner, DstID: brand,
	}, nil)
	require.NoError(t, err)

	_, err = svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, page.Pairs, 1)
	require.Equal(t, graph.ConsolidationBandExactCrossType, page.Pairs[0].Band)

	req := &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: brand,
		SourceCanonicalID: burner,
		KeepType:          "ProductBrand",
		Strategy:          graph.MergeStrategyEnrich,
		Reason:            "one real-world thing typed twice",
		DecidedBy:         "test",
	}

	plan, err := svc.PreviewObjectMerge(ctx, req)
	require.NoError(t, err)
	require.False(t, plan.TypeChanged, "the survivor is already a ProductBrand")
	require.Contains(t, plan.PropertiesFilled, "rated_output", "the absorbed property is a fill, not a conflict")
	require.Equal(t, 1, plan.RelationshipsCollapsed, "the duplicate manufactured_at edge collapses")
	require.Equal(t, 1, plan.RelationshipsDropped, "the self-loop is dropped")

	res, err := svc.MergeObjects(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, res.PairsSettled, "the merge settles the queue pair")

	// The survivor is a new HEAD version carrying both objects' facts.
	var typ, desc, output string
	var version int
	require.NoError(t, db.NewRaw(`
		SELECT type, coalesce(properties->>'description',''), coalesce(properties->>'rated_output',''), version
		FROM kb.graph_objects
		WHERE project_id = ? AND canonical_id = ? AND branch_id IS NULL AND supersedes_id IS NULL`,
		pid, brand).Scan(ctx, &typ, &desc, &output, &version))
	require.Equal(t, "ProductBrand", typ)
	require.Equal(t, "Ignis burner brand", desc, "enrich keeps the survivor's value on a conflict")
	require.Equal(t, "20 kW", output, "enrich fills the survivor's missing property")
	require.Equal(t, 2, version, "the survivor gained exactly one version")

	// The absorbed object is tombstoned and carries the merge ledger.
	var deleted bool
	require.NoError(t, db.NewRaw(`
		SELECT deleted_at IS NOT NULL FROM kb.graph_objects
		WHERE project_id = ? AND canonical_id = ? AND branch_id IS NULL AND supersedes_id IS NULL`,
		pid, burner).Scan(ctx, &deleted))
	require.True(t, deleted, "the absorbed object's HEAD must be a tombstone")

	var mergedTo *uuid.UUID
	require.NoError(t, db.NewRaw(`
		SELECT merged_to_canonical_id FROM kb.graph_objects
		WHERE project_id = ? AND canonical_id = ? AND merged_to_canonical_id IS NOT NULL LIMIT 1`,
		pid, burner).Scan(ctx, &mergedTo))
	require.NotNil(t, mergedTo, "the absorbed object must record where it went")
	require.Equal(t, brand, *mergedTo)

	// No live edge touches the absorbed canonical, and exactly one
	// manufactured_at edge survives between the survivor and the factory.
	var liveOnAbsorbed, manufactured int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL AND deleted_at IS NULL
		  AND (src_id = ? OR dst_id = ?)`, pid, burner, burner).Scan(ctx, &liveOnAbsorbed))
	require.Zero(t, liveOnAbsorbed, "no live relationship may still point at the absorbed object")

	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL AND deleted_at IS NULL
		  AND type = 'manufactured_at' AND src_id = ? AND dst_id = ?`,
		pid, brand, factory).Scan(ctx, &manufactured))
	require.Equal(t, 1, manufactured, "the duplicate edge must be collapsed to one")

	// The queue row is the verdict log.
	status, survivor := consolidationPairRow(t, ctx, db, pid, brand, burner)
	require.Equal(t, graph.ConsolidationStatusMerged, status)
	require.NotNil(t, survivor)
	require.Equal(t, brand, *survivor)
	// The pair is no longer proposed, so it cannot be drained again.
	remaining, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Empty(t, remaining.Pairs)
}

// TestConsolidationStaleSweepRetiresDeadEndpoints pins the queue's own health
// rule: a pair whose endpoint stops being a live main-graph head is retired as
// `stale`, so the queue cannot accumulate work that can never be decided.
func TestConsolidationStaleSweepRetiresDeadEndpoints(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_stale")

	seedObject(t, ctx, svc, pid, "Site", "plant-7-a", "Plant 7", nil)
	seedObject(t, ctx, svc, pid, "Site", "plant-7-b", "Plant 7", nil)

	res, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, res.PairsProposed)

	// Descope one endpoint by hand; the next discovery retires the pair.
	_, err = db.NewRaw(`
		UPDATE kb.graph_objects SET deleted_at = now()
		WHERE project_id = ? AND type = 'Site' AND key = 'plant-7-b'
		  AND branch_id IS NULL AND supersedes_id IS NULL`, pid).Exec(ctx)
	require.NoError(t, err)

	res, err = svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, res.PairsStaled, "a pair with a dead endpoint must be retired")

	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Empty(t, page.Pairs, "a stale pair must leave the queue")
}

// TestConsolidationDiscoveryDrainsBacklogUnderMaxPairs pins the unseen-first
// ordering in discovery. With max_pairs below the backlog, each capped run must
// prefer a candidate the queue has never seen, so repeated runs drain the
// backlog instead of re-reading — and, because an unchanged proposed row is not
// re-written, making no progress on — the same first rows forever.
func TestConsolidationDiscoveryDrainsBacklogUnderMaxPairs(t *testing.T) {
	ctx, _, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_backlog")

	// Four independent duplicate names, so discovery can build four pairs.
	for _, name := range []string{"Alpha", "Bravo", "Charlie", "Delta"} {
		seedObject(t, ctx, svc, pid, "Site", name+"-site", name, nil)
		seedObject(t, ctx, svc, pid, "Asset", name+"-asset", name, nil)
	}

	for want := 1; want <= 4; want++ {
		res, err := svc.DiscoverConsolidationPairs(ctx, pid,
			graph.ConsolidationDiscoveryOptions{MaxPairs: 1})
		require.NoError(t, err)
		require.Equal(t, 1, res.PairsProposed,
			"run %d must propose a pair the queue has not seen, not re-read a proposed one", want)
		require.Equal(t, want, res.PairsQueued,
			"run %d must grow the backlog by one", want)
	}

	res, err := svc.DiscoverConsolidationPairs(ctx, pid,
		graph.ConsolidationDiscoveryOptions{MaxPairs: 1})
	require.NoError(t, err)
	require.Zero(t, res.PairsProposed, "a drained backlog writes nothing")
	require.Equal(t, 4, res.PairsQueued, "all four pairs stay queued")
}
