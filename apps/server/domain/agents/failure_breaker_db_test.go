package agents

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/scheduler"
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

	// A real (if inert) executor, so removing the guard fails the assertion below
	// on the log rather than panicking on a nil field: with the guard gone the
	// run reaches Execute, which refuses via the kill switch, and the "skipping"
	// line is never written.
	var buf bytes.Buffer
	ae := newBudgetTestExecutor(nil, false)
	ae.safeguards.ExecutionEnabled = false
	ts := NewTriggerService(scheduler.NewScheduler(testAgentLogger()), ae, repo, nil,
		slog.New(slog.NewTextHandler(&buf, nil)))

	require.NoError(t, ts.executeTriggeredAgent(ctx, agentID, projectID, "", ""))
	require.Contains(t, buf.String(), "skipping inline run for disabled agent")

	var runs int
	require.NoError(t, tdb.DB.NewRaw(
		`SELECT count(*) FROM kb.agent_runs WHERE agent_id = ?`, agentID).Scan(ctx, &runs))
	require.Zero(t, runs, "a disabled agent must not start an inline run")
}

// TestExecuteTriggeredAgent_BudgetBlockIsNotAFailure is the fail-first
// regression for the one class the inline path must not count: `Execute`
// refuses before a run starts when the project's budget window is exhausted,
// which is not the agent's fault and hits every agent in the project at once.
// Counting it would auto-disable every cron agent in a frozen project within a
// handful of ticks — the exact opposite of the queued path, which exempts it
// (worker_pool.go) and which the enqueue path already does with the same error.
func TestExecuteTriggeredAgent_BudgetBlockIsNotAFailure(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_inline_budget")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "budgeted-cron")
	_, err := tdb.DB.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type = 'schedule', cron_schedule = '0 * * * *' WHERE id = ?`, agentID)
	require.NoError(t, err)

	ae := newBudgetTestExecutor(&fakeBudgetChecker{exceeded: true}, true)
	ae.safeguards.ExecutionEnabled = true
	ae.safeguards.ConsecutiveFailureThreshold = 1 // one counted failure would disable it

	ts := NewTriggerService(scheduler.NewScheduler(testAgentLogger()), ae, repo, nil, testAgentLogger())
	err = ts.executeTriggeredAgent(ctx, agentID, projectID, "", "")
	require.Error(t, err)
	require.True(t, isBudgetFailure(err), "the executor must refuse with a budget error: %v", err)

	var failures int
	var enabled bool
	require.NoError(t, tdb.DB.NewRaw(
		`SELECT consecutive_failures, enabled FROM kb.agents WHERE id = ?`, agentID).Scan(ctx, &failures, &enabled))
	require.Zero(t, failures, "a budget block is not the agent's failure")
	require.True(t, enabled, "a budget block must not disable the agent")
}

// TestExecuteTriggeredAgent_FailureTripsBreakerAndUnregisters covers the
// positive half end to end: a non-budget failure counts, the threshold disables
// the agent, and the registration is torn down in the same call — otherwise a
// disabled cron keeps waking every tick until the next process start, because
// the breaker writes the row directly and only the API paths re-sync triggers.
func TestExecuteTriggeredAgent_FailureTripsBreakerAndUnregisters(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_inline_trip")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "broken-cron")
	_, err := tdb.DB.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type = 'schedule', cron_schedule = '0 * * * *' WHERE id = ?`, agentID)
	require.NoError(t, err)

	ae := newBudgetTestExecutor(nil, false)
	ae.safeguards.ExecutionEnabled = false // the kill switch: a plain, non-budget error
	ae.safeguards.ConsecutiveFailureThreshold = 1

	sched := scheduler.NewScheduler(testAgentLogger())
	require.NoError(t, sched.AddIntervalTask(triggerTaskName(agentID), time.Hour, func(context.Context) error { return nil }))
	require.Contains(t, sched.ListTasks(), triggerTaskName(agentID))

	ts := NewTriggerService(sched, ae, repo, nil, testAgentLogger())
	err = ts.executeTriggeredAgent(ctx, agentID, projectID, "", "")
	require.Error(t, err)
	require.False(t, isBudgetFailure(err))

	var failures int
	var enabled bool
	var reason *string
	require.NoError(t, tdb.DB.NewRaw(
		`SELECT consecutive_failures, enabled, disabled_reason FROM kb.agents WHERE id = ?`, agentID).Scan(ctx, &failures, &enabled, &reason))
	require.Equal(t, 1, failures)
	require.False(t, enabled, "the threshold failure must disable the agent")
	require.NotNil(t, reason)
	require.Contains(t, *reason, "auto-disabled after 1 consecutive failure")

	require.NotContains(t, sched.ListTasks(), triggerTaskName(agentID),
		"the tripped agent's registration must be removed, or it keeps waking")
}
