package graph_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// seedBranchObject inserts an object that exists only on srcBranch, so a merge
// fixture holds a branch-created canonical distinct from the main entity's.
func seedBranchObject(t *testing.T, ctx context.Context, db bun.IDB, projectID, srcBranch uuid.UUID, typ, key, name string) uuid.UUID {
	t.Helper()
	canonicalID := uuid.New()
	_, err := db.ExecContext(ctx, `
		INSERT INTO kb.graph_objects
			(id, project_id, branch_id, canonical_id, supersedes_id, version, type, name, key,
			 properties, content_hash, created_at, updated_at)
		VALUES (?, ?, ?, ?, NULL, 1, ?, ?, ?, '{}'::jsonb, ?, NOW(), NOW())`,
		uuid.New(), projectID, srcBranch, canonicalID, typ, name, key, []byte(key))
	require.NoError(t, err)
	return canonicalID
}

// seedAbsorbedBranchObject creates an object on srcBranch and stamps the merge
// ledger on it, so it looks exactly like an object a previous merge pass already
// cloned to the target under targetCanonical.
func seedAbsorbedBranchObject(t *testing.T, ctx context.Context, db bun.IDB, projectID, srcBranch uuid.UUID, typ, key, name string, targetCanonical uuid.UUID) uuid.UUID {
	t.Helper()
	canonicalID := seedBranchObject(t, ctx, db, projectID, srcBranch, typ, key, name)
	_, err := db.ExecContext(ctx, `
		UPDATE kb.graph_objects SET merged_to_canonical_id = ?
		WHERE canonical_id = ? AND branch_id = ? AND supersedes_id IS NULL`,
		targetCanonical, canonicalID, srcBranch)
	require.NoError(t, err)
	return canonicalID
}

// seedMainCanonicalRow inserts a live main-branch object whose canonical id is
// fixed by the fixture, so a test can control the order in which the merge ledger
// tie-break has to choose.
func seedMainCanonicalRow(t *testing.T, ctx context.Context, db bun.IDB, projectID, canonical uuid.UUID, key string) uuid.UUID {
	t.Helper()
	_, err := db.ExecContext(ctx, `
		INSERT INTO kb.graph_objects
			(id, project_id, branch_id, canonical_id, supersedes_id, version, type, name, key,
			 properties, content_hash, created_at, updated_at)
		VALUES (?, ?, NULL, ?, NULL, 1, 'Organization', ?, ?, '{}'::jsonb, ?, NOW(), NOW())`,
		canonical, projectID, canonical, key, key, []byte(key))
	require.NoError(t, err)
	return canonical
}

// seedLedgerPointerRow inserts a HEAD row for canonicalID on branchID (nil =
// main) carrying only the merge ledger pointer to target. A nested branch forks
// object rows preserving canonical_id, so one canonical can hold the pointer on
// more than one branch — the fan-out the tie-break has to resolve.
func seedLedgerPointerRow(t *testing.T, ctx context.Context, db bun.IDB, projectID uuid.UUID, branchID *uuid.UUID, canonicalID, target uuid.UUID, key string) {
	t.Helper()
	_, err := db.ExecContext(ctx, `
		INSERT INTO kb.graph_objects
			(id, project_id, branch_id, canonical_id, supersedes_id, version, type, name, key,
			 properties, content_hash, created_at, updated_at, deleted_at, merged_to_canonical_id)
		VALUES (?, ?, ?, ?, NULL, 1, 'Organization', ?, ?, '{}'::jsonb, ?, NOW(), NOW(), NOW(), ?)`,
		uuid.New(), projectID, branchID, canonicalID, key, key, []byte(key), target)
	require.NoError(t, err)
}

