package sources

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
)

// reviewLaneBudgetCheckTimeout bounds the background check publication so a
// GitHub outage cannot hold the dispatch callback open indefinitely.
const reviewLaneBudgetCheckTimeout = 30 * time.Second

// reviewLaneBudgetTarget is the GitHub identity a budget-parked review lane
// needs to publish its check: the repo, head SHA, and the source whose App
// credentials mint the token.
type reviewLaneBudgetTarget struct {
	Repo     string
	HeadSHA  string
	SourceID string
}

// reviewLaneBudgetTargetFromHead extracts the target from a GitHubReviewLane
// head. A lane outside the source workflow (or one missing its GitHub
// properties) has no check to publish and is skipped.
func reviewLaneBudgetTargetFromHead(head *graph.WorkObjectHead) (reviewLaneBudgetTarget, bool) {
	if head == nil || head.Type != "GitHubReviewLane" {
		return reviewLaneBudgetTarget{}, false
	}
	props := head.Properties
	repo, _ := props["repo"].(string)
	headSHA, _ := props["head_sha"].(string)
	sourceID, _ := props["source_id"].(string)
	target := reviewLaneBudgetTarget{
		Repo:     strings.TrimSpace(repo),
		HeadSHA:  strings.TrimSpace(headSHA),
		SourceID: strings.TrimSpace(sourceID),
	}
	if target.Repo == "" || target.HeadSHA == "" || target.SourceID == "" {
		return reviewLaneBudgetTarget{}, false
	}
	return target, true
}

// reviewLaneBudgetCheck builds the check payload for a review lane the spending
// gate refused to schedule. The conclusion is "failure", never "neutral":
// `reviewed` is a required context on dev and GitHub treats a neutral required
// check as a success, so publishing neutral here would let an unreviewed head
// merge on `ci` alone. A failure is terminal-with-a-reason, matching the
// `reviewed: unapprovable` precedent (#1022) — the head has not been judged.
//
// The summary is built from the agent name only. ev.Reason carries the project
// UUID and the cap state, and a GitHub check summary is visible to every reader
// of the repo, so it is not copied here; the durable work item keeps the full
// reason.
func reviewLaneBudgetCheck(agentName string) (string, string, string) {
	summary := fmt.Sprintf(
		"Review agent %q was not scheduled because the project is over its spending budget. "+
			"Raise budget_usd in the project's budget settings or reset the budget window; "+
			"the lane resumes automatically once the cap allows.",
		agentName,
	)
	return "failure", "reviewed: unavailable — budget", summary
}

// OnWorkBudgetParked publishes a head-bound, failing `reviewed` check when the
// spending gate refuses to schedule a review lane. Without it the required
// check stays in_progress forever and the PR looks blocked for no visible
// reason: the reviewer run was never created (#1032). The conclusion is failure
// rather than neutral because a neutral required check counts as passing, which
// would make an unreviewed head mergeable; the failure names the budget reason
// and clears as soon as a real review runs on a new head.
func (d *SourceEventDispatcher) OnWorkBudgetParked(ctx context.Context, ev agents.WorkBudgetParkedEvent) {
	if d == nil {
		return
	}
	target, ok := reviewLaneBudgetTargetFromHead(ev.Head)
	if !ok {
		return
	}
	if d.repo == nil || d.newClient == nil {
		return
	}
	// The listener runs on the dispatch path. Publish in the background with a
	// bounded, cancellation-independent context so a slow GitHub call cannot
	// delay the trigger goroutine or the reconciler's scan.
	go func() {
		publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewLaneBudgetCheckTimeout)
		defer cancel()
		d.publishReviewLaneBudgetUnavailable(publishCtx, ev, target)
	}()
}

// publishReviewLaneBudgetUnavailable resolves the lane's source App, mints a
// repo-scoped installation token, and posts the budget check. Every failure is
// best-effort: the durable work-item park is the primary truth.
func (d *SourceEventDispatcher) publishReviewLaneBudgetUnavailable(ctx context.Context, ev agents.WorkBudgetParkedEvent, target reviewLaneBudgetTarget) {
	conclusion, title, summary := reviewLaneBudgetCheck(ev.AgentName)
	d.publishReviewLaneCheckUnavailable(ctx, ev.ProjectID, target, conclusion, title, summary)
}

