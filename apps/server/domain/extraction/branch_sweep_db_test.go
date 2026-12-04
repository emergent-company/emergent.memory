package extraction

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/notifications"
)

// TestBranchSweepReapsStaleBranches pins that the retention sweep soft-deletes a
// stale unmerged extraction branch's objects and relationships and removes the
// branch, while leaving a fresh branch and non-extraction branches alone.
func TestBranchSweepReapsStaleBranches(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)
	projectID := seedEmbeddingProject(t, ctx, db)

	branch := func(origin string, createdAgo time.Duration) string {
		id := uuid.NewString()
		_, err := db.NewRaw(`INSERT INTO kb.branches (id, project_id, name, origin, created_at)
			VALUES (?, ?, ?, ?, now() - (? * interval '1 second'))`, id, projectID, "b-"+id[:8], origin, createdAgo.Seconds()).Exec(ctx)
		require.NoError(t, err)
		return id
	}
	object := func(branchID string) string {
		id := uuid.NewString()
		_, err := db.NewRaw(`INSERT INTO kb.graph_objects
			(id, project_id, canonical_id, version, type, name, status, properties, labels, branch_id, created_at, updated_at)
			VALUES (?, ?, ?, 1, 'Thing', ?, 'active', '{}'::jsonb, '{}'::text[], ?, now(), now())`,
			id, projectID, id, "obj-"+id[:8], branchID).Exec(ctx)
		require.NoError(t, err)
		return id
	}
	relationship := func(branchID, srcID, dstID string) string {
		id := uuid.NewString()
		_, err := db.NewRaw(`INSERT INTO kb.graph_relationships
			(id, project_id, canonical_id, version, type, src_id, dst_id, properties, branch_id, created_at)
			VALUES (?, ?, ?, 1, 'RELATES_TO', ?, ?, '{}'::jsonb, ?, now())`,
			id, projectID, id, srcID, dstID, branchID).Exec(ctx)
		require.NoError(t, err)
		return id
	}

	stale := branch("extraction", 2*time.Hour)
	staleObj := object(stale)
	staleRel := relationship(stale, staleObj, staleObj)

	fresh := branch("extraction", time.Minute)
	_ = object(fresh)

	manual := branch("manual", 2*time.Hour)
	_ = object(manual)

	worker := NewBranchSweepWorker(db, quietLogger(), &BranchSweepConfig{
		Interval:  time.Minute,
		Retention: time.Hour,
	})

	res, err := worker.Sweep(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, res.BranchesReaped, "only the stale extraction branch is reaped")
	require.Equal(t, 1, res.ObjectsDeleted)
	require.Equal(t, 1, res.RelationshipsDeleted)

	// Stale branch row is gone and its object soft-deleted + branch_id cleared.
	var branchCount int
	require.NoError(t, db.NewRaw(`SELECT count(*) FROM kb.branches WHERE id = ?`, stale).Scan(ctx, &branchCount))
	require.Equal(t, 0, branchCount)

	var deletedAt *time.Time
	var objBranchID *string
	require.NoError(t, db.NewRaw(`SELECT deleted_at, branch_id FROM kb.graph_objects WHERE id = ?`, staleObj).Scan(ctx, &deletedAt, &objBranchID))
	require.NotNil(t, deletedAt, "stale branch object must be soft-deleted")
	require.Nil(t, objBranchID, "soft-deleted object must have its branch_id cleared")

	var relDeletedAt *time.Time
	require.NoError(t, db.NewRaw(`SELECT deleted_at FROM kb.graph_relationships WHERE id = ?`, staleRel).Scan(ctx, &relDeletedAt))
	require.NotNil(t, relDeletedAt, "stale branch relationship must be soft-deleted")

	// Fresh extraction branch and the manual branch are untouched.
	var kept int
	require.NoError(t, db.NewRaw(`SELECT count(*) FROM kb.branches WHERE id = ? OR id = ?`, fresh, manual).Scan(ctx, &kept))
	require.Equal(t, 2, kept)
}

