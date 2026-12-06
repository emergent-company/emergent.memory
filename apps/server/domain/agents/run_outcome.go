package agents

import (
	"context"
	"strings"
)

// Run-outcome failure classes.
//
// These are written on kb.agent_runs.failure_class when a run reaches a
// terminal state, so the board can answer "why did this work item stop?"
// without joining the work block, the tool calls or the issue. They are a
// different axis from FailureClass (work_transitions.go): that one drives the
// item-level failure policy (retry/block), while these describe the run's
// outcome for a human reading the board.
const (
	// FailureClassNoArtifact is a completed work run that produced nothing: no
	// file write and no commit. It is the most common bad ending and the one the
	// board used to render as success.
	FailureClassNoArtifact FailureClass = "no_artifact"
	// FailureClassNonConverging is a completed work run whose last
	// nonConvergingWindowSteps steps contain no write: it ran but stopped making
	// progress before it finished.
	FailureClassNonConverging FailureClass = "non_converging"
	// FailureClassFailed is a terminal failure with an error that matches no more
	// specific class.
	FailureClassFailed FailureClass = "failed"
	// FailureClassCancelled is a run a human stopped. It is distinct from a
	// platform kill so the board does not report a user stop as a fault.
	FailureClassCancelled FailureClass = "cancelled"
	// FailureClassProviderError is an LLM provider failure (no choices, 5xx,
	// exhausted quota) that is not the agent's or the item's fault.
	FailureClassProviderError FailureClass = "provider_error"
	// FailureClassStepWatchdog is a run killed by the no-progress watchdog.
	FailureClassStepWatchdog FailureClass = "step_watchdog"
	// FailureClassServerRestart is a run killed by a server restart or queue
	// teardown, not by anything the agent or the item did.
	FailureClassServerRestart FailureClass = "server_restarted"
	// FailureClassWorkerLost is a cancelled run whose execution context went
	// away: an abandoned stream, or a worker that never came back for a paused
	// run. It is not a person giving up (issue #1266).
	FailureClassWorkerLost FailureClass = "worker_lost"
	// FailureClassSuperseded is a cancelled run replaced by a newer run or
	// dispatch for the same subject (issue #1266).
	FailureClassSuperseded FailureClass = "superseded"
)

// nonConvergingWindowSteps is N from the run-outcome design: a completed run
// whose last N steps wrote nothing is not converging.
const nonConvergingWindowSteps = 10

// runOutcomeFacts are the run-row and tool-call facts the outcome class is
// derived from. Deliberately no issue/PR lookup and no GitHub call: every fact
// lives in the product database.
type runOutcomeFacts struct {
	// WorkRun is true when the run is attached to a work object. Only work runs
	// are judged on whether they produced an artifact; a chat run is not.
	WorkRun bool
	// HasArtifact is true when the run made at least one write or commit, or
	// completed an external work product such as a review submission.
	HasArtifact bool
	// TailArtifact is true when the run produced such an artifact within its
	// last nonConvergingWindowSteps steps.
	TailArtifact bool
	// CancelReason is the run's summary.reason when it was cancelled, in the
	// vocabulary recorded by the cancel writers (issue #1266).
	CancelReason string
}

// classifyRunOutcome maps a terminal run to its outcome class, or "" when the
// run needs no class (a successful chat run, a skipped run). It is pure so the
// policy is unit-testable without a database.
func classifyRunOutcome(status AgentRunStatus, errorMessage string, facts runOutcomeFacts) FailureClass {
	switch status {
	case RunStatusSuccess:
		if !facts.WorkRun {
			return ""
		}
		if !facts.HasArtifact {
			return FailureClassNoArtifact
		}
		if !facts.TailArtifact {
			return FailureClassNonConverging
		}
		return ""
	case RunStatusError:
		if cls := classifyRunErrorMessage(errorMessage); cls != "" {
			return cls
		}
		return FailureClassFailed
	case RunStatusCancelled:
		// The recorded cancel reason is the most specific evidence: a stop at
		// the step budget is not a person giving up, and a lost worker is not
		// an operator action (issue #1266).
		switch facts.CancelReason {
		case CancelReasonStepBudget:
			return FailureClassStepLimit
		case CancelReasonWorkerLost:
			return FailureClassWorkerLost
		case CancelReasonSuperseded:
			return FailureClassSuperseded
		}
		if cls := classifyRunErrorMessage(errorMessage); cls != "" {
			return cls
		}
		return FailureClassCancelled
	default:
		// Queued/running/paused/skipped/input-required are not terminal
		// outcomes. A step-limit pause writes its class explicitly.
		return ""
	}
}