// TestMergeRelationshipEndpointsFollowTheMergeLedger is the regression test for
// a re-merge of the same branch cloning a relationship whose endpoint a prior
// pass had already absorbed.
//
// Before the fix, applyMerge's canonicalIDMap only covered decisions taken in the
// current pass: an object already stamped by the merge ledger classifies as
// "merged" (no object write, no mapping), so the relationship clone copied the
// source's branch-local canonical verbatim into a main-branch row. Main could not
// read that canonical, and the object page rendered the endpoint as a bare "#id"
// with no name or type.
func TestMergeRelationshipEndpointsFollowTheMergeLedger(t *testing.T) {
	ctx, db, repo, svc, projectID := setupProvenanceTest(t)

	srcBranch := &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "rel-endpoint-src"}
	require.NoError(t, repo.CreateBranch(ctx, srcBranch))

	// Main carries the live entities the page is about.
	reki := seedObject(t, ctx, svc, projectID, "Product", "reki", "Reki", nil)
	huma := seedObject(t, ctx, svc, projectID, "Organization", "huma", "Huma", nil)

	// The branch has a second, branch-local Huma that a previous merge pass
	// already absorbed into the main canonical.
	branchHuma := seedAbsorbedBranchObject(t, ctx, db, projectID, srcBranch.ID,
		"Organization", "huma", "Huma", huma)

	// A relationship the branch created against its local Huma.
	seedRelHead(t, ctx, db, projectID, uuid.New(), uuid.New(), reki, branchHuma,
		&srcBranch.ID, "made_by", `{}`, []byte("rel-endpoint-branch-hash"))

	_, err := svc.MergeBranch(ctx, projectID, nil, &graph.BranchMergeRequest{
		SourceBranchID: srcBranch.ID,
		Execute:        true,
		Policy:         "enrich_no_sim",
	})
	require.NoError(t, err)

	var dangling int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL
		  AND (src_id = ? OR dst_id = ?)`,
		projectID, branchHuma, branchHuma).Scan(ctx, &dangling))
	assert.Zero(t, dangling,
		"a re-merge must not clone an absorbed branch-local endpoint onto main")

	var cloned int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL
		  AND type = 'made_by' AND src_id = ? AND dst_id = ?`,
		projectID, reki, huma).Scan(ctx, &cloned))
	assert.Equal(t, 1, cloned,
		"the cloned relationship must point at the canonical that is live on main")
}

// TestResolveCanonicalIDsOnBranchFollowsChains pins the resolver the merge write
// path and the repair command share: it walks a multi-hop ledger (a survivor that
// was itself absorbed later), scopes only the live-HEAD check to the branch, and
// leaves an id with no live head and no pointer unresolved.
func TestResolveCanonicalIDsOnBranchFollowsChains(t *testing.T) {
	ctx, db, repo, svc, projectID := setupProvenanceTest(t)

	srcBranch := &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "rel-endpoint-chain"}
	require.NoError(t, repo.CreateBranch(ctx, srcBranch))

	// Only the end of the chain is live on main.
	survivor := seedObject(t, ctx, svc, projectID, "Organization", "survivor", "Survivor", nil)
	// P was absorbed into B, and B was itself absorbed into the survivor.
	intermediate := seedAbsorbedBranchObject(t, ctx, db, projectID, srcBranch.ID,
		"Organization", "intermediate", "Intermediate", survivor)
	leaf := seedAbsorbedBranchObject(t, ctx, db, projectID, srcBranch.ID,
		"Organization", "leaf", "Leaf", intermediate)
	orphan := uuid.New()

	resolved, err := repo.ResolveCanonicalIDsOnBranch(ctx, db, projectID, nil,
		[]uuid.UUID{leaf, intermediate, survivor, orphan})
	require.NoError(t, err)

	assert.Equal(t, survivor, resolved[leaf], "a two-hop ledger must resolve to the live end")
	assert.Equal(t, survivor, resolved[intermediate])
	assert.Equal(t, survivor, resolved[survivor], "a live id resolves to itself")
	_, ok := resolved[orphan]
	assert.False(t, ok, "an id with no live head and no pointer stays unresolved")
}

