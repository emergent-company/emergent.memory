package agents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// insertSubjectRun inserts a run linked to a work object so the outcome
// classifier sees a work run (`subject_object_id IS NOT NULL`).
func insertSubjectRun(t *testing.T, db *bun.DB, ctx context.Context, agentID, status, canonicalID string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := db.ExecContext(ctx,
		`INSERT INTO kb.agent_runs (id, agent_id, status, started_at, subject_object_id) VALUES (?, ?, ?, now(), ?)`,
		id, agentID, status, canonicalID)
	require.NoError(t, err)
	return id
}

// insertToolCall records one tool invocation for a run.
func insertToolCall(t *testing.T, db *bun.DB, ctx context.Context, runID, toolName, input string, step int) {
	t.Helper()
	_, err := db.ExecContext(ctx,
		`INSERT INTO kb.agent_run_tool_calls (run_id, tool_name, input, step_number) VALUES (?, ?, ?::jsonb, ?)`,
		runID, toolName, input, step)
	require.NoError(t, err)
}

// insertReviewToolCall records one tool invocation with its persisted output and
// status, so a test can pin the artifact rule for a review submission.
func insertReviewToolCall(t *testing.T, db *bun.DB, ctx context.Context, runID, toolName, input, output, status string, step int) {
	t.Helper()
	_, err := db.ExecContext(ctx,
		`INSERT INTO kb.agent_run_tool_calls (run_id, tool_name, input, output, status, step_number) VALUES (?, ?, ?::jsonb, ?::jsonb, ?, ?)`,
		runID, toolName, input, output, status, step)
	require.NoError(t, err)
}

func runFailureClass(t *testing.T, db *bun.DB, ctx context.Context, runID string) string {
	t.Helper()
	var class *string
	require.NoError(t, db.NewRaw(`SELECT failure_class FROM kb.agent_runs WHERE id = ?`, runID).Scan(ctx, &class))
	if class == nil {
		return ""
	}
	return *class
}

// TestRunOutcome_CompletedWithoutWritesIsNoArtifact is the issue's headline
// case: a completed work run that made no write and no commit must carry
// no_artifact, not look like success.
func TestRunOutcome_CompletedWithoutWritesIsNoArtifact(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_run_outcome_no_artifact")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "outcome-agent")
	canonicalID := uuid.NewString()
	runID := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), canonicalID)
	insertToolCall(t, tdb.DB, ctx, runID, "workspace_read", `{}`, 1)

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.CompleteRunWithSteps(ctx, runID, map[string]any{"ok": true}, 2, 100))

	require.Equal(t, string(FailureClassNoArtifact), runFailureClass(t, tdb.DB, ctx, runID))
}

// TestRunOutcome_CompletedWithWriteIsNotClassified is the negative half: a run
// that actually wrote must not be labelled no_artifact.
func TestRunOutcome_CompletedWithWriteIsNotClassified(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_run_outcome_with_write")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "outcome-agent")
	canonicalID := uuid.NewString()
	runID := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), canonicalID)
	insertToolCall(t, tdb.DB, ctx, runID, "workspace_write", `{}`, 1)
	insertToolCall(t, tdb.DB, ctx, runID, "workspace_read", `{}`, 2)

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.CompleteRunWithSteps(ctx, runID, map[string]any{"ok": true}, 2, 100))

	require.Empty(t, runFailureClass(t, tdb.DB, ctx, runID))
}

// TestRunOutcome_StoppedWritingIsNonConverging covers the second completed
// shape: writes happened, but not within the last nonConvergingWindowSteps.
func TestRunOutcome_StoppedWritingIsNonConverging(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_run_outcome_non_converging")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "outcome-agent")
	canonicalID := uuid.NewString()
	runID := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), canonicalID)
	insertToolCall(t, tdb.DB, ctx, runID, "workspace_write", `{}`, 1)
	insertToolCall(t, tdb.DB, ctx, runID, "workspace_read", `{}`, nonConvergingWindowSteps+5)

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.CompleteRunWithSteps(ctx, runID, map[string]any{"ok": true}, nonConvergingWindowSteps+5, 100))

	require.Equal(t, string(FailureClassNonConverging), runFailureClass(t, tdb.DB, ctx, runID))
}

// TestRunOutcome_BlockClassWins verifies the precedence rule: a class already
// written by a block producer (step_limit) is never overwritten by the
// finalization classifier.
func TestRunOutcome_BlockClassWins(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_run_outcome_block_wins")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "outcome-agent")
	canonicalID := uuid.NewString()
	runID := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), canonicalID)

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.SetRunFailureClass(ctx, runID, FailureClassStepLimit))
	require.NoError(t, repo.CompleteRunWithSteps(ctx, runID, map[string]any{"ok": true}, 2, 100))

	require.Equal(t, string(FailureClassStepLimit), runFailureClass(t, tdb.DB, ctx, runID))
}