// publishReviewLaneCheckUnavailable posts a terminal, head-bound `reviewed`
// check for a review lane that could not be scheduled. It is shared by every
// caller that owns a lane whose reviewer will not run (a budget park, a disabled
// agent): without it the required check stays in_progress forever and the pull
// request looks blocked for no visible reason.
func (d *SourceEventDispatcher) publishReviewLaneCheckUnavailable(ctx context.Context, projectID string, target reviewLaneBudgetTarget, conclusion, title, summary string) {
	if d == nil || d.repo == nil || d.newClient == nil {
		return
	}
	sourceID, err := uuid.Parse(target.SourceID)
	if err != nil {
		d.logWarn("review lane check has an invalid source id", "source_id", target.SourceID, "error", err)
		return
	}
	src, err := d.repo.FindSourceByID(ctx, sourceID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			d.logWarn("could not resolve source for an unscheduled review lane", "source_id", target.SourceID, "error", err)
		}
		return
	}
	// The lane carries the project it belongs to; a mismatched source must not
	// let one project's lane touch another project's checks.
	if src.ProjectID.String() != projectID {
		d.logWarn("unscheduled review lane source belongs to another project",
			"source_id", target.SourceID, "project_id", projectID)
		return
	}
	if src.AppID == nil || src.ExternalAccountID == nil {
		return
	}
	installationID, err := strconv.ParseInt(strings.TrimSpace(*src.ExternalAccountID), 10, 64)
	if err != nil {
		d.logWarn("unscheduled review lane source has an invalid installation id", "source_id", target.SourceID, "error", err)
		return
	}
	app, err := d.repo.FindSourceAppByID(ctx, *src.AppID)
	if err != nil {
		d.logWarn("could not resolve the App for an unscheduled review lane", "source_id", target.SourceID, "error", err)
		return
	}
	token, err := d.mintToken(ctx, app, installationID, target.Repo)
	if err != nil {
		d.logWarn("could not mint a token to publish an unscheduled review check",
			"repo", target.Repo, "head_sha", target.HeadSHA, "error", err)
		return
	}
	if err := d.newClient(d.apiBaseURL, token).CreateReviewedCheck(ctx, target.Repo, target.HeadSHA,
		conclusion, title, summary); err != nil {
		d.logWarn("failed to publish the unscheduled reviewed check",
			"repo", target.Repo, "head_sha", target.HeadSHA, "error", err)
	}
}

// logWarn is a nil-safe logger shim for the budget-park listener.
func (d *SourceEventDispatcher) logWarn(msg string, args ...any) {
	if d != nil && d.log != nil {
		d.log.Warn(msg, args...)
	}
}

// reviewLaneBlockedCheck builds the check payload for a review lane parked by a
// durable work block. Without it the head's required `reviewed` check sits
// in_progress with no reviewer scheduled and no visible cause (#1822). The
// conclusion is failure for the same reason the budget park uses one: a failed
// required check is honest about a head that has not been judged, while a
// neutral one would count as a success.
//
// Only the failure class is published. A check summary is readable by every
// viewer of the repository (the Checks UI on a public repo is world-readable),
// and a block's reason is free-form agent/tool error text that can carry provider
// error bodies, paths, echoed output or content derived from an untrusted pull
// request. The reason therefore stays in internal logs and the summary describes
// the class and the action instead of quoting it (#1822 review).
func reviewLaneBlockedCheck(class string) (string, string, string) {
	class = publicFailureClass(class)
	summary := fmt.Sprintf(
		"The reviewer was not scheduled because the review lane is parked by a durable work block "+
			"(failure class %q). The block's reason is recorded in the work item's internal logs. "+
			"Retry the work item to resume it; a new head clears the block automatically.",
		class,
	)
	return "failure", "reviewed: blocked — " + class, summary
}

// publicFailureClass maps a work block's failure class onto the closed
// vocabulary that may appear in a public check. Anything outside it becomes
// "unclassified": the check must never echo arbitrary block text.
func publicFailureClass(class string) string {
	switch agents.FailureClass(strings.TrimSpace(class)) {
	case agents.FailureClassRetryable,
		agents.FailureClassDeterministic,
		agents.FailureClassHuman,
		agents.FailureClassQuota,
		agents.FailureClassCapability,
		agents.FailureClassProtocol,
		agents.FailureClassTimeout,
		agents.FailureClassBudget,
		agents.FailureClassStepLimit,
		agents.FailureClassNoArtifact,
		agents.FailureClassNonConverging,
		agents.FailureClassFailed,
		agents.FailureClassCancelled,
		agents.FailureClassProviderError,
		agents.FailureClassStepWatchdog,
		agents.FailureClassServerRestart,
		agents.FailureClassWorkerLost,
		agents.FailureClassSuperseded:
		return strings.TrimSpace(class)
	default:
		return "unclassified"
	}
}

// OnWorkBlocked publishes a head-bound, failing `reviewed` check when a review
// lane acquires a durable block. A block suppresses dispatch, so without this
// surface the only symptom is a required check that never concludes (#1822).
func (d *SourceEventDispatcher) OnWorkBlocked(ctx context.Context, ev agents.WorkBlockedEvent) {
	if d == nil {
		return
	}
	target, ok := reviewLaneBudgetTargetFromHead(ev.Head)
	if !ok {
		return
	}
	if d.repo == nil || d.newClient == nil {
		return
	}
	// The listener runs on the run-finalization path. Publish in the background
	// with a bounded, cancellation-independent context so a slow GitHub call
	// cannot delay the worker that recorded the block.
	go func() {
		publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviewLaneBudgetCheckTimeout)
		defer cancel()
		conclusion, title, summary := reviewLaneBlockedCheck(ev.FailureClass)
		d.publishReviewLaneCheckUnavailable(publishCtx, ev.ProjectID, target, conclusion, title, summary)
	}()
}
