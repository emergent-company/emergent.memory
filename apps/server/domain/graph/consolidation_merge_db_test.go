package graph_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// sourceProps builds a `_sources` array as the extraction worker writes it.
func sourceProps(docIDs ...string) map[string]any {
	sources := make([]any, 0, len(docIDs))
	for _, id := range docIDs {
		sources = append(sources, map[string]any{"document_id": id, "job_id": "job-" + id})
	}
	return map[string]any{"_sources": sources}
}

// TestConsolidationProvenanceIsUnionedAndNotAConflict pins the review finding
// that preview reported `_sources` as a property conflict even though merge
// always unions provenance regardless of strategy: preview and merge must agree,
// and absorbing an object must never drop the other document's sources.
func TestConsolidationProvenanceIsUnionedAndNotAConflict(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_prov")

	brandProps := map[string]any{"description": "Ignis burner brand"}
	for k, v := range sourceProps("doc-a") {
		brandProps[k] = v
	}
	brand := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", brandProps)

	burnerProps := map[string]any{"description": "A gas burner"}
	for k, v := range sourceProps("doc-b") {
		burnerProps[k] = v
	}
	burner := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", burnerProps)

	req := &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: brand,
		SourceCanonicalID: burner,
		Reason:            "one brand",
		DecidedBy:         "test",
	}

	plan, err := svc.PreviewObjectMerge(ctx, req)
	require.NoError(t, err)
	require.NotContains(t, plan.PropertiesFilled, "_sources",
		"provenance is never a fill")
	require.NotContains(t, plan.PropertiesConflicting, "_sources",
		"provenance is never a conflict: both sides' sources always survive")
	require.Contains(t, plan.PropertiesConflicting, "description",
		"a real property conflict is still reported")

	_, err = svc.MergeObjects(ctx, req)
	require.NoError(t, err)

	var docs string
	require.NoError(t, db.NewRaw(`
		SELECT string_agg(e->>'document_id', ',' ORDER BY e->>'document_id')
		FROM kb.graph_objects go, jsonb_array_elements(go.properties->'_sources') e
		WHERE go.project_id = ? AND go.canonical_id = ?
		  AND go.branch_id IS NULL AND go.supersedes_id IS NULL`,
		pid, brand).Scan(ctx, &docs))
	require.Equal(t, "doc-a,doc-b", docs,
		"the absorbed object's source must survive the merge")
}

// TestConsolidationMergeStrategies pins the two non-default property policies,
// and that a strategy never deletes a value the other side does not carry.
func TestConsolidationMergeStrategies(t *testing.T) {
	ctx, _, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_strat")

	target := seedObject(t, ctx, svc, pid, "Site", "overwrite-target", "Plant 7",
		map[string]any{"description": "short", "country": "DE"})
	source := seedObject(t, ctx, svc, pid, "Site", "overwrite-source", "Plant 7",
		map[string]any{"description": "the absorbed side says this in far more detail"})

	// overwrite: the absorbed side wins a conflict, but a key it does not carry
	// survives.
	_, err := svc.MergeObjects(ctx, &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: target,
		SourceCanonicalID: source,
		Strategy:          graph.MergeStrategyOverwrite,
		DecidedBy:         "test",
	})
	require.NoError(t, err)

	resp, err := svc.GetByID(ctx, pid, target, true)
	require.NoError(t, err)
	require.Equal(t, "the absorbed side says this in far more detail", resp.Properties["description"],
		"overwrite lets the absorbed side win a conflict")
	require.Equal(t, "DE", resp.Properties["country"],
		"overwrite must not delete a value only the survivor carries")

	// keep_richer: on a conflict, the value with more content wins.
	short := seedObject(t, ctx, svc, pid, "Site", "richer-short", "Plant 8",
		map[string]any{"note": "brief"})
	rich := seedObject(t, ctx, svc, pid, "Site", "richer-long", "Plant 8",
		map[string]any{"note": "a substantially more informative note about the plant"})

	_, err = svc.MergeObjects(ctx, &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: short,
		SourceCanonicalID: rich,
		Strategy:          graph.MergeStrategyKeepRicher,
		DecidedBy:         "test",
	})
	require.NoError(t, err)

	resp, err = svc.GetByID(ctx, pid, short, true)
	require.NoError(t, err)
	require.Equal(t, "a substantially more informative note about the plant", resp.Properties["note"],
		"keep_richer keeps the longer value on a conflict")
}

