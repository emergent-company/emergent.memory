package agents

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestWorkActionsRetry_TerminalRunDispatches is the relaxed Retry precondition
// from issue #1416: an unblocked item whose latest run is terminal and has
// nothing live over it is retryable, and retry dispatches a fresh run.
func TestWorkActionsRetry_TerminalRunDispatches(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-terminal", "in_progress", "researcher")
	insertSubjectRun(t, db, ctx, agentID, string(RunStatusSuccess), canonicalID)

	res, err := newWorkActions(repo, gSvc).Retry(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.NotEmpty(t, res.RunID)
	require.Equal(t, 1, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
}

// TestWorkActionsRetry_LiveRunRejected keeps the single-execution guarantee: a
// live run still blocks retry with a conflict.
func TestWorkActionsRetry_LiveRunRejected(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-live", "in_progress", "researcher")
	insertSubjectRun(t, db, ctx, agentID, string(RunStatusRunning), canonicalID)

	_, err := newWorkActions(repo, gSvc).Retry(ctx, projectID, canonicalID)
	require.Error(t, err)
	require.Equal(t, 0, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
}

// TestWorkActionsRetry_AwaitingInputRejected keeps a paused run out of the retry
// path: awaiting input has its own answer path.
func TestWorkActionsRetry_AwaitingInputRejected(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-paused", "in_progress", "researcher")
	insertSubjectRun(t, db, ctx, agentID, string(RunStatusPaused), canonicalID)

	_, err := newWorkActions(repo, gSvc).Retry(ctx, projectID, canonicalID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "awaiting input")
	require.Equal(t, 0, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
}

// TestWorkActionsContinue_StepLimitDispatches verifies continue clears a
// recoverable park and dispatches a continuation run.
func TestWorkActionsContinue_StepLimitDispatches(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-continue", "in_progress", "researcher")
	require.NoError(t, repo.UpsertWorkBlock(ctx, &WorkBlock{
		CanonicalID: canonicalID, ProjectID: projectID, Reason: "step budget",
		FailureClass: strPtr(string(FailureClassStepLimit)),
	}))

	res, err := newWorkActions(repo, gSvc).Continue(ctx, projectID, canonicalID)
	require.NoError(t, err)
	require.NotEmpty(t, res.RunID)
	require.Equal(t, 1, countQueuedSubjectRuns(t, ctx, repo, canonicalID))

	blocked, err := repo.IsWorkBlocked(ctx, canonicalID)
	require.NoError(t, err)
	require.False(t, blocked)
}

// TestWorkActionsContinue_BudgetOverCapRefused proves continue never bypasses
// the spending cap: while the project is over cap it refuses and leaves the
// block (and the item) untouched.
func TestWorkActionsContinue_BudgetOverCapRefused(t *testing.T) {
	ctx, db, repo, gSvc, projectID := setupWorkActions(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher", `{}`)
	insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-budget", "in_progress", "researcher")
	require.NoError(t, repo.UpsertWorkBlock(ctx, &WorkBlock{
		CanonicalID: canonicalID, ProjectID: projectID, Reason: "spending cap",
		FailureClass: strPtr(string(FailureClassBudget)),
	}))
	repo.SetBudgetGate(&fakeBudgetChecker{exceeded: true}, true)

	_, err := newWorkActions(repo, gSvc).Continue(ctx, projectID, canonicalID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "over its spending cap")

	blocked, err := repo.IsWorkBlocked(ctx, canonicalID)
	require.NoError(t, err)
	require.True(t, blocked, "a refused continue must not clear the budget block")
	require.Equal(t, 0, countQueuedSubjectRuns(t, ctx, repo, canonicalID))
}

// TestWorkActionsContinue_DeterministicBlockRejected verifies continue is only
// for recoverable parks; a deterministic block is retried/unblocked instead.
func TestWorkActionsContinue_DeterministicBlockRejected(t *testing.T) {
	ctx, _, repo, gSvc, projectID := setupWorkActions(t)
	canonicalID := createWorkObject(t, ctx, gSvc, projectID, "k-poison", "in_progress", "researcher")
	require.NoError(t, repo.UpsertWorkBlock(ctx, &WorkBlock{
		CanonicalID: canonicalID, ProjectID: projectID, Reason: "bad item",
		FailureClass: strPtr(string(FailureClassDeterministic)),
	}))

	_, err := newWorkActions(repo, gSvc).Continue(ctx, projectID, canonicalID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cannot be continued")
}
