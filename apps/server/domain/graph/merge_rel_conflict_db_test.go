package graph_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// recordingBranchStore records the branches a merge stamped merged, so a test
// can observe whether a merge closed its source branch without reaching into
// the real branches store.
type recordingBranchStore struct {
	merged []string
}

func (s *recordingBranchStore) SetMergedAt(_ context.Context, branchID string, _ time.Time) error {
	s.merged = append(s.merged, branchID)
	return nil
}

// conflictMergeFixture places one relationship with the same canonical id and
// the same endpoints on main, the source branch and the target branch, with
// different properties, so the merge classifies it as a conflict. It returns a
// service wired to a recording branch store plus the ids the assertions read.
func conflictMergeFixture(t *testing.T) (
	ctx context.Context,
	db bun.IDB,
	svc *graph.Service,
	store *recordingBranchStore,
	projectID uuid.UUID,
	srcBranch *graph.Branch,
	tgtBranch *graph.Branch,
	canonicalID uuid.UUID,
) {
	t.Helper()
	ctx, db, repo, _, projectID := setupProvenanceTest(t)

	srcBranch = &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "rel-conflict-src"}
	require.NoError(t, repo.CreateBranch(ctx, srcBranch))
	tgtBranch = &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "rel-conflict-tgt"}
	require.NoError(t, repo.CreateBranch(ctx, tgtBranch))

	canonicalID = uuid.New()
	srcID, dstID := uuid.New(), uuid.New()

	// main/base: {"note":"base"}
	seedRelHead(t, ctx, db, projectID, uuid.New(), canonicalID, srcID, dstID, nil,
		"rel_conflict", `{"confidence":"main","note":"base"}`, []byte("rel-conflict-main-hash"))
	// source branch: introduces a differing "confidence".
	seedRelHead(t, ctx, db, projectID, uuid.New(), canonicalID, srcID, dstID, &srcBranch.ID,
		"rel_conflict", `{"confidence":"low","note":"base","src_only":"s"}`, []byte("rel-conflict-src-hash"))
	// target branch: the other side of the same conflict.
	seedRelHead(t, ctx, db, projectID, uuid.New(), canonicalID, srcID, dstID, &tgtBranch.ID,
		"rel_conflict", `{"confidence":"high","note":"base"}`, []byte("rel-conflict-tgt-hash"))

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store = &recordingBranchStore{}
	svc = graph.NewService(repo, log, nil, nil, nil, nil, nil, graph.NoopEventSink{}, store, nil)
	return ctx, db, svc, store, projectID, srcBranch, tgtBranch, canonicalID
}

// readRelHead returns the target branch's HEAD properties and version for the
// canonical relationship.
func readRelHead(t *testing.T, ctx context.Context, db bun.IDB, projectID uuid.UUID, branchID *uuid.UUID, canonicalID uuid.UUID) (string, int) {
	t.Helper()
	var props string
	var version int
	require.NoError(t, db.NewRaw(`
		SELECT properties::text, version FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NOT DISTINCT FROM ? AND canonical_id = ?
		  AND supersedes_id IS NULL`,
		projectID, branchID, canonicalID).Scan(ctx, &props, &version))
	return props, version
}

// TestMergeRelationshipConflictResolvesOnTarget is the regression test for
// #2042: a relationship with the same key on both branches and different
// properties used to match no case in applyMerge's relationship switch and be
// dropped silently while the response reported it as merged. Under a resolving
// strategy the resolved version must land on the target branch, and the
// resolved edge must no longer keep the source branch open.
func TestMergeRelationshipConflictResolvesOnTarget(t *testing.T) {
	ctx, db, svc, store, projectID, srcBranch, tgtBranch, canonicalID := conflictMergeFixture(t)

	resp, err := svc.MergeBranch(ctx, projectID, &tgtBranch.ID, &graph.BranchMergeRequest{
		SourceBranchID: srcBranch.ID,
		Execute:        true,
		Policy:         "mine_no_sim", // CanonicalConflictAction = overwrite (source wins)
	})
	require.NoError(t, err)

	require.NotNil(t, resp.RelationshipsConflictCount)
	assert.Equal(t, 1, *resp.RelationshipsConflictCount, "the edge must be classified as a conflict")
	assert.True(t, resp.Applied)
	assert.Equal(t, 0, resp.LeftForReviewCount, "an overwrite-resolved relationship is not left for review")
	assert.Equal(t, 1, resp.ResolvedCount, "a resolved relationship conflict counts as resolved")

	var resolution string
	for _, sum := range resp.Relationships {
		if sum.CanonicalID == canonicalID {
			resolution = sum.Resolution
		}
	}
	assert.Equal(t, "overwritten", resolution, "the merge plan must label the resolved relationship")

	// The resolved version — the source's winning properties — must be on the
	// target branch as a new HEAD version, not silently dropped.
	props, version := readRelHead(t, ctx, db, projectID, &tgtBranch.ID, canonicalID)
	assert.JSONEq(t, `{"confidence":"low","note":"base","src_only":"s"}`, props,
		"the resolved relationship must land on the target branch")
	assert.Equal(t, 2, version, "resolution must write a new version, not a no-op")

	// A relationship conflict the strategy resolved no longer keeps the branch
	// open; before #2042 every relationship conflict blocked the close.
	assert.Equal(t, []string{srcBranch.ID.String()}, store.merged,
		"a fully resolved merge must stamp the source branch merged")
	assert.True(t, resp.SourceBranchMerged)
}

// TestMergeRelationshipConflictLeftForReview pins the other half of #2042: when
// the strategy cannot resolve a relationship conflict (preserve_target), the
// edge must be counted as left for review, excluded from the merged count and
// named in the plan — never written and never reported as merged.
func TestMergeRelationshipConflictLeftForReview(t *testing.T) {
	ctx, db, svc, store, projectID, srcBranch, tgtBranch, canonicalID := conflictMergeFixture(t)

	resp, err := svc.MergeBranch(ctx, projectID, &tgtBranch.ID, &graph.BranchMergeRequest{
		SourceBranchID: srcBranch.ID,
		Execute:        true,
		Policy:         "partial", // CanonicalConflictAction = preserve_target
	})
	require.NoError(t, err)

	require.NotNil(t, resp.RelationshipsConflictCount)
	assert.Equal(t, 1, *resp.RelationshipsConflictCount)
	assert.Equal(t, 1, resp.LeftForReviewCount,
		"an unresolvable relationship conflict must be left for review, not counted as merged")
	assert.Equal(t, 1, resp.SkippedCount)
	assert.Equal(t, 0, resp.ResolvedCount)
	assert.False(t, resp.SourceBranchMerged, "a partial merge keeps the source branch open")
	assert.Empty(t, store.merged)

	var resolution string
	for _, sum := range resp.Relationships {
		if sum.CanonicalID == canonicalID {
			resolution = sum.Resolution
		}
	}
	assert.Equal(t, "skipped", resolution)

	// Nothing was written: the target keeps its own HEAD.
	props, version := readRelHead(t, ctx, db, projectID, &tgtBranch.ID, canonicalID)
	assert.JSONEq(t, `{"confidence":"high","note":"base"}`, props)
	assert.Equal(t, 1, version)
}