// TestConsolidationKeepType pins keep_type: the survivor may take the absorbed
// object's type (which is how a decider says the other type was the right one),
// but it keeps its own key, so a key collision under the new type is refused
// rather than discovered as a unique violation mid-transaction.
func TestConsolidationKeepType(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_keeptype")

	brand := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", nil)
	burner := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)

	// Another Burner already owns the survivor's key: taking the Burner type
	// would make two live Burner heads share (project, type, key).
	seedObject(t, ctx, svc, pid, "Burner", "ignis-brand", "Ignis (duplicate key)", nil)

	req := &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: brand,
		SourceCanonicalID: burner,
		KeepType:          "Burner",
		DecidedBy:         "test",
	}
	_, err := svc.PreviewObjectMerge(ctx, req)
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, "keep_type_key_conflict", appErr.Code)

	// A type that is neither side's is refused, never invented.
	_, err = svc.PreviewObjectMerge(ctx, &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: brand,
		SourceCanonicalID: burner,
		KeepType:          "Organization",
		DecidedBy:         "test",
	})
	require.Error(t, err)
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, "invalid_keep_type", appErr.Code)

	// Remove the collider, and the same request now changes the survivor's type
	// while keeping its key.
	_, err = db.NewRaw(`
		UPDATE kb.graph_objects SET deleted_at = now()
		WHERE project_id = ? AND type = 'Burner' AND key = 'ignis-brand'
		  AND branch_id IS NULL AND supersedes_id IS NULL`, pid).Exec(ctx)
	require.NoError(t, err)

	req.KeepType = "Burner"
	plan, err := svc.PreviewObjectMerge(ctx, req)
	require.NoError(t, err)
	require.True(t, plan.TypeChanged)

	_, err = svc.MergeObjects(ctx, req)
	require.NoError(t, err)

	var typ, key string
	require.NoError(t, db.NewRaw(`
		SELECT type, key FROM kb.graph_objects
		WHERE project_id = ? AND canonical_id = ? AND branch_id IS NULL AND supersedes_id IS NULL`,
		pid, brand).Scan(ctx, &typ, &key))
	require.Equal(t, "Burner", typ, "keep_type renames the survivor's type")
	require.Equal(t, "ignis-brand", key, "the survivor keeps its own key")
}

// TestConsolidationDeferredReopensOnlyOnNewEvidence pins `deferred` — the verdict
// for "this needs evidence I do not have yet" — and that it follows the same
// reopen rule as `distinct` rather than staying out of the queue forever.
func TestConsolidationDeferredReopensOnlyOnNewEvidence(t *testing.T) {
	ctx, _, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_defer")

	seedObject(t, ctx, svc, pid, "Site", "plant-7-a", "Plant 7", nil)
	plantB := seedObject(t, ctx, svc, pid, "Site", "plant-7-b", "Plant 7", nil)

	_, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, page.Pairs, 1)
	pairID := page.Pairs[0].ID

	_, err = svc.DecideConsolidationPair(ctx, pid, pairID, graph.ConsolidationStatusDeferred,
		"need the plant register", "test")
	require.NoError(t, err)

	empty, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Empty(t, empty.Pairs, "a deferred pair leaves the queue")

	// A decision on an already-decided pair is refused: the verdict log is not a
	// mutable scratch pad, and a decider working from a stale queue page is told
	// so instead of silently overwriting the earlier verdict.
	_, err = svc.DecideConsolidationPair(ctx, pid, pairID, graph.ConsolidationStatusDistinct, "", "test")
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, "pair_not_proposed", appErr.Code)

	res, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Zero(t, res.PairsProposed, "unchanged heads must not reopen a deferred verdict")

	_, err = svc.Patch(ctx, pid, plantB, &graph.PatchGraphObjectRequest{
		Properties: map[string]any{"address": "Werksstrasse 1"},
	}, nil)
	require.NoError(t, err)

	res, err = svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, res.PairsProposed, "a new version is new evidence and reopens the pair")
}

