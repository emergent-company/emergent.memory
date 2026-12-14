package entitlements

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// Repository reads and writes kb.org_entitlements and resolves the
// project → organization relationship needed to check a project's tenant.
type Repository struct {
	db  bun.IDB
	log *slog.Logger
}

// NewRepository creates an entitlements repository over the bun DB.
func NewRepository(db bun.IDB, log *slog.Logger) *Repository {
	return &Repository{db: db, log: log.With(logger.Scope("entitlements.repo"))}
}

// Get returns the organization's entitlement row, or (nil, nil) when the
// organization has none (which callers must resolve as the free plan).
func (r *Repository) Get(ctx context.Context, orgID string) (*OrgEntitlement, error) {
	var row OrgEntitlement
	err := r.db.NewSelect().
		Model(&row).
		Where("org_id = ?", orgID).
		Scan(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		r.log.Error("failed to read organization entitlement",
			slog.String("org_id", orgID),
			logger.Error(err),
		)
		return nil, apperror.NewDatabase("failed to read organization entitlement", err)
	}
	if row.Features == nil {
		row.Features = map[string]any{}
	}
	return &row, nil
}

// InsertDefault creates an explicit free-tier row for a new organization,
// leaving an existing row untouched on conflict.
func (r *Repository) InsertDefault(ctx context.Context, orgID, source string) error {
	if source == "" {
		source = SourceSignup
	}
	row := &OrgEntitlement{
		OrgID:    orgID,
		Plan:     PlanFree,
		Features: map[string]any{},
		Source:   source,
	}
	_, err := r.db.NewInsert().
		Model(row).
		On("CONFLICT (org_id) DO NOTHING").
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to provision default organization entitlement",
			slog.String("org_id", orgID),
			logger.Error(err),
		)
		return apperror.NewDatabase("failed to provision default organization entitlement", err)
	}
	return nil
}

// Upsert writes the full entitlement row for an organization.
func (r *Repository) Upsert(ctx context.Context, row *OrgEntitlement) error {
	if row.Features == nil {
		row.Features = map[string]any{}
	}
	row.UpdatedAt = time.Now()
	_, err := r.db.NewInsert().
		Model(row).
		On("CONFLICT (org_id) DO UPDATE").
		Set("plan = EXCLUDED.plan").
		Set("features = EXCLUDED.features").
		Set("source = EXCLUDED.source").
		Set("note = EXCLUDED.note").
		Set("updated_at = EXCLUDED.updated_at").
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to write organization entitlement",
			slog.String("org_id", row.OrgID),
			logger.Error(err),
		)
		return apperror.NewDatabase("failed to write organization entitlement", err)
	}
	return nil
}

// OrgIDForProject resolves the owning organization of an active project.
// Returns sql.ErrNoRows when the project does not exist.
func (r *Repository) OrgIDForProject(ctx context.Context, projectID string) (string, error) {
	var orgID string
	err := r.db.NewSelect().
		TableExpr("kb.projects AS p").
		Column("p.organization_id").
		Where("p.id = ?", projectID).
		Where("p.deleted_at IS NULL").
		Scan(ctx, &orgID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", sql.ErrNoRows
	}
	if err != nil {
		r.log.Error("failed to resolve project organization",
			slog.String("project_id", projectID),
			logger.Error(err),
		)
		return "", apperror.NewDatabase("failed to resolve project organization", err)
	}
	return orgID, nil
}

// OrgExists reports whether an organization with the id exists and is not
// soft-deleted.
func (r *Repository) OrgExists(ctx context.Context, orgID string) (bool, error) {
	count, err := r.db.NewSelect().
		TableExpr("kb.orgs AS o").
		Where("o.id = ?", orgID).
		Where("o.deleted_at IS NULL").
		Count(ctx)
	if err != nil {
		r.log.Error("failed to check organization existence",
			slog.String("org_id", orgID),
			logger.Error(err),
		)
		return false, apperror.NewDatabase("failed to check organization existence", err)
	}
	return count > 0, nil
}
