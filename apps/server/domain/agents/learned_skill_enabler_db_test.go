package agents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestEnableAutoLoadSkillsTurnsOnTheLoader pins the write an approval makes:
// accepting a capture must make the agent load it on the next run, and that is
// exactly this one column. Anything else in the definition is left alone
// because the settings form posts it back separately.
func TestEnableAutoLoadSkillsTurnsOnTheLoader(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_enable_auto_load_skills")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertAgentDefinition(t, tdb.DB, ctx, projectID, "learning-agent", "project")
	_, err := tdb.DB.ExecContext(ctx,
		`UPDATE kb.agent_definitions SET auto_load_skills = false, skills = ARRAY['hand.picked']::text[] WHERE id = ?`, agentID)
	require.NoError(t, err)

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.EnableAutoLoadSkills(ctx, projectID, agentID))

	def, err := repo.FindDefinitionByID(ctx, agentID, &projectID)
	require.NoError(t, err)
	require.NotNil(t, def)
	require.True(t, def.AutoLoadSkills, "approval must turn the learned-skill loader on")
	require.Equal(t, []string{"hand.picked"}, def.Skills, "assigned skills must survive the flip")

	// Idempotent: a second capture approved for the same agent is not an error.
	require.NoError(t, repo.EnableAutoLoadSkills(ctx, projectID, agentID))
}

// TestEnableAutoLoadSkillsIsProjectScoped keeps a cross-project id from flipping
// another project's agent: the caller is a review scoped to one project.
func TestEnableAutoLoadSkillsIsProjectScoped(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_enable_auto_load_scoped")
	t.Cleanup(tdb.Close)

	orgID, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	otherProjectID := uuid.NewString()
	_, err := tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		otherProjectID, orgID, "agent-skills-other-project")
	require.NoError(t, err)

	agentID := insertAgentDefinition(t, tdb.DB, ctx, projectID, "owned-agent", "project")

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.EnableAutoLoadSkills(ctx, otherProjectID, agentID))

	def, err := repo.FindDefinitionByID(ctx, agentID, &projectID)
	require.NoError(t, err)
	require.NotNil(t, def)
	require.False(t, def.AutoLoadSkills, "a different project's review must not flip this agent")
}
