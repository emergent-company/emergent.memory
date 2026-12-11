package agents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/tasks"
)

// FailureClass classifies a failed run for the object-driven failure policy
// (design.md "Failure policy"). Only retryable and deterministic failures
// consume the per-item budget.
type FailureClass string

const (
	FailureClassRetryable     FailureClass = "retryable"
	FailureClassDeterministic FailureClass = "deterministic"
	FailureClassHuman         FailureClass = "human"
	FailureClassQuota         FailureClass = "quota"
	FailureClassCapability    FailureClass = "capability"
	FailureClassProtocol      FailureClass = "protocol"
	FailureClassTimeout       FailureClass = "timeout"
	// FailureClassBudget is a project spending-window block. It is neither the
	// agent's fault nor the item's: it must not increment the agent failure
	// counter (which auto-disables agents) nor consume the item failure budget.
	FailureClassBudget FailureClass = "budget"
	// FailureClassStepLimit marks a durable block written when a run paused at
	// its step budget and nothing resumed it. It is auto-recoverable like a
	// budget park: the run stopped, the item did not fail. The reconciler
	// clears it and dispatches a fresh run with a continuation note, up to
	// stepLimitAutoResumeLimit exhaustions; only then does it stay parked for a
	// human (issue #993 follow-up).
	FailureClassStepLimit FailureClass = "step_limit"
)

// isProviderBudgetMessage reports whether an error body names a provider or
// gateway spending-cap refusal rather than an item or agent fault. The litellm
// gateway answers a capped project with a 429 whose body reads
// `{"error":{"message":"Budget has been exceeded! ...","type":"budget_exceeded"}}`.
// Those spellings match neither the typed gate error nor the generic quota
// signatures, so before #1532 such a run fell through to deterministic, was
// treated as a poison item and wrote a durable block that outlived the budget.
func isProviderBudgetMessage(s string) bool {
	if s == "" {
		return false
	}
	s = strings.ToLower(s)
	return strings.Contains(s, "budget_exceeded") ||
		strings.Contains(s, "budget has been exceeded")
}

// isBudgetFailure reports whether err is a project budget-window block: either
// the typed gate error or a provider spending-cap refusal carrying its
// signature. A capped project is neither the agent's fault nor the item's, so
// every caller that routes on this predicate parks or releases the item instead
// of consuming a failure budget.
func isBudgetFailure(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*BudgetExceededError](err); ok {
		return true
	}
	return isProviderBudgetMessage(err.Error())
}

// defaultWorkFailureLimit is the per-item failure budget applied when the agent
// definition's workConfig does not set failureLimit.
const defaultWorkFailureLimit = 3

// defaultWorkRevisionLimit is the rework (revision) cap applied when the agent
// definition's workConfig does not set revisionLimit: after this many
// request-changes rounds the item escalates to a human instead of re-enqueuing.
const defaultWorkRevisionLimit = 3

// QuotaError is a typed provider quota/rate-limit error. It is the minimal
// net-new structured typing that lets the worker pool route quota failures to
// the agent-level breaker instead of consuming the item budget. The executor's
// in-run handling (RESOURCE_EXHAUSTED auto-disable, transient 429 retry) still
// happens first; this type is surfaced for failures that escape that path.
type QuotaError struct{ msg string }

func (e *QuotaError) Error() string { return e.msg }

// NewQuotaError wraps a provider quota/rate-limit failure.
func NewQuotaError(msg string) *QuotaError { return &QuotaError{msg: msg} }

// CapabilityError is a typed "wrong specialist" failure. When an assigned agent
// signals it cannot perform the work, the item is unassigned and returned to
// ready rather than consuming the item budget.
type CapabilityError struct{ msg string }

func (e *CapabilityError) Error() string { return e.msg }

// NewCapabilityError wraps a capability (wrong-specialist) failure.
func NewCapabilityError(msg string) *CapabilityError { return &CapabilityError{msg: msg} }

// isQuotaError reports whether err is a provider quota/rate-limit failure,
// either typed or matching the provider's textual signature.
func isQuotaError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*QuotaError](err); ok {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "RESOURCE_EXHAUSTED") ||
		strings.Contains(s, "spending cap") ||
		strings.Contains(s, "quota")
}

// isCapabilityError reports whether err is a capability (wrong-specialist)
// failure.
func isCapabilityError(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := errors.AsType[*CapabilityError](err); ok {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "capability") || strings.Contains(s, "wrong specialist")
}

