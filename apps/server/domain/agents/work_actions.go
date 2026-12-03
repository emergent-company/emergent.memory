package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/tasks"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// WorkActionService implements the human-action write path for object-driven
// work items (P3): approve, request-changes, retry, reassign, and cancel. Every
// status move flows through the graph single-work-status writer; the service
// only adds the surrounding bookkeeping (review columns, append-only feedback,
// rework/retry enqueue, escalation tasks, and in-flight-run cancellation).
type WorkActionService struct {
	repo           *Repository
	workObjects    WorkObjectStore
	workInvocation WorkInvocationResolver
	log            *slog.Logger
}

// NewWorkActionService creates the human-action service.
func NewWorkActionService(repo *Repository, log *slog.Logger) *WorkActionService {
	return &WorkActionService{repo: repo, log: log.With(slog.String("component", "work-actions"))}
}

// SetWorkObjectStore injects the graph work-object surface after construction.
func (s *WorkActionService) SetWorkObjectStore(store WorkObjectStore) {
	s.workObjects = store
}

// SetWorkInvocationResolver installs the source-trigger invocation resolver.
func (s *WorkActionService) SetWorkInvocationResolver(r WorkInvocationResolver) {
	s.workInvocation = r
}

// WorkActionResult is the outcome of a human action, returned to the handler
// for response shaping. Round is the new feedback round (request-changes);
// Escalated reports that the revision cap was reached and no rework was
// re-enqueued; RunID is the rework/retry run when one was enqueued.
type WorkActionResult struct {
	Head      *graph.WorkObjectHead
	Round     int
	Escalated bool
	RunID     string
}

// resolveWorkContext resolves the work object's HEAD and its owning agent and
// definition (so the action uses the agent's configured status values). The
// agent is resolved from the latest subject run, falling back to the assignee.
func (s *WorkActionService) resolveWorkContext(ctx context.Context, projectID, canonicalID string) (*graph.WorkObjectHead, *Agent, *AgentDefinition, error) {
	head, err := s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, nil, nil, err
	}
	if head == nil {
		return nil, nil, nil, apperror.NewNotFound("WorkItem", canonicalID)
	}
	var agent *Agent
	if run, err := s.repo.FindLatestRunForSubject(ctx, canonicalID); err != nil {
		return nil, nil, nil, err
	} else if run != nil {
		agent, _ = s.repo.FindByID(ctx, run.AgentID, &projectID)
	}
	if agent == nil && head.Assignee != "" {
		agent, _ = s.repo.FindByName(ctx, projectID, head.Assignee)
	}
	var def *AgentDefinition
	if agent != nil {
		if d, err := s.repo.ResolveDefinitionForAgent(ctx, agent); err != nil {
			return nil, nil, nil, err
		} else {
			def = d
		}
	}
	return head, agent, def, nil
}

