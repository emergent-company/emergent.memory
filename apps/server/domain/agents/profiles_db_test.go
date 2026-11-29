package agents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// seedProfileRunFixture creates a throwaway database with an org, a project and
// one agent row, and returns a repository over it. Skips (or fails under
// REQUIRE_DB) when no database is available.
func seedProfileRunFixture(t *testing.T, suffix string) (*Repository, string) {
	t.Helper()
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), suffix)
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	orgID := uuid.NewString()
	_, err := tdb.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "profile-org-"+orgID)
	require.NoError(t, err)

	projectID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		projectID, orgID, "profile-project-"+projectID)
	require.NoError(t, err)

	agentID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id, config)
		 VALUES (?, ?, 'graph', '', ?, '{}'::jsonb)`,
		agentID, "profile-agent-"+agentID, projectID)
	require.NoError(t, err)

	return NewRepository(tdb.DB), agentID
}

// TestCreateRunPersistsProfile pins the migration and the write path: a run
// records the profile it executes in, and NULL is the default build profile that
// every pre-existing row carries.
func TestCreateRunPersistsProfile(t *testing.T) {
	repo, agentID := seedProfileRunFixture(t, "agents_profile_persist")
	ctx := context.Background()

	planRun, err := repo.CreateRunWithOptions(ctx, CreateRunOptions{
		AgentID: agentID,
		Profile: strPtrIfNotEmpty(ProfilePlanID),
	})
	require.NoError(t, err)
	require.NotNil(t, planRun.Profile)
	assert.Equal(t, ProfilePlanID, *planRun.Profile)

	// Read it back through the normal path: the column round-trips, so a resume
	// that re-reads the paused row sees plan rather than build.
	got, err := repo.FindRunByID(ctx, planRun.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Profile)
	assert.Equal(t, ProfilePlanID, *got.Profile)

	// An empty profile is the default build profile, stored as NULL rather than
	// an empty string, so it matches every older row.
	buildRun, err := repo.CreateRunWithOptions(ctx, CreateRunOptions{
		AgentID: agentID,
		Profile: strPtrIfNotEmpty(""),
	})
	require.NoError(t, err)
	assert.Nil(t, buildRun.Profile)

	// A resume child that inherited the profile can have it carried onto a
	// pre-created row (the path that has no CreateRunOptions of its own).
	require.NoError(t, repo.UpdateRunProfile(ctx, planRun.ID, ProfilePlanID))
	got, err = repo.FindRunByID(ctx, planRun.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Profile)
	assert.Equal(t, ProfilePlanID, *got.Profile)

	// Clearing it returns the run to the default profile instead of an empty
	// string: UpdateRunProfile normalizes through nilIfEmpty.
	require.NoError(t, repo.UpdateRunProfile(ctx, planRun.ID, ""))
	got, err = repo.FindRunByID(ctx, planRun.ID)
	require.NoError(t, err)
	assert.Nil(t, got.Profile)
}