// classifyRunFailure maps a run's terminal outcome to a failure class.
func classifyRunFailure(execErr error, result *ExecuteResult) FailureClass {
	if execErr != nil {
		// Budget is checked before quota: a budget gate may fail open and a
		// provider quota message must not be mistaken for a project cap.
		if isBudgetFailure(execErr) {
			return FailureClassBudget
		}
		if isQuotaError(execErr) {
			return FailureClassQuota
		}
		if isCapabilityError(execErr) {
			return FailureClassCapability
		}
		if isRetryableErr(execErr) {
			return FailureClassRetryable
		}
		// A detector stop that surfaced as an error carries its own message
		// rather than a reason the policy knows (#2013).
		if isStepWatchdogMessage(execErr.Error()) {
			return FailureClassStepWatchdog
		}
		return FailureClassDeterministic
	}
	if result != nil && result.Status == RunStatusError {
		if r, ok := result.Summary["reason"].(string); ok && r == "timeout" {
			return FailureClassTimeout
		}
		// The no-progress watchdog records its cancel reason as the error and
		// a generic `cancelled` reason, so it used to fall through to
		// deterministic and block the item as poison (#2013). A watchdog stop
		// means the run made no progress, not that the input is unrecoverable:
		// it is the same class as a timeout, and finishWorkRun retries it on
		// the item budget instead of parking the item for a manual clear.
		if msg, ok := result.Summary["error"].(string); ok && isStepWatchdogMessage(msg) {
			return FailureClassStepWatchdog
		}
		return FailureClassDeterministic
	}
	return FailureClassDeterministic
}

// isRetryableErr reports a transient (provider 5xx / unavailable) failure that
// should be retried. Rate-limit (429) is excluded — that is quota, not retryable.
func isRetryableErr(err error) bool {
	s := err.Error()
	if strings.Contains(s, "23503") || strings.Contains(s, "foreign key constraint") {
		return false
	}
	return strings.Contains(s, "503") || strings.Contains(s, "UNAVAILABLE") || strings.Contains(s, "500")
}

// workConfigOf returns the agent definition's work config, or the zero value
// (defaults) when the definition is nil.
func workConfigOf(def *AgentDefinition) AgentWorkConfig {
	if def == nil {
		return AgentWorkConfig{}
	}
	return def.WorkConfig
}

// effectiveWorkPolicy is the resolved per-item failure budget and retry attempt
// budget for a work run, after applying precedence: per-type override >
// agent-definition value > built-in default (P4.3).
type effectiveWorkPolicy struct {
	failureLimit int
	maxAttempts  int
}

// resolveWorkPolicy resolves the effective failureLimit and retry maxAttempts
// for a work run's subject type, layering per-type overrides over the agent
// definition. When the subject type is empty or its config is unavailable, the
// agent-definition values (or defaults) apply unchanged.
func (p *WorkerPool) resolveWorkPolicy(ctx context.Context, projectID, subjectType string, agentDef *AgentDefinition) effectiveWorkPolicy {
	wc := workConfigOf(agentDef)
	pol := effectiveWorkPolicy{
		failureLimit: wc.FailureLimitValue(),
		maxAttempts:  1,
	}
	if wc.RetryPolicy.MaxAttempts > 0 {
		pol.maxAttempts = wc.RetryPolicy.MaxAttempts
	}
	if p.workObjects == nil || subjectType == "" {
		return pol
	}
	cfg, err := p.workObjects.GetObjectTypeWorkConfig(ctx, projectID, subjectType)
	if err != nil || cfg == nil {
		return pol
	}
	if cfg.FailureLimit > 0 {
		pol.failureLimit = cfg.FailureLimit
	}
	if cfg.RetryPolicy != nil && cfg.RetryPolicy.MaxAttempts > 0 {
		pol.maxAttempts = cfg.RetryPolicy.MaxAttempts
	}
	return pol
}