// TestResolveCanonicalIDsOnBranchAgreesWithResolveMergeTarget pins the fan-out
// tie-break: one canonical can carry the merge pointer on more than one branch,
// because a nested branch forks object rows preserving canonical_id and each
// fork's rows are merged separately. The two pointers lead to different live
// entities, so the choice has to be the one ResolveMergeTarget makes (main first)
// rather than whichever uuid happens to sort first as text — a batch resolver that
// disagrees with the single-id form silently links an edge to the wrong object.
func TestResolveCanonicalIDsOnBranchAgreesWithResolveMergeTarget(t *testing.T) {
	ctx, db, repo, _, projectID := setupProvenanceTest(t)

	branch := &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "rel-endpoint-fanout"}
	require.NoError(t, repo.CreateBranch(ctx, branch))

	// Fixed ids: the branch-pointer target sorts BEFORE the main-pointer target as
	// uuid text, so ordering by the pointer's target alone picks the branch
	// survivor and disagrees with ResolveMergeTarget.
	absorbed := uuid.MustParse("11111111-1111-4111-8111-111111111111")
	fromBranch := uuid.MustParse("22222222-2222-4222-8222-222222222222")
	fromMain := uuid.MustParse("33333333-3333-4333-8333-333333333333")

	seedMainCanonicalRow(t, ctx, db, projectID, fromBranch, "fanout-branch")
	seedMainCanonicalRow(t, ctx, db, projectID, fromMain, "fanout-main")
	seedLedgerPointerRow(t, ctx, db, projectID, nil, absorbed, fromMain, "fanout-main-pointer")
	seedLedgerPointerRow(t, ctx, db, projectID, &branch.ID, absorbed, fromBranch, "fanout-branch-pointer")

	want, err := repo.ResolveMergeTarget(ctx, db, projectID, absorbed)
	require.NoError(t, err)
	require.Equal(t, fromMain, want, "the single-id form prefers the pointer on main")

	got, err := repo.ResolveCanonicalIDsOnBranch(ctx, db, projectID, nil,
		[]uuid.UUID{absorbed, fromMain, fromBranch})
	require.NoError(t, err)
	assert.Equal(t, want, got[absorbed],
		"the batch form must break the fan-out exactly as the single-id form does")
	assert.Equal(t, fromMain, got[fromMain], "a live id resolves to itself")
	assert.Equal(t, fromBranch, got[fromBranch], "a live id resolves to itself")
}

// TestListIncludeMergedResolvesAbsorbedIDs pins the read-side mitigation: an
// ids lookup that names a canonical absorbed by a merge returns the survivor only
// when IncludeMerged is set, so a relationship row still carrying a branch-local
// endpoint resolves to the live entity instead of a bare id.
func TestListIncludeMergedResolvesAbsorbedIDs(t *testing.T) {
	ctx, db, repo, svc, projectID := setupProvenanceTest(t)

	srcBranch := &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "rel-endpoint-list"}
	require.NoError(t, repo.CreateBranch(ctx, srcBranch))

	survivor := seedObject(t, ctx, svc, projectID, "Organization", "list-survivor", "Survivor", nil)
	absorbed := seedAbsorbedBranchObject(t, ctx, db, projectID, srcBranch.ID,
		"Organization", "list-absorbed", "Absorbed", survivor)

	exact, err := repo.List(ctx, graph.ListParams{ProjectID: projectID, IDs: []uuid.UUID{absorbed}, Limit: 100})
	require.NoError(t, err)
	assert.Empty(t, exact, "without include_merged an absorbed id must not match")

	merged, err := repo.List(ctx, graph.ListParams{ProjectID: projectID, IDs: []uuid.UUID{absorbed}, Limit: 100, IncludeMerged: true})
	require.NoError(t, err)
	require.Len(t, merged, 1)
	assert.Equal(t, survivor, merged[0].CanonicalID)

	// The service names the mapping, so a caller holding the old id (a
	// relationship row written before the merge fix) can resolve the id it asked
	// about rather than guessing by elimination.
	resp, err := svc.List(ctx, graph.ListParams{ProjectID: projectID, IDs: []uuid.UUID{absorbed}, Limit: 100, IncludeMerged: true})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{absorbed.String(): survivor.String()}, resp.MergedFrom)

	plain, err := svc.List(ctx, graph.ListParams{ProjectID: projectID, IDs: []uuid.UUID{absorbed}, Limit: 100})
	require.NoError(t, err)
	assert.Nil(t, plain.MergedFrom, "the mapping is opt-in with include_merged")
}

