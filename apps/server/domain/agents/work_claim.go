package agents

import (
	"context"
	"log/slog"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// WorkIssueClaimer claims the external GitHub issue a source-dispatched work
// item references, at the moment the work run starts. It is implemented by the
// sources domain, which owns the GitHub client and the claim labels, so the
// agents package keeps no GitHub client of its own.
//
// Claiming at run start rather than at ingest is what keeps the live issue
// honest when the board gates a new issue into an entry lane (issue #1729): a
// fresh issue sits in a lane the work rule does not pick up, so ingest creates no
// run and has nothing to claim for; the run only exists once a human moves the
// item into a lane the rule picks up, and that is the moment the issue is
// claimed.
type WorkIssueClaimer interface {
	ClaimWorkIssue(ctx context.Context, req WorkIssueClaimRequest) (*WorkIssueClaim, error)
}

// WorkIssueClaimRequest names the issue to claim. SourceID and TriggerID come
// from the board item's proven source trigger row, never from the writable
// property bag; Repo and IssueNumber come from the item itself.
type WorkIssueClaimRequest struct {
	ProjectID   string
	SourceID    string
	TriggerID   string
	AgentName   string
	Repo        string
	IssueNumber int
}

// WorkIssueClaim is the verdict of a run-start claim.
//
// Configured=false means the source has no responsible owner, so the legacy
// no-claim path is kept. Foreign=true means another lane or source owns the live
// issue and the run must not start. Degraded is the reason a claim write failed;
// a degraded claim still lets the run start (issue #1438).
type WorkIssueClaim struct {
	Configured bool
	Claimed    bool
	Foreign    bool
	Degraded   string
}

// claimWorkIssue claims the live GitHub issue backing a source-dispatched board
// item and reports whether the run may start. It returns the claim's degradation
// reason (empty when healthy) and whether the dispatch may proceed.
//
// It is called only from a fresh-dispatch path that has already passed the
// rule's pickup check, so an item in a lane the rule does not pick up never
// reaches it. It claims only for an item a live source trigger minted
// (resolvedSourceTrigger), so the bulk-backfill path — which has no trigger row —
// stays offline and never touches GitHub.
//
// A foreign claim stops the run: another lane or source owns the issue, so a
// second implementation can only conflict. That is the same verdict
// skipForeignIssueClaim reaches from the mirrored labels, now confirmed against
// GitHub at the moment it matters. A claim that cannot be attempted also stops
// the run, because without a live read the item cannot be proven to be the only
// owner; the reconciler retries the ready item later.
func claimWorkIssue(ctx context.Context, claimer WorkIssueClaimer, resolver WorkInvocationResolver, log *slog.Logger, projectID, objectType, agentName string, head *graph.WorkObjectHead) (degraded string, mayStart bool) {
	if claimer == nil || objectType != "GitHubIssue" || head == nil || head.Properties == nil {
		return "", true
	}
	row := resolvedSourceTrigger(ctx, resolver, projectID, head)
	if row == nil {
		return "", true
	}
	repo, _ := head.Properties["repo"].(string)
	repo = strings.TrimSpace(repo)
	number := intProperty(head.Properties["issue_number"])
	if repo == "" || number <= 0 {
		return "", true
	}
	claim, err := claimer.ClaimWorkIssue(ctx, WorkIssueClaimRequest{
		ProjectID:   projectID,
		SourceID:    row.SourceID,
		TriggerID:   row.TriggerID,
		AgentName:   agentName,
		Repo:        repo,
		IssueNumber: number,
	})
	if err != nil {
		if log != nil {
			log.Warn("skipping object-driven run: could not confirm the issue claim",
				slog.String("object_type", objectType),
				slog.String("agent", agentName),
				slog.String("project_id", projectID),
				slog.String("canonical_id", head.CanonicalID),
				slog.String("error", err.Error()),
			)
		}
		return "", false
	}
	if claim == nil {
		return "", true
	}
	if claim.Foreign {
		if log != nil {
			log.Info("skipping object-driven run: issue claimed by another lane (live)",
				slog.String("object_type", objectType),
				slog.String("agent", agentName),
				slog.String("project_id", projectID),
				slog.String("canonical_id", head.CanonicalID),
			)
		}
		return "", false
	}
	return claim.Degraded, true
}