// finishWorkRun applies the run-end → item-transition mapping (design.md
// "Run-end → item-transition mapping") for a subject-object run. It is the
// single place a work run's terminal outcome is translated into an item
// transition and a failure-budget effect. The caller returns immediately after.
func (p *WorkerPool) finishWorkRun(ctx context.Context, log *slog.Logger, job *AgentRunJob, run *AgentRun, agent *Agent, agentDef *AgentDefinition, result *ExecuteResult, execErr error) {
	if run.SubjectObjectID == nil || *run.SubjectObjectID == "" {
		return
	}
	canonicalID := *run.SubjectObjectID
	projectID := agent.ProjectID
	subjectType := ""
	if run.SubjectObjectType != nil {
		subjectType = *run.SubjectObjectType
	}

	// success with a terminator → done/review (already transitioned by the tool).
	if execErr == nil && result != nil && result.Status == RunStatusSuccess {
		if term, _ := result.Summary["work_terminator"].(string); term != "" {
			if err := p.repo.CompleteJob(ctx, job.ID, job.RunID); err != nil {
				log.Warn("failed to complete work run job", slog.String("error", err.Error()))
			}
			_ = p.repo.ResetFailureCounter(ctx, agent.ID)
			_ = p.repo.ClearWorkItemState(ctx, projectID, canonicalID)
			p.clearWorkBlock(ctx, log, canonicalID)
			log.Info("work run finalized with terminator", slog.String("terminator", term), slog.String("canonical_id", canonicalID))
			return
		}
		// A review tool may have finalized the lane directly (done/revision) even
		// though it is not a work_complete terminator. Treat a terminal lane as
		// finalized instead of a protocol violation.
		if head, err := p.workObjects.GetHeadObject(ctx, projectID, canonicalID); err == nil && (isTerminalLaneStatus(head) || isIssueReviewFinal(head)) {
			if err := p.repo.CompleteJob(ctx, job.ID, job.RunID); err != nil {
				log.Warn("failed to complete finalized work run job", slog.String("error", err.Error()))
			}
			_ = p.repo.ResetFailureCounter(ctx, agent.ID)
			_ = p.repo.ClearWorkItemState(ctx, projectID, canonicalID)
			p.clearWorkBlock(ctx, log, canonicalID)
			log.Info("work run finalized by tool", slog.String("status", head.Status), slog.String("canonical_id", canonicalID))
			return
		}
		// success without a terminator → protocol violation (bounded retry, else block).
		p.protocolViolation(ctx, log, job, run, agent, agentDef, canonicalID, projectID, subjectType)
		return
	}

	// paused (ask_user) → item stays in-progress, no budget change.
	if result != nil && result.Status == RunStatusPaused {
		if err := p.repo.PauseJob(ctx, job.ID); err != nil {
			log.Warn("failed to pause work run job", slog.String("error", err.Error()))
		}
		return
	}

	// cancelled (durable cancel) → ready, or blocked when human-cancelled.
	if result != nil && result.Status == RunStatusCancelled {
		if err := p.repo.PauseJob(ctx, job.ID); err != nil {
			log.Warn("failed to retire cancelled work job", slog.String("error", err.Error()))
		}
		reason, _ := result.Summary["reason"].(string)
		if reason == "user_cancelled" {
			// Cancellation is a terminal outcome, not a work failure. The
			// cancel action already moved the item; do not create a durable
			// block that would keep showing a blocked badge on a cancelled item.
			p.clearWorkBlock(ctx, log, canonicalID)
			log.Info("work run cancelled by user", slog.String("canonical_id", canonicalID))
			return
		}
		p.transitionToReady(ctx, log, canonicalID, projectID, subjectType, agentDef)
		return
	}

	// interrupted (executor teardown) → not a terminal outcome. The run kept its
	// status, its steps and its durable session, and the reclaim sweep resets its
	// job and resumes it. Touch nothing: the item is still claimed by a live run
	// (HasLiveRunForSubject), so the reconciler will not enqueue a duplicate and
	// the resumed execution continues this task instead of restarting it.
	if result != nil && result.Status == RunStatusQueued {
		log.Info("work run interrupted; left resumable for the reclaim sweep",
			slog.String("canonical_id", canonicalID),
			slog.String("run_id", run.ID),
		)
		return
	}

	// failure — classify and route.
	//
	// A cancellation that surfaced as an error is not a work failure. The
	// executor records cancellations as a result status, but a run unwinding
	// through an error can still arrive here with the context's error; routing
	// that through classifyRunFailure would block the item as poison and count
	// it against the agent (issue #2010).
	if execErr != nil && errors.Is(execErr, context.Canceled) && !errors.Is(execErr, context.DeadlineExceeded) {
		if err := p.repo.PauseJob(ctx, job.ID); err != nil {
			log.Warn("failed to retire cancelled work job", slog.String("error", err.Error()))
		}
		p.transitionToReady(ctx, log, canonicalID, projectID, subjectType, agentDef)
		return
	}

	cls := classifyRunFailure(execErr, result)
	errMsg := failureMessage(execErr, result)

	// Fail the job without requeue: the item transition below decides whether a
	// fresh run is enqueued (with backoff), so the job's own attempt budget is
	// not double-spent.
	if err := p.repo.FailJob(ctx, job.ID, job.RunID, errMsg, false, time.Time{}); err != nil {
		log.Warn("failed to mark work run job failed", slog.String("error", err.Error()))
	}

	switch cls {
	case FailureClassBudget:
		// Budget block: nothing the agent or the item did wrong. Release the
		// ready→in_progress claim so the item can be picked up once the window
		// resets, and leave both the agent failure counter and the item failure
		// budget untouched.
		p.transitionToReady(ctx, log, canonicalID, projectID, subjectType, agentDef)
		log.Warn("work run blocked by project budget; item returned to ready",
			slog.String("canonical_id", canonicalID),
			slog.String("project_id", projectID),
		)
	case FailureClassQuota:
		// agent-level only: no item change, no item budget.
		p.handleFailure(ctx, log, agent)
		log.Warn("work run failed with quota error; item unchanged", slog.String("canonical_id", canonicalID))
	case FailureClassCapability:
		// wrong specialist: unassign → ready with requeue backoff, budget 0.
		p.capabilityUnassign(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, errMsg)
	case FailureClassTimeout:
		p.timeoutFailure(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, errMsg)
	case FailureClassStepWatchdog:
		p.stepWatchdogFailure(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, errMsg)
	case FailureClassRetryable:
		p.retryableFailure(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, errMsg)
	default: // deterministic / poison
		p.poisonFailure(ctx, log, agentDef, canonicalID, projectID, subjectType, errMsg)
	}
}