// TestConsolidationQueuePagesWithCursor pins the cursor: a decider that stops
// halfway resumes where it stopped instead of re-reading the first page, which
// is what makes a large queue drainable.
func TestConsolidationQueuePagesWithCursor(t *testing.T) {
	ctx, _, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_cursor")

	seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", nil)
	seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)
	seedObject(t, ctx, svc, pid, "ProductLine", "ignis-line", "Ignis", nil)
	seedObject(t, ctx, svc, pid, "Site", "plant-7-a", "Plant 7", nil)
	seedObject(t, ctx, svc, pid, "Site", "plant-7-b", "Plant 7", nil)

	res, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Equal(t, 3, res.PairsProposed)
	require.Equal(t, 3, res.PairsQueued, "the queue count is the whole backlog, not this run's inserts")

	first, err := svc.ListConsolidationPairs(ctx, pid, "", 2, "")
	require.NoError(t, err)
	require.Len(t, first.Pairs, 2)
	require.NotEmpty(t, first.NextCursor)

	second, err := svc.ListConsolidationPairs(ctx, pid, first.NextCursor, 2, "")
	require.NoError(t, err)
	require.Len(t, second.Pairs, 1)
	require.Empty(t, second.NextCursor, "the last page has no cursor")

	seen := map[uuid.UUID]bool{}
	for _, p := range append(first.Pairs, second.Pairs...) {
		require.False(t, seen[p.ID], "pages must not overlap")
		seen[p.ID] = true
	}
	require.Len(t, seen, 3)
}

// TestConsolidationMergeStalesNeighboursWithoutClaimingThem pins two review
// findings at once: absorbing an object retires every other proposed pair naming
// it (so a decider is never shown a pair whose side is gone), and the survivor
// is recorded only on the pair actually merged — a staled row was never decided
// and must not claim a verdict.
func TestConsolidationMergeStalesNeighboursWithoutClaimingThem(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_settle")

	// Burner is the discovery anchor (lowest type name), so both pairs name it.
	burner := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)
	brand := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", nil)
	line := seedObject(t, ctx, svc, pid, "ProductLine", "ignis-line", "Ignis", nil)

	_, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, page.Pairs, 2)

	res, err := svc.MergeObjects(ctx, &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: brand,
		SourceCanonicalID: burner,
		Reason:            "the brand is the entity",
		DecidedBy:         "test",
	})
	require.NoError(t, err)
	require.Equal(t, 2, res.PairsSettled, "the merged pair and the one neighbour are both settled")

	status, survivor := consolidationPairRow(t, ctx, db, pid, brand, burner)
	require.Equal(t, graph.ConsolidationStatusMerged, status)
	require.NotNil(t, survivor)
	require.Equal(t, brand, *survivor)

	status, survivor = consolidationPairRow(t, ctx, db, pid, line, burner)
	require.Equal(t, graph.ConsolidationStatusStale, status,
		"a pair naming the absorbed object is retired, not left proposed")
	require.Nil(t, survivor, "a staled pair must not claim a survivor it never decided")

	remaining, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Empty(t, remaining.Pairs)
}

