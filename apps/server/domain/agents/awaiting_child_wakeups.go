package agents

import (
	"context"
	"fmt"
	"time"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/runstatus"
)

// awaitingChildParentCandidate is a paused run parked on
// SuspendReasonAwaitingChild whose child run has already reached a terminal
// state. The normal wake path (AgentExecutor.maybeWakeParent, from the child's
// own completion) never ran for it: the child was finalised by a route that does
// not own the parent wake — a give-up in ReclaimInterruptedRuns, a cancel served
// by another instance, a run failed after its dispatch job was already retired,
// or an inline child that returned an error. Nothing else resolves the pause:
// ListAbandonedPausedWorkRuns deliberately spares a waiting reason, so the
// stranded parent would stay input-required (holding its work item) until a
// human cancels it (issue #1355).
type awaitingChildParentCandidate struct {
	ParentRunID string `bun:"parent_run_id"`
	ChildRunID  string `bun:"child_run_id"`
}

// ListPausedAwaitingTerminalChildRuns returns paused parent runs whose
// SuspendSignal.WaitingForRunID points at a run that is already terminal and has
// been so for at least olderThan.
//
// The child-side age is the guard, not the parent's: a parent pauses when it
// spawns the child, so a long-running child can make the parent look idle for
// hours while the child is still executing. Waiting for the *child* to have been
// terminal for the window gives the normal completion wake (maybeWakeParent) the
// first chance to resume the parent, and only surfaces a parent that nothing
// woke.
//
// The join is textual rather than a UUID cast on purpose: waiting_for_run_id is
// free-form JSONB, and one corrupt value must not make the whole sweep fail. A
// waiting_for_run_id that does not match a row is not returned here; the caller
// treats a missing child as a terminal failure so the parent is not parked for
// ever.
func (r *Repository) ListPausedAwaitingTerminalChildRuns(ctx context.Context, olderThan time.Duration, limit int) ([]*awaitingChildParentCandidate, error) {
	if olderThan <= 0 {
		return nil, fmt.Errorf("ListPausedAwaitingTerminalChildRuns: olderThan must be positive")
	}
	if limit <= 0 {
		limit = 500
	}
	cutoff := time.Now().Add(-olderThan)
	terminal := make([]string, 0, len(runstatus.Terminal()))
	for _, s := range runstatus.Terminal() {
		terminal = append(terminal, string(s))
	}

	var rows []awaitingChildParentCandidate
	err := r.db.NewRaw(`
		SELECT p.id AS parent_run_id,
		       c.id AS child_run_id
		  FROM kb.agent_runs p
		  JOIN kb.agent_runs c
		    ON c.id::text = p.suspend_context->>'waiting_for_run_id'
		 WHERE p.status = ?
		   AND COALESCE(p.suspend_context->>'reason', '') = ?
		   AND c.status IN (?)
		   AND COALESCE(c.completed_at, c.last_step_at, c.started_at) < ?
		 ORDER BY COALESCE(c.completed_at, c.last_step_at, c.started_at) ASC
		 LIMIT ?`,
		string(RunStatusPaused),
		string(SuspendReasonAwaitingChild),
		bun.In(terminal),
		cutoff,
		limit,
	).Scan(ctx, &rows)
	if err != nil {
		return nil, err
	}
	out := make([]*awaitingChildParentCandidate, 0, len(rows))
	for i := range rows {
		out = append(out, &rows[i])
	}
	return out, nil
}
