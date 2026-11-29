package agents

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestListPausedAwaitingTerminalChildRunsRejectsNonPositiveThreshold guards the
// sweep's safety contract: an unconditional query would wake every parent that
// is merely waiting for a child that is still running.
func TestListPausedAwaitingTerminalChildRunsRejectsNonPositiveThreshold(t *testing.T) {
	repo := NewRepository(nil)
	for _, olderThan := range []time.Duration{0, -time.Minute} {
		_, err := repo.ListPausedAwaitingTerminalChildRuns(context.Background(), olderThan, 10)
		require.Error(t, err)
	}
}

// TestListPausedAwaitingTerminalChildRunsSelectsOnlyStrandedParents pins the
// shape of the sweep query (issue #1355): it must join the paused parent to the
// run named in its suspend signal, require the child to be terminal, and apply
// the child-age guard so the normal completion wake gets first refusal.
func TestListPausedAwaitingTerminalChildRunsSelectsOnlyStrandedParents(t *testing.T) {
	resetCaptureDriver()
	repo := newCaptureExecRepository(t)

	_, err := repo.ListPausedAwaitingTerminalChildRuns(context.Background(), 30*time.Minute, 10)
	require.NoError(t, err)

	q := sharedCaptureDriver.lastQuery()
	require.Contains(t, q, "kb.agent_runs", "the sweep must read agent runs; got: %s", q)
	require.Contains(t, q, "waiting_for_run_id", "the sweep must key off the suspend signal's child id; got: %s", q)
	require.Contains(t, q, "c.status IN (", "the child must be restricted to terminal statuses; got: %s", q)
	for _, terminal := range []string{"'completed'", "'skipped'", "'failed'", "'cancelled'"} {
		require.Contains(t, q, terminal, "terminal status %s must be eligible; got: %s", terminal, q)
	}
	require.Contains(t, q, "completed_at", "the sweep must use the child's completion time as the idle guard; got: %s", q)
	require.Contains(t, q, "c.id::text", "the join must not cast untrusted jsonb to uuid; got: %s", q)
}

// TestChildRunOutputText covers the value the parent's resumed tool response
// carries for each terminal child outcome.
func TestChildRunOutputText(t *testing.T) {
	t.Run("success relays the child's output", func(t *testing.T) {
		run := &AgentRun{Status: RunStatusSuccess, Summary: map[string]any{"output": "all done"}}
		require.Equal(t, "all done", childRunOutputText(run))
	})
	t.Run("success without output stays empty", func(t *testing.T) {
		run := &AgentRun{Status: RunStatusSuccess, Summary: map[string]any{}}
		require.Empty(t, childRunOutputText(run))
	})
	t.Run("failure names the status and cause", func(t *testing.T) {
		msg := "tool exploded"
		run := &AgentRun{ID: "child-1", Status: RunStatusError, ErrorMessage: &msg, Summary: map[string]any{}}
		out := childRunOutputText(run)
		require.Contains(t, out, "child-1")
		require.Contains(t, out, string(RunStatusError))
		require.Contains(t, out, "tool exploded")
	})
	t.Run("cancellation names the status", func(t *testing.T) {
		run := &AgentRun{ID: "child-2", Status: RunStatusCancelled, Summary: map[string]any{}}
		out := childRunOutputText(run)
		require.Contains(t, out, string(RunStatusCancelled))
	})
	t.Run("nil child is safe", func(t *testing.T) {
		require.Empty(t, childRunOutputText(nil))
	})
}