// TestRunOutcome_FailureClassifiesInfrastructure covers the measured production
// errors from the issue: a watchdog kill used to be an unclassified failure.
func TestRunOutcome_FailureClassifiesInfrastructure(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_run_outcome_infra")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "outcome-agent")
	runID := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), uuid.NewString())

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.FailRunWithSteps(ctx, runID,
		"agent stopped: step watchdog timeout — no progress within 10m0s", 20))

	require.Equal(t, string(FailureClassStepWatchdog), runFailureClass(t, tdb.DB, ctx, runID))
}

// TestRunOutcome_StepsAfterLastToolCallAreNonConverging pins that the window is
// counted in RUN steps, not tool-call rows: a write at step 2 followed by 28
// steps that made no tool call at all has still spent its last 10 steps without
// producing anything. Measuring from the highest tool-call step instead would
// call this run converged, which is the silent "kept thinking, wrote nothing"
// ending the issue is about.
func TestRunOutcome_StepsAfterLastToolCallAreNonConverging(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_run_outcome_quiet_tail")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "outcome-agent")
	canonicalID := uuid.NewString()
	runID := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), canonicalID)
	insertToolCall(t, tdb.DB, ctx, runID, "workspace_write", `{}`, 2)

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.CompleteRunWithSteps(ctx, runID, map[string]any{"ok": true}, 30, 100))

	require.Equal(t, string(FailureClassNonConverging), runFailureClass(t, tdb.DB, ctx, runID))
}

// TestRunOutcome_SuccessfulReviewSubmissionIsAnArtifact pins #1534: a review run
// never writes a file, so its work product is the external review submission. A
// completed github-review-submit step must count as the artifact instead of
// labelling every successful review no_artifact.
func TestRunOutcome_SuccessfulReviewSubmissionIsAnArtifact(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_run_outcome_review_submit")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "outcome-agent")
	canonicalID := uuid.NewString()
	runID := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), canonicalID)
	insertReviewToolCall(t, tdb.DB, ctx, runID, "github-pr-diff", `{}`, `{"ok": true}`, "completed", 1)
	insertReviewToolCall(t, tdb.DB, ctx, runID, "github-review-submit",
		`{"verdict": "MERGE"}`, `{"ok": true, "result": "MERGE posted for owner/repo#7 at head"}`, "completed", 2)

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.CompleteRunWithSteps(ctx, runID, map[string]any{"ok": true}, 2, 100))

	require.Empty(t, runFailureClass(t, tdb.DB, ctx, runID),
		"a posted review is the run's work product, not an absent artifact")
}

// TestRunOutcome_FailedReviewSubmissionIsNotAnArtifact is the negative half: a
// refused submit reports ok=false (or is recorded failed), so it must still be
// classified no_artifact rather than credited with a review it never posted.
func TestRunOutcome_FailedReviewSubmissionIsNotAnArtifact(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_run_outcome_review_submit_failed")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "outcome-agent")
	canonicalID := uuid.NewString()
	runID := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), canonicalID)
	insertReviewToolCall(t, tdb.DB, ctx, runID, "github-review-submit",
		`{"verdict": "MERGE"}`, `{"ok": false, "error": "PR head moved"}`, "failed", 1)

	repo := NewRepository(tdb.DB)
	require.NoError(t, repo.CompleteRunWithSteps(ctx, runID, map[string]any{"ok": true}, 1, 100))

	require.Equal(t, string(FailureClassNoArtifact), runFailureClass(t, tdb.DB, ctx, runID))
}

// TestRunHasArtifact pins the predicate the work-run router uses to keep
// no-artifact runs off the agent breaker (#1699): reads do not count, writes and
// commits do, and a review submission counts only when it actually completed and
// did not report ok=false.
func TestRunHasArtifact(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_run_has_artifact")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "artifact-agent")
	repo := NewRepository(tdb.DB)

	emptyRun := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), uuid.NewString())
	insertToolCall(t, tdb.DB, ctx, emptyRun, "workspace_read", `{}`, 1)
	has, err := repo.RunHasArtifact(ctx, emptyRun)
	require.NoError(t, err)
	require.False(t, has, "a run that only read produced no artifact")

	writeRun := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), uuid.NewString())
	insertToolCall(t, tdb.DB, ctx, writeRun, "workspace_write", `{}`, 1)
	has, err = repo.RunHasArtifact(ctx, writeRun)
	require.NoError(t, err)
	require.True(t, has, "a file write is an artifact")

	refusedRun := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), uuid.NewString())
	insertReviewToolCall(t, tdb.DB, ctx, refusedRun, "github-review-submit", `{}`, `{"ok": false}`, "completed", 2)
	has, err = repo.RunHasArtifact(ctx, refusedRun)
	require.NoError(t, err)
	require.False(t, has, "a refused review submission is not a review")

	reviewRun := insertSubjectRun(t, tdb.DB, ctx, agentID, string(RunStatusRunning), uuid.NewString())
	insertReviewToolCall(t, tdb.DB, ctx, reviewRun, "github-review-submit", `{}`, `{"ok": true}`, "completed", 2)
	has, err = repo.RunHasArtifact(ctx, reviewRun)
	require.NoError(t, err)
	require.True(t, has, "a completed review submission is the review run's artifact")
}