// classifyRunErrorMessage maps a terminal run's error text to an infrastructure
// class. The patterns are the ones actually observed in production (issue
// #1416): provider errors, the step watchdog, and restarts all used to be
// indistinguishable from a user cancel.
func classifyRunErrorMessage(msg string) FailureClass {
	if msg == "" {
		return ""
	}
	lower := strings.ToLower(msg)
	switch {
	case isStepWatchdogMessage(lower):
		return FailureClassStepWatchdog
	case strings.Contains(lower, "server restarted") ||
		strings.Contains(lower, "queue teardown") ||
		strings.Contains(lower, "server is shutting down"):
		return FailureClassServerRestart
	// Budget is checked before the generic provider signature: a spending-cap
	// 429 arrives wrapped in the provider's own error text (the url alone
	// contains "openai-compatible"), and calling it a bare provider error hides
	// the one thing an operator can act on (#1532).
	case isProviderBudgetMessage(lower) ||
		strings.Contains(lower, "spending limit") ||
		strings.Contains(lower, "spending cap") ||
		strings.Contains(lower, "budget exceeded"):
		return FailureClassBudget
	case strings.Contains(lower, "openai-compatible") ||
		strings.Contains(lower, "response had no choices") ||
		strings.Contains(lower, "resource_exhausted") ||
		strings.Contains(lower, "provider") ||
		strings.Contains(lower, "unavailable") ||
		strings.Contains(lower, "503"):
		return FailureClassProviderError
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return FailureClassTimeout
	default:
		return ""
	}
}

// isStepWatchdogMessage reports whether a terminal error text names the
// no-progress step watchdog (the cancel reason executor_watchdog.go records).
// It is shared by the board's outcome classifier and the item failure policy so
// the two cannot disagree about what a watchdog stop is (issue #2013).
func isStepWatchdogMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "step watchdog") || strings.Contains(lower, "no progress within")
}

// terminalRunOutcome combines the run's own terminal status with its tool-call
// history and stamps failure_class when the row does not already carry one. A
// class written by a work block (step_limit, budget) wins over any computed
// one, so this never overwrites a more specific producer.
func (r *Repository) terminalRunOutcome(ctx context.Context, runID string) {
	if r == nil || runID == "" {
		return
	}
	facts, status, errMsg, err := r.loadRunOutcomeFacts(ctx, runID)
	if err != nil {
		return // best effort: the terminal write already succeeded
	}
	cls := classifyRunOutcome(status, errMsg, facts)
	if cls == "" {
		return
	}
	_ = r.setRunFailureClassIfUnset(ctx, runID, cls)
}

// reviewSubmitToolCallPredicate is the SQL predicate deciding whether one tool
// call posted a review verdict: a completed github-review-submit that did not
// report ok=false. It is shared by the artifact classifier (a verdict is a work
// artifact) and by the terminal-run listener deciding whether a review run owes
// the head a failing `reviewed` check (issue #1768), so the two can never
// disagree about what "a verdict was posted" means.
const reviewSubmitToolCallPredicate = `(c.tool_name = 'github-review-submit'
					       AND c.status = 'completed'
					       AND COALESCE(c.output->>'ok', 'true') <> 'false')`

// artifactToolCallPredicate is the SQL predicate deciding whether one tool call
// produced a work artifact: a file write/edit, a workspace_git commit, or a
// posted review verdict. It is shared by the outcome classifier and
// RunHasArtifact so the two can never disagree about what "the run produced
// something" means.
const artifactToolCallPredicate = `(c.tool_name IN ('workspace_write', 'workspace_edit')
					       OR (c.tool_name = 'workspace_git' AND c.input->>'action' = 'commit')
					       OR ` + reviewSubmitToolCallPredicate + `)`

