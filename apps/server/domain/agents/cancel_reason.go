package agents

import (
	"context"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// Run cancellation reasons.
//
// Every writer that moves a run to status `cancelled` records one of these in
// kb.agent_runs.summary->>'reason' (issue #1266). Without it a stopped run is
// visible but not diagnosable: the board used to render every `cancelled` row
// as "cancelled by a person", so a step-budget stop, a lost worker and a
// superseded dispatch were indistinguishable.
const (
	// CancelReasonStepBudget is a stop at the run's step budget. It is not a
	// human decision and must not be offered as "retry" without widening the
	// budget.
	CancelReasonStepBudget = "step-budget"
	// CancelReasonOperator is a stop requested by a person through an operator
	// surface (the admin/chat cancel route, the board's Cancel action).
	CancelReasonOperator = "operator"
	// CancelReasonWorkerLost is a stop because the execution context went away:
	// an abandoned stream, a worker that never came back for a paused run.
	CancelReasonWorkerLost = "worker-lost"
	// CancelReasonSuperseded is a stop because a newer run or dispatch took the
	// subject's single live-run claim.
	CancelReasonSuperseded = "superseded"
)

// RunCancelProvenance is why and by whom a run was cancelled, recorded as
// summary.reason and cancelled_by respectively (issue #1266).
type RunCancelProvenance struct {
	// Reason is one of the CancelReason* values.
	Reason string
	// Actor names the principal that requested the stop, or "" when the stop
	// was system-driven. The constructor CancelledBy is the normal way to set
	// the pair.
	Actor string
}

// CancelOption configures a run cancelling writer. Options exist so a writer
// that has no provenance (legacy tests, internal callers) still compiles while
// every production path states its reason explicitly.
type CancelOption func(*RunCancelProvenance)

// CancelledBy is the cancel option that records why a run was stopped and, for
// a person-ordered stop, who ordered it.
func CancelledBy(reason, actor string) CancelOption {
	return func(p *RunCancelProvenance) {
		p.Reason = reason
		p.Actor = actor
	}
}

// applyCancelOptions folds the option set into one provenance value.
func applyCancelOptions(opts []CancelOption) RunCancelProvenance {
	var p RunCancelProvenance
	for _, opt := range opts {
		if opt != nil {
			opt(&p)
		}
	}
	return p
}

// CancellerFromContext names the authenticated principal behind a cancel, or
// "" when the context carries no user (background/system work). A user profile
// id is preferred; an API token id is recorded as token:<id> so a token-driven
// stop is still attributable.
func CancellerFromContext(ctx context.Context) string {
	user := auth.UserFromContext(ctx)
	if user != nil {
		if user.ID != "" {
			return user.ID
		}
		if user.APITokenID != "" {
			return "token:" + user.APITokenID
		}
	}
	return ""
}

// mergeCancelReason records why the run was cancelled, replacing any earlier
// reason. It is for the writer that owns the cancel intent.
func mergeCancelReason(q *bun.UpdateQuery, reason string) *bun.UpdateQuery {
	if reason == "" {
		return q
	}
	return q.Set(`summary = COALESCE(summary, '{}'::jsonb) || jsonb_build_object('reason', ?::text)`, reason)
}

// cancelReasonRecorded is the SQL predicate for "this row already records why it
// was stopped". It is the shared definition behind mergeCancelReasonIfUnset,
// which writes a fallback reason only when this is false, and
// preserveCancelledRunSummary, which declines to overwrite a summary once this
// is true — one predicate so the two cannot disagree about what a recorded
// reason is.
const cancelReasonRecorded = `NULLIF(summary->>'reason', '') IS NOT NULL`

// mergeCancelReasonIfUnset records why the run was cancelled only when the row
// carries no reason yet, so a finalizer cannot overwrite the reason recorded by
// the writer that requested the cancel.
func mergeCancelReasonIfUnset(q *bun.UpdateQuery, reason string) *bun.UpdateQuery {
	if reason == "" {
		return q
	}
	return q.Set(`summary = CASE
		WHEN `+cancelReasonRecorded+`
		THEN summary
		ELSE COALESCE(summary, '{}'::jsonb) || jsonb_build_object('reason', ?::text) END`, reason)
}

// preserveCancelledRunSummary keeps the summary a durable cancel already wrote
// when a completion writer loses the race against it. A run parked in
// "cancelling" finalizes as "cancelled" in the same UPDATE (setTerminalStatus),
// so writing the completing execution's own summary there would erase the
// summary.reason the cancel request recorded — the row would say it was stopped
// without saying why (issue #1266). The guard reads the pre-UPDATE row, like the
// other CASE expressions in a terminal write, so it needs no read-modify-write.
//
// The status arm matters: a summary.reason on a non-cancelling row is not a
// cancel provenance (a pause reason, for instance), and freezing the summary
// for it would drop the completing run's own result.
func preserveCancelledRunSummary(q *bun.UpdateQuery, summary map[string]any) *bun.UpdateQuery {
	return q.Set(`summary = CASE WHEN status = ? AND `+cancelReasonRecorded+`
		THEN summary ELSE ? END`, RunStatusCancelling, summary)
}

// recordCanceller writes the canceller only when one is known, and never
// overwrites an attribution already on the row.
func recordCanceller(q *bun.UpdateQuery, actor string) *bun.UpdateQuery {
	if actor == "" {
		return q
	}
	return q.Set(`cancelled_by = COALESCE(NULLIF(cancelled_by, ''), ?)`, actor)
}

// withCancelProvenance applies an authoritative cancel intent: the reason
// replaces any earlier one.
func withCancelProvenance(q *bun.UpdateQuery, p RunCancelProvenance) *bun.UpdateQuery {
	return recordCanceller(mergeCancelReason(q, p.Reason), p.Actor)
}

// withCancelProvenanceIfUnset applies a fallback provenance: the reason is only
// written when nothing more specific is already recorded on the row.
func withCancelProvenanceIfUnset(q *bun.UpdateQuery, p RunCancelProvenance) *bun.UpdateQuery {
	return recordCanceller(mergeCancelReasonIfUnset(q, p.Reason), p.Actor)
}
