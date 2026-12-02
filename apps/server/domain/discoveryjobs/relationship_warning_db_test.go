package discoveryjobs

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestRelationshipWarningSurvivesCompletion pins the ordering the Schema page
// depends on: a relationship phase that lost edges is recorded on the job before
// the completion write, and the completion write does not clear it.
//
// Both writes are status-fenced in opposite directions — UpdateProgress refuses a
// terminal job, MarkCompleted refuses a terminal job — so the window in which a
// warning can be recorded is exactly "before MarkCompleted". Getting the order
// wrong silently loses the warning on a job that still reports `completed`, which
// is the reported symptom: a run that discovered no relationships presented as a
// clean success.
func TestRelationshipWarningSurvivesCompletion(t *testing.T) {
	ctx := context.Background()
	testDB := testdb.SetupTestDBOrFail(t, ctx, "discoveryjobs_warning")
	t.Cleanup(testDB.Close)
	db := testDB.DB

	orgID := uuid.NewString()
	projectID := uuid.New()
	_, err := db.NewRaw(
		`INSERT INTO kb.orgs (id, name, created_at, updated_at) VALUES (?, 'T', now(), now())`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(
		`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at) VALUES (?, 'T', ?, now(), now())`,
		projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	repo := NewRepository(db, quietLogger())
	svc := &Service{repo: repo, log: quietLogger()}

	job := &DiscoveryJob{
		ID:             uuid.New(),
		OrganizationID: uuid.MustParse(orgID),
		ProjectID:      projectID,
		Status:         StatusPending,
	}
	require.NoError(t, repo.Create(ctx, job))

	warning := "relationship discovery incomplete (2 of 4 groups failed): group 3/4 (20 types): timeout"
	svc.recordJobWarning(ctx, job.ID, warning)
	require.NoError(t, repo.MarkCompleted(ctx, job.ID, nil, JSONArray{}, JSONArray{}))

	stored, err := repo.GetByID(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, StatusCompleted, stored.Status,
		"the run still completed: the warning reports a partial result, it does not fail the job")
	require.Equal(t, warning, stored.Progress["warning"],
		"the warning written before completion must survive the completion write")
	require.Equal(t, "Discovery finished with a warning.", stored.Progress["message"])

	// The fence in the other direction: a warning recorded after completion is
	// dropped, which is why the caller records it first.
	svc.recordJobWarning(ctx, job.ID, "late warning")
	stored, err = repo.GetByID(ctx, job.ID)
	require.NoError(t, err)
	require.Equal(t, warning, stored.Progress["warning"],
		"UpdateProgress is a no-op on a terminal job")
}
