package graph_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/branches"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TestExtractionBacklogCountsOnlyPendingExtractionBranches is the regression
// test for #496: a project whose extraction ran with auto-merge off has all of
// its objects on unmerged extraction branches, so default graph reads (main
// graph only) report nothing. The backlog must count those objects, ignore
// merged/agent/manual branches, and expose the stranded state.
func TestExtractionBacklogCountsOnlyPendingExtractionBranches(t *testing.T) {
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "extractionbacklog")
	t.Cleanup(testDB.Close)
	db := testDB.GetDB()

	orgID := uuid.NewString()
	require.NoError(t, testutil.CreateTestOrganization(ctx, db, orgID, "Backlog Org"))
	projectID := uuid.NewString()
	require.NoError(t, testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Backlog Project",
	}, testutil.AdminUser.ID))

	pid := uuid.MustParse(projectID)
	repo := graph.NewRepository(db, slog.Default(), testDB.Config)
	svc := graph.NewService(repo, slog.Default(), nil, nil, nil, nil, nil, nil, nil, nil)

	makeBranch := func(name, origin string, merged bool) *graph.Branch {
		b := &graph.Branch{ID: uuid.New(), ProjectID: pid, Name: name, Origin: origin, CreatedAt: time.Now().UTC()}
		if merged {
			at := time.Now().UTC().Add(-time.Hour)
			b.MergedAt = &at
		}
		require.NoError(t, repo.CreateBranch(ctx, b))
		return b
	}

	pendingBranch := makeBranch("extraction/doc-a/job-1", "extraction", false)
	mergedBranch := makeBranch("extraction/doc-b/job-2", "extraction", true)
	agentBranch := makeBranch("agent/run-3", "agent", false)

	createOn := func(key string, branchID *uuid.UUID) *graph.GraphObjectResponse {
		k := key
		obj, err := svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{
			Type:     "BenchEntity",
			Key:      &k,
			BranchID: branchID,
		}, nil)
		require.NoError(t, err)
		return obj
	}

	// Two live objects on the pending branch; one on the already-merged branch
	// and one on an agent branch (neither is extraction backlog); one on main so
	// default reads are not empty.
	objA := createOn("pending-a", &pendingBranch.ID)
	objB := createOn("pending-b", &pendingBranch.ID)
	createOn("merged", &mergedBranch.ID)
	createOn("agent-owned", &agentBranch.ID)
	createOn("main-visible", nil)

	// One live relationship on the pending branch.
	_, err := db.ExecContext(ctx, `
		INSERT INTO kb.graph_relationships
			(id, project_id, type, src_id, dst_id, properties, canonical_id, version, branch_id)
		VALUES (?, ?, 'RelatedTo', ?, ?, '{}'::jsonb, ?, 1, ?)
	`, uuid.New(), pid, objA.CanonicalID, objB.CanonicalID, uuid.New(), pendingBranch.ID)
	require.NoError(t, err)

	backlog, err := svc.ExtractionBacklog(ctx, pid)
	require.NoError(t, err)

	require.Equal(t, 1, backlog.BranchCount, "only the unmerged extraction branch is pending")
	require.Equal(t, 2, backlog.ObjectCount, "both live objects on the pending branch count")
	require.Equal(t, 1, backlog.RelationshipCount, "the relationship on the pending branch counts")
	require.Equal(t, 1, backlog.MainGraphObjectCount, "the main-graph object is what default reads see")
	require.False(t, backlog.Stranded, "main graph is not empty")
	require.Len(t, backlog.Branches, 1)
	require.Equal(t, pendingBranch.ID, backlog.Branches[0].ID)
}

