package sources

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
)

// reviewLaneDisabledCheck builds the check payload for a review lane whose
// reviewer agent is disabled. The conclusion is "failure", never "neutral":
// `reviewed` is a required context on dev and GitHub treats a neutral required
// check as a success, so a neutral check would let an unreviewed head merge on
// `ci` alone. A failure is terminal-with-a-reason, matching the budget-park and
// `reviewed: unapprovable` precedents: the head has not been judged.
//
// The summary names the agent only. The disabled_reason may carry operator
// detail (and an auto-disable message), which must not be mirrored into a
// repository-visible check summary.
func reviewLaneDisabledCheck(agentName string) (conclusion, title, summary string) {
	name := strings.TrimSpace(agentName)
	if name == "" {
		name = "the review agent"
	} else {
		name = fmt.Sprintf("%q", name)
	}
	summary = fmt.Sprintf(
		"Review agent %s is disabled, so this head could not be reviewed. "+
			"Re-enable the agent (POST /api/projects/{projectId}/agents/{id}/enable); "+
			"the review lane is re-dispatched automatically once it is enabled.",
		name,
	)
	return "failure", "reviewed: unavailable — agent disabled", summary
}

// sourceSubjectRef rebuilds the `owner/repo#N` subject reference a run's
// verified source subject names. It returns false when the subject has no
// number, which is the only case with no claim to release.
func sourceSubjectRef(subj *agents.SourceSubject) (string, bool) {
	if subj == nil {
		return "", false
	}
	repo := strings.TrimSpace(subj.Repo)
	if repo == "" {
		return "", false
	}
	number := subj.PRNumber
	if strings.EqualFold(subj.Kind, "issue") {
		number = subj.IssueNumber
	}
	if number <= 0 {
		return "", false
	}
	return fmt.Sprintf("%s#%d", repo, number), true
}

// OnAgentDisabledSkip releases the source state a skipped run held, so a later
// delivery is not suppressed as a duplicate, and resolves the review lane's
// required check instead of leaving it in_progress for ever (issue #1699).
//
// The run is skipped because its agent is disabled, which is an operator (or
// breaker) decision, not a delivery failure. Releasing the claim is what makes
// recovery possible: ClaimSourceSubject only re-claims a row in
// ('superseded','cancelled','done'), so a claim left pending would swallow
// every later delivery for the same head.
func (d *SourceEventDispatcher) OnAgentDisabledSkip(ctx context.Context, ev agents.AgentDisabledSkipEvent) {
	if d == nil || d.repo == nil {
		return
	}
	projectID, err := uuid.Parse(strings.TrimSpace(ev.ProjectID))
	if err != nil {
		d.logWarn("disabled-agent skip has an invalid project id", "project_id", ev.ProjectID, "error", err)
		return
	}
	if ev.RunID != "" {
		if runID, err := uuid.Parse(ev.RunID); err == nil {
			if n, err := d.repo.ReleaseSourceEventClaimsForRun(ctx, projectID, runID); err != nil {
				d.logWarn("could not release the claim of a skipped run", "run_id", ev.RunID, "error", err)
			} else if n > 0 {
				d.logInfo("released source event claim of a disabled-agent run",
					"run_id", ev.RunID, "claims", n)
			}
		}
	}
	// A run created outside the claim-binding path (the work-object dispatcher)
	// leaves the claim pending with run_id NULL. Release by subject as well, so
	// that shape recovers too.
	if subj := ev.SourceSubject; subj != nil && strings.TrimSpace(subj.HeadSHA) != "" {
		if sourceID, err := uuid.Parse(strings.TrimSpace(subj.SourceID)); err == nil {
			if ref, ok := sourceSubjectRef(subj); ok {
				if released, err := d.repo.ReleaseSourceEventClaimForSubject(ctx, projectID, sourceID, ref, strings.TrimSpace(subj.HeadSHA)); err != nil {
					d.logWarn("could not release the claim of a disabled-agent subject",
						"subject", ref, "head_sha", subj.HeadSHA, "error", err)
				} else if released {
					d.logInfo("released source event claim of a disabled-agent subject",
						"subject", ref, "head_sha", subj.HeadSHA)
				}
			}
		}
	}

	target, ok := reviewLaneBudgetTargetFromHead(ev.Head)
	if !ok || d.newClient == nil {
		return
	}
	// The worker calls this on its claiming goroutine. Publish in the
	// background with a bounded, cancellation-independent context so a slow
	// GitHub call cannot delay the worker or be cut off by a queue teardown.
	go func() {
		publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewLaneBudgetCheckTimeout)
		defer cancel()
		conclusion, title, summary := reviewLaneDisabledCheck(ev.AgentName)
		d.publishReviewLaneCheckUnavailable(publishCtx, ev.ProjectID, target, conclusion, title, summary)
	}()
}

// logInfo is a nil-safe logger shim for lifecycle listeners.
func (d *SourceEventDispatcher) logInfo(msg string, args ...any) {
	if d != nil && d.log != nil {
		d.log.Info(msg, args...)
	}
}