func isIssueReviewFinal(head *graph.WorkObjectHead) bool {
	return head != nil && head.Type == "GitHubIssue" && head.Status == "review"
}

func failureMessage(execErr error, result *ExecuteResult) string {
	if execErr != nil {
		return execErr.Error()
	}
	if result != nil {
		if e, ok := result.Summary["error"].(string); ok && e != "" {
			return e
		}
	}
	return "work run failed"
}

// protocolViolation handles a run that ended success without a terminator: it
// is a bounded retry against the item budget, otherwise the item is blocked as
// a protocol violation.
//
// A run that produced no artifact at all is a different outcome. The item could
// not be worked as dispatched (a review whose diff GitHub will not return, an
// unreviewable head), which says nothing about the agent's health. Counting it
// against the breaker is what let two unreviewable pull requests disable the
// repository's only review agent for ever (issue #1699). Such a run is recorded
// as no_artifact, retried on the item budget, and never touches the breaker.
func (p *WorkerPool) protocolViolation(ctx context.Context, log *slog.Logger, job *AgentRunJob, run *AgentRun, agent *Agent, agentDef *AgentDefinition, canonicalID, projectID, subjectType string) {
	if err := p.repo.CompleteJob(ctx, job.ID, job.RunID); err != nil {
		log.Warn("failed to complete job for protocol violation", slog.String("error", err.Error()))
	}
	hasArtifact, err := p.repo.RunHasArtifact(ctx, run.ID)
	if err != nil {
		// Failing closed (count the failure) preserves the old behaviour when
		// the artifact record cannot be read; it is not evidence of an artifact.
		log.Warn("failed to inspect run artifacts; counting the protocol violation against the agent",
			slog.String("run_id", run.ID), slog.String("error", err.Error()))
		hasArtifact = true
	}
	reason := "run ended without a work terminator"
	if !protocolViolationTripsBreaker(hasArtifact) {
		if clsErr := p.repo.SetRunFailureClass(ctx, run.ID, FailureClassNoArtifact); clsErr != nil {
			log.Warn("failed to record no_artifact outcome", slog.String("run_id", run.ID), slog.String("error", clsErr.Error()))
		}
		reason = "run produced no artifact: no file write, no commit and no review verdict. Split the work so it can be performed in one run"
		log.Warn("work run produced no artifact; item-level retry without touching the agent breaker",
			slog.String("canonical_id", canonicalID),
			slog.String("run_id", run.ID),
		)
		p.retryOrBlock(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, reason, FailureClassProtocol)
		return
	}
	p.handleFailure(ctx, log, agent)
	p.retryOrBlock(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, reason, FailureClassProtocol)
}

