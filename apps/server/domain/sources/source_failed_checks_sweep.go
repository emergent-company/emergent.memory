package sources

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
)

const (
	// failedCheckSweepLinkLimit bounds one reconciler pass. Open issue/PR links
	// are few and the sweep is idempotent, so a bounded oldest-first batch makes
	// progress even when the backlog is larger than the limit.
	failedCheckSweepLinkLimit = 500

	// checksReworkAuthor marks CI-authored feedback rounds so the sweep can tell
	// whether this head already triggered a rework.
	checksReworkAuthor = "ci"
)

// failedChecksReworkCandidate decides whether a review-stage board item needs
// a retry-on-red rework from the mirrored check state. It is the pure decision
// the sweeper makes per item: the item must still be in the review lane, its
// mirrored state must be failure, and the mirrored head must be the pull
// request's current head.
func failedChecksReworkCandidate(issueStatus, reviewStatus string, props map[string]any, linkHeadSHA string) (head string, failed []string, conclusion string, ok bool) {
	if props == nil {
		return "", nil, "", false
	}
	reviewStatus = strings.TrimSpace(reviewStatus)
	if reviewStatus == "" || !strings.EqualFold(strings.TrimSpace(issueStatus), reviewStatus) {
		return "", nil, "", false
	}
	state, _ := props[checksStateProperty].(string)
	if !strings.EqualFold(strings.TrimSpace(state), checksStateFailure) {
		return "", nil, "", false
	}
	head, _ = props[checksHeadSHAProperty].(string)
	head = strings.TrimSpace(head)
	linkHeadSHA = strings.TrimSpace(linkHeadSHA)
	if head == "" || linkHeadSHA == "" || head != linkHeadSHA {
		return "", nil, "", false
	}
	conclusion, _ = props[checksConclusionProperty].(string)
	conclusion = strings.TrimSpace(conclusion)
	failed = checkFailedNamesFromProps(props[checksFailedProperty])
	return head, failed, conclusion, true
}

// checkFailedNamesFromProps reads the mirrored failing check names. The graph
// round-trips JSON arrays as []any; older rows or hand-written properties may
// carry []string.
func checkFailedNamesFromProps(v any) []string {
	var raw []string
	switch t := v.(type) {
	case []string:
		raw = t
	case []any:
		for _, item := range t {
			if name, ok := item.(string); ok {
				raw = append(raw, name)
			}
		}
	case string:
		if t != "" {
			raw = []string{t}
		}
	}
	out := make([]string, 0, len(raw))
	for _, name := range raw {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		out = append(out, name)
		if len(out) == maxFailedCheckNames {
			break
		}
	}
	return out
}

func checksReworkShortHead(head string) string {
	head = strings.TrimSpace(head)
	if len(head) > 12 {
		head = head[:12]
	}
	return head
}

// checksReworkMarker is the stable per-head phrase in the CI feedback. It is
// the de-duplication key: one rework per pull request head, no matter whether
// the check_suite delivery or the sweep triggered it.
func checksReworkMarker(prNumber int, head string) string {
	return "pull request #" + strconv.Itoa(prNumber) + " at " + checksReworkShortHead(head)
}

// checksReworkAlreadyDispatched reports whether a CI rework round for this
// exact head is already on the item's feedback ledger. Without this the
// periodic sweep would burn the revision cap on the same failed head.
func checksReworkAlreadyDispatched(feedback []*agents.WorkItemFeedback, prNumber int, head string) bool {
	marker := checksReworkMarker(prNumber, head)
	if marker == "" {
		return false
	}
	for _, f := range feedback {
		if f == nil {
			continue
		}
		if f.Author == nil || !strings.EqualFold(strings.TrimSpace(*f.Author), checksReworkAuthor) {
			continue
		}
		if strings.Contains(f.Text, marker) {
			return true
		}
	}
	return false
}