// TestListIncludeMergedClassifiesUnrenderableIDs pins the classification behind
// the read-side decision in #2050: an edge whose endpoint object exists but has
// no live HEAD on the branch cannot be rendered, so the lookup names it in
// unrenderable_ids and the object surfaces hide the edge. An id that resolves
// through the merge ledger is NOT unrenderable — it has a live survivor — and an
// id with no object row at all is not unrenderable either: it is genuinely
// orphaned and keeps its bare-id fallback.
func TestListIncludeMergedClassifiesUnrenderableIDs(t *testing.T) {
	ctx, db, repo, svc, projectID := setupProvenanceTest(t)

	srcBranch := &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "unrenderable-ids"}
	require.NoError(t, repo.CreateBranch(ctx, srcBranch))

	live := seedObject(t, ctx, svc, projectID, "Organization", "u-live", "Live", nil)
	survivor := seedObject(t, ctx, svc, projectID, "Organization", "u-survivor", "Survivor", nil)
	absorbed := seedAbsorbedBranchObject(t, ctx, db, projectID, srcBranch.ID,
		"Organization", "u-absorbed", "Absorbed", survivor)
	// A deleted object: its tombstone HEAD and the version it superseded remain,
	// so the canonical has rows but no live HEAD.
	deleted := seedObject(t, ctx, svc, projectID, "Organization", "u-deleted", "Deleted", nil)
	require.NoError(t, svc.Delete(ctx, projectID, deleted, nil, nil, nil))
	// An object that exists only on the branch: rows exist, main has no HEAD.
	branchOnly := seedBranchObject(t, ctx, db, projectID, srcBranch.ID,
		"Organization", "u-branch-only", "Branch only")
	// No object row anywhere: the endpoint is orphaned, not hidden.
	orphan := uuid.New()

	// A second version of a live object has its own physical row id. An edge can
	// carry that id as its endpoint, and the lookup returns the row (HEAD, live),
	// so it must not be classified unrenderable.
	updated, err := svc.Patch(ctx, projectID, live, &graph.PatchGraphObjectRequest{
		Properties: map[string]any{"note": "v2"},
	}, nil)
	require.NoError(t, err)
	require.NotEqual(t, live, updated.ID, "a second version has its own physical id")
	physicalHead := updated.ID

	resp, err := svc.List(ctx, graph.ListParams{
		ProjectID: projectID,
		IDs:       []uuid.UUID{live, absorbed, deleted, branchOnly, orphan, physicalHead},
		Limit:     100, IncludeMerged: true,
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{deleted.String(), branchOnly.String()}, resp.UnrenderableIDs,
		"an id with rows but no live HEAD on the branch is unrenderable; a live, physical-head or orphan id is not")
	assert.Equal(t, map[string]string{absorbed.String(): survivor.String()}, resp.MergedFrom,
		"an absorbed id is still reported as a merge mapping, never as unrenderable")

	// The branch-scoped lookup can read the branch-only object, so it is live
	// there and must not be classified unrenderable.
	branchResp, err := svc.List(ctx, graph.ListParams{
		ProjectID: projectID, BranchID: &srcBranch.ID,
		IDs:   []uuid.UUID{branchOnly},
		Limit: 100, IncludeMerged: true,
	})
	require.NoError(t, err)
	require.Len(t, branchResp.Items, 1)
	assert.Empty(t, branchResp.UnrenderableIDs,
		"an object that is live on the requested branch is renderable there")

	// The classification is opt-in with include_merged, like merged_from.
	plain, err := svc.List(ctx, graph.ListParams{
		ProjectID: projectID, IDs: []uuid.UUID{deleted}, Limit: 100,
	})
	require.NoError(t, err)
	assert.Empty(t, plain.UnrenderableIDs)
}

