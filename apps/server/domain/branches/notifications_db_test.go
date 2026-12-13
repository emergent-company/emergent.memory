package branches

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// recordingBranchResolver records the (project, branch) pairs a deleted branch
// reported, and can fail so the best-effort path is exercised.
type recordingBranchResolver struct {
	calls [][2]string
	err   error
}

func (r *recordingBranchResolver) ResolveByBranch(_ context.Context, projectID, branchID string) error {
	r.calls = append(r.calls, [2]string{projectID, branchID})
	return r.err
}

// TestDeleteResolvesBranchNotifications pins the deletion half of the
// review-ready lifecycle. Merge already resolved the rows for a branch that
// closed; deletion had no resolver at all, so 405 of 757 unresolved review-ready
// rows in one deployment pointed at branches that no longer existed. A deleted
// branch leaves nothing to review, and the resolve is best-effort: a
// notifications failure must never fail the delete.
func TestDeleteResolvesBranchNotifications(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "branches_delete_notify")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID, projectID := uuid.NewString(), uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?, 'Branch Notify Org', now(), now())`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?, 'Branch Notify Project', ?, now(), now())`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	rec := &recordingBranchResolver{}
	svc := newService(serviceParams{Store: NewStore(db), Notifications: rec})

	created, err := svc.Create(ctx, &CreateBranchRequest{ProjectID: &projectID, Name: "extraction/delete-me"})
	require.NoError(t, err)
	require.NoError(t, svc.Delete(ctx, created.ID, projectID))
	require.Equal(t, [][2]string{{projectID, created.ID}}, rec.calls,
		"deleting a branch must resolve its review-ready rows")

	// A resolver failure is swallowed: the delete already committed.
	other, err := svc.Create(ctx, &CreateBranchRequest{ProjectID: &projectID, Name: "extraction/delete-me-too"})
	require.NoError(t, err)
	svc.notifications = &recordingBranchResolver{err: errors.New("notifications down")}
	require.NoError(t, svc.Delete(ctx, other.ID, projectID))

	// A service without a resolver still deletes.
	plain := NewService(NewStore(db))
	orphan, err := plain.Create(ctx, &CreateBranchRequest{ProjectID: &projectID, Name: "extraction/no-resolver"})
	require.NoError(t, err)
	require.NoError(t, plain.Delete(ctx, orphan.ID, projectID))
}
