package agents

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

type wakeCall struct {
	parentRunID string
	childRunID  string
	childStatus AgentRunStatus
}

type recordingAwaitingChildWaker struct {
	mu    sync.Mutex
	calls []wakeCall
}

func (w *recordingAwaitingChildWaker) WakeAwaitingChildParent(parentRun, childRun *AgentRun) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls = append(w.calls, wakeCall{
		parentRunID: parentRun.ID,
		childRunID:  childRun.ID,
		childStatus: childRun.Status,
	})
}

func (w *recordingAwaitingChildWaker) snapshot() []wakeCall {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]wakeCall, len(w.calls))
	copy(out, w.calls)
	return out
}

// TestStaleRunReaper_WakesParentAwaitingTerminalChild pins issue #1355: a child
// run finalised outside the executor's own completion path never calls
// maybeWakeParent, so its parent stays input-required for ever. The reaper's
// sweep must find exactly those parents — paused on awaiting_child, with a
// terminal child that has been terminal past the grace window — and wake each
// one with the child's actual status.
//
// A child that is still running and a freshly finished child are spared: the
// normal wake still owns them, and reaping them here would race it.
func TestStaleRunReaper_WakesParentAwaitingTerminalChild(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_awaiting_child_wakeup")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	db := tdb.DB
	repo := NewRepository(db)
	_, agentID := seedReaperAgent(t, ctx, tdb, "awaiting-child")

	now := time.Now()
	old := now.Add(-2 * time.Hour)

	insertParent := func(reason, waitingForRunID string) string {
		t.Helper()
		id := uuid.NewString()
		suspend := map[string]any{"reason": reason}
		if waitingForRunID != "" {
			suspend["waiting_for_run_id"] = waitingForRunID
		}
		raw, err := json.Marshal(suspend)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `
			INSERT INTO kb.agent_runs
				(id, agent_id, status, started_at, completed_at, step_count, suspend_context)
			VALUES (?,?,?,?,?,?,?::jsonb)`,
			id, agentID, string(RunStatusPaused), old.Add(-time.Hour), old, 3, string(raw))
		require.NoError(t, err)
		return id
	}

	insertChild := func(status AgentRunStatus, completedAt time.Time, errMsg string) string {
		t.Helper()
		id := uuid.NewString()
		var errPtr any
		if errMsg != "" {
			errPtr = errMsg
		}
		_, err := db.ExecContext(ctx, `
			INSERT INTO kb.agent_runs
				(id, agent_id, status, started_at, completed_at, step_count, summary, error_message)
			VALUES (?,?,?,?,?,?,?::jsonb,?)`,
			id, agentID, string(status), completedAt.Add(-time.Hour), completedAt, 2, `{"output":"child output"}`, errPtr)
		require.NoError(t, err)
		return id
	}

	failedChildID := insertChild(RunStatusError, old, "child executor disappeared")
	strandedParentID := insertParent(string(SuspendReasonAwaitingChild), failedChildID)

	// Spared: the child is still working, so the parent is legitimately waiting.
	runningChildID := insertChild(RunStatusRunning, old, "")
	insertParent(string(SuspendReasonAwaitingChild), runningChildID)

	// Spared: the child finished inside the grace window; the normal completion
	// wake still owns it.
	freshChildID := insertChild(RunStatusSuccess, now.Add(-time.Minute), "")
	insertParent(string(SuspendReasonAwaitingChild), freshChildID)

	// Spared: a human-owned pause is not this sweep's business even if its
	// suspend context happens to reference a terminal run.
	cancelledChildID := insertChild(RunStatusCancelled, old, "")
	insertParent(string(SuspendReasonAwaitingHuman), cancelledChildID)

	t.Run("wakes exactly the stranded parent with the child's status", func(t *testing.T) {
		waker := &recordingAwaitingChildWaker{}
		reaper := NewStaleRunReaper(repo, testAgentLogger())
		reaper.SetAwaitingChildParentWaker(waker)

		reaper.reapAwaitingChildParents(ctx)

		calls := waker.snapshot()
		require.Len(t, calls, 1)
		require.Equal(t, strandedParentID, calls[0].parentRunID)
		require.Equal(t, failedChildID, calls[0].childRunID)
		require.Equal(t, RunStatusError, calls[0].childStatus,
			"the parent must be woken with the child's real terminal status")
	})

	t.Run("no waker leaves the sweep inert", func(t *testing.T) {
		reaper := NewStaleRunReaper(repo, testAgentLogger())
		reaper.reapAwaitingChildParents(ctx) // must not panic or mutate

		var status string
		require.NoError(t, db.NewRaw(`SELECT status FROM kb.agent_runs WHERE id = ?`, strandedParentID).Scan(ctx, &status))
		require.Equal(t, string(RunStatusPaused), status,
			"without a waker the reaper must not cancel or otherwise touch the parent")
	})
}

// TestStaleRunReaper_ReapWakesAwaitingChildParent wires the sweep into reap so
// the periodic path, not just the direct call, covers the stranded parent.
func TestStaleRunReaper_ReapWakesAwaitingChildParent(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_awaiting_child_reap")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	db := tdb.DB
	repo := NewRepository(db)
	_, agentID := seedReaperAgent(t, ctx, tdb, "awaiting-child-reap")

	old := time.Now().Add(-2 * time.Hour)
	childID := uuid.NewString()
	_, err := db.ExecContext(ctx, `
		INSERT INTO kb.agent_runs
			(id, agent_id, status, started_at, completed_at, step_count, summary)
		VALUES (?,?,?,?,?,?,?::jsonb)`,
		childID, agentID, string(RunStatusError), old.Add(-time.Hour), old, 2, `{}`)
	require.NoError(t, err)

	parentID := uuid.NewString()
	raw, err := json.Marshal(map[string]any{
		"reason":             string(SuspendReasonAwaitingChild),
		"waiting_for_run_id": childID,
	})
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO kb.agent_runs
			(id, agent_id, status, started_at, completed_at, step_count, suspend_context)
		VALUES (?,?,?,?,?,?,?::jsonb)`,
		parentID, agentID, string(RunStatusPaused), old.Add(-time.Hour), old, 3, string(raw))
	require.NoError(t, err)

	waker := &recordingAwaitingChildWaker{}
	reaper := NewStaleRunReaper(repo, testAgentLogger())
	reaper.SetAwaitingChildParentWaker(waker)

	reaper.reap(ctx)

	calls := waker.snapshot()
	require.Len(t, calls, 1)
	require.Equal(t, parentID, calls[0].parentRunID)
}
