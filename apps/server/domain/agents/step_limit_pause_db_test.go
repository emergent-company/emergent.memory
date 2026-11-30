package agents

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestStepLimitPause_SurvivesCancelWriters is the issue #1482 regression: a run
// parked at its step budget must stay paused — with its marker and a named
// reason — when a cancel writer that only knows the row was non-terminal runs
// afterwards, and only the deliberate pause cancel may finalize it.
func TestStepLimitPause_SurvivesCancelWriters(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_step_limit_pause")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "capped-agent")
	repo := NewRepository(tdb.DB)

	const maxSteps = 120
	runID := insertAgentRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), true)
	_, err := tdb.DB.ExecContext(ctx,
		`UPDATE kb.agent_runs SET step_count = ?, max_steps = ? WHERE id = ?`, maxSteps, maxSteps, runID)
	require.NoError(t, err)

	// The executor's step-limit pause: marker first, then the pause with reason.
	marker := SuspendSignal{Reason: SuspendReasonStepLimit}
	require.NoError(t, repo.UpdateSuspendContext(ctx, runID, marker.ToMap()))
	require.NoError(t, repo.PauseRunAtStepLimit(ctx, runID, maxSteps, maxSteps))

	run, err := repo.FindRunByID(ctx, runID)
	require.NoError(t, err)
	require.NotNil(t, run)
	require.Equal(t, RunStatusPaused, run.Status, "the pause must be the persisted status")
	require.NotNil(t, run.ErrorMessage)
	require.Contains(t, *run.ErrorMessage, "step limit reached (120/120)")
	require.Contains(t, *run.ErrorMessage, "run paused and resumable")
	sig := SuspendSignalFromMap(run.SuspendContext)
	require.NotNil(t, sig, "the step-limit marker must identify the pause as a continuation")
	require.Equal(t, SuspendReasonStepLimit, sig.Reason)

	// A cancel that only knows "non-terminal" must not consume the pause.
	cancelled, err := repo.CancelRun(ctx, runID)
	require.NoError(t, err)
	require.False(t, cancelled, "a cancel must not convert a pause into a cancel")
	require.Equal(t, string(RunStatusPaused), runStatus(t, tdb, runID))

	cancelled, err = repo.CancelRunWithSteps(ctx, runID, userCancelReason, maxSteps)
	require.NoError(t, err)
	require.False(t, cancelled, "a step-limited cancel must not convert a pause into a cancel")
	require.Equal(t, string(RunStatusPaused), runStatus(t, tdb, runID))

	// The reason survives the rejected writes, and never borrows the user-cancel
	// reason the step-limit path must not write.
	var errMsg string
	require.NoError(t, tdb.DB.NewRaw(`SELECT COALESCE(error_message, '') FROM kb.agent_runs WHERE id = ?`, runID).Scan(ctx, &errMsg))
	require.Contains(t, errMsg, "step limit reached (120/120)")
	require.NotEqual(t, userCancelReason, errMsg)

	// Only the deliberate pause cancel finalizes it, and it names the outcome.
	cancelled, err = repo.CancelRunIfPausedWithReason(ctx, runID,
		"step limit reached (120/120); run not resumable (parked for 30m0s without a resume)")
	require.NoError(t, err)
	require.True(t, cancelled)
	require.Equal(t, string(RunStatusCancelled), runStatus(t, tdb, runID))
	var finalMsg string
	require.NoError(t, tdb.DB.NewRaw(`SELECT COALESCE(error_message, '') FROM kb.agent_runs WHERE id = ?`, runID).Scan(ctx, &finalMsg))
	require.Contains(t, finalMsg, "run not resumable")
}
