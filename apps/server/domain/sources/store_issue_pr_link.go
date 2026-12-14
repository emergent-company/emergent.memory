package sources

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// UpsertSourceIssuePRLink records the server-owned issue/PR link.
func (r *Repository) UpsertSourceIssuePRLink(ctx context.Context, link *SourceIssuePRLink) error {
	if link == nil {
		return nil
	}
	err := r.projectTx(ctx, link.ProjectID, func(ctx context.Context, tx bun.Tx) error {
		_, err := tx.NewInsert().Model(link).
			On("CONFLICT (project_id, repo, pr_number) DO UPDATE").
			Set("issue_canonical_id = EXCLUDED.issue_canonical_id").
			Set("issue_number = EXCLUDED.issue_number").
			Set("issue_source_id = EXCLUDED.issue_source_id").
			Set("pr_url = EXCLUDED.pr_url").
			Set("branch = EXCLUDED.branch").
			Set("head_sha = EXCLUDED.head_sha").
			Set("state = EXCLUDED.state").
			Set("closes_issue = EXCLUDED.closes_issue").
			Set("updated_at = now()").
			Returning("*").
			Exec(ctx)
		return err
	})
	if err != nil {
		return apperror.NewDatabase("failed to upsert issue pull request link", err)
	}
	return nil
}

// FindSourceIssuePRLink returns the server-owned link for a repository PR.
func (r *Repository) FindSourceIssuePRLink(ctx context.Context, projectID uuid.UUID, repo string, prNumber int) (*SourceIssuePRLink, error) {
	var link SourceIssuePRLink
	err := r.projectTx(ctx, projectID, func(ctx context.Context, tx bun.Tx) error {
		return tx.NewSelect().Model(&link).
			Where("ipr.project_id = ?", projectID).
			Where("ipr.repo = ?", repo).
			Where("ipr.pr_number = ?", prNumber).
			Scan(ctx)
	})
	if err != nil {
		return nil, err
	}
	return &link, nil
}

// FindSourceIssuePRLinkByHeadSHA resolves the issue/PR link for a commit. A
// check suite names only the commit, so the head SHA is the join key back to
// the board item; the link is our own server-owned record, never a PR title or
// branch string from the delivery.
func (r *Repository) FindSourceIssuePRLinkByHeadSHA(ctx context.Context, projectID uuid.UUID, repo, headSHA string) (*SourceIssuePRLink, error) {
	headSHA = strings.TrimSpace(headSHA)
	if headSHA == "" {
		return nil, nil
	}
	var link SourceIssuePRLink
	err := r.projectTx(ctx, projectID, func(ctx context.Context, tx bun.Tx) error {
		return tx.NewSelect().Model(&link).
			Where("ipr.project_id = ?", projectID).
			Where("ipr.repo = ?", repo).
			Where("ipr.head_sha = ?", headSHA).
			Order("ipr.updated_at DESC").
			Limit(1).
			Scan(ctx)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperror.NewDatabase("failed to resolve issue pull request link by head", err)
	}
	return &link, nil
}

// ListOpenSourceIssuePRLinks returns open issue/pull-request links across
// projects, oldest updated first, bounded by limit. The failed-check sweep uses
// it to find board items whose pull request is red and still waiting in review.
func (r *Repository) ListOpenSourceIssuePRLinks(ctx context.Context, limit int) ([]*SourceIssuePRLink, error) {
	if limit <= 0 {
		limit = 500
	}
	var links []*SourceIssuePRLink
	if err := r.db.NewSelect().Model(&links).
		Where("ipr.state = ?", "open").
		Where("ipr.issue_number > 0").
		Order("ipr.updated_at ASC").
		Limit(limit).
		Scan(ctx); err != nil {
		return nil, apperror.NewDatabase("failed to list open issue pull request links", err)
	}
	return links, nil
}