// protocolViolationTripsBreaker reports whether a run that ended success
// without a work terminator counts against the agent's consecutive-failure
// breaker. A run that produced an artifact got far enough to be judged on its
// protocol handling; a run that produced nothing is an item-level outcome (the
// subject could not be worked) and must not disable the agent. Two PRs whose
// diffs GitHub would not return were enough to take the review agent down for
// the whole repository (issue #1699).
func protocolViolationTripsBreaker(hasArtifact bool) bool {
	return hasArtifact
}

// retryableFailure: item → ready + re-enqueue with backoff; budget +1.
func (p *WorkerPool) retryableFailure(ctx context.Context, log *slog.Logger, agent *Agent, agentDef *AgentDefinition, canonicalID, projectID, subjectType, errMsg string) {
	p.handleFailure(ctx, log, agent)
	p.retryOrBlock(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, errMsg, FailureClassRetryable)
}

// timeoutFailure: retry once with a longer backoff, else block; budget +1.
func (p *WorkerPool) timeoutFailure(ctx context.Context, log *slog.Logger, agent *Agent, agentDef *AgentDefinition, canonicalID, projectID, subjectType, errMsg string) {
	p.handleFailure(ctx, log, agent)
	p.retryOrBlock(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, errMsg, FailureClassTimeout)
}

// stepWatchdogFailure handles a run stopped by the no-progress watchdog
// (#2013). The run needs to continue, not a dead input: it is retried on the
// item budget with backoff, exactly like a timeout, instead of blocking the
// item as poison and making an operator clear the block before anything can
// pick the item up again. A repeated watchdog stop still exhausts the budget
// and blocks, but with its own class so the board says why.
func (p *WorkerPool) stepWatchdogFailure(ctx context.Context, log *slog.Logger, agent *Agent, agentDef *AgentDefinition, canonicalID, projectID, subjectType, errMsg string) {
	p.handleFailure(ctx, log, agent)
	p.retryOrBlock(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, errMsg, FailureClassStepWatchdog)
}

// poisonFailure: deterministic failure → block (no retry); budget +1. It does
// NOT touch the agent breaker — a poison item blocks the item, not the agent.
func (p *WorkerPool) poisonFailure(ctx context.Context, log *slog.Logger, agentDef *AgentDefinition, canonicalID, projectID, subjectType, errMsg string) {
	p.recordFailure(ctx, log, canonicalID, projectID, agentDef, FailureClassDeterministic, nil)
	p.blockWorkObject(ctx, log, canonicalID, projectID, subjectType, agentDef, errMsg, FailureClassDeterministic)
}

