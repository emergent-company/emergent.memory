package agents

import (
	"context"
	"strings"
)

// RunTerminalEvent describes a run that has just reached a terminal status.
//
// It exists because the code that finalizes a run cannot repair the state around
// it: the source-event claim that gated the delivery, and the head-bound
// `reviewed` check waiting for a verdict, both live in the sources module. A
// review run that ended without a verdict left the required check in_progress
// for ever, so no promotion could satisfy it (issue #1768).
type RunTerminalEvent struct {
	ProjectID string
	RunID     string
	AgentID   string
	AgentName string
	Status    AgentRunStatus
	// Reason carries the run's error_message, or its skip_reason for a skipped
	// run. Empty for a run that finished without a message.
	Reason string
	// FailureClass is the run-outcome classification (for example no_artifact).
	// Unlike Reason it is a closed vocabulary, so a listener may publish it in a
	// repository-visible check summary.
	FailureClass string
	// SubjectObjectID is the work object the run was dispatched for, if any.
	SubjectObjectID string
	ObjectType      string
	// SourceSubject is the verified source identity persisted on the run.
	SourceSubject *SourceSubject
}

// RunTerminalListener observes a run reaching a terminal status. It runs on
// whichever goroutine finalized the run, so implementations must be quick and
// must not fail the transition.
type RunTerminalListener func(ctx context.Context, ev RunTerminalEvent)

// AddRunTerminalListener registers a listener for terminal runs. Registered
// once at construction by the sources module; nil-safe.
func (r *Repository) AddRunTerminalListener(fn RunTerminalListener) {
	if r == nil || fn == nil {
		return
	}
	r.runTerminalMu.Lock()
	defer r.runTerminalMu.Unlock()
	r.runTerminalListeners = append(r.runTerminalListeners, fn)
}

// NotifyRunTerminal fans a terminal-run event out to every listener. A listener
// panic must not take down the goroutine that finalized the run, and a listener
// error is that listener's responsibility to log.
func (r *Repository) NotifyRunTerminal(ctx context.Context, ev RunTerminalEvent) {
	if r == nil {
		return
	}
	r.runTerminalMu.RLock()
	listeners := append([]RunTerminalListener(nil), r.runTerminalListeners...)
	r.runTerminalMu.RUnlock()
	for _, fn := range listeners {
		func() {
			defer func() { _ = recover() }()
			fn(ctx, ev)
		}()
	}
}

// notifyRunTerminal reads the run that just finalized and fans its event out.
// It is best effort: the terminal write already succeeded, so a read failure is
// dropped rather than surfaced to the caller.
func (r *Repository) notifyRunTerminal(ctx context.Context, runID string) {
	if r == nil || strings.TrimSpace(runID) == "" || !r.hasRunTerminalListeners() {
		return
	}
	run, err := r.FindRunByID(ctx, runID)
	if err != nil || run == nil {
		return
	}
	ev := RunTerminalEvent{
		RunID:         run.ID,
		AgentID:       run.AgentID,
		Status:        run.Status,
		SourceSubject: run.SourceSubject,
	}
	if run.Agent != nil {
		ev.ProjectID = run.Agent.ProjectID
		ev.AgentName = run.Agent.Name
	}
	if run.SubjectObjectID != nil {
		ev.SubjectObjectID = *run.SubjectObjectID
	}
	if run.SubjectObjectType != nil {
		ev.ObjectType = *run.SubjectObjectType
	}
	if run.ErrorMessage != nil {
		ev.Reason = strings.TrimSpace(*run.ErrorMessage)
	}
	if ev.Reason == "" && run.SkipReason != nil {
		ev.Reason = strings.TrimSpace(*run.SkipReason)
	}
	if run.FailureClass != nil {
		ev.FailureClass = strings.TrimSpace(*run.FailureClass)
	}
	r.NotifyRunTerminal(ctx, ev)
}

// hasRunTerminalListeners reports whether any listener is registered, so a
// repository with none pays no extra read on every terminal write.
func (r *Repository) hasRunTerminalListeners() bool {
	if r == nil {
		return false
	}
	r.runTerminalMu.RLock()
	defer r.runTerminalMu.RUnlock()
	return len(r.runTerminalListeners) > 0
}

// finalizeRunSideEffects is the bookkeeping every first-time terminal run
// transition owes: the run-outcome class, the terminal listener notification,
// and the release of any work lease the run held. All are best effort; the
// terminal write already succeeded, and the next acquire sweeps a claim left by
// a holder that finalized without releasing it (expiry remains the backstop for
// the agent-run slot scope).
func (r *Repository) finalizeRunSideEffects(ctx context.Context, runID string) {
	r.releaseWorkLeaseBestEffort(ctx, runID)
	r.terminalRunOutcome(ctx, runID)
	r.notifyRunTerminal(ctx, runID)
}

// RunSubmittedReviewVerdict reports whether a run posted a review verdict: a
// completed github-review-submit that did not report ok=false. The predicate is
// the same one the run-outcome classifier uses to count a review submission as a
// work artifact, so the two can never disagree about what "a verdict was posted"
// means.
//
// A review lane that ended without one owes the head a terminal `reviewed`
// check: no verdict exists for this head, and leaving the required check
// in_progress is what blocked a promotion for ever (issue #1768).
func (r *Repository) RunSubmittedReviewVerdict(ctx context.Context, runID string) (bool, error) {
	if r == nil || strings.TrimSpace(runID) == "" {
		return false, nil
	}
	var row struct {
		Count int64 `bun:"count"`
	}
	err := r.db.NewRaw(`
		SELECT COUNT(*) AS count
		  FROM kb.agent_run_tool_calls c
		 WHERE c.run_id = ? AND `+reviewSubmitToolCallPredicate, runID).Scan(ctx, &row)
	if err != nil {
		return false, err
	}
	return row.Count > 0, nil
}