// Approve finalizes a review: review→done, sets reviewed_by/reviewed_at, clears
// needs_review, and clears the failure ledger. Returns a conflict when the item
// is not in the review status.
func (s *WorkActionService) Approve(ctx context.Context, projectID, canonicalID, reviewerID string) (*WorkActionResult, error) {
	head, _, def, err := s.resolveWorkContext(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	st := def.EffectiveWorkStatus(head.Type)
	ok, err := s.workObjects.ApproveWorkObject(ctx, projectID, canonicalID, st.Review, st.Done, reviewerID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperror.New(http.StatusConflict, "conflict", "work item is not in the review status")
	}
	_ = s.repo.ClearWorkItemState(ctx, projectID, canonicalID)
	head, err = s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	return &WorkActionResult{Head: head}, nil
}

// RequestChanges sends a review back for rework: review→revision, records an
// append-only feedback round (non-empty required), and enqueues a rework run
// carrying all prior feedback (the worker must see why it is re-running). The
// review→revision transition still emits a status_changed event for other
// consumers, but the rework run is enqueued directly here so it carries the
// feedback history; a work agent that also declares the revision status as a
// trigger status is protected from double-dispatch by its required
// concurrencyStrategy: skip. Once the revision cap is reached it escalates to a
// human (kb.tasks) and does NOT re-enqueue. The rework run's id is persisted on
// the feedback round it produced (rather than trusting a caller-supplied id).
// RequestWorkItemChanges is the source-tool adapter for RequestChanges.
func (s *WorkActionService) RequestWorkItemChanges(ctx context.Context, projectID, canonicalID, author, text string) error {
	_, err := s.RequestChanges(ctx, projectID, canonicalID, author, text)
	return err
}

func (s *WorkActionService) RequestChanges(ctx context.Context, projectID, canonicalID, author, text string) (*WorkActionResult, error) {
	head, agent, def, err := s.resolveWorkContext(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	if text == "" {
		return nil, apperror.New(http.StatusBadRequest, "bad_request", "feedback is required")
	}
	// Refuse before the review→revision transition: otherwise a peer-claimed
	// issue is moved with no rework run and the feedback is dropped.
	if err := foreignIssueClaimConflict(head); err != nil {
		return nil, err
	}
	wc := workConfigOf(def)
	st := def.EffectiveWorkStatus(head.Type)
	var reworkAgentID *uuid.UUID
	if agent != nil {
		id := uuid.MustParse(agent.ID)
		reworkAgentID = &id
	}
	round, err := s.repo.FeedbackRoundCount(ctx, projectID, canonicalID)
	if err != nil {
		return nil, apperror.NewInternal("failed to resolve feedback round", err)
	}
	round++

	feedback, err := s.repo.ListWorkFeedback(ctx, projectID, canonicalID)
	if err != nil {
		return nil, apperror.NewInternal("failed to load work feedback", err)
	}
	feedbackList := feedbackToMaps(feedback)
	// Include the current round in the feedback history carried to the rework run
	// and escalation task (the rework run must know why it is re-running).
	currentFeedback := map[string]any{"round": round, "text": text}
	if author != "" {
		currentFeedback["author"] = author
	}
	feedbackList = append(feedbackList, currentFeedback)

	// toRevision performs the review→revision move every non-refused path of this
	// action implies. Each path calls it only once its own preconditions hold, so
	// a refused action leaves the item in review.
	toRevision := func() error {
		ok, err := s.workObjects.RequestChangesWorkObject(ctx, projectID, canonicalID, st.Review, st.Revision, reworkAgentID)
		if err != nil {
			return err
		}
		if !ok {
			return apperror.New(http.StatusConflict, "conflict", "work item is not in the review status")
		}
		return nil
	}

	res := &WorkActionResult{Round: round}
	escalate := func() {
		if _, err := s.repo.AppendWorkFeedback(ctx, projectID, canonicalID, author, text, nil); err != nil {
			s.log.Warn("failed to record escalated feedback", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
		}
		s.escalateRevisionCap(ctx, projectID, canonicalID, feedbackList)
		res.Escalated = true
	}

	if round >= wc.RevisionLimitValue() {
		if err := toRevision(); err != nil {
			return nil, err
		}
		escalate()
		return s.finishRequestChanges(ctx, projectID, canonicalID, res)
	}
	if agent == nil {
		s.log.Warn("request-changes: no agent resolved to rework the item; escalating",
			slog.String("canonical_id", canonicalID))
		if err := toRevision(); err != nil {
			return nil, err
		}
		escalate()
		return s.finishRequestChanges(ctx, projectID, canonicalID, res)
	}
	if head.Status != st.Review {
		return nil, apperror.New(http.StatusConflict, "conflict", "work item is not in the review status")
	}

	// revertRequestChanges is the compensating half of every failure below: once
	// review→revision has committed, returning an error without restoring review
	// would strand the item in revision with no rework run and no feedback
	// (issue #1359).
	revert := func() {
		s.revertRequestChanges(ctx, projectID, canonicalID, st.Revision, st.Review)
	}

	if err := toRevision(); err != nil {
		return nil, err
	}

	// A paused (input-required) prior run counts as live for the subject's single
	// claim slot, so it would block the rework enqueue *after* the status already
	// moved. A human asking for changes supersedes that parked run: the cancel is
	// guarded, so a run that resumed in the meantime is reported as a blocker
	// instead of being clobbered. Superseding runs only once the transition has
	// committed, so a refused move leaves the parked run intact.
	blockingRunID, err := s.supersedePausedRunsForSubject(ctx, canonicalID)
	if err != nil {
		revert()
		return nil, apperror.NewInternal("failed to supersede the paused run", err)
	}
	if blockingRunID != "" {
		revert()
		return nil, apperror.New(http.StatusConflict, "conflict",
			fmt.Sprintf("work item already has live run %s; cancel it before requesting changes", blockingRunID))
	}

	res.Head, err = s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		revert()
		return nil, err
	}

	runIDEnqueued, err := s.enqueueWorkRun(ctx, head, agent, def, feedbackList, "")
	if err != nil {
		// Every enqueue failure after the transition committed leaves the item
		// with no rework run and no feedback, so all of them restore review — a
		// live run that won the race (ErrWorkItemBusy), the peer-claim 409, the
		// budget gate, or a transport error (#1359).
		revert()
		if errors.Is(err, ErrWorkItemBusy) {
			return nil, apperror.New(http.StatusConflict, "conflict",
				"work item already has a live run; cancel it before requesting changes")
		}
		// Preserve an app error (notably the peer-claim 409) so the handler
		// surfaces the real status instead of a generic 500.
		if appErr, ok := errors.AsType[*apperror.Error](err); ok {
			return nil, appErr
		}
		return nil, apperror.NewInternal("failed to enqueue rework run", err)
	}
	// Persist the feedback round with the id of the rework run it produced.
	if _, err := s.repo.AppendWorkFeedback(ctx, projectID, canonicalID, author, text, &runIDEnqueued); err != nil {
		return nil, apperror.NewInternal("failed to record work feedback", err)
	}
	res.RunID = runIDEnqueued
	return res, nil
}

// finishRequestChanges reloads the HEAD after a terminal (escalating) path and
// returns the action result.
func (s *WorkActionService) finishRequestChanges(ctx context.Context, projectID, canonicalID string, res *WorkActionResult) (*WorkActionResult, error) {
	head, err := s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	res.Head = head
	return res, nil
}

// supersedePausedRunsForSubject cancels the paused (input-required) runs linked
// to a work item so a human action can take the subject's single live-run claim,
// and returns the id of any genuinely live run (queued or working) that still
// blocks the action. A live blocker is reported before any cancel runs: a
// refused action must not destroy the item's parked execution. The cancel is
// guarded (CancelRunIfPaused): a run resumed between the listing and the cancel
// is reported as the blocker, never clobbered.
func (s *WorkActionService) supersedePausedRunsForSubject(ctx context.Context, canonicalID string) (string, error) {
	runs, err := s.repo.FindLiveRunsForSubject(ctx, canonicalID)
	if err != nil {
		return "", err
	}
	for _, r := range runs {
		if r != nil && r.Status != RunStatusPaused {
			return r.ID, nil
		}
	}
	var blocker string
	for _, r := range runs {
		if r == nil || r.Status != RunStatusPaused {
			continue
		}
		cancelled, err := s.repo.CancelRunIfPaused(ctx, r.ID, CancelledBy(CancelReasonSuperseded, ""))
		if err != nil {
			return "", err
		}
		if !cancelled && blocker == "" {
			blocker = r.ID
		}
	}
	return blocker, nil
}

// revertRequestChanges restores a work item from revision to review after any
// failure that follows a committed review→revision transition, so the error the
// caller receives leaves the item where it found it instead of stranding it in
// revision with no rework run and no feedback (issue #1359). The move is a
// from-status CAS: it only applies while the item is still in revision, so a
// concurrent legitimate transition (a peer approving or blocking it) is never
// overwritten. needs_review is restored because that is what a review HEAD
// carries. Best-effort: the original failure is already being returned, and a
// failed revert is logged for the operator/reconciler.
func (s *WorkActionService) revertRequestChanges(ctx context.Context, projectID, canonicalID, revisionStatus, reviewStatus string) {
	needsReview := true
	ok, err := s.workObjects.TransitionWorkObject(ctx, projectID, canonicalID, graph.WorkObjectTransition{
		FromStatus:     revisionStatus,
		ToStatus:       reviewStatus,
		SetNeedsReview: &needsReview,
	})
	if err != nil {
		s.log.Warn("request-changes: failed to restore the review status after a post-transition failure",
			slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
		return
	}
	if !ok {
		s.log.Debug("request-changes: item left revision before the review status could be restored",
			slog.String("canonical_id", canonicalID))
	}
}

// Unblock clears a durable block and re-enqueues the item from its current
// workflow status. The optional note becomes the run's user message so the
// agent gets the human context. The failure budget is reset.
func (s *WorkActionService) Unblock(ctx context.Context, projectID, canonicalID, note string) (*WorkActionResult, error) {
	head, agent, def, err := s.resolveWorkContext(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	// Refuse before clearing the durable block (and before any run): the issue
	// is owned by another lane, so this item must not start work.
	if err := foreignIssueClaimConflict(head); err != nil {
		return nil, err
	}
	cleared, err := s.repo.ClearWorkBlock(ctx, canonicalID)
	if err != nil {
		return nil, err
	}
	if !cleared {
		return nil, apperror.New(http.StatusConflict, "conflict", "work item is not blocked")
	}
	_ = s.repo.ClearWorkItemState(ctx, projectID, canonicalID)
	res := &WorkActionResult{}
	if agent != nil {
		var trigger *AgentWorkTrigger
		if def != nil {
			trigger = def.MatchWorkTrigger(head.Type, head.Status)
		}
		inv := workRunInvocation(ctx, s.workInvocation, head.ProjectID, head, trigger, def)
		opts := CreateRunQueuedOptions{
			SubjectObjectID:   &head.CanonicalID,
			SubjectObjectType: &head.Type,
			TrustedInternal:   workRunTrusted(head),
			TriggerMetadata:   workTriggerMetadata(head),
			Invocation:        inv,
			SourceTriggerID:   workSourceTriggerID(head),
			SourceSubject:     workSourceSubject(head),
		}
		if inv != nil {
			opts.Priority = inv.Priority
		}
		if note != "" {
			opts.TriggerMessage = &note
			opts.TriggerMetadata["work_unblock_note"] = note
		}
		maxAttempts := 1
		if def != nil && def.WorkConfig.RetryPolicy.MaxAttempts > 0 {
			maxAttempts = def.WorkConfig.RetryPolicy.MaxAttempts
		}
		if run, err := s.repo.CreateRunQueued(ctx, agent.ID, maxAttempts, opts); err != nil {
			if !errors.Is(err, ErrWorkItemBusy) {
				s.log.Warn("unblock: enqueue failed", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
			}
		} else {
			res.RunID = run.ID
		}
	}
	res.Head, err = s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// ClearBlock removes a durable block without enqueuing a run. It is the
// state-repair action for a stale block on an object that is already terminal.
func (s *WorkActionService) ClearBlock(ctx context.Context, projectID, canonicalID string) (*WorkActionResult, error) {
	if _, _, _, err := s.resolveWorkContext(ctx, projectID, canonicalID); err != nil {
		return nil, err
	}
	cleared, err := s.repo.ClearWorkBlock(ctx, canonicalID)
	if err != nil {
		return nil, err
	}
	if !cleared {
		return nil, apperror.New(http.StatusConflict, "conflict", "work item is not blocked")
	}
	_ = s.repo.ClearWorkItemState(ctx, projectID, canonicalID)
	head, err := s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	return &WorkActionResult{Head: head}, nil
}

// Retry returns a blocked work item to ready and enqueues it, clearing the
// failure ledger. It also accepts an unblocked item whose latest run is
// terminal and no run is live (issue #1416): a run that finished having
// produced nothing is retryable from the board, not only a blocked one.
// Returns a conflict when the issue is claimed by another lane, the item has a
// live run, is awaiting input, or has no terminal run to retry, and any other
// enqueue failure is surfaced instead of reported as a successful retry.
func (s *WorkActionService) Retry(ctx context.Context, projectID, canonicalID string) (*WorkActionResult, error) {
	head, agent, def, err := s.resolveWorkContext(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	// Refuse before clearing the durable block (and before any status move):
	// the issue is owned by another lane, so this item must not start work.
	// Unblock has always refused here; Retry used to clear the block, move
	// blocked→ready and then discard the enqueue refusal, leaving the item
	// ready with no run for the reconciler to pick up (issue #1507).
	if err := foreignIssueClaimConflict(head); err != nil {
		return nil, err
	}
	prevBlock, err := s.repo.GetWorkBlock(ctx, canonicalID)
	if err != nil {
		return nil, err
	}
	blocked := prevBlock != nil
	st := def.EffectiveWorkStatus(head.Type)
	if !blocked && head.Status != st.Blocked {
		// No block: the only other retryable shape is a finished run with
		// nothing live covering the item. A paused (input-required) run is
		// live on purpose and has its own answer path, so it is never
		// retried here.
		live, lerr := s.repo.FindLiveRunsForSubject(ctx, canonicalID)
		if lerr != nil {
			return nil, lerr
		}
		for _, r := range live {
			if r != nil && r.Status == RunStatusPaused {
				return nil, apperror.New(http.StatusConflict, "conflict",
					"work item is awaiting input; answer the pending question instead of retrying")
			}
		}
		if len(live) > 0 {
			return nil, apperror.New(http.StatusConflict, "conflict",
				"work item has a live run; cancel it before retrying")
		}
		latest, lerr := s.repo.FindLatestRunForSubject(ctx, canonicalID)
		if lerr != nil {
			return nil, lerr
		}
		if latest == nil || !isTerminalRunStatus(latest.Status) {
			return nil, apperror.New(http.StatusConflict, "conflict", "work item is not blocked")
		}
	}
	if _, err := s.repo.ClearWorkBlock(ctx, canonicalID); err != nil {
		return nil, err
	}
	// Legacy rows may still be in the blocked status; return them to ready.
	movedToReady := false
	if head.Status == st.Blocked {
		if ok, err := s.workObjects.TransitionWorkObject(ctx, projectID, canonicalID, graph.WorkObjectTransition{
			FromStatus: st.Blocked,
			ToStatus:   st.Ready,
		}); err != nil {
			return nil, err
		} else if !ok {
			return nil, apperror.New(http.StatusConflict, "conflict", "work item is not blocked")
		}
		movedToReady = true
	}
	_ = s.repo.ClearWorkItemState(ctx, projectID, canonicalID)
	res := &WorkActionResult{}
	if agent != nil {
		runID, eerr := s.enqueueWorkRun(ctx, head, agent, def, nil, "")
		if eerr != nil {
			// A retry whose enqueue failed must not report success: restore the
			// block and the blocked status so the item stays where the human
			// found it, then surface the real reason (issue #1507).
			s.restoreRetryState(ctx, projectID, canonicalID, st, movedToReady, prevBlock)
			if errors.Is(eerr, ErrWorkItemBusy) {
				return nil, apperror.New(http.StatusConflict, "conflict",
					"work item already has a live run; cancel it before retrying")
			}
			// Preserve an app error (notably the peer-claim 409) so the handler
			// surfaces the real status instead of a generic 500.
			if appErr, ok := errors.AsType[*apperror.Error](eerr); ok {
				return nil, appErr
			}
			return nil, apperror.NewInternal("failed to enqueue retry run", eerr)
		}
		res.RunID = runID
	}
	res.Head, err = s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// restoreRetryState undoes the committed part of a retry whose enqueue failed:
// the legacy blocked→ready move and the cleared durable block. A failed retry
// must leave the item where it found it, the same guarantee RequestChanges
// gives its compensating revert. The failure ledger is not restored: a retry
// clears it by design, so a human retrying again starts with the full budget.
// Best-effort — the caller already has the enqueue failure to return, and the
// claim-safe reconciler does not dispatch a blocked item either way.
func (s *WorkActionService) restoreRetryState(ctx context.Context, projectID, canonicalID string, st AgentWorkStatusConfig, movedToReady bool, prevBlock *WorkBlock) {
	if movedToReady {
		ok, err := s.workObjects.TransitionWorkObject(ctx, projectID, canonicalID, graph.WorkObjectTransition{
			FromStatus: st.Ready,
			ToStatus:   st.Blocked,
		})
		if err != nil {
			s.log.Warn("retry: failed to restore the blocked status after a failed enqueue",
				slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
		} else if !ok {
			s.log.Warn("retry: item left the ready status before its block could be restored",
				slog.String("canonical_id", canonicalID))
		}
	}
	if prevBlock != nil {
		if err := s.repo.UpsertWorkBlock(ctx, prevBlock); err != nil {
			s.log.Warn("retry: failed to restore the durable block after a failed enqueue",
				slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
		}
	}
}

// Continue resumes a work item parked by a recoverable block (step_limit or
// budget). It clears the block and dispatches one continuation run carrying the
// same continuation note the reconciler uses, so a human continue and an
// automatic resume reach the agent in the same shape. A budget cap is never
// bypassed: while the project is over cap the action refuses before anything is
// cleared and says so.
func (s *WorkActionService) Continue(ctx context.Context, projectID, canonicalID string) (*WorkActionResult, error) {
	head, agent, def, err := s.resolveWorkContext(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	block, err := s.repo.GetWorkBlock(ctx, canonicalID)
	if err != nil {
		return nil, err
	}
	if block == nil || block.FailureClass == nil {
		return nil, apperror.New(http.StatusConflict, "conflict", "work item has no continuable block")
	}
	class := FailureClass(*block.FailureClass)
	switch class {
	case FailureClassStepLimit:
	case FailureClassBudget:
		if berr := s.repo.checkBudgetGate(ctx, projectID); berr != nil {
			return nil, apperror.New(http.StatusConflict, "conflict",
				fmt.Sprintf("cannot continue: %s", berr.Error()))
		}
	default:
		return nil, apperror.New(http.StatusConflict, "conflict",
			fmt.Sprintf("work item block (%s) cannot be continued; unblock or retry it instead", class))
	}
	cleared, err := s.repo.ClearWorkBlock(ctx, canonicalID)
	if err != nil {
		return nil, err
	}
	if !cleared {
		return nil, apperror.New(http.StatusConflict, "conflict", "work item is not blocked")
	}
	_ = s.repo.ClearWorkItemState(ctx, projectID, canonicalID)
	// Legacy rows may still sit in the blocked status; the continuation needs a
	// pickup status to be claimed by the run it enqueues.
	st := def.EffectiveWorkStatus(head.Type)
	if head.Status == st.Blocked {
		if ok, terr := s.workObjects.TransitionWorkObject(ctx, projectID, canonicalID, graph.WorkObjectTransition{
			FromStatus: st.Blocked,
			ToStatus:   st.Ready,
		}); terr != nil {
			return nil, terr
		} else if !ok {
			return nil, apperror.New(http.StatusConflict, "conflict", "work item is not blocked")
		}
	}
	res := &WorkActionResult{}
	if agent != nil {
		if runID, eerr := s.enqueueWorkRun(ctx, head, agent, def, nil, workContinueMessage(class)); eerr != nil {
			if !errors.Is(eerr, ErrWorkItemBusy) {
				s.log.Warn("continue: enqueue failed; reconciler will retry",
					slog.String("canonical_id", canonicalID), slog.String("error", eerr.Error()))
			}
		} else {
			res.RunID = runID
		}
	}
	res.Head, err = s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// workContinueMessage is the continuation note for a human continue. It mirrors
// stepLimitResumeMessage: re-orient from repository/PR state instead of starting
// the work over, which is what burns the budget again.
func workContinueMessage(class FailureClass) string {
	if class == FailureClassBudget {
		return "A human continued this item after it was parked by the project spending cap. " +
			"Check the current state first (the branch, any open PR and its checks) and continue from there — do not start the work over."
	}
	return "A human continued this item after it stopped at its step budget. " +
		"Check the current state first (the branch, any open PR and its checks) and continue from there — do not start the work over."
}

// Reassign sets or clears the assignee on a work item without a status move. An
// empty assignee clears it. A ready item is subsequently routed by the
// reconciler to the new assignee (or any listener).
func (s *WorkActionService) Reassign(ctx context.Context, projectID, canonicalID string, assignee *string) (*WorkActionResult, error) {
	ok, err := s.workObjects.ReassignWorkObject(ctx, projectID, canonicalID, assignee)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperror.New(http.StatusConflict, "conflict", "work item not found or missing key")
	}
	head, err := s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	return &WorkActionResult{Head: head}, nil
}

// SetStatus sets a work item to an exact status (the human set-status action):
// an any→status transition via the graph single-work-status writer. The status
// is validated against the type's allowed set (when declared) before the write;
// needs_review is set by the graph layer when the target is the review status.
// No run is enqueued.
func (s *WorkActionService) SetStatus(ctx context.Context, projectID, canonicalID, status string) (*WorkActionResult, error) {
	if status == "" {
		return nil, apperror.NewBadRequest("status is required")
	}
	head, _, def, err := s.resolveWorkContext(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	cfg, err := s.workObjects.GetObjectTypeWorkConfig(ctx, projectID, head.Type)
	if err != nil {
		return nil, err
	}
	if err := graph.ValidateWorkObjectStatus(cfg, status); err != nil {
		return nil, err
	}
	st := def.EffectiveWorkStatus(head.Type)
	ok, err := s.workObjects.UpdateWorkObjectStatus(ctx, projectID, canonicalID, status, st.Review)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperror.New(http.StatusConflict, "conflict", "work item not found or missing key")
	}
	head, err = s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	return &WorkActionResult{Head: head}, nil
}

// Cancel closes a work item: it transitions the item to the configured
// cancelled status (a terminal status distinct from blocked, so cancelled work
// is not counted as backlog) and cancels any in-flight (live) run. Any durable
// block left by an earlier failure is cleared, so a cancelled item cannot keep
// showing a blocked badge. Done items are not cancellable.
func (s *WorkActionService) Cancel(ctx context.Context, projectID, canonicalID string) (*WorkActionResult, error) {
	head, _, def, err := s.resolveWorkContext(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	st := def.EffectiveWorkStatus(head.Type)
	if head.Status == st.Done {
		return nil, apperror.New(http.StatusConflict, "conflict", "work item is already done")
	}
	ok, err := s.workObjects.CancelWorkObject(ctx, projectID, canonicalID, st.Cancelled)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperror.New(http.StatusConflict, "conflict", "work item not found or missing key")
	}
	// Cancelled is terminal: a block row from an earlier failure must not
	// outlive it and keep the item looking blocked on the board.
	if _, err := s.repo.ClearWorkBlock(ctx, canonicalID); err != nil {
		s.log.Warn("cancel: failed to clear work block", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
	}
	_ = s.repo.ClearWorkItemState(ctx, projectID, canonicalID)
	if runs, err := s.repo.FindLiveRunsForSubject(ctx, canonicalID); err != nil {
		s.log.Warn("cancel: failed to find live runs", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
	} else {
		for _, r := range runs {
			if _, err := s.repo.RequestRunCancellation(ctx, r.ID, CancelledBy(CancelReasonOperator, CancellerFromContext(ctx))); err != nil {
				s.log.Warn("cancel: failed to cancel run", slog.String("run_id", r.ID), slog.String("error", err.Error()))
			}
		}
	}
	res := &WorkActionResult{}
	res.Head, err = s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	return res, nil
}

// AddComment records a durable human comment on a work item. It resolves the
// work object's HEAD to 404 on a missing item, then appends an append-only
// comment with actor_type='user' attributed to the authoring user. A comment
// never transitions the item.
func (s *WorkActionService) AddComment(ctx context.Context, projectID, canonicalID, author, body string) (*WorkActionResult, error) {
	if body == "" {
		return nil, apperror.New(http.StatusBadRequest, "bad_request", "comment is required")
	}
	if s.workObjects == nil {
		return nil, fmt.Errorf("work object store not wired")
	}
	head, err := s.workObjects.GetHeadObject(ctx, projectID, canonicalID)
	if err != nil {
		return nil, err
	}
	if head == nil {
		return nil, apperror.NewNotFound("WorkItem", canonicalID)
	}
	if _, err := s.repo.AppendWorkComment(ctx, projectID, canonicalID, author, body, "user", nil); err != nil {
		return nil, apperror.NewInternal("failed to record work comment", err)
	}
	return &WorkActionResult{Head: head}, nil
}

// workItemStallThreshold is how long a ready item may sit with no live run and
// no pending job before its shape is abnormal (issue #1438). Ready + nothing
// running + nothing queued is always a defect, never a healthy queue.
const workItemStallThreshold = 10 * time.Minute

// workItemStalled reports whether a ready work item has sat with no live run and
// no pending job past the threshold. It is derived board state: nothing is
// re-persisted on the item.
func workItemStalled(it *graph.WorkItem, now time.Time) bool {
	if it == nil || it.Blocked || it.IsWorking || it.LatestRunQueued {
		return false
	}
	if it.Status != "ready" || it.UpdatedAt.IsZero() {
		return false
	}
	return now.Sub(it.UpdatedAt) >= workItemStallThreshold
}

// workItemStallReason is the last diagnostic the board already has: the latest
// run's status and failure class, or the absence of any run at all.
func workItemStallReason(it *graph.WorkItem) string {
	reason := "ready with no live run and no pending job"
	if it.RunCount == 0 || it.LatestRunStatus == "" {
		return reason + "; no run has been enqueued"
	}
	reason += "; last run " + it.LatestRunStatus
	if it.LatestRunFailureClass != "" {
		reason += " (failure_class: " + it.LatestRunFailureClass + ")"
	}
	return reason
}

// ListWorkItems returns the board projection of work items (objects joined to
// their latest run), with the derived unroutable and stalled flags overlaid.
// status empty = all statuses; typeName empty = all board-enabled types.
func (s *WorkActionService) ListWorkItems(ctx context.Context, projectID, status, typeName string, limit int) ([]*graph.WorkItem, error) {
	if s.workObjects == nil {
		return nil, fmt.Errorf("work object store not wired")
	}
	items, err := s.workObjects.ListWorkItems(ctx, projectID, status, typeName, limit)
	if err != nil {
		return nil, err
	}
	return s.overlayUnroutable(ctx, projectID, items)
}

// ListWorkItemsWorkingOn returns the items an agent definition is executing
// right now, in the same projection as ListWorkItems (latest run, block and the
// derived attention flags). It backs the agent dashboard's "Working on now" box.
func (s *WorkActionService) ListWorkItemsWorkingOn(ctx context.Context, projectID, agentDefinitionID string, limit int) ([]*graph.WorkItem, error) {
	if s.workObjects == nil {
		return nil, fmt.Errorf("work object store not wired")
	}
	items, err := s.workObjects.ListWorkItemsWorkingOn(ctx, projectID, agentDefinitionID, limit)
	if err != nil {
		return nil, err
	}
	return s.overlayUnroutable(ctx, projectID, items)
}

// overlayUnroutable sets the derived attention flags the graph store cannot
// know: unroutable, from the project's listener footprint, and stalled — a ready
// item with no live run and no pending job for longer than the threshold, whose
// last diagnostic rides along (issue #1438).
func (s *WorkActionService) overlayUnroutable(ctx context.Context, projectID string, items []*graph.WorkItem) ([]*graph.WorkItem, error) {
	idx, err := s.repo.buildWorkListenerIndex(ctx, projectID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	for _, it := range items {
		it.Unroutable = !idx.isRoutable(it.Type, it.Assignee)
		it.Stalled = workItemStalled(it, now)
		if it.Stalled {
			it.StalledReason = workItemStallReason(it)
		}
	}
	return items, nil
}

// WorkItemDetail is the board card drawer projection: the work item joined to
// its latest run, its full feedback history, its durable comments, and its
// recent runs.
type WorkItemDetail struct {
	Item     *graph.WorkItem
	Feedback []*WorkItemFeedback
	Comments []*WorkItemComment
	Runs     []*AgentRun
}

// GetWorkItemDetail returns one work item joined to its latest run, its
// feedback history, and its recent runs, for the card drawer.
func (s *WorkActionService) GetWorkItemDetail(ctx context.Context, projectID, canonicalID string) (*WorkItemDetail, error) {
	if s.workObjects == nil {
		return nil, fmt.Errorf("work object store not wired")
	}
	items, err := s.workObjects.ListWorkItems(ctx, projectID, "", "", 1000)
	if err != nil {
		return nil, err
	}
	var item *graph.WorkItem
	for _, it := range items {
		if it.CanonicalID == canonicalID {
			item = it
			break
		}
	}
	if item == nil {
		return nil, apperror.NewNotFound("WorkItem", canonicalID)
	}
	idx, err := s.repo.buildWorkListenerIndex(ctx, projectID)
	if err != nil {
		return nil, err
	}
	item.Unroutable = !idx.isRoutable(item.Type, item.Assignee)
	if item.Stalled = workItemStalled(item, time.Now()); item.Stalled {
		item.StalledReason = workItemStallReason(item)
	}

	detail := &WorkItemDetail{Item: item}
	if feedback, err := s.repo.ListWorkFeedback(ctx, projectID, canonicalID); err != nil {
		return nil, err
	} else {
		detail.Feedback = feedback
	}
	if comments, err := s.repo.ListWorkComments(ctx, projectID, canonicalID); err != nil {
		return nil, err
	} else {
		detail.Comments = comments
	}
	if runs, err := s.repo.ListRunsForSubject(ctx, canonicalID, 20); err != nil {
		return nil, err
	} else {
		detail.Runs = runs
	}
	return detail, nil
}

// foreignIssueClaimConflict returns the 409 a human action must return when the
// work object is a GitHub issue another lane already claimed. Centralised so
// every action that can start a run refuses with the same status/message before
// mutating the item.
func foreignIssueClaimConflict(head *graph.WorkObjectHead) error {
	if head == nil || !skipForeignIssueClaim(head.Type, head) {
		return nil
	}
	return apperror.New(http.StatusConflict, "conflict",
		"issue is claimed by another lane; this work item cannot start a run")
}

// enqueueWorkRun enqueues a fresh run for the subject work object, optionally
// carrying the full rework feedback history in the trigger metadata. It returns
// ErrWorkItemBusy when a live run already covers the item; callers must never
// treat an empty run id as a successful enqueue (issue #1359).
func (s *WorkActionService) enqueueWorkRun(ctx context.Context, head *graph.WorkObjectHead, agent *Agent, agentDef *AgentDefinition, feedback []map[string]any, continuation string) (string, error) {
	if agent == nil {
		return "", fmt.Errorf("no agent to enqueue work run")
	}
	// A human action (retry, request-changes) must not start a run on an issue
	// another lane claimed: the board still says `ready`, the issue says
	// `in-progress` under a peer manager.
	if err := foreignIssueClaimConflict(head); err != nil {
		return "", err
	}
	maxAttempts := 1
	if agentDef != nil && agentDef.WorkConfig.RetryPolicy.MaxAttempts > 0 {
		maxAttempts = agentDef.WorkConfig.RetryPolicy.MaxAttempts
	}
	var trigger *AgentWorkTrigger
	if agentDef != nil {
		trigger = agentDef.MatchWorkTrigger(head.Type, head.Status)
	}
	inv := workRunInvocation(ctx, s.workInvocation, head.ProjectID, head, trigger, agentDef)
	opts := CreateRunQueuedOptions{
		SubjectObjectID:   &head.CanonicalID,
		SubjectObjectType: &head.Type,
		TrustedInternal:   workRunTrusted(head),
		TriggerMetadata:   workTriggerMetadata(head),
		Invocation:        inv,
		SourceTriggerID:   workSourceTriggerID(head),
		SourceSubject:     workSourceSubject(head),
	}
	if inv != nil {
		opts.Priority = inv.Priority
	}
	if len(feedback) > 0 {
		if opts.TriggerMetadata == nil {
			opts.TriggerMetadata = map[string]any{}
		}
		opts.TriggerMetadata["work_feedback"] = feedback
		msg := "Rework this item using the review feedback in work_feedback. Update the existing pull request branch; do not open a second pull request."
		opts.TriggerMessage = &msg
	}
	if continuation != "" {
		msg := continuation
		opts.TriggerMessage = &msg
	}
	run, err := s.repo.CreateRunQueued(ctx, agent.ID, maxAttempts, opts)
	if err != nil {
		if errors.Is(err, ErrWorkItemBusy) {
			// A live run already covers the item. Surface it as an error so no
			// caller can persist the empty run id this used to return as success.
			return "", ErrWorkItemBusy
		}
		return "", err
	}
	if run == nil || run.ID == "" {
		return "", fmt.Errorf("enqueue returned no run id")
	}
	return run.ID, nil
}

// escalateRevisionCap creates a human-facing kb.tasks escalation carrying the
// item reference and the full feedback history.
func (s *WorkActionService) escalateRevisionCap(ctx context.Context, projectID, canonicalID string, feedback []map[string]any) {
	desc := "Work item reached the revision cap and was escalated for human review."
	meta, _ := json.Marshal(map[string]any{
		"canonical_id": canonicalID,
		"reason":       "revision_cap_reached",
		"feedback":     feedback,
	})
	t := &tasks.Task{
		ProjectID:   projectID,
		Title:       "Work item needs review (revision cap reached)",
		Description: &desc,
		Type:        "work-escalation",
		Status:      "pending",
		SourceType:  strPtr("work_object"),
		SourceID:    &canonicalID,
		Metadata:    meta,
	}
	if _, err := s.repo.CreateWorkTask(ctx, t); err != nil {
		s.log.Warn("failed to create revision-cap escalation task", slog.String("canonical_id", canonicalID), slog.String("error", err.Error()))
	}
}

// feedbackToMaps converts the stored feedback history into the wire shape
// carried in rework metadata and escalation tasks.
func feedbackToMaps(feedback []*WorkItemFeedback) []map[string]any {
	out := make([]map[string]any, 0, len(feedback))
	for _, f := range feedback {
		if f == nil {
			continue
		}
		m := map[string]any{
			"round": f.Round,
			"text":  f.Text,
		}
		if f.Author != nil {
			m["author"] = *f.Author
		}
		if f.RunID != nil {
			m["runId"] = *f.RunID
		}
		out = append(out, m)
	}
	return out
}
