package agents

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestSingleFlightGuardDB exercises the guard against Postgres: the "is there an
// active run" read, the already-terminal skip row, and the release once the
// active run reaches a terminal state.
func TestSingleFlightGuardDB(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_trigger_gate")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	orgID := uuid.NewString()
	_, err := tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "gate-org-"+orgID)
	require.NoError(t, err)

	projectID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		projectID, orgID, "gate-project-"+projectID)
	require.NoError(t, err)

	agentID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id, trigger_type, config)
		 VALUES (?, ?, 'test', '*/10 * * * *', ?, 'schedule', '{}'::jsonb)`,
		agentID, "gate-agent-"+agentID, projectID)
	require.NoError(t, err)

	repo := NewRepository(tdb.DB)
	agent, err := repo.FindByID(ctx, agentID, &projectID)
	require.NoError(t, err)
	require.NotNil(t, agent)

	// Nothing in flight: the guard allows a tick.
	ids, err := repo.ActiveRunIDsForAgent(ctx, agentID, 1)
	require.NoError(t, err)
	require.Empty(t, ids)
	_, blocked := gateSingleFlight(ctx, repo, agent, "schedule", testLogger())
	require.False(t, blocked)

	// A non-terminal run suppresses the next tick and names it.
	active, err := repo.CreateRun(ctx, agentID)
	require.NoError(t, err)
	outcome, blocked := gateSingleFlight(ctx, repo, agent, "schedule", testLogger())
	require.True(t, blocked)
	require.True(t, outcome.Suppressed)
	require.Contains(t, outcome.Reason, active.ID)
	require.NotEmpty(t, outcome.RunID)

	// The skip row is already terminal: no executor can pick it up.
	var status string
	var reason *string
	row := tdb.DB.QueryRowContext(ctx,
		`SELECT status, skip_reason FROM kb.agent_runs WHERE id = ?`, outcome.RunID)
	require.NoError(t, row.Scan(&status, &reason))
	require.Equal(t, "skipped", status)
	require.NotNil(t, reason)
	require.Contains(t, *reason, "concurrency")

	// Once the active run terminates, the next tick is allowed again.
	require.NoError(t, repo.CompleteRun(ctx, active.ID, map[string]any{}))
	_, blocked = gateSingleFlight(ctx, repo, agent, "schedule", testLogger())
	require.False(t, blocked)
}

// TestGateTriggerConditionRecordsSkipDB verifies the condition path records an
// already-terminal skipped run, that the same condition gates a non-scheduled
// (reaction) fire, and that a manual trigger with force:false is suppressed
// instead of starting a run.
func TestGateTriggerConditionRecordsSkipDB(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_trigger_condition")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	orgID := uuid.NewString()
	_, err := tdb.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "cond-org-"+orgID)
	require.NoError(t, err)
	projectID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		projectID, orgID, "cond-project-"+projectID)
	require.NoError(t, err)

	if _, ok := LookupWorkSource("test_gate_empty_queue"); !ok {
		RegisterWorkSource("test_gate_empty_queue", func(context.Context, string) (int, error) { return 0, nil })
	}

	agentID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id, trigger_type, config)
		 VALUES (?, ?, 'test', '*/10 * * * *', ?, 'schedule',
		         '{"triggerCondition":{"checks":[{"type":"pending_work_min","params":{"source":"test_gate_empty_queue","min":1}}]}}'::jsonb)`,
		agentID, "cond-agent-"+agentID, projectID)
	require.NoError(t, err)

	repo := NewRepository(tdb.DB)
	agent, err := repo.FindByID(ctx, agentID, &projectID)
	require.NoError(t, err)
	require.True(t, agent.HasTriggerCondition())

	outcome := gateTrigger(ctx, repo, agent, projectID, "schedule", false, testLogger())
	require.True(t, outcome.Suppressed)
	require.Contains(t, outcome.Reason, "pending_work_min")
	require.NotEmpty(t, outcome.RunID)

	var status string
	row := tdb.DB.QueryRowContext(ctx, `SELECT status FROM kb.agent_runs WHERE id = ?`, outcome.RunID)
	require.NoError(t, row.Scan(&status))
	require.Equal(t, "skipped", status)

	// The condition is not a schedule-only rule: a reaction dispatch that reaches
	// executeTriggeredAgent is gated the same way, with single-flight off because
	// reactions carry their own per-target ConcurrencyStrategy.
	outcome = gateTrigger(ctx, repo, agent, projectID, "reaction", false, testLogger())
	require.True(t, outcome.Suppressed)
	require.Contains(t, outcome.Reason, "pending_work_min")

	// A manual trigger bypasses the gates by default; force:false opts into them.
	// Assert the MCP path, because that is the surface an operator reaches when
	// the REST route is not in front of them.
	mcpHandler := NewMCPToolHandler(repo, nil, testLogger(), nil, nil)
	res, err := mcpHandler.ExecuteTriggerAgent(ctx, projectID, map[string]any{
		"agent_id": agentID,
		"force":    false,
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	require.False(t, res.IsError)
	require.NotEmpty(t, res.Content)
	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Content[0].Text), &payload))
	require.Equal(t, true, payload["skipped"])
	require.Contains(t, payload["reason"], "pending_work_min")
}
