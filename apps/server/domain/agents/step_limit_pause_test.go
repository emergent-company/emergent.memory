package agents

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests lock the fix for issue #1482: a step-limit pause must survive.
//
// A run that reaches its step budget pauses so a resume can continue it. The
// production rows showed no `paused` run at all: the pause was consumed by a
// cancel writer that only knew the row was non-terminal (an A2A stream consumer
// disconnecting, a teardown, a superseded dispatch), leaving a bare `cancelled`
// with a NULL error_message — indistinguishable from a human pressing stop. A
// cancel must not be able to reach a paused row, and the pause must name the
// budget that stopped it.

func TestStepLimitPauseReason_NamesTheBudget(t *testing.T) {
	assert.Equal(t,
		"step limit reached (120/120); run paused and resumable — raise max_steps on the agent definition (or its trigger invocation) to fit the work",
		stepLimitPauseReason(120, 120),
		"a run inside the cumulative cap is resumable and the reason must say so and name the lever")

	assert.Contains(t, stepLimitPauseReason(MaxTotalStepsPerRun, MaxTotalStepsPerRun),
		"step limit reached (500/500); run not resumable",
		"at the global cumulative cap the reason must not promise a resume")

	assert.Contains(t, stepLimitPauseReason(MaxTotalStepsPerRun-1, MaxTotalStepsPerRun-1),
		"run paused and resumable",
		"below the global cap the run is still resumable")
}

// TestCancelWriters_DoNotConsumeAPause pins the guard: neither cancel terminal
// writer may target a paused row. A paused run is parked for a resume, and the
// cancel paths are reached by writers that only know the run was non-terminal.
func TestCancelWriters_DoNotConsumeAPause(t *testing.T) {
	repo, drv := newA2AResumeRepository(t)
	ctx := context.Background()

	_, err := repo.CancelRun(ctx, "run-1")
	require.NoError(t, err)
	assertCancelUpdateExcludesPaused(t, drv.queriesCopy())

	before := len(drv.queriesCopy())
	_, err = repo.CancelRunWithSteps(ctx, "run-1", userCancelReason, 120)
	require.NoError(t, err)
	assertCancelUpdateExcludesPaused(t, drv.queriesCopy()[before:])
}

// assertCancelUpdateExcludesPaused asserts every cancel UPDATE in queries is
// guarded on the cancellable statuses and never mentions the paused status.
func assertCancelUpdateExcludesPaused(t *testing.T, queries []string) {
	t.Helper()
	found := 0
	for _, q := range queries {
		if !strings.Contains(q, `UPDATE "kb"."agent_runs"`) || !strings.Contains(q, "status = 'cancelled'") {
			continue
		}
		found++
		assert.NotContains(t, q, "input-required",
			"a cancel terminal write must not reach a paused run (issue #1482): %s", q)
		assert.Contains(t, q, "'"+string(RunStatusQueued)+"'", "a queued run must stay cancellable: %s", q)
		assert.Contains(t, q, "'"+string(RunStatusRunning)+"'", "a running run must stay cancellable: %s", q)
		assert.Contains(t, q, "'"+string(RunStatusCancelling)+"'", "a committed cancel must stay finalizable: %s", q)
		assert.NotContains(t, q, "COALESCE(status", "the cancel guard must be a plain status set: %s", q)
	}
	require.NotZero(t, found, "expected a cancel UPDATE in the recorded statements")
}

// TestPausedRunOutcome_KeepsThePause pins the executor-side finalizer: when the
// row is already paused, the post-execute outcome is the pause, so no late
// cancel/failure branch can overwrite it.
func TestPausedRunOutcome_KeepsThePause(t *testing.T) {
	repo, _ := newA2AResumeRepository(t)
	ae := &AgentExecutor{repo: repo, log: testAgentLogger()}

	paused := &AgentRun{
		ID:             "run-1",
		Status:         RunStatusPaused,
		StepCount:      120,
		SuspendContext: map[string]any{"reason": string(SuspendReasonStepLimit)},
	}
	outcome := ae.pausedRunOutcome(context.Background(), paused, 120, time.Second, &AskPauseState{})
	require.NotNil(t, outcome)
	assert.Equal(t, RunStatusPaused, outcome.Status)
	assert.Equal(t, "step_limit_reached", outcome.Summary["reason"])
	assert.Equal(t, 120, outcome.Summary["steps"])

	running := &AgentRun{ID: "run-2", Status: RunStatusRunning}
	assert.Nil(t, ae.pausedRunOutcome(context.Background(), running, 5, time.Second, &AskPauseState{}),
		"a running row must not be reported as paused")
	assert.Nil(t, ae.pausedRunOutcome(context.Background(), nil, 5, time.Second, &AskPauseState{}),
		"a missing row must not be reported as paused")
}

// TestPausedRunOutcome_AskUserPauseStaysAwaitingInput keeps the existing
// discrimination between a step-limit pause and a question-answering pause.
func TestPausedRunOutcome_AskUserPauseStaysAwaitingInput(t *testing.T) {
	repo, _ := newA2AResumeRepository(t)
	ae := &AgentExecutor{repo: repo, log: testAgentLogger()}

	ask := &AskPauseState{}
	ask.RequestPause("q-1")

	outcome := ae.pausedRunOutcome(context.Background(),
		&AgentRun{ID: "run-1", Status: RunStatusPaused}, 3, time.Second, ask)
	require.NotNil(t, outcome)
	assert.Equal(t, RunStatusPaused, outcome.Status)
	assert.Equal(t, "awaiting_user_input", outcome.Summary["reason"])
	assert.Equal(t, "q-1", outcome.Summary["question_id"])
}

// TestAbandonedPausedWorkRunTerminalReason_NamesTheStepBudget pins the reaper's
// terminal reason: the one writer that gives up on a pause must not leave a
// cancelled row that says nothing about the step budget.
func TestAbandonedPausedWorkRunTerminalReason_NamesTheStepBudget(t *testing.T) {
	maxSteps := 120
	got := abandonedPausedWorkRunTerminalReason(&pausedWorkRunCandidate{
		RunID:       "run-1",
		StepCount:   120,
		MaxSteps:    &maxSteps,
		PauseReason: string(SuspendReasonStepLimit),
	}, 30*time.Minute)
	assert.Contains(t, got, "step limit reached (120/120)")
	assert.Contains(t, got, "run not resumable")

	assert.Empty(t, abandonedPausedWorkRunTerminalReason(&pausedWorkRunCandidate{
		RunID:       "run-1",
		PauseReason: string(SuspendReasonAwaitingChild),
	}, 30*time.Minute), "an unidentified pause keeps the reason the pause wrote")
}