// TestConsolidationRestoreOfMergedObjectIsRefused pins the merge ledger on the
// tombstone: a later extraction that matches the absorbed identity must not
// resurrect the duplicate the merge removed, and must be told where the content
// lives.
func TestConsolidationRestoreOfMergedObjectIsRefused(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_restore")

	brand := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", nil)
	burner := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)

	_, err := svc.MergeObjects(ctx, &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: brand,
		SourceCanonicalID: burner,
		DecidedBy:         "test",
	})
	require.NoError(t, err)

	_, _, err = svc.CreateOrUpdate(ctx, pid, &graph.CreateGraphObjectRequest{
		Type:       "Burner",
		Key:        strPtr("ignis-burner"),
		Name:       strPtr("Ignis"),
		Properties: map[string]any{"description": "re-extracted from another document"},
	}, nil)
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, "object_merged", appErr.Code)
	require.Contains(t, appErr.Message, brand.String(),
		"the refusal must name the survivor the content now lives on")

	var live int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		WHERE project_id = ? AND canonical_id = ? AND branch_id IS NULL
		  AND supersedes_id IS NULL AND deleted_at IS NULL`, pid, burner).Scan(ctx, &live))
	require.Zero(t, live, "the absorbed identity must stay tombstoned")
}

// TestConsolidationDiscoveryRefreshesProposedVersions pins the queue's own
// freshness: a proposed pair whose head advanced is re-recorded, so the row never
// keeps serving versions that no longer exist — and an unchanged re-run still
// writes nothing.
func TestConsolidationDiscoveryRefreshesProposedVersions(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_refresh")

	seedObject(t, ctx, svc, pid, "Site", "plant-7-a", "Plant 7", nil)
	plantB := seedObject(t, ctx, svc, pid, "Site", "plant-7-b", "Plant 7", nil)

	_, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)

	_, err = svc.Patch(ctx, pid, plantB, &graph.PatchGraphObjectRequest{
		Properties: map[string]any{"address": "Werksstrasse 1"},
	}, nil)
	require.NoError(t, err)

	res, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Equal(t, 1, res.PairsProposed, "a moved head refreshes the proposed pair")

	var version int
	require.NoError(t, db.NewRaw(`
		SELECT greatest(a_version, b_version)
		FROM kb.consolidation_pairs WHERE project_id = ?`, pid).Scan(ctx, &version))
	require.Equal(t, 2, version, "the recorded version must follow the head")

	res, err = svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	require.Zero(t, res.PairsProposed, "an unchanged re-run writes nothing")
	require.Equal(t, 1, res.PairsQueued)
}

// TestConsolidationConcurrentMergesAreSerialized pins the object-lock ordering:
// two merges of the same pair cannot both apply, and the loser fails cleanly
// rather than leaving a half-merged graph.
func TestConsolidationConcurrentMergesAreSerialized(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_concurrent")

	brand := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", nil)
	burner := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)

	req := func() *graph.ObjectMergeRequest {
		return &graph.ObjectMergeRequest{
			ProjectID:         pid,
			TargetCanonicalID: brand,
			SourceCanonicalID: burner,
			DecidedBy:         "test",
		}
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = svc.MergeObjects(context.Background(), req())
		}(i)
	}
	wg.Wait()

	ok := 0
	for _, err := range errs {
		if err == nil {
			ok++
		}
	}
	require.Equal(t, 1, ok, "exactly one merge may apply")

	var liveBrand, liveBurner, liveEdges int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		WHERE project_id = ? AND canonical_id = ? AND branch_id IS NULL
		  AND supersedes_id IS NULL AND deleted_at IS NULL`, pid, brand).Scan(ctx, &liveBrand))
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		WHERE project_id = ? AND canonical_id = ? AND branch_id IS NULL
		  AND supersedes_id IS NULL AND deleted_at IS NULL`, pid, burner).Scan(ctx, &liveBurner))
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL
		  AND deleted_at IS NULL AND (src_id = ? OR dst_id = ?)`,
		pid, burner, burner).Scan(ctx, &liveEdges))

	require.Equal(t, 1, liveBrand, "the survivor stays live")
	require.Zero(t, liveBurner, "the absorbed object stays tombstoned")
	require.Zero(t, liveEdges, "no live edge may point at the absorbed object")
}

