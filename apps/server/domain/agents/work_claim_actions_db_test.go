package agents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestWorkClaimActionsDB proves the rule claim-action surface is a thin wrapper
// over the existing work_leases (scope work_object) primitive: take only wins a
// free claim, hold refreshes the holder's expiry, and hand_off only releases the
// caller's own claim.
func TestWorkClaimActionsDB(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_work_claim_actions")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	orgID := uuid.NewString()
	_, err := tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "claim-action-org-"+orgID)
	require.NoError(t, err)

	projectID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		projectID, orgID, "claim-action-project-"+projectID)
	require.NoError(t, err)

	agentID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id, trigger_type, config)
		 VALUES (?, ?, 'test', '*/10 * * * *', ?, 'schedule', '{}'::jsonb)`,
		agentID, "claim-action-agent-"+agentID, projectID)
	require.NoError(t, err)

	repo := NewRepository(tdb.DB)
	objectID := uuid.NewString()
	objectType := "BoardTask"

	// The run-creating path takes the automatic claim; a later run is a plain
	// run with no subject so it exists only as the competing actor.
	holder, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{
		SubjectObjectID:   &objectID,
		SubjectObjectType: &objectType,
	})
	require.NoError(t, err)
	require.NotNil(t, holder)

	contender, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{})
	require.NoError(t, err)
	require.NotNil(t, contender)

	claim, err := repo.GetWorkObjectClaim(ctx, projectID, objectID)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Equal(t, holder.ID, claim.HolderRunID)
	require.NotEmpty(t, claim.HolderAgentName)

	// take only takes when free: a live holder's claim is reported, not stolen.
	got, taken, err := repo.TakeWorkObjectClaim(ctx, projectID, objectID, contender.ID)
	require.NoError(t, err)
	require.False(t, taken)
	require.Nil(t, got)
	claim, err = repo.GetWorkObjectClaim(ctx, projectID, objectID)
	require.NoError(t, err)
	require.Equal(t, holder.ID, claim.HolderRunID, "a busy take must not move the claim")

	// hold keeps the holder's claim and refreshes its expiry.
	before, err := repo.GetWorkObjectClaim(ctx, projectID, objectID)
	require.NoError(t, err)
	held, taken, err := repo.HoldWorkObjectClaim(ctx, projectID, objectID, holder.ID)
	require.NoError(t, err)
	require.True(t, taken)
	require.Equal(t, holder.ID, held.HolderRunID)
	require.True(t, held.ExpiresAt.After(before.ExpiresAt), "hold must refresh the claim's expiry")

	// hand_off only releases the caller's own claim.
	released, err := repo.HandOffWorkObjectClaim(ctx, projectID, objectID, contender.ID)
	require.NoError(t, err)
	require.False(t, released, "a non-holder must not release another run's claim")
	claim, err = repo.GetWorkObjectClaim(ctx, projectID, objectID)
	require.NoError(t, err)
	require.NotNil(t, claim)
	require.Equal(t, holder.ID, claim.HolderRunID)

	released, err = repo.HandOffWorkObjectClaim(ctx, projectID, objectID, holder.ID)
	require.NoError(t, err)
	require.True(t, released)
	claim, err = repo.GetWorkObjectClaim(ctx, projectID, objectID)
	require.NoError(t, err)
	require.Nil(t, claim, "hand_off must free the object")

	// With the claim free, the next rule takes it.
	claim, taken, err = repo.TakeWorkObjectClaim(ctx, projectID, objectID, contender.ID)
	require.NoError(t, err)
	require.True(t, taken)
	require.NotNil(t, claim)
	require.Equal(t, contender.ID, claim.HolderRunID)
}