// capabilityUnassign clears the assignee and returns the item to ready with a
// requeue backoff; the item budget is unchanged and attempt history survives.
func (p *WorkerPool) capabilityUnassign(ctx context.Context, log *slog.Logger, agent *Agent, agentDef *AgentDefinition, canonicalID, projectID, subjectType, errMsg string) {
	backoffAt := time.Now().Add(itemRequeueBackoff())
	if _, err := p.workObjects.ReassignWorkObject(ctx, projectID, canonicalID, nil); err != nil {
		log.Warn("capability unassign failed", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
	}
	// Keep attempt history: record the failure but do not consume the budget.
	if _, err := p.repo.IncrementWorkItemFailure(ctx, projectID, canonicalID, string(FailureClassCapability), &backoffAt); err != nil {
		log.Warn("failed to record capability failure", slog.String("error", err.Error()))
	}
	p.reenqueueWork(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, backoffAt)
	log.Info("work item unassigned and returned to ready", slog.String("canonical_id", canonicalID), slog.String("error", errMsg))
}

// retryOrBlock transitions the item back to ready and re-enqueues while the
// item budget remains; once exhausted the item is blocked (dead-letter). The
// budget is resolved with per-type overrides (P4.3): type > agent > default.
func (p *WorkerPool) retryOrBlock(ctx context.Context, log *slog.Logger, agent *Agent, agentDef *AgentDefinition, canonicalID, projectID, subjectType, errMsg string, cls FailureClass) {
	st := agentDef.EffectiveWorkStatus(subjectType)
	policy := p.resolveWorkPolicy(ctx, projectID, subjectType, agentDef)
	backoffAt := time.Now().Add(itemRequeueBackoff())
	count := p.recordFailure(ctx, log, canonicalID, projectID, agentDef, cls, &backoffAt)
	if count > policy.failureLimit {
		p.blockWorkObject(ctx, log, canonicalID, projectID, subjectType, agentDef, errMsg, cls)
		return
	}
	// New-model items stay in their pickup status; only legacy in-progress rows
	// need a transition back to ready.
	if head, herr := p.workObjects.GetHeadObject(ctx, projectID, canonicalID); herr == nil && head != nil && head.Status == st.InProgress {
		if _, err := p.workObjects.TransitionWorkObject(ctx, projectID, canonicalID, graph.WorkObjectTransition{
			FromStatus: st.InProgress,
			ToStatus:   st.Ready,
		}); err != nil {
			log.Warn("work item ready transition failed", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
		}
	}
	p.reenqueueWork(ctx, log, agent, agentDef, canonicalID, projectID, subjectType, backoffAt)
}

// recordFailure increments the per-item failure count and returns the new value.
func (p *WorkerPool) recordFailure(ctx context.Context, log *slog.Logger, canonicalID, projectID string, agentDef *AgentDefinition, cls FailureClass, backoffAt *time.Time) int {
	count, err := p.repo.IncrementWorkItemFailure(ctx, projectID, canonicalID, string(cls), backoffAt)
	if err != nil {
		log.Warn("failed to record work item failure", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
		return 0
	}
	return count
}

// transitionToReady returns an in-progress item to ready (used by the cancelled
// path).
func (p *WorkerPool) transitionToReady(ctx context.Context, log *slog.Logger, canonicalID, projectID, subjectType string, agentDef *AgentDefinition) {
	st := agentDef.EffectiveWorkStatus(subjectType)
	if ok, err := p.workObjects.TransitionWorkObject(ctx, projectID, canonicalID, graph.WorkObjectTransition{
		FromStatus: st.InProgress,
		ToStatus:   st.Ready,
	}); err != nil {
		log.Warn("work item ready transition failed", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
	} else if !ok {
		log.Warn("work item ready transition skipped (not in progress)", slog.String("canonical_id", canonicalID))
	}
}

// clearWorkBlock removes a durable block left by an earlier run. Terminal
// success/cancellation must not leave a stale blocked badge on the object.
func (p *WorkerPool) clearWorkBlock(ctx context.Context, log *slog.Logger, canonicalID string) {
	if _, err := p.repo.ClearWorkBlock(ctx, canonicalID); err != nil {
		log.Warn("failed to clear work block", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
	}
}

// blockWorkObject transitions an item to blocked and creates a human-facing
// dead-letter task.
func (p *WorkerPool) blockWorkObject(ctx context.Context, log *slog.Logger, canonicalID, projectID, subjectType string, agentDef *AgentDefinition, errMsg string, cls FailureClass) {
	class := string(cls)
	// Read the subject head so a run-scoped park is stamped with the head it
	// describes. The block is keyed on the canonical id (the pull request), so
	// without the stamp a new head would inherit this park forever (#1822).
	var head *graph.WorkObjectHead
	if p.workObjects != nil {
		head, _ = p.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	}
	block := &WorkBlock{
		CanonicalID:  canonicalID,
		ProjectID:    projectID,
		Reason:       errMsg,
		FailureClass: &class,
	}
	if err := p.repo.UpsertWorkBlockForHead(ctx, block, head); err != nil {
		log.Warn("work item block failed", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
	} else {
		p.repo.NotifyWorkBlocked(ctx, block, head)
	}
	desc := fmt.Sprintf("class=%s: %s", cls, errMsg)
	t := &tasks.Task{
		ProjectID:   projectID,
		Title:       fmt.Sprintf("Work item blocked (%s)", cls),
		Description: &desc,
		Type:        "work-escalation",
		Status:      "pending",
		SourceType:  strPtr("work_object"),
		SourceID:    &canonicalID,
	}
	if _, err := p.repo.CreateWorkTask(ctx, t); err != nil {
		log.Warn("failed to create dead-letter task", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
	}
}

// reenqueueWork enqueues a fresh run for the work object, optionally with a
// requeue backoff. A lost race with the reconciler is tolerated by the claim
// skip path. The retry attempt budget honours per-type retryPolicy overrides
// (P4.3): type > agent definition > default.
func (p *WorkerPool) reenqueueWork(ctx context.Context, log *slog.Logger, agent *Agent, agentDef *AgentDefinition, canonicalID, projectID, subjectType string, backoffAt time.Time) {
	// Deliberately not guarded by skipForeignIssueClaim: this re-enqueues a run
	// we already own after a failure or timeout, so it is not a fresh-dispatch
	// path. A mirrored peer claim cannot hand the item to another lane here;
	// every fresh-dispatch path (board, reconciler, human actions) applies the
	// guard. The requeue nevertheless re-resolves its invocation and step budget
	// exactly as a fresh dispatch would (see requeueInvocation).
	maxAttempts := p.resolveWorkPolicy(ctx, projectID, subjectType, agentDef).maxAttempts
	var nextRunAt *time.Time
	if backoffAt.After(time.Now()) {
		nextRunAt = &backoffAt
	}
	subjectTypePtr := &subjectType
	if subjectType == "" {
		subjectTypePtr = nil
	}
	meta := map[string]any{"work_trigger_event": string(EventTypeStatusChanged)}
	var head *graph.WorkObjectHead
	if h, herr := p.workObjects.GetHeadObject(ctx, projectID, canonicalID); herr == nil && h != nil {
		head = h
		meta = workTriggerMetadata(head)
	}
	var trigger *AgentWorkTrigger
	if agentDef != nil && head != nil {
		trigger = agentDef.MatchWorkTrigger(head.Type, head.Status)
	}
	inv := workRunInvocation(ctx, p.workInvocation, projectID, head, trigger, agentDef)
	sourceTriggerID := workSourceTriggerID(head)
	if prev, perr := p.repo.FindLatestRunForSubject(ctx, canonicalID); perr == nil && prev != nil && prev.AgentID == agent.ID {
		// The retry runs under the configuration in force now; the previous
		// snapshot only supplies what the fresh resolution could not resolve,
		// and never its step budget (#1719). A review lane keeps its previous
		// budget as a floor so a cleared changed-file count cannot re-size it
		// down (see requeueInvocation).
		reviewLane := subjectType == ReviewLaneObjectType || (head != nil && head.Type == ReviewLaneObjectType)
		inv = requeueInvocation(inv, prev.RunInvocation, reviewLane)
		// The audit pointer keeps the trigger the item was dispatched under:
		// prev.SourceTriggerID is server-written, while the head's
		// `source_trigger_id` property is project-writable and may now name a
		// different, or deleted, row. The invocation above is re-resolved from
		// the live trigger, so the two differ when the item was moved;
		// run_invocation is the record of what actually ran.
		if prev.SourceTriggerID != nil {
			sourceTriggerID = prev.SourceTriggerID
		}
	}
	opts := CreateRunQueuedOptions{
		SubjectObjectID:   &canonicalID,
		SubjectObjectType: subjectTypePtr,
		TrustedInternal:   workRunTrusted(head),
		NextRunAt:         nextRunAt,
		TriggerMetadata:   meta,
		Invocation:        inv,
		SourceTriggerID:   sourceTriggerID,
		SourceSubject:     workSourceSubject(head),
	}
	if inv != nil {
		opts.Priority = inv.Priority
	}
	_, err := p.repo.CreateRunQueued(ctx, agent.ID, maxAttempts, opts)
	if err != nil {
		if errors.Is(err, ErrWorkItemBusy) {
			log.Info("work item already has a live run; re-enqueue skipped", slog.String("canonical_id", canonicalID))
			return
		}
		log.Warn("failed to re-enqueue work run", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
		return
	}
	log.Info("re-enqueued work run", slog.String("canonical_id", canonicalID))
}

// itemRequeueBackoff is the fixed requeue delay applied to a re-enqueued item.
// It keeps a failed/timed-out item from immediately hammering the queue while
// still bounded for tests.
func itemRequeueBackoff() time.Duration {
	return 30 * time.Second
}

func isTerminalLaneStatus(head *graph.WorkObjectHead) bool {
	if head == nil {
		return false
	}
	switch head.Status {
	case "done", "revision", "cancelled":
		return true
	default:
		return false
	}
}
