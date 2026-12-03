package sources

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
)

// reviewRunTerminalCheck builds the check payload for a review run that ended
// without a verdict.
//
// The conclusion is "failure", never "neutral": `reviewed` is a required context
// on dev and GitHub treats a neutral required check as a success, so a neutral
// check would let an unreviewed head merge on `ci` alone. A failure is
// terminal-with-a-reason, matching the `reviewed: unapprovable` (#1022),
// budget-park (#1032) and disabled-agent (#1699) precedents: the head has not
// been judged, and leaving the required check in_progress blocks every merge
// path for ever (issue #1768).
//
// The summary is built from the run's terminal status and its closed-vocabulary
// failure class only. The run's error_message may carry operator or provider
// detail and a GitHub check summary is visible to every reader of the repository,
// so it is not copied here. The failure class is safe to name, and a
// no_artifact run is exactly the shape a head that moved under a review produces
// (issue #1823).
func reviewRunTerminalCheck(status agents.AgentRunStatus, failureClass string) (conclusion, title, summary string) {
	if failureClass == string(agents.FailureClassNoArtifact) {
		summary = "The review run ended without a verdict and produced no artifact for this head. " +
			"The head may have moved while the run was reading it, or the diff could not be read in full in one run. " +
			"Push a new head or re-run the review so a run can certify it."
		return "failure", "reviewed: unavailable — no artifact", summary
	}
	var reason string
	switch status {
	case agents.RunStatusCancelled:
		reason = "The review run was cancelled before it posted a verdict."
	case agents.RunStatusError:
		reason = "The review run failed before it posted a verdict."
	case agents.RunStatusSkipped:
		reason = "The review run was skipped before it posted a verdict."
	default:
		reason = "The review run ended without posting a verdict."
	}
	summary = reason + " The required reviewed check is red for this head: the change may be larger than one review run can read, or the run stopped early. " +
		"Split the change into reviewable pull requests, re-run the review, or push a new head so a review run can certify it."
	return "failure", "reviewed: unavailable — no verdict", summary
}

// reviewRunOwesTerminalCheck reports whether a terminated run must settle the
// head's required `reviewed` check.
//
// It fires only when the run is one of the gate's required reviewers and did not
// post a verdict for a gate that is still pending. Every other shape is already
// settled or not this run's to settle:
//
//   - no gate (a legacy source): no aggregation exists, so nothing was left
//     in_progress on this run's account;
//   - a terminal gate (approved, changes_requested, unapprovable): the head has
//     an answer, and a late duplicate run must not turn a green check red;
//   - a submitted verdict: the verdict path already published the check, and a
//     multi-reviewer gate that is still pending is waiting for someone else;
//   - a run whose agent is not a required reviewer (a coding or rework run on
//     the same pull request): it never owed the review check.
func reviewRunOwesTerminalCheck(gate *ReviewGate, reviewerAgentID string, submittedVerdict bool) bool {
	if gate == nil || submittedVerdict {
		return false
	}
	if gate.Status != ReviewGatePending {
		return false
	}
	id := strings.TrimSpace(reviewerAgentID)
	if id == "" {
		return false
	}
	for _, reviewer := range gate.RequiredReviewers {
		if reviewer.AgentID == id {
			return true
		}
	}
	return false
}