// TestConsolidationRestoreOfAbsorbedObjectIsRefused pins the explicit restore
// endpoint to the same ledger rule as the extraction write path. Restoring a
// merge tombstone would resurrect the duplicate the merge removed and reopen the
// pair on the next discovery run, so the endpoint refuses it and names the
// survivor instead of acting as an implicit unmerge.
func TestConsolidationRestoreOfAbsorbedObjectIsRefused(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_restore_endpoint")

	brand := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", nil)
	burner := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)

	_, err := svc.MergeObjects(ctx, &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: brand,
		SourceCanonicalID: burner,
		DecidedBy:         "test",
	})
	require.NoError(t, err)

	_, err = svc.Restore(ctx, pid, burner, nil)
	require.Error(t, err, "restoring an absorbed object must be refused")
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Equal(t, "object_merged", appErr.Code)
	require.Contains(t, appErr.Message, brand.String(),
		"the refusal must name the survivor the content now lives on")

	var live int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		WHERE project_id = ? AND canonical_id = ? AND branch_id IS NULL
		  AND supersedes_id IS NULL AND deleted_at IS NULL`, pid, burner).Scan(ctx, &live))
	require.Zero(t, live, "the absorbed identity must stay tombstoned")
}

// TestConsolidationMergeDropsDuplicateOfDeletedEdge pins the third repoint
// outcome: when the absorbed object's edge would repoint onto an edge the
// survivor already had and someone had deleted, the duplicate assertion is
// dropped and reported, not revived. Reviving it would silently undo the
// deletion that said this edge is not true.
func TestConsolidationMergeDropsDuplicateOfDeletedEdge(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_tombstoned_edge")

	brand := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", nil)
	burner := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)
	factory := seedObject(t, ctx, svc, pid, "Site", "plant-9", "Plant 9", nil)

	// The survivor's edge exists and was deliberately deleted.
	survivorEdge, err := svc.CreateRelationship(ctx, pid, &graph.CreateGraphRelationshipRequest{
		Type: "manufactured_at", SrcID: brand, DstID: factory,
	}, nil)
	require.NoError(t, err)
	_, err = svc.DeleteRelationship(ctx, pid, survivorEdge.ID, nil, nil, nil)
	require.NoError(t, err)

	// The absorbed object asserts the same edge. Once repointed it collides with
	// the tombstone.
	_, err = svc.CreateRelationship(ctx, pid, &graph.CreateGraphRelationshipRequest{
		Type: "manufactured_at", SrcID: burner, DstID: factory,
	}, nil)
	require.NoError(t, err)

	req := &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: brand,
		SourceCanonicalID: burner,
		DecidedBy:         "test",
	}

	plan, err := svc.PreviewObjectMerge(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, plan.RelationshipsDropped,
		"the duplicate of a deleted edge is dropped, not repointed")
	require.Zero(t, plan.RelationshipsRepointed)
	require.Zero(t, plan.RelationshipsCollapsed)
	require.Contains(t, strings.Join(plan.Warnings, "\n"), "dropped, not revived",
		"the plan must warn that the deleted edge was not revived")

	res, err := svc.MergeObjects(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, res.Plan.RelationshipsDropped,
		"merge must apply the dropped outcome preview reported")

	// The survivor's tombstoned edge is still a tombstone: nothing revived it.
	var survivorDeleted, absorbedDeleted bool
	require.NoError(t, db.NewRaw(`
		SELECT deleted_at IS NOT NULL FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL
		  AND type = 'manufactured_at' AND src_id = ? AND dst_id = ?`,
		pid, brand, factory).Scan(ctx, &survivorDeleted))
	require.True(t, survivorDeleted, "the surviving edge must stay deleted")

	// The duplicate assertion was tombstoned rather than resurrected.
	require.NoError(t, db.NewRaw(`
		SELECT deleted_at IS NOT NULL FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL
		  AND type = 'manufactured_at' AND src_id = ? AND dst_id = ?`,
		pid, burner, factory).Scan(ctx, &absorbedDeleted))
	require.True(t, absorbedDeleted, "the duplicate edge is dropped")

	var live int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL
		  AND deleted_at IS NULL AND type = 'manufactured_at'
		  AND src_id = ? AND dst_id = ?`, pid, brand, factory).Scan(ctx, &live))
	require.Zero(t, live, "no live edge may survive the deleted-edge drop")
}

