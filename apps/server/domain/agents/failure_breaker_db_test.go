package agents

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestRecordAgentFailure_TripsBreakerAtThreshold pins the shared breaker that
// the inline (cron and legacy reaction) path now uses. Before it, the counter was
// only incremented inside the worker pool, so a scheduled agent that failed on
// every tick kept `consecutive_failures = 0` and `enabled = true` for ever —
// 720 consecutive failures over 30 days on four prod agents (#1279).
func TestRecordAgentFailure_TripsBreakerAtThreshold(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_failure_breaker")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)

	// A scheduled agent: the shape that fires with nobody asking.
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "hourly-monitor")
	_, err := tdb.DB.ExecContext(ctx, `UPDATE kb.agents SET trigger_type = 'schedule' WHERE id = ?`, agentID)
	require.NoError(t, err)
	agent := &Agent{ID: agentID, Name: "hourly-monitor", ProjectID: projectID}

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	failuresAndEnabled := func() (int, bool) {
		var failures int
		var enabled bool
		require.NoError(t, tdb.DB.NewRaw(
			`SELECT consecutive_failures, enabled FROM kb.agents WHERE id = ?`, agentID).Scan(ctx, &failures, &enabled))
		return failures, enabled
	}

	// Two failures below a threshold of three: counted, still running.
	for i := 0; i < 2; i++ {
		require.False(t, recordAgentFailure(ctx, repo, 3, log, agent), "the breaker must not trip below the threshold")
	}
	failures, enabled := failuresAndEnabled()
	require.Equal(t, 2, failures)
	require.True(t, enabled)

	// The third trips it, and the report says so — that is what lets the trigger
	// service tear the registration down instead of waking the agent again.
	require.True(t, recordAgentFailure(ctx, repo, 3, log, agent), "the threshold failure must trip the breaker")

	failures, enabled = failuresAndEnabled()
	require.Equal(t, 3, failures)
	require.False(t, enabled, "an agent at the threshold must be disabled")

	var reason *string
	require.NoError(t, tdb.DB.NewRaw(`SELECT disabled_reason FROM kb.agents WHERE id = ?`, agentID).Scan(ctx, &reason))
	require.NotNil(t, reason)
	require.Contains(t, *reason, "3 consecutive failures")

	require.Contains(t, buf.String(), "auto-disabling agent due to consecutive failures")
	// The log names the trigger type, which is how an operator tells a cron
	// agent apart from a reaction one without another query.
	require.Contains(t, buf.String(), "trigger_type=schedule")
}

// TestExecuteTriggeredAgent_SkipsDisabledAgent pins the belt-and-braces check on
// the inline path: the registration is torn down when the breaker trips, but the
// breaker writes the row directly and only the API paths re-sync, so a
// registration can outlive the disable. An inline run has no job row to fail, so
// starting one only burns the provider call.
func TestExecuteTriggeredAgent_SkipsDisabledAgent(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_inline_disabled")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)

	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "disabled-cron")
	_, err := tdb.DB.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type = 'schedule', cron_schedule = '0 * * * *', enabled = false WHERE id = ?`,
		agentID)
	require.NoError(t, err)

	// A zero executor is enough: the guard returns before Execute is reached, and
	// the only earlier use is the queue-depth safeguard, whose zero value falls
	// back to a sane default.
	var buf bytes.Buffer
	ts := NewTriggerService(nil, &AgentExecutor{}, repo, nil, slog.New(slog.NewTextHandler(&buf, nil)))

	require.NoError(t, ts.executeTriggeredAgent(ctx, agentID, projectID, "", ""))
	require.Contains(t, buf.String(), "skipping inline run for disabled agent")

	var runs int
	require.NoError(t, tdb.DB.NewRaw(
		`SELECT count(*) FROM kb.agent_runs WHERE agent_id = ?`, agentID).Scan(ctx, &runs))
	require.Zero(t, runs, "a disabled agent must not start an inline run")
}