// TestBranchSweepNonPositiveRetentionDisabled pins that a non-positive retention
// disables the sweep (nothing is reaped).
func TestBranchSweepNonPositiveRetentionDisabled(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)
	projectID := seedEmbeddingProject(t, ctx, db)

	id := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.branches (id, project_id, name, origin, created_at)
		VALUES (?, ?, ?, 'extraction', now() - interval '2 hours')`, id, projectID, "stale").Exec(ctx)
	require.NoError(t, err)

	worker := NewBranchSweepWorker(db, quietLogger(), &BranchSweepConfig{Interval: time.Minute, Retention: 0})
	res, err := worker.Sweep(ctx)
	require.NoError(t, err)
	require.Zero(t, res.BranchesReaped)

	var count int
	require.NoError(t, db.NewRaw(`SELECT count(*) FROM kb.branches WHERE id = ?`, id).Scan(ctx, &count))
	require.Equal(t, 1, count, "non-positive retention must reap nothing")
}

// TestBranchSweepSkipsMergedBranch pins the TOCTOU guard: a branch that was
// merged (merged_at set) after the candidate list was read is left untouched by
// reapBranch — its objects stay live and the branch row survives.
func TestBranchSweepSkipsMergedBranch(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)
	projectID := seedEmbeddingProject(t, ctx, db)

	merged := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.branches (id, project_id, name, origin, created_at, merged_at)
		VALUES (?, ?, ?, 'extraction', now() - interval '2 hours', now() - interval '1 hour')`, merged, projectID, "merged-branch").Exec(ctx)
	require.NoError(t, err)

	objID := uuid.NewString()
	_, err = db.NewRaw(`INSERT INTO kb.graph_objects
		(id, project_id, canonical_id, version, type, name, status, properties, labels, branch_id, created_at, updated_at)
		VALUES (?, ?, ?, 1, 'Thing', ?, 'active', '{}'::jsonb, '{}'::text[], ?, now(), now())`,
		objID, projectID, objID, "merged-obj", merged).Exec(ctx)
	require.NoError(t, err)

	worker := NewBranchSweepWorker(db, quietLogger(), &BranchSweepConfig{Interval: time.Minute, Retention: time.Hour})
	_, _, reaped, err := worker.reapBranch(ctx, merged)
	require.NoError(t, err)
	require.False(t, reaped, "a merged branch must not be reaped")

	var deletedAt *time.Time
	require.NoError(t, db.NewRaw(`SELECT deleted_at FROM kb.graph_objects WHERE id = ?`, objID).Scan(ctx, &deletedAt))
	require.Nil(t, deletedAt, "merged branch object must stay live")

	var branchCount int
	require.NoError(t, db.NewRaw(`SELECT count(*) FROM kb.branches WHERE id = ?`, merged).Scan(ctx, &branchCount))
	require.Equal(t, 1, branchCount, "merged branch row must survive")
}

// TestBranchSweepResolvesReviewReadyRows pins the hole this sweep left: it
// deletes a branch but never touched the review-ready rows naming it, so those
// rows kept demanding action for a branch nobody could review again (405 of 757
// unresolved review-ready rows in one deployment). The resolve now happens in
// the same transaction as the removal.
func TestBranchSweepResolvesReviewReadyRows(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)
	projectID := seedEmbeddingProject(t, ctx, db)

	userID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO core.user_profiles (id, zitadel_user_id, display_name, created_at, updated_at)
		VALUES (?, ?, 'Ada', now(), now())`, userID, "zitadel-"+userID).Exec(ctx)
	require.NoError(t, err)

	branchID := uuid.NewString()
	_, err = db.NewRaw(`INSERT INTO kb.branches (id, project_id, name, origin, created_at)
		VALUES (?, ?, ?, 'extraction', now() - interval '2 hours')`,
		branchID, projectID, "stale-with-row").Exec(ctx)
	require.NoError(t, err)

	notificationID := uuid.NewString()
	_, err = db.NewRaw(`INSERT INTO kb.notifications
		(id, project_id, user_id, title, message, requires_action, related_resource_type, related_resource_id, event_key)
		VALUES (?, ?, ?, 'Review extraction results', 'review', true, 'graph_branch', ?, 'extraction.review_ready')`,
		notificationID, projectID, userID, branchID).Exec(ctx)
	require.NoError(t, err)

	log := quietLogger()
	svc := notifications.NewService(notifications.NewRepository(db, log), nil, log)
	worker := NewBranchSweepWorker(db, log, &BranchSweepConfig{Interval: time.Minute, Retention: time.Hour})
	worker.notifications = svc

	res, err := worker.Sweep(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, res.BranchesReaped)

	var status *string
	require.NoError(t, db.NewRaw(`SELECT action_status FROM kb.notifications WHERE id = ?`, notificationID).Scan(ctx, &status))
	require.NotNil(t, status, "a reaped branch must not leave its review-ready row unresolved")
	require.Equal(t, "resolved", *status)
}

// failingBranchResolver stands in for a notifications outage.
type failingBranchResolver struct{}

func (failingBranchResolver) ResolveByBranchTx(context.Context, bun.IDB, string, string) error {
	return errors.New("notifications unavailable")
}

// TestBranchSweepKeepsBranchWhenResolveFails pins that the resolve is inside the
// removal transaction: if notifications cannot be updated the branch survives and
// the next pass retries, rather than the branch vanishing while its row still
// demands action.
func TestBranchSweepKeepsBranchWhenResolveFails(t *testing.T) {
	ctx, db := openEmbeddingWorkerTestDB(t)
	projectID := seedEmbeddingProject(t, ctx, db)

	branchID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.branches (id, project_id, name, origin, created_at)
		VALUES (?, ?, ?, 'extraction', now() - interval '2 hours')`,
		branchID, projectID, "stale-resolve-fails").Exec(ctx)
	require.NoError(t, err)

	worker := NewBranchSweepWorker(db, quietLogger(), &BranchSweepConfig{Interval: time.Minute, Retention: time.Hour})
	worker.notifications = failingBranchResolver{}

	res, err := worker.Sweep(ctx)
	require.NoError(t, err, "a resolve failure is logged and the pass continues")
	require.Zero(t, res.BranchesReaped)

	var count int
	require.NoError(t, db.NewRaw(`SELECT count(*) FROM kb.branches WHERE id = ?`, branchID).Scan(ctx, &count))
	require.Equal(t, 1, count, "a failed resolve must roll the removal back for the next pass")
}