// TestConsolidationStalingPreservesPriorVerdict pins the audit trail: a merge
// that stales a pair whose two sides it did not decide must not rewrite that
// pair's rationale. The status changes to stale; reason, decided_by and the
// decision time still belong to the decider who judged it.
func TestConsolidationStalingPreservesPriorVerdict(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_stale_verdict")

	// x and y are the judged pair; z is where y is later absorbed.
	x := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", nil)
	y := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)
	z := seedObject(t, ctx, svc, pid, "ProductLine", "zeta-line", "Zeta", nil)

	_, err := svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)
	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, page.Pairs, 1)

	_, err = svc.DecideConsolidationPair(ctx, pid, page.Pairs[0].ID,
		graph.ConsolidationStatusDistinct, "different things", "alice")
	require.NoError(t, err)

	_, err = svc.MergeObjects(ctx, &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: z,
		SourceCanonicalID: y,
		Reason:            "z is the real line",
		DecidedBy:         "bob",
	})
	require.NoError(t, err)

	lo, hi := x, y
	if lo.String() > hi.String() {
		lo, hi = hi, lo
	}
	var status string
	var reason, decidedBy *string
	var decidedAtSet bool
	require.NoError(t, db.NewRaw(`
		SELECT status, reason, decided_by, decided_at IS NOT NULL
		FROM kb.consolidation_pairs
		WHERE project_id = ? AND a_canonical_id = ? AND b_canonical_id = ?`,
		pid, lo, hi).Scan(ctx, &status, &reason, &decidedBy, &decidedAtSet))

	require.Equal(t, graph.ConsolidationStatusStale, status)
	require.NotNil(t, reason, "a staled pair keeps its prior rationale")
	require.Equal(t, "different things", *reason,
		"staling must not rewrite the prior verdict's reason")
	require.NotNil(t, decidedBy)
	require.Equal(t, "alice", *decidedBy,
		"staling must not reassign the prior verdict to the merging agent")
	require.True(t, decidedAtSet, "the prior decision time must be preserved")
}

// TestConsolidationMergeHonoursRelationshipDropBudget pins the optional budget
// on edge loss: a merge that would drop an edge is refused before anything is
// committed, and the refusal leaves the objects, their edges and the queue row
// exactly as they were — so the same request replayed with a budget that covers
// the drop still merges. A nil budget keeps the pre-budget behaviour, which the
// tests above exercise.
func TestConsolidationMergeHonoursRelationshipDropBudget(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_drop_budget")

	brand := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis", nil)
	burner := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)
	// The edge is internal to the absorbed object: once its endpoint moves,
	// both ends are the survivor and the edge is dropped.
	_, err := svc.CreateRelationship(ctx, pid, &graph.CreateGraphRelationshipRequest{
		Type: "part_of", SrcID: burner, DstID: brand,
	}, nil)
	require.NoError(t, err)
	_, err = svc.DiscoverConsolidationPairs(ctx, pid, graph.ConsolidationDiscoveryOptions{})
	require.NoError(t, err)

	req := &graph.ObjectMergeRequest{
		ProjectID:         pid,
		TargetCanonicalID: brand,
		SourceCanonicalID: burner,
		KeepType:          "ProductBrand",
		DecidedBy:         "test",
		Reason:            "one real-world thing typed twice",
	}
	zero := 0
	req.MaxRelationshipsDropped = &zero

	_, err = svc.MergeObjects(ctx, req)
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, "merge_would_drop_relationships", appErr.Code)

	// Nothing was written.
	var liveHeads, liveOnAbsorbed, survivorVersion int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		WHERE project_id = ? AND canonical_id IN (?, ?)
		  AND branch_id IS NULL AND supersedes_id IS NULL AND deleted_at IS NULL`,
		pid, brand, burner).Scan(ctx, &liveHeads))
	require.Equal(t, 2, liveHeads, "both heads must still be live after a refused merge")
	require.NoError(t, db.NewRaw(`
		SELECT version FROM kb.graph_objects
		WHERE project_id = ? AND canonical_id = ?
		  AND branch_id IS NULL AND supersedes_id IS NULL`, pid, brand).Scan(ctx, &survivorVersion))
	require.Equal(t, 1, survivorVersion, "the survivor must gain no version")
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL AND deleted_at IS NULL
		  AND src_id = ? AND dst_id = ?`, pid, burner, brand).Scan(ctx, &liveOnAbsorbed))
	require.Equal(t, 1, liveOnAbsorbed, "the edge must still belong to the absorbed object")
	status, _ := consolidationPairRow(t, ctx, db, pid, brand, burner)
	require.Equal(t, graph.ConsolidationStatusProposed, status, "the pair stays queued")

	// A budget that covers the drop merges the same pair.
	one := 1
	req.MaxRelationshipsDropped = &one
	res, err := svc.MergeObjects(ctx, req)
	require.NoError(t, err)
	require.Equal(t, 1, res.Plan.RelationshipsDropped, "the self-loop is the one drop")

	status, survivor := consolidationPairRow(t, ctx, db, pid, brand, burner)
	require.Equal(t, graph.ConsolidationStatusMerged, status)
	require.NotNil(t, survivor)
	require.Equal(t, brand, *survivor)
}
