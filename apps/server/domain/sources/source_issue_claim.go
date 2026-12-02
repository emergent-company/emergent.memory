package sources

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
)

// ClaimWorkIssue implements agents.WorkIssueClaimer. It is called by the agents
// domain when a source-dispatched board item starts a work run, and performs the
// live GitHub claim the ingest path no longer makes for an issue that is waiting
// in an entry lane (issue #1729).
//
// The board item's `source_id` / `source_trigger_id` are only pointers: agents
// resolved them through ResolveSourceTriggerRow before calling, so the request
// names a live trigger row in this project. The source row is re-read here to
// get the App and installation that mint the claim token, and the repo is
// checked against the source's allowlist — the repo property is writable, so a
// project writer must not be able to point a claim at an arbitrary repository.
//
// Claims are idempotent: an issue already held by this source is reported as
// claimed without any write, and a failed label write degrades instead of
// cancelling the run (issue #1438). A claim held by another lane or source is
// reported foreign; the caller must not start the run.
func (d *SourceEventDispatcher) ClaimWorkIssue(ctx context.Context, req agents.WorkIssueClaimRequest) (*agents.WorkIssueClaim, error) {
	if d == nil || d.repo == nil {
		return nil, fmt.Errorf("sources: issue claim resolver is not wired")
	}
	projectID, err := uuid.Parse(strings.TrimSpace(req.ProjectID))
	if err != nil {
		return nil, fmt.Errorf("sources: claim issue: malformed project id")
	}
	sourceID, err := uuid.Parse(strings.TrimSpace(req.SourceID))
	if err != nil {
		return nil, fmt.Errorf("sources: claim issue: malformed source id")
	}
	repoName := strings.TrimSpace(req.Repo)
	if repoName == "" || req.IssueNumber <= 0 {
		// Nothing to claim: an item without a GitHub coordinate cannot be a
		// source-dispatched issue, so leave the run to the legacy path.
		return nil, nil
	}
	src, err := d.repo.FindSourceByID(ctx, sourceID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// The source is gone; the trigger row agents proved is stale. Do not
			// claim (there is nothing to claim with) and let the run proceed as
			// it would for a source-less item.
			return nil, nil
		}
		return nil, fmt.Errorf("sources: load source for issue claim: %w", err)
	}
	if src == nil || src.ProjectID != projectID {
		return nil, nil
	}
	if !repoAllowed(src.Config, repoName) {
		return nil, fmt.Errorf("sources: issue claim for %s is outside source %s's repo allowlist", repoName, sourceID)
	}
	if src.AppID == nil || src.ExternalAccountID == nil {
		// A source without an App installation cannot mint a token, so it had no
		// claim semantics before this change either.
		return nil, nil
	}
	installationID, err := strconv.ParseInt(strings.TrimSpace(*src.ExternalAccountID), 10, 64)
	if err != nil || installationID <= 0 {
		return nil, fmt.Errorf("sources: issue claim: source %s has no installation id", sourceID)
	}
	app, err := d.repo.FindSourceAppByID(ctx, *src.AppID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("sources: load source app for issue claim: %w", err)
	}
	if app == nil {
		return nil, nil
	}
	result, err := d.claimIssueFor(ctx, src, app, installationID, repoName, req.IssueNumber, req.AgentName, true, nil)
	if err != nil {
		return nil, err
	}
	return &agents.WorkIssueClaim{
		Configured: result.configured,
		Claimed:    result.ours,
		Foreign:    result.foreign,
		Degraded:   result.degraded,
	}, nil
}