// TestMergeExtractionBacklogDryRunTouchesNothing pins the safety default: a
// request without execute=true reports what would be merged and leaves the
// branch and its objects untouched. This is the "one-click preview" half of the
// acceptance criteria — merging must be an explicit second step.
func TestMergeExtractionBacklogDryRunTouchesNothing(t *testing.T) {
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "extractionbacklogmerge")
	t.Cleanup(testDB.Close)
	db := testDB.GetDB()

	orgID := uuid.NewString()
	require.NoError(t, testutil.CreateTestOrganization(ctx, db, orgID, "Backlog Merge Org"))
	projectID := uuid.NewString()
	require.NoError(t, testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Backlog Merge Project",
	}, testutil.AdminUser.ID))

	pid := uuid.MustParse(projectID)
	repo := graph.NewRepository(db, slog.Default(), testDB.Config)
	svc := graph.NewService(repo, slog.Default(), nil, nil, nil, nil, nil, nil, nil, nil)

	branch := &graph.Branch{ID: uuid.New(), ProjectID: pid, Name: "extraction/doc/job", Origin: "extraction", CreatedAt: time.Now().UTC()}
	require.NoError(t, repo.CreateBranch(ctx, branch))
	k := "dry-run-object"
	_, err := svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{
		Type: "BenchEntity", Key: &k, BranchID: &branch.ID,
	}, nil)
	require.NoError(t, err)

	resp, err := svc.MergeExtractionBacklog(ctx, pid, &graph.ExtractionBacklogMergeRequest{})
	require.NoError(t, err)

	require.True(t, resp.DryRun, "an unset execute must be a dry run")
	require.Equal(t, 1, resp.BranchesTotal)
	require.Equal(t, 1, resp.BranchesProcessed)
	require.Equal(t, 0, resp.BranchesClosed, "a dry run closes nothing")
	require.Equal(t, 1, resp.BranchesRemaining, "a dry run leaves every branch pending")
	require.Equal(t, "partial", resp.Policy, "the project default merge policy is used")
	require.Len(t, resp.Results, 1)
	require.Empty(t, resp.Results[0].Error)
	require.NotNil(t, resp.Results[0].Result)
	require.False(t, resp.Results[0].Closed, "a dry run does not close the branch")

	// The branch is still open and still pending.
	after, err := svc.ExtractionBacklog(ctx, pid)
	require.NoError(t, err)
	require.Equal(t, 1, after.BranchCount)
	require.Equal(t, 1, after.ObjectCount)
}

