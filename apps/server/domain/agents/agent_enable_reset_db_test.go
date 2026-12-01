package agents

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestEnableAgentResetsFailureCounter pins the recovery path from #1699:
// clearing disabled_reason alone left consecutive_failures at the threshold, so
// the first failure after a re-enable disabled the agent again and the
// documented recovery (enable the agent) never recovered it.
func TestEnableAgentResetsFailureCounter(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_enable_resets_failures")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "breaker-agent")
	_, err := tdb.DB.ExecContext(ctx,
		`UPDATE kb.agents SET enabled = false, disabled_reason = 'auto-disabled after 5 consecutive failures', consecutive_failures = 5 WHERE id = ?`,
		agentID)
	require.NoError(t, err)

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.EnableAgent(ctx, agentID))

	agent, err := repo.FindByID(ctx, agentID, &projectID)
	require.NoError(t, err)
	require.NotNil(t, agent)
	require.True(t, agent.Enabled)
	require.Zero(t, agent.ConsecutiveFailures,
		"enabling an agent must reset the breaker, or the first failure re-disables it")
	require.Nil(t, agent.DisabledReason)
}