// OnRunTerminal is the terminal-run listener for source workflow state. It does
// the two things a finished run owes the dispatcher that started it:
//
//   - it releases the source-event claim the run bound, so the claim no longer
//     suppresses every later delivery for the subject as a duplicate of a run
//     that has ended (issue #1768); and
//   - when the run was a required reviewer that ended without posting a verdict,
//     it publishes a failing, head-bound `reviewed` check naming the reason
//     instead of leaving the required check in_progress for ever.
//
// It runs on whichever goroutine finalized the run, so all GitHub work is done
// on a detached, bounded goroutine.
func (d *SourceEventDispatcher) OnRunTerminal(ctx context.Context, ev agents.RunTerminalEvent) {
	if d == nil || d.repo == nil {
		return
	}
	projectID, err := uuid.Parse(strings.TrimSpace(ev.ProjectID))
	if err != nil {
		d.logWarn("terminal run has an invalid project id",
			"run_id", ev.RunID, "project_id", ev.ProjectID, "error", err)
		return
	}
	if runID, err := uuid.Parse(strings.TrimSpace(ev.RunID)); err == nil {
		if n, err := d.repo.ReleaseSourceEventClaimsForRun(ctx, projectID, runID); err != nil {
			d.logWarn("could not release the claim of a terminal run", "run_id", ev.RunID, "error", err)
		} else if n > 0 {
			d.logInfo("released source event claim of a terminal run", "run_id", ev.RunID, "claims", n)
		}
	}
	// A board-dispatched review lane run is created outside the claim-binding
	// path, so a delivery's claim for that head can be left pending with run_id
	// NULL. The run it was waiting for has now ended without binding it, so
	// release that unbound lease: nothing else will ever honour it (issue
	// #1823). A claim bound to another run is left alone.
	if ev.ObjectType == agents.ReviewLaneObjectType {
		d.releaseUnboundReviewLaneClaim(ctx, projectID, ev.SourceSubject)
	}

	subj := ev.SourceSubject
	if subj == nil || !subj.RepositoryValid() {
		return
	}
	if d.reviewGates == nil || d.agents == nil || d.newClient == nil {
		return
	}
	submitted, err := d.agents.RunSubmittedReviewVerdict(ctx, ev.RunID)
	if err != nil {
		d.logWarn("could not tell whether a terminal review run posted a verdict",
			"run_id", ev.RunID, "error", err)
		return
	}
	subjectRef := strings.ToLower(fmt.Sprintf("%s#%d", subj.Repo, subj.PRNumber))
	gate, err := d.reviewGates.Get(ctx, projectID, "GitHubPullRequest", subjectRef, subj.HeadSHA)
	if err != nil {
		if !errors.Is(err, ErrReviewGateNotFound) {
			d.logWarn("could not read the review gate of a terminal run",
				"subject", subjectRef, "head_sha", subj.HeadSHA, "error", err)
		}
		return
	}
	if !reviewRunOwesTerminalCheck(gate, ev.AgentID, submitted) {
		return
	}
	target := reviewLaneBudgetTarget{
		Repo:     strings.TrimSpace(subj.Repo),
		HeadSHA:  strings.TrimSpace(subj.HeadSHA),
		SourceID: strings.TrimSpace(subj.SourceID),
	}
	projectIDText := projectID.String()
	runStatus := ev.Status
	go func() {
		publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewLaneBudgetCheckTimeout)
		defer cancel()
		conclusion, title, summary := reviewRunTerminalCheck(runStatus, ev.FailureClass)
		d.publishReviewLaneCheckUnavailable(publishCtx, projectIDText, target, conclusion, title, summary)
	}()
}

// releaseUnboundReviewLaneClaim cancels the pending, run-less claim a delivery
// left for a review lane's subject and head. It is scoped to claims with
// run_id NULL so a lease another run is honouring is never torn down.
func (d *SourceEventDispatcher) releaseUnboundReviewLaneClaim(ctx context.Context, projectID uuid.UUID, subj *agents.SourceSubject) {
	if d == nil || d.repo == nil || subj == nil {
		return
	}
	headSHA := strings.TrimSpace(subj.HeadSHA)
	if headSHA == "" {
		return
	}
	sourceID, err := uuid.Parse(strings.TrimSpace(subj.SourceID))
	if err != nil {
		return
	}
	ref, ok := sourceSubjectRef(subj)
	if !ok {
		return
	}
	released, err := d.repo.ReleaseUnboundSourceEventClaimForSubject(ctx, projectID, sourceID, ref, headSHA)
	if err != nil {
		d.logWarn("could not release the unbound claim of a terminal review lane run",
			"subject", ref, "head_sha", headSHA, "error", err)
		return
	}
	if released {
		d.logInfo("released the unbound claim of a terminal review lane run",
			"subject", ref, "head_sha", headSHA)
	}
}