// TestMergeExtractionBacklogUsesRequestedPolicyAndClosesBranches is the
// regression test for #1844: the backlog merge used to hardcode "partial", the
// one preset that leaves every canonical conflict for review and therefore never
// stamps a branch merged. The same branch that stays open under "partial" must
// close under a resolving policy, and the response must say so per branch.
func TestMergeExtractionBacklogUsesRequestedPolicyAndClosesBranches(t *testing.T) {
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "extractionbacklogpolicy")
	t.Cleanup(testDB.Close)
	db := testDB.GetDB()

	orgID := uuid.NewString()
	require.NoError(t, testutil.CreateTestOrganization(ctx, db, orgID, "Backlog Policy Org"))
	projectID := uuid.NewString()
	require.NoError(t, testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Backlog Policy Project",
	}, testutil.AdminUser.ID))

	pid := uuid.MustParse(projectID)
	repo := graph.NewRepository(db, slog.Default(), testDB.Config)
	svc := graph.NewService(repo, slog.Default(), nil, nil, nil, nil, nil, nil, branches.NewStore(db), nil)

	name := "Barry Farber"
	key := "barry-farber"
	_, err := svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{
		Type: "Person", Key: &key, Name: &name,
		Properties: map[string]any{"name": name, "role": "radio host"},
	}, nil)
	require.NoError(t, err)

	branch := &graph.Branch{ID: uuid.New(), ProjectID: pid, Name: "extraction/doc/job", Origin: "extraction", CreatedAt: time.Now().UTC()}
	require.NoError(t, repo.CreateBranch(ctx, branch))
	_, err = svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{
		Type: "Person", Key: &key, Name: &name, BranchID: &branch.ID,
		Properties: map[string]any{"name": name, "role": "author"},
	}, nil)
	require.NoError(t, err)

	// "partial" applies the clean subset but leaves the canonical conflict for
	// review, so the branch stays open — the livelock #1844 reports.
	partial, err := svc.MergeExtractionBacklog(ctx, pid, &graph.ExtractionBacklogMergeRequest{
		Execute: true,
		Policy:  "partial",
	})
	require.NoError(t, err)
	require.Equal(t, "partial", partial.Policy)
	require.Equal(t, 0, partial.BranchesClosed, "partial never closes a conflicting branch")
	require.Len(t, partial.Results, 1)
	require.False(t, partial.Results[0].Closed)
	require.Equal(t, 1, partial.BranchesRemaining, "a branch that did not close still counts as remaining")
	require.Nil(t, branchMergedAt(t, ctx, db, branch.ID))

	// A resolving policy on the same branch must close it and say so.
	merged, err := svc.MergeExtractionBacklog(ctx, pid, &graph.ExtractionBacklogMergeRequest{
		Execute: true,
		Policy:  "mine_no_sim",
	})
	require.NoError(t, err)
	require.Equal(t, 1, merged.BranchesProcessed)
	require.Equal(t, 1, merged.BranchesClosed)
	require.Len(t, merged.Results, 1)
	require.True(t, merged.Results[0].Closed, "the branch must be reported closed")
	require.NotNil(t, merged.Results[0].Result)
	require.True(t, merged.Results[0].Result.SourceBranchMerged)
	require.Equal(t, 0, merged.BranchesRemaining)
	require.NotNil(t, branchMergedAt(t, ctx, db, branch.ID), "a closed branch is stamped merged_at")

	after, err := svc.ExtractionBacklog(ctx, pid)
	require.NoError(t, err)
	require.Equal(t, 0, after.BranchCount, "the drained branch left the backlog")
}

// TestMergeExtractionBacklogDefaultsToProjectMergePolicy pins the second half of
// #1844's first defect: when the request names no policy the endpoint must use
// the project's configured pipeline merge policy, not a literal "partial".
func TestMergeExtractionBacklogDefaultsToProjectMergePolicy(t *testing.T) {
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "extractionbacklogdefault")
	t.Cleanup(testDB.Close)
	db := testDB.GetDB()

	orgID := uuid.NewString()
	require.NoError(t, testutil.CreateTestOrganization(ctx, db, orgID, "Backlog Default Org"))
	projectID := uuid.NewString()
	require.NoError(t, testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Backlog Default Project",
	}, testutil.AdminUser.ID))
	pid := uuid.MustParse(projectID)

	_, err := db.NewRaw(
		`UPDATE kb.projects SET pipeline_mode = 'auto', pipeline_policy = ?::jsonb WHERE id = ?`,
		`{"merge":{"policy":"newest"}}`, pid,
	).Exec(ctx)
	require.NoError(t, err)

	repo := graph.NewRepository(db, slog.Default(), testDB.Config)
	svc := graph.NewService(repo, slog.Default(), nil, nil, nil, nil, nil, nil, branches.NewStore(db), nil)

	branch := &graph.Branch{ID: uuid.New(), ProjectID: pid, Name: "extraction/doc/job", Origin: "extraction", CreatedAt: time.Now().UTC()}
	require.NoError(t, repo.CreateBranch(ctx, branch))
	k := "project-policy-object"
	_, err = svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{
		Type: "BenchEntity", Key: &k, BranchID: &branch.ID,
	}, nil)
	require.NoError(t, err)

	resp, err := svc.MergeExtractionBacklog(ctx, pid, &graph.ExtractionBacklogMergeRequest{})
	require.NoError(t, err)
	require.Equal(t, "newest", resp.Policy, "the project's merge.policy is the default, not partial")
}