// loadRunOutcomeFacts reads the authoritative terminal row and its tool calls in
// one query. Reading back (instead of trusting the caller's arguments) keeps the
// classification correct when a durable cancel rewrote the terminal status and
// message inside the same UPDATE.
//
// A write counts as an artifact when the tool was workspace_write or
// workspace_edit, or when it was a workspace_git commit -- a commit counts even
// if no file tool ran, because the agent may have edited through bash.
//
// A successful github-review-submit also counts. A review run never writes a
// file: its work product is the external review submission, so inferring "no
// artifact" from the absence of file writes labelled every successful review
// no_artifact, including the runs that posted the MERGE verdict that unblocked a
// pull request (#1534). The run's own facts supply the artifact: the step must
// have completed and not report ok=false, so a refused or errored submit is
// still judged as producing nothing.
//
// The tool names are written literally in artifactToolCallPredicate, shared by
// both `COUNT(*) FILTER` blocks above and by RunHasArtifact. A Go slice is not
// used: `bun.In(writeToolNames)` would render the identical IN list anyway --
// bun interpolates the slice rather than binding it -- so a slice would only
// move the literals, not remove them. #1452 declared a `writeToolNames` slice
// for this and never referenced it; the rule lives in the predicate.
func (r *Repository) loadRunOutcomeFacts(ctx context.Context, runID string) (runOutcomeFacts, AgentRunStatus, string, error) {
	var row struct {
		WorkRun      bool   `bun:"work_run"`
		Status       string `bun:"status"`
		ErrorMessage string `bun:"error_message"`
		CancelReason string `bun:"cancel_reason"`
		HasArtifact  int64  `bun:"has_artifact"`
		TailArtifact int64  `bun:"tail_artifact"`
	}
	err := r.db.NewRaw(`
		SELECT
			(ar.subject_object_id IS NOT NULL) AS work_run,
			ar.status AS status,
			COALESCE(ar.error_message, '') AS error_message,
			COALESCE(ar.summary->>'reason', '') AS cancel_reason,
			COALESCE(tc.has_artifact, 0) AS has_artifact,
			COALESCE(tc.tail_artifact, 0) AS tail_artifact
		FROM kb.agent_runs ar
		LEFT JOIN LATERAL (
			SELECT
				COUNT(*) FILTER (WHERE `+artifactToolCallPredicate+`) AS has_artifact,
					COUNT(*) FILTER (WHERE `+artifactToolCallPredicate+`
					  AND c.step_number > ar.step_count - ?
					) AS tail_artifact
			FROM kb.agent_run_tool_calls c
			WHERE c.run_id = ar.id
		) tc ON true
		WHERE ar.id = ?`, nonConvergingWindowSteps, runID).Scan(ctx, &row)
	if err != nil {
		return runOutcomeFacts{}, "", "", err
	}
	return runOutcomeFacts{
		WorkRun:      row.WorkRun,
		HasArtifact:  row.HasArtifact > 0,
		TailArtifact: row.TailArtifact > 0,
		CancelReason: row.CancelReason,
	}, AgentRunStatus(row.Status), row.ErrorMessage, nil
}

// RunHasArtifact reports whether a run produced a work artifact: a file write,
// a commit, or a completed review submission. It is the same test the outcome
// classifier uses, exposed so the work-run failure router can tell "the agent
// crashed" from "this run produced nothing to show". The latter is not evidence
// the agent is broken, and must never count against its circuit breaker
// (issue #1699).
func (r *Repository) RunHasArtifact(ctx context.Context, runID string) (bool, error) {
	if r == nil || runID == "" {
		return true, nil
	}
	var row struct {
		Count int64 `bun:"count"`
	}
	err := r.db.NewRaw(`
		SELECT COUNT(*) FILTER (WHERE `+artifactToolCallPredicate+`) AS count
		  FROM kb.agent_run_tool_calls c
		 WHERE c.run_id = ?`, runID).Scan(ctx, &row)
	if err != nil {
		return true, err
	}
	return row.Count > 0, nil
}

// SetRunFailureClass records an outcome class on a run, overwriting any previous
// value. It is for the producers that own a more specific verdict than the
// generic finalization classification (the step-limit park). Nil/empty inputs
// are no-ops.
func (r *Repository) SetRunFailureClass(ctx context.Context, runID string, class FailureClass) error {
	if r == nil || runID == "" || class == "" {
		return nil
	}
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("failure_class = ?", string(class)).
		Where("id = ?", runID).
		Exec(ctx)
	return err
}

// SetLatestSubjectRunFailureClass records an outcome class on the newest run of
// a work item. It is used by the block producers (budget park, step-limit park)
// when the block, not a run finalization, is what explains why the item
// stopped: the board still needs the class on the run it displays.
func (r *Repository) SetLatestSubjectRunFailureClass(ctx context.Context, canonicalID string, class FailureClass) error {
	if r == nil || canonicalID == "" || class == "" {
		return nil
	}
	_, err := r.db.NewRaw(`
		UPDATE kb.agent_runs
		   SET failure_class = ?
		 WHERE id = (
		       SELECT id FROM kb.agent_runs
		        WHERE subject_object_id = ?::uuid
		        ORDER BY created_at DESC
		        LIMIT 1
		 )`, string(class), canonicalID).Exec(ctx)
	return err
}

// setRunFailureClassIfUnset records an outcome class only when the run carries
// none, so a class already written by a block wins over a computed one.
func (r *Repository) setRunFailureClassIfUnset(ctx context.Context, runID string, class FailureClass) error {
	if r == nil || runID == "" || class == "" {
		return nil
	}
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("failure_class = ?", string(class)).
		Where("id = ?", runID).
		Where("failure_class IS NULL").
		Exec(ctx)
	return err
}