// failedChecksReworkFeedback is the review→revision feedback used by the
// failed-check sweep. It mirrors checkReworkFeedback's wording so the same
// marker deduplicates both paths, and names the branch so the coding lane can
// update the right pull request.
func failedChecksReworkFeedback(link *SourceIssuePRLink, head string, failed []string, conclusion string) string {
	body := "CI checks failed for " + checksReworkMarker(link.PRNumber, head)
	if len(failed) > 0 {
		body += ": " + strings.Join(failed, ", ")
	}
	if branch := strings.TrimSpace(link.Branch); branch != "" {
		body += " on branch " + branch
	}
	if strings.TrimSpace(conclusion) == "" {
		conclusion = checksStateFailure
	}
	body += " (" + strings.TrimSpace(conclusion) + "). Fix the failing checks and update the pull request."
	return truncateUTF8(body, 4000)
}

// ReconcileFailedChecks re-dispatches coding rework for review-stage items
// whose pull request head is red and which have not been reworked for that
// head yet. A check_suite delivery can arrive while the coding run is still
// mid-flight (the review→revision dispatch is refused then) or be missed
// entirely; because the review lane only picks up green checks, a red item
// would otherwise sit in review for ever. This sweep is the retry trigger.
func (d *SourceEventDispatcher) ReconcileFailedChecks(ctx context.Context) error {
	if d == nil || d.repo == nil || d.workObjects == nil || d.reworker == nil {
		return nil
	}
	links, err := d.repo.ListOpenSourceIssuePRLinks(ctx, failedCheckSweepLinkLimit)
	if err != nil {
		return err
	}
	for _, link := range links {
		if link == nil || link.IssueSourceID == uuid.Nil || link.IssueNumber <= 0 || strings.TrimSpace(link.HeadSHA) == "" {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(link.State), "open") {
			continue
		}
		src, err := d.repo.FindSourceByID(ctx, link.IssueSourceID)
		if err != nil {
			if !errors.Is(err, sql.ErrNoRows) {
				d.warnSweep("failed to resolve source for issue pull request link", link, err)
			}
			continue
		}
		if src == nil {
			continue
		}
		issueRef := githubRef(link.IssueSourceID, link.Repo, link.IssueNumber, "")
		issue, err := d.workObjects.FindHeadObjectByExternalRef(ctx, src.ProjectID.String(), "GitHubIssue", issueRef)
		if err != nil {
			d.warnSweep("failed to read issue board item for failed checks", link, err)
			continue
		}
		if issue == nil {
			continue
		}
		issueStatus := ""
		if issue.Status != nil {
			issueStatus = *issue.Status
		}
		head, failed, conclusion, ok := failedChecksReworkCandidate(issueStatus, d.issueReviewStatus(ctx, src, issue), issue.Properties, link.HeadSHA)
		if !ok {
			continue
		}
		if d.agents != nil {
			feedback, ferr := d.agents.ListWorkFeedback(ctx, src.ProjectID.String(), issue.CanonicalID.String())
			if ferr != nil {
				d.warnSweep("failed to read work feedback for failed checks", link, ferr)
				continue
			}
			if checksReworkAlreadyDispatched(feedback, link.PRNumber, head) {
				continue
			}
		}
		text := failedChecksReworkFeedback(link, head, failed, conclusion)
		if err := d.reworker.RequestWorkItemChanges(ctx, src.ProjectID.String(), issue.CanonicalID.String(), checksReworkAuthor, text); err != nil {
			// A conflict is expected when the item already moved out of review
			// or a peer lane owns the issue. Keep sweeping the other links.
			d.warnSweep("could not dispatch rework for failed checks", link, err)
			continue
		}
	}
	return nil
}

func (d *SourceEventDispatcher) warnSweep(msg string, link *SourceIssuePRLink, err error) {
	if d == nil || d.log == nil || link == nil {
		return
	}
	d.log.Warn("sources: "+msg,
		"repo", link.Repo, "pr", link.PRNumber, "issue", link.IssueNumber, "head", link.HeadSHA, "error", err)
}
