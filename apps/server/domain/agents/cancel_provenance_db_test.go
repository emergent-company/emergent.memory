package agents

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// These tests lock issue #1266: a run that ends `cancelled` must say why (in
// summary.reason) and, for a person-ordered stop, who (in cancelled_by). Before
// this, every cancel writer left the row bare, so an operator could not tell a
// step-budget stop from an operator giving up, a lost worker or a superseded
// dispatch.

// runCancelProvenance reads the recorded cancellation provenance from a run row.
func runCancelProvenance(t *testing.T, tdb *testdb.TestDB, runID string) (reason, actor string) {
	t.Helper()
	var row struct {
		Reason string  `bun:"reason"`
		Actor  *string `bun:"actor"`
	}
	require.NoError(t, tdb.DB.NewRaw(
		`SELECT COALESCE(summary->>'reason', '') AS reason, cancelled_by AS actor FROM kb.agent_runs WHERE id = ?`,
		runID,
	).Scan(context.Background(), &row))
	if row.Actor != nil {
		actor = *row.Actor
	}
	return row.Reason, actor
}

// TestRequestRunCancellationRecordsOperatorAndPrincipal pins the operator path:
// the durable cancel intent records both the reason and the principal, so a
// later finalizer (the executor or the stale-run reaper) cannot leave the row
// unattributed.
func TestRequestRunCancellationRecordsOperatorAndPrincipal(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_cancel_provenance_operator")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "cancel-provenance-agent")
	repo := NewRepository(tdb.DB)

	run, err := repo.CreateRunQueued(ctx, agentID, 1)
	require.NoError(t, err)

	accepted, err := repo.RequestRunCancellation(ctx, run.ID, CancelledBy(CancelReasonOperator, "user-123"))
	require.NoError(t, err)
	require.True(t, accepted)

	reason, actor := runCancelProvenance(t, tdb, run.ID)
	require.Equal(t, CancelReasonOperator, reason)
	require.Equal(t, "user-123", actor)

	// The executor's terminal write is a fallback: it must not lose the
	// operator attribution recorded by the request.
	_, err = repo.CancelRunWithSteps(ctx, run.ID, userCancelReason, 2, CancelledBy(CancelReasonOperator, ""))
	require.NoError(t, err)
	reason, actor = runCancelProvenance(t, tdb, run.ID)
	require.Equal(t, CancelReasonOperator, reason)
	require.Equal(t, "user-123", actor)
}

// TestCancelRunWithStepsPreservesRequesterReason pins the precedence rule: a
// superseded dispatch records `superseded`, and the executor's later
// `operator` fallback must not rewrite it.
func TestCancelRunWithStepsPreservesRequesterReason(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_cancel_provenance_superseded")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "cancel-provenance-agent")
	repo := NewRepository(tdb.DB)

	run, err := repo.CreateRunQueued(ctx, agentID, 1)
	require.NoError(t, err)

	accepted, err := repo.RequestRunCancellation(ctx, run.ID, CancelledBy(CancelReasonSuperseded, ""))
	require.NoError(t, err)
	require.True(t, accepted)

	_, err = repo.CancelRunWithSteps(ctx, run.ID, userCancelReason, 4, CancelledBy(CancelReasonOperator, ""))
	require.NoError(t, err)

	reason, _ := runCancelProvenance(t, tdb, run.ID)
	require.Equal(t, CancelReasonSuperseded, reason,
		"the requester's reason must win over the finalizer's fallback")
}

// TestCancelRunIfPausedRecordsStepBudget pins the paused-run path the reaper
// and the board use: a step-limit park that is given up on ends as a budget
// stop, not as an unattributed cancel.
func TestCancelRunIfPausedRecordsStepBudget(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_cancel_provenance_step_budget")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "cancel-provenance-agent")
	repo := NewRepository(tdb.DB)

	runID := insertAgentRun(t, tdb.DB, ctx, agentID, string(RunStatusPaused), true)

	cancelled, err := repo.CancelRunIfPausedWithReason(ctx, runID, "step limit reached (120/120)", CancelledBy(CancelReasonStepBudget, ""))
	require.NoError(t, err)
	require.True(t, cancelled)

	reason, _ := runCancelProvenance(t, tdb, runID)
	require.Equal(t, CancelReasonStepBudget, reason)
}

// TestCompletionWritersPreserveCancelReason is the issue #1266 regression on the
// completion path: a durable cancel can land after the executor last looks at
// the row and before its terminal write. The write finalizes the run as
// cancelled (setTerminalStatus), and it must not replace the summary.reason the
// cancel request recorded with the completing execution's own summary — the row
// would then say it was stopped without saying why, which is the original
// symptom.
func TestCompletionWritersPreserveCancelReason(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_cancel_provenance_completion")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "cancel-provenance-agent")
	repo := NewRepository(tdb.DB)

	writers := []struct {
		name     string
		complete func(runID string) error
	}{
		{
			name: "CompleteRunWithSteps",
			complete: func(runID string) error {
				return repo.CompleteRunWithSteps(ctx, runID, map[string]any{"steps": 7, "final_response": "all done"}, 7, 1234)
			},
		},
		{
			name: "CompleteRun",
			complete: func(runID string) error {
				return repo.CompleteRun(ctx, runID, map[string]any{"steps": 7, "final_response": "all done"})
			},
		},
	}
	for _, w := range writers {
		t.Run(w.name, func(t *testing.T) {
			run, err := repo.CreateRunQueued(ctx, agentID, 1)
			require.NoError(t, err)

			accepted, err := repo.RequestRunCancellation(ctx, run.ID, CancelledBy(CancelReasonOperator, "user-123"))
			require.NoError(t, err)
			require.True(t, accepted)

			// The executor finished before it observed the cancel: the
			// completion write loses the race and finalizes the row as cancelled.
			require.NoError(t, w.complete(run.ID))

			require.Equal(t, string(RunStatusCancelled), runStatus(t, tdb, run.ID),
				"a completion that races a durable cancel must not report success")
			reason, actor := runCancelProvenance(t, tdb, run.ID)
			require.Equal(t, CancelReasonOperator, reason,
				"a late completion must not overwrite the reason recorded by the cancel request")
			require.Equal(t, "user-123", actor)
		})
	}
}

// TestFinalizeCancellingRunsWritesFallbackReason covers the safety net: a row
// parked in `cancelling` with no recorded reason (a legacy or direct writer) is
// finalized as an operator cancel rather than a bare `cancelled`.
func TestFinalizeCancellingRunsWritesFallbackReason(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_cancel_provenance_finalize")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "cancel-provenance-agent")
	repo := NewRepository(tdb.DB)

	run, err := repo.CreateRunQueued(ctx, agentID, 1)
	require.NoError(t, err)
	// Park it in `cancelling` without provenance, as a direct writer would.
	require.NoError(t, repo.SetRunCancelling(ctx, run.ID))
	// Backdate it past the sweeper's idle threshold.
	_, err = tdb.DB.ExecContext(ctx, `UPDATE kb.agent_runs SET started_at = now() - interval '1 hour' WHERE id = ?`, run.ID)
	require.NoError(t, err)

	n, err := repo.FinalizeCancellingRuns(ctx, time.Minute)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, string(RunStatusCancelled), runStatus(t, tdb, run.ID))

	reason, _ := runCancelProvenance(t, tdb, run.ID)
	require.Equal(t, CancelReasonOperator, reason)
}