// TestRepairRelationshipEndpointsRepointsAndFoldsDuplicates pins the one-shot
// repair under the tombstone-exempt head index (00354): a dangling endpoint is
// repointed to the live canonical, a repoint that would land on a key another
// live head already holds is folded — the head on the destination key is retired
// with a tombstone and the dangling row is repointed onto it, so the duplicate
// pair becomes one live edge — an endpoint with no ledger target is counted
// unresolved, and a dry run reports the same plan without writing.
//
// The fixture is paged two rows at a time, and a later page's duplicate targets a
// key the FIRST page claimed, so the fold bookkeeping has to carry across
// batches: were an earlier repoint forgotten, that page would issue an UPDATE
// onto a key a live head already holds. The fold also has to retire a row this
// run repointed itself on an earlier page, which is the case a "skip the
// incumbent" shortcut would miss.
func TestRepairRelationshipEndpointsRepointsAndFoldsDuplicates(t *testing.T) {
	ctx, db, repo, svc, projectID := setupProvenanceTest(t)

	srcBranch := &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "rel-endpoint-repair"}
	require.NoError(t, repo.CreateBranch(ctx, srcBranch))

	subject := seedObject(t, ctx, svc, projectID, "Product", "repair-subject", "Subject", nil)
	repointedTarget := seedObject(t, ctx, svc, projectID, "Organization", "repair-a", "Repair A", nil)
	collidingTarget := seedObject(t, ctx, svc, projectID, "Organization", "repair-b", "Repair B", nil)

	absorbedA := seedAbsorbedBranchObject(t, ctx, db, projectID, srcBranch.ID,
		"Organization", "repair-a", "Repair A", repointedTarget)
	absorbedB := seedAbsorbedBranchObject(t, ctx, db, projectID, srcBranch.ID,
		"Organization", "repair-b", "Repair B", collidingTarget)
	// A second branch-local duplicate of Repair A, so two dangling rows target the
	// same live key: the first repoint claims it, the second is a fold.
	absorbedD := seedAbsorbedBranchObject(t, ctx, db, projectID, srcBranch.ID,
		"Organization", "repair-d", "Repair A again", repointedTarget)
	// No object and no ledger pointer anywhere: the ledger cannot repair this one.
	orphan := uuid.New()

	// Ascending ids fix the page order the counting depends on: rows 1-2 are page
	// one, rows 3-4 page two, row 5 page three.
	edgeIDs := []uuid.UUID{
		uuid.MustParse("00000000-0000-4000-8000-000000000001"),
		uuid.MustParse("00000000-0000-4000-8000-000000000002"),
		uuid.MustParse("00000000-0000-4000-8000-000000000003"),
		uuid.MustParse("00000000-0000-4000-8000-000000000004"),
		uuid.MustParse("00000000-0000-4000-8000-000000000005"),
	}
	canonIDs := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	// 1: repointable. 2: already-correct head row 3 duplicates. 3: folds into row
	// 2. 4: duplicates the key row 1 claimed. 5: orphan.
	seedRelHead(t, ctx, db, projectID, edgeIDs[0], canonIDs[0], subject, absorbedA,
		nil, "made_by", `{}`, []byte("repair-a"))
	seedRelHead(t, ctx, db, projectID, edgeIDs[1], canonIDs[1], subject, collidingTarget,
		nil, "made_by", `{}`, []byte("repair-correct"))
	seedRelHead(t, ctx, db, projectID, edgeIDs[2], canonIDs[2], subject, absorbedB,
		nil, "made_by", `{}`, []byte("repair-b"))
	seedRelHead(t, ctx, db, projectID, edgeIDs[3], canonIDs[3], subject, absorbedD,
		nil, "made_by", `{}`, []byte("repair-d"))
	seedRelHead(t, ctx, db, projectID, edgeIDs[4], canonIDs[4], subject, orphan,
		nil, "mentions", `{}`, []byte("repair-orphan"))

	dry, err := repo.RepairRelationshipEndpoints(ctx, projectID, true, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(5), dry.Scanned)
	assert.Equal(t, int64(1), dry.Repointed)
	assert.Equal(t, int64(2), dry.Folded)
	assert.Equal(t, int64(1), dry.Unresolved, "an endpoint with no ledger target is reported, not hidden")

	// A dry run writes nothing.
	var before uuid.UUID
	require.NoError(t, db.NewRaw(`
		SELECT dst_id FROM kb.graph_relationships
		WHERE project_id = ? AND id = ?`,
		projectID, edgeIDs[0]).Scan(ctx, &before))
	assert.Equal(t, absorbedA, before)

	applied, err := repo.RepairRelationshipEndpoints(ctx, projectID, false, 2)
	require.NoError(t, err)
	assert.Equal(t, dry.Scanned, applied.Scanned)
	assert.Equal(t, dry.Repointed, applied.Repointed)
	assert.Equal(t, dry.Folded, applied.Folded)
	assert.Equal(t, dry.Unresolved, applied.Unresolved)

	var colliding, crossBatch, orphanDst, retiredRepoint uuid.UUID
	require.NoError(t, db.NewRaw(`
		SELECT dst_id FROM kb.graph_relationships
		WHERE project_id = ? AND id = ?`,
		projectID, edgeIDs[2]).Scan(ctx, &colliding))
	require.NoError(t, db.NewRaw(`
		SELECT dst_id FROM kb.graph_relationships
		WHERE project_id = ? AND id = ?`,
		projectID, edgeIDs[3]).Scan(ctx, &crossBatch))
	require.NoError(t, db.NewRaw(`
		SELECT dst_id FROM kb.graph_relationships
		WHERE project_id = ? AND id = ?`,
		projectID, edgeIDs[4]).Scan(ctx, &orphanDst))
	require.NoError(t, db.NewRaw(`
		SELECT dst_id FROM kb.graph_relationships
		WHERE project_id = ? AND canonical_id = ? AND supersedes_id IS NULL`,
		projectID, canonIDs[0]).Scan(ctx, &retiredRepoint))
	assert.Equal(t, repointedTarget, retiredRepoint,
		"the retired head keeps the endpoint it had on the key the fold freed")
	assert.Equal(t, collidingTarget, colliding, "the folding duplicate takes the destination key")
	assert.Equal(t, repointedTarget, crossBatch,
		"a key claimed on an earlier page is folded, not taken twice")
	assert.Equal(t, orphan, orphanDst, "an unresolvable edge is left exactly as it was")

	// The rows that held the two destination keys are retired with a tombstone
	// version of their own chain, marked with the fold reason.
	for _, canon := range []uuid.UUID{canonIDs[0], canonIDs[1]} {
		var head struct {
			DeletedAt *time.Time
			Reason    *string
		}
		require.NoError(t, db.NewRaw(`
			SELECT deleted_at, delete_reason FROM kb.graph_relationships
			WHERE project_id = ? AND canonical_id = ? AND supersedes_id IS NULL`,
			projectID, canon).Scan(ctx, &head.DeletedAt, &head.Reason))
		assert.NotNil(t, head.DeletedAt, "the retired duplicate must end its chain in a tombstone")
		require.NotNil(t, head.Reason)
		assert.Contains(t, *head.Reason, "folded", "the fold is auditable from the tombstone")
	}

	// One live head per destination key, and the lost row is not live anywhere.
	for _, dst := range []uuid.UUID{collidingTarget, repointedTarget} {
		var live int
		require.NoError(t, db.NewRaw(`
			SELECT count(*) FROM kb.graph_relationships
			WHERE project_id = ? AND branch_id IS NULL AND type = 'made_by'
			  AND src_id = ? AND dst_id = ? AND supersedes_id IS NULL
			  AND deleted_at IS NULL`,
			projectID, subject, dst).Scan(ctx, &live))
		assert.Equal(t, 1, live, "a fold must leave exactly one live head on the key")
	}

	// Re-running is safe and idempotent: the repointed rows resolve to themselves
	// and the fold leaves no live duplicate behind.
	again, err := repo.RepairRelationshipEndpoints(ctx, projectID, false, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(3), again.Scanned)
	assert.Zero(t, again.Repointed)
	assert.Zero(t, again.Folded)
	assert.Equal(t, int64(1), again.Unresolved)
}
