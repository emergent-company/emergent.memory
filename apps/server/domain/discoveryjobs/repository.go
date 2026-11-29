package discoveryjobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// Repository handles database operations for discovery jobs
type Repository struct {
	db  bun.IDB
	log *slog.Logger
}

// NewRepository creates a new discovery jobs repository
func NewRepository(db bun.IDB, log *slog.Logger) *Repository {
	return &Repository{
		db:  db,
		log: log.With(logger.Scope("discoveryjobs.repo")),
	}
}

// Create creates a new discovery job
func (r *Repository) Create(ctx context.Context, job *DiscoveryJob) error {
	_, err := r.db.NewInsert().Model(job).Exec(ctx)
	if err != nil {
		r.log.Error("failed to create discovery job", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// GetByID retrieves a discovery job by ID
func (r *Repository) GetByID(ctx context.Context, jobID uuid.UUID) (*DiscoveryJob, error) {
	job := &DiscoveryJob{}
	err := r.db.NewSelect().
		Model(job).
		Where("id = ?", jobID).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, apperror.ErrNotFound.WithMessage("discovery job not found")
		}
		r.log.Error("failed to get discovery job", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return job, nil
}

// ListByProject retrieves discovery jobs for a project
func (r *Repository) ListByProject(ctx context.Context, projectID uuid.UUID, limit int) ([]*DiscoveryJob, error) {
	if limit <= 0 {
		limit = 20
	}

	var jobs []*DiscoveryJob
	err := r.db.NewSelect().
		Model(&jobs).
		Where("project_id = ?", projectID).
		Order("created_at DESC").
		Limit(limit).
		Scan(ctx)
	if err != nil {
		r.log.Error("failed to list discovery jobs", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return jobs, nil
}

// nonTerminalStatuses are the statuses a run can be advanced from. Every write
// the worker makes carries this predicate, so a job that was cancelled while a
// batch was running (a member's cancel, or the stale-job takeover) cannot be
// moved on or "completed" afterwards by a run that is still in flight. It is
// derived from the status vocabulary rather than re-listed, so the predicate and
// IsTerminalStatus cannot drift apart.
var nonTerminalStatuses = statusesMatching(func(status string) bool { return !IsTerminalStatus(status) })

// cancellableStatuses are the statuses a member may cancel from, derived from
// the same predicate the job entity uses (IsCancellableStatus).
var cancellableStatuses = statusesMatching(IsCancellableStatus)

// finalisableStatuses are the statuses the manual finalize path may complete a
// job from: everything except the two that mean the run ended without reaching a
// pack. `completed` is included on purpose — finalizing an already-completed job
// is how the MCP finalize path links a pack it built from a `document_id` (it
// creates a pre-completed stub job), and re-finalizing a completed run is not a
// state conflict.
var finalisableStatuses = statusesMatching(func(status string) bool {
	return !IsTerminalStatus(status) || status == StatusCompleted
})

// statusesMatching filters the canonical status list with keep, preserving
// lifecycle order.
func statusesMatching(keep func(string) bool) []string {
	all := AllStatuses()
	out := make([]string, 0, len(all))
	for _, status := range all {
		if keep(status) {
			out = append(out, status)
		}
	}
	return out
}

// UpdateStatus updates the status and optional error message. It reports
// ErrJobNoLongerActive instead of writing when the job already reached a
// terminal status, which is how a cancelled run is stopped from overwriting it.
func (r *Repository) UpdateStatus(ctx context.Context, jobID uuid.UUID, status string, errorMessage *string) error {
	q := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("status = ?", status).
		Set("updated_at = now()").
		Where("id = ?", jobID).
		Where("status IN (?)", bun.In(nonTerminalStatuses))

	if errorMessage != nil {
		q = q.Set("error_message = ?", *errorMessage)
	}

	result, err := q.Exec(ctx)
	if err != nil {
		r.log.Error("failed to update job status", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return ErrJobNoLongerActive
	}
	return nil
}

// UpdateProgress updates the job progress. A terminal job is left untouched:
// progress from a cancelled run is noise, and the job's own status is the
// record of what happened.
func (r *Repository) UpdateProgress(ctx context.Context, jobID uuid.UUID, progress JSONMap) error {
	_, err := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("progress = ?", progress).
		Set("updated_at = now()").
		Where("id = ?", jobID).
		Where("status IN (?)", bun.In(nonTerminalStatuses)).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to update job progress", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// JobStatus reads just the status column. The worker calls it between batches
// so a run that was cancelled mid-flight stops instead of spending more model
// calls on documents nobody is waiting for. It reuses GetByID so the "not
// found" mapping stays in one place.
func (r *Repository) JobStatus(ctx context.Context, jobID uuid.UUID) (string, error) {
	job, err := r.GetByID(ctx, jobID)
	if err != nil {
		return "", err
	}
	return job.Status, nil
}

// MarkStarted records that the run began. It carries the same non-terminal
// predicate as every other worker write, so a job cancelled between the start
// request and this goroutine cannot have its start time written by a run that is
// stopping.
func (r *Repository) MarkStarted(ctx context.Context, jobID uuid.UUID) error {
	result, err := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("started_at = now()").
		Set("updated_at = now()").
		Where("id = ?", jobID).
		Where("status IN (?)", bun.In(nonTerminalStatuses)).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to mark job started", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return ErrJobNoLongerActive
	}
	return nil
}

// SetTraceID records the OpenTelemetry trace id on the job row. A write is
// skipped when traceID is empty (tracing disabled → NULL, no-op). Failures are
// best-effort and never fail the enclosing run, mirroring extraction.
func (r *Repository) SetTraceID(ctx context.Context, jobID uuid.UUID, traceID string) error {
	if traceID == "" {
		return nil
	}
	_, err := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("trace_id = ?", traceID).
		Set("updated_at = now()").
		Where("id = ?", jobID).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("set trace id: %w", err)
	}
	return nil
}

// MarkCompleted marks the job as completed with results. It reports
// ErrJobNoLongerActive instead of writing when the job was cancelled while the
// pack was being created, so a cancelled run cannot present itself as finished.
func (r *Repository) MarkCompleted(ctx context.Context, jobID uuid.UUID, schemaID *uuid.UUID, discoveredTypes, discoveredRelationships JSONArray) error {
	result, err := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("status = ?", StatusCompleted).
		Set("schema_id = ?", schemaID).
		Set("discovered_types = ?", discoveredTypes).
		Set("discovered_relationships = ?", discoveredRelationships).
		Set("completed_at = now()").
		Set("updated_at = now()").
		Where("id = ?", jobID).
		Where("status IN (?)", bun.In(nonTerminalStatuses)).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to mark job completed", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return ErrJobNoLongerActive
	}
	return nil
}

// CancelJob cancels a job if it's in a cancellable state. The cancelled job's
// run is fenced (see ErrJobNoLongerActive), so it stops instead of finishing.
func (r *Repository) CancelJob(ctx context.Context, jobID uuid.UUID) error {
	result, err := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("status = ?", StatusCancelled).
		Set("completed_at = now()").
		Set("updated_at = now()").
		Where("id = ?", jobID).
		Where("status IN (?)", bun.In(cancellableStatuses)).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to cancel job", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}

	rows, _ := result.RowsAffected()
	if rows == 0 {
		// Not cancellable: the job is already terminal (completed, failed or
		// cancelled), is creating its pack, or does not exist. 409 per the
		// cancellation contract (issue #1003) — cancelling a job that can no
		// longer be cancelled is a state conflict, not a malformed request.
		return apperror.ErrConflict.WithMessage("job cannot be cancelled (it already finished, was cancelled, or is creating its pack)")
	}
	return nil
}

// CancelStalledJob cancels a job that has stopped reporting progress because
// the process running it went away (restart, deploy, crash). It covers every
// non-terminal status — including creating_pack, which a user-initiated cancel
// treats as too late — and records why, so the run is diagnosable and no longer
// holds the project's one-run slot.
func (r *Repository) CancelStalledJob(ctx context.Context, jobID uuid.UUID) error {
	reason := "cancelled as stalled: no progress reported inside the stale window (the process running it stopped, e.g. a restart or deploy)"
	result, err := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("status = ?", StatusCancelled).
		Set("error_message = ?", reason).
		Set("completed_at = now()").
		Set("updated_at = now()").
		Where("id = ?", jobID).
		Where("status NOT IN (?)", bun.In([]string{StatusCompleted, StatusFailed, StatusCancelled})).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to cancel stalled job", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		// Someone else finished or cancelled it between the read and this
		// update: the slot is already free, so the caller can proceed.
		r.log.Info("stalled job was already terminal", slog.String("job_id", jobID.String()))
	}
	return nil
}

// GetProjectOrgID returns the organization_id for the given project.
func (r *Repository) GetProjectOrgID(ctx context.Context, projectID uuid.UUID) (uuid.UUID, error) {
	var orgID uuid.UUID
	err := r.db.NewSelect().
		Table("kb.projects").
		Column("organization_id").
		Where("id = ?", projectID).
		Scan(ctx, &orgID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return uuid.Nil, apperror.ErrNotFound.WithMessage("project not found")
		}
		return uuid.Nil, apperror.ErrInternal.WithInternal(err)
	}
	return orgID, nil
}

// GetProjectInfo retrieves the KB purpose for a project
func (r *Repository) GetProjectInfo(ctx context.Context, projectID uuid.UUID) (string, error) {
	var projectInfo string
	err := r.db.NewSelect().
		Table("kb.projects").
		Column("project_info").
		Where("id = ?", projectID).
		Scan(ctx, &projectInfo)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", apperror.ErrNotFound.WithMessage("project not found")
		}
		r.log.Error("failed to get project info", logger.Error(err))
		return "", apperror.ErrInternal.WithInternal(err)
	}
	if projectInfo == "" {
		projectInfo = "General purpose knowledge base for project documentation and knowledge management."
	}
	return projectInfo, nil
}

// ActiveJobForProject returns the project's non-terminal discovery job, if any.
// Allowing one run per project at a time keeps a second start from doubling the
// model spend and from finalising two packs over the same documents.
func (r *Repository) ActiveJobForProject(ctx context.Context, projectID uuid.UUID) (*DiscoveryJob, error) {
	job := &DiscoveryJob{}
	err := r.db.NewSelect().
		Model(job).
		Where("project_id = ?", projectID).
		Where("status NOT IN (?)", bun.In([]string{StatusCompleted, StatusFailed, StatusCancelled})).
		Order("created_at DESC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		r.log.Error("failed to find active discovery job", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return job, nil
}

// ProjectDocumentIDs returns the ids of a project's analysable documents,
// newest first, capped at limit. It mirrors the document listing's canonical
// filters: HEAD rows only (superseded versions are history) and no documents
// deleted at the source. Documents with no content are skipped — there is
// nothing for the model to read and they would only pad the prompt.
func (r *Repository) ProjectDocumentIDs(ctx context.Context, projectID uuid.UUID, limit int) ([]uuid.UUID, error) {
	ids := []uuid.UUID{}
	query := r.db.NewSelect().
		Table("kb.documents").
		Column("id").
		Where("project_id = ?", projectID).
		Where("supersedes_id IS NULL").
		Where("source_status IS DISTINCT FROM ?", "deleted_from_source").
		Where("COALESCE(content, '') <> ''").
		Order("created_at DESC")
	if limit > 0 {
		query = query.Limit(limit)
	}
	if err := query.Scan(ctx, &ids); err != nil {
		r.log.Error("failed to list project documents", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return ids, nil
}

// CountProjectDocuments counts the documents ProjectDocumentIDs would return
// without a limit, so a caller can tell the user a run covered a subset.
func (r *Repository) CountProjectDocuments(ctx context.Context, projectID uuid.UUID) (int, error) {
	count, err := r.db.NewSelect().
		Table("kb.documents").
		Where("project_id = ?", projectID).
		Where("supersedes_id IS NULL").
		Where("source_status IS DISTINCT FROM ?", "deleted_from_source").
		Where("COALESCE(content, '') <> ''").
		Count(ctx)
	if err != nil {
		r.log.Error("failed to count project documents", logger.Error(err))
		return 0, apperror.ErrInternal.WithInternal(err)
	}
	return count, nil
}

// AutoDiscoveryEnabled reports the project's auto-discovery setting. It is read
// through the discovery repository because the sync worker only has this
// domain wired, and a project lookup here avoids a cross-domain dependency for
// one boolean.
func (r *Repository) AutoDiscoveryEnabled(ctx context.Context, projectID uuid.UUID) (bool, error) {
	var enabled bool
	err := r.db.NewSelect().
		Table("kb.projects").
		Column("auto_discovery_enabled").
		Where("id = ?", projectID).
		Scan(ctx, &enabled)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, apperror.ErrNotFound.WithMessage("project not found")
		}
		r.log.Error("failed to read auto_discovery_enabled", logger.Error(err))
		return false, apperror.ErrInternal.WithInternal(err)
	}
	return enabled, nil
}

// CreateTypeCandidate creates a new type candidate
func (r *Repository) CreateTypeCandidate(ctx context.Context, candidate *DiscoveryTypeCandidate) error {
	_, err := r.db.NewInsert().Model(candidate).Exec(ctx)
	if err != nil {
		r.log.Error("failed to create type candidate", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// GetCandidatesByJob retrieves all candidates for a job
func (r *Repository) GetCandidatesByJob(ctx context.Context, jobID uuid.UUID, status string) ([]*DiscoveryTypeCandidate, error) {
	var candidates []*DiscoveryTypeCandidate
	q := r.db.NewSelect().
		Model(&candidates).
		Where("job_id = ?", jobID).
		Order("confidence DESC")

	if status != "" {
		q = q.Where("status = ?", status)
	}

	err := q.Scan(ctx)
	if err != nil {
		r.log.Error("failed to get type candidates", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return candidates, nil
}

// UpdateCandidateStatus updates the status of a type candidate
func (r *Repository) UpdateCandidateStatus(ctx context.Context, candidateID uuid.UUID, status string) error {
	_, err := r.db.NewUpdate().
		Model((*DiscoveryTypeCandidate)(nil)).
		Set("status = ?", status).
		Set("updated_at = now()").
		Where("id = ?", candidateID).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to update candidate status", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// SaveDiscoveredTypes saves the discovered types to the job
func (r *Repository) SaveDiscoveredTypes(ctx context.Context, jobID uuid.UUID, types JSONArray) error {
	_, err := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("discovered_types = ?", types).
		Set("updated_at = now()").
		Where("id = ?", jobID).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to save discovered types", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// SaveDiscoveredRelationships saves the discovered relationships to the job
func (r *Repository) SaveDiscoveredRelationships(ctx context.Context, jobID uuid.UUID, relationships JSONArray) error {
	_, err := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("discovered_relationships = ?", relationships).
		Set("updated_at = now()").
		Where("id = ?", jobID).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to save discovered relationships", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// GetDocumentContents retrieves document contents for the given IDs
func (r *Repository) GetDocumentContents(ctx context.Context, documentIDs []uuid.UUID) ([]DocumentContent, error) {
	var docs []DocumentContent
	err := r.db.NewSelect().
		Table("kb.documents").
		Column("id", "content", "filename").
		Where("id IN (?)", bun.In(documentIDs)).
		Scan(ctx, &docs)
	if err != nil {
		r.log.Error("failed to get document contents", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return docs, nil
}

// DocumentContent represents document data needed for discovery
type DocumentContent struct {
	ID       uuid.UUID `bun:"id"`
	Content  string    `bun:"content"`
	Filename string    `bun:"filename"`
}

// CreateMemorySchema creates a new memory schema from discovery results
func (r *Repository) CreateMemorySchema(ctx context.Context, params CreateMemorySchemaParams) (uuid.UUID, error) {
	type row struct {
		bun.BaseModel `bun:"table:kb.graph_schemas"`

		Name                    string     `bun:"name"`
		Version                 string     `bun:"version"`
		Description             string     `bun:"description"`
		Author                  string     `bun:"author"`
		ObjectTypeSchemas       JSONMap    `bun:"object_type_schemas,type:jsonb"`
		RelationshipTypeSchemas JSONMap    `bun:"relationship_type_schemas,type:jsonb"`
		UIConfigs               JSONMap    `bun:"ui_configs,type:jsonb"`
		Source                  string     `bun:"source"`
		DiscoveryJobID          *uuid.UUID `bun:"discovery_job_id,type:uuid"`
		PendingReview           bool       `bun:"pending_review"`
		ProjectID               *uuid.UUID `bun:"project_id,type:uuid"`
	}

	r2 := &row{
		Name:                    params.Name,
		Version:                 params.Version,
		Description:             params.Description,
		Author:                  params.Author,
		ObjectTypeSchemas:       params.ObjectTypeSchemas,
		RelationshipTypeSchemas: params.RelationshipTypeSchemas,
		UIConfigs:               params.UIConfigs,
		Source:                  params.Source,
		DiscoveryJobID:          params.DiscoveryJobID,
		PendingReview:           params.PendingReview,
		ProjectID:               params.ProjectID,
	}

	var packID uuid.UUID
	err := r.db.NewInsert().
		Model(r2).
		Returning("id").
		Scan(ctx, &packID)
	if err != nil {
		r.log.Error("failed to create memory schema", logger.Error(err))
		return uuid.Nil, apperror.ErrInternal.WithInternal(err)
	}
	return packID, nil
}

// CreateMemorySchemaParams contains parameters for creating a memory schema
type CreateMemorySchemaParams struct {
	Name                    string
	Version                 string
	Description             string
	Author                  string
	ObjectTypeSchemas       JSONMap
	RelationshipTypeSchemas JSONMap
	UIConfigs               JSONMap
	Source                  string
	DiscoveryJobID          *uuid.UUID
	PendingReview           bool
	ProjectID               *uuid.UUID
}

// DiscoveredSchemaSnapshot is the current pending discovery pack for a
// project: the row discovery is allowed to update in place.
type DiscoveredSchemaSnapshot struct {
	ID                      uuid.UUID `bun:"id"`
	Name                    string    `bun:"name"`
	ObjectTypeSchemas       JSONMap   `bun:"object_type_schemas,type:jsonb"`
	RelationshipTypeSchemas JSONMap   `bun:"relationship_type_schemas,type:jsonb"`
	UIConfigs               JSONMap   `bun:"ui_configs,type:jsonb"`
}

// RegisteredTypeNames returns the project's reviewed/registered object type
// names. Discovery uses these as the canonical spelling for near-duplicates.
func (r *Repository) RegisteredTypeNames(ctx context.Context, projectID uuid.UUID) ([]string, error) {
	var names []string
	err := r.db.NewSelect().
		Table("kb.project_object_schema_registry").
		Column("type_name").
		Where("project_id = ?", projectID).
		// A retired row keeps its definition history under a `~superseded`
		// spelling; offering it would tell the model that spelling is a type to
		// reuse, and the semantic reconcile would fold a new type into it.
		Where("superseded_at IS NULL").
		Order("type_name ASC").
		Scan(ctx, &names)
	if err != nil {
		r.log.Error("failed to list registered type names", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return names, nil
}

// CurrentDiscoveredSchema returns the newest pending discovered pack for a
// project, or (nil, nil) when the project has none yet. Older appended rows are
// excluded by superseded_by; migration 00277 backfilled that column for the
// duplicate rows created before discovery reconciled in place.
func (r *Repository) CurrentDiscoveredSchema(ctx context.Context, projectID uuid.UUID) (*DiscoveredSchemaSnapshot, error) {
	snapshot := &DiscoveredSchemaSnapshot{}
	err := r.db.NewSelect().
		Table("kb.graph_schemas").
		Column("id", "name", "object_type_schemas", "relationship_type_schemas", "ui_configs").
		Where("project_id = ?", projectID).
		Where("source = 'discovered'").
		Where("pending_review = true").
		Where("superseded_by IS NULL").
		Order("created_at DESC").
		Order("id DESC").
		Limit(1).
		Scan(ctx, snapshot)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		r.log.Error("failed to get current discovered schema", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return snapshot, nil
}

// UpsertDiscoveredMemorySchema updates the project's current pending discovered
// pack in place, or inserts the first one. It returns created=true only when a
// new graph_schemas row was inserted.
func (r *Repository) UpsertDiscoveredMemorySchema(ctx context.Context, params CreateMemorySchemaParams) (uuid.UUID, bool, error) {
	if params.ProjectID == nil {
		return uuid.Nil, false, apperror.ErrBadRequest.WithMessage("project id is required for a discovered schema")
	}
	existing, err := r.CurrentDiscoveredSchema(ctx, *params.ProjectID)
	if err != nil {
		return uuid.Nil, false, err
	}
	if existing == nil {
		id, err := r.CreateMemorySchema(ctx, params)
		if err != nil {
			return uuid.Nil, false, err
		}
		return id, true, nil
	}

	_, err = r.db.NewUpdate().
		Table("kb.graph_schemas").
		Set("description = ?", params.Description).
		Set("author = ?", params.Author).
		Set("object_type_schemas = ?", params.ObjectTypeSchemas).
		Set("relationship_type_schemas = ?", params.RelationshipTypeSchemas).
		Set("ui_configs = ?", params.UIConfigs).
		Set("discovery_job_id = ?", params.DiscoveryJobID).
		Set("updated_at = now()").
		Where("id = ?", existing.ID).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to update current discovered schema", logger.Error(err))
		return uuid.Nil, false, apperror.ErrInternal.WithInternal(err)
	}
	return existing.ID, false, nil
}

// GetMemorySchema retrieves a memory schema by ID
func (r *Repository) GetMemorySchema(ctx context.Context, packID uuid.UUID) (*MemorySchema, error) {
	return r.getMemorySchema(ctx, r.db, packID)
}

// getMemorySchema reads a pack through db, so the apply can read the pack it is
// installing inside its own transaction.
func (r *Repository) getMemorySchema(ctx context.Context, db bun.IDB, packID uuid.UUID) (*MemorySchema, error) {
	pack := &MemorySchema{}
	err := db.NewSelect().
		Table("kb.graph_schemas").
		Column("id", "object_type_schemas", "relationship_type_schemas", "ui_configs").
		Where("id = ?", packID).
		Scan(ctx, pack)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, apperror.ErrNotFound.WithMessage("memory schema not found")
		}
		r.log.Error("failed to get memory schema", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return pack, nil
}

// MemorySchema represents a memory schema (subset of fields)
type MemorySchema struct {
	ID                      uuid.UUID `bun:"id"`
	ObjectTypeSchemas       JSONMap   `bun:"object_type_schemas,type:jsonb"`
	RelationshipTypeSchemas JSONMap   `bun:"relationship_type_schemas,type:jsonb"`
	UIConfigs               JSONMap   `bun:"ui_configs,type:jsonb"`
}

// InstalledDiscoveredSchema returns the project's currently installed
// discovered pack (pending_review=false), or nil when the project has none yet.
func (r *Repository) InstalledDiscoveredSchema(ctx context.Context, projectID uuid.UUID) (*MemorySchema, error) {
	pack := &MemorySchema{}
	err := r.db.NewSelect().
		Table("kb.graph_schemas").
		Column("id", "object_type_schemas", "relationship_type_schemas", "ui_configs").
		Where("project_id = ?", projectID).
		Where("source = 'discovered'").
		Where("pending_review = false").
		Where("superseded_by IS NULL").
		Order("created_at DESC").
		Order("id DESC").
		Limit(1).
		Scan(ctx, pack)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		r.log.Error("failed to get installed discovered schema", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return pack, nil
}

// UpdateMemorySchema updates an existing memory schema
func (r *Repository) UpdateMemorySchema(ctx context.Context, packID uuid.UUID, objectSchemas, relSchemas, uiConfigs JSONMap) error {
	_, err := r.db.NewUpdate().
		Table("kb.graph_schemas").
		Set("object_type_schemas = ?", objectSchemas).
		Set("relationship_type_schemas = ?", relSchemas).
		Set("ui_configs = ?", uiConfigs).
		Set("updated_at = now()").
		Where("id = ?", packID).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to update memory schema", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// SetJobMemorySchema completes a job from the manual finalize path. It is the
// second writer of `status = completed`, so it is fenced too: a job a cancel or
// a failure already ended cannot be flipped back to completed with its pack
// presented as the run's result. It accepts `completed` as a source status
// because that is what re-finalizing (and the MCP stub) do.
func (r *Repository) SetJobMemorySchema(ctx context.Context, jobID, schemaID uuid.UUID) error {
	result, err := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("schema_id = ?", schemaID).
		Set("status = ?", StatusCompleted).
		Set("completed_at = now()").
		Set("updated_at = now()").
		Where("id = ?", jobID).
		Where("status IN (?)", bun.In(finalisableStatuses)).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to set job memory schema", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	if rows, _ := result.RowsAffected(); rows == 0 {
		return ErrJobNoLongerActive
	}
	return nil
}

// InstallSchemaToProject inserts a row into kb.project_schemas to make the schema active in the project.
func (r *Repository) InstallSchemaToProject(ctx context.Context, projectID, schemaID uuid.UUID) error {
	return r.installSchemaToProject(ctx, r.db, projectID, schemaID)
}

func (r *Repository) installSchemaToProject(ctx context.Context, db bun.IDB, projectID, schemaID uuid.UUID) error {
	type row struct {
		bun.BaseModel `bun:"table:kb.project_schemas"`
		ProjectID     uuid.UUID `bun:"project_id,type:uuid"`
		SchemaID      uuid.UUID `bun:"schema_id,type:uuid"`
		Active        bool      `bun:"active"`
	}
	rec := &row{
		ProjectID: projectID,
		SchemaID:  schemaID,
		Active:    true,
	}
	_, err := db.NewInsert().
		Model(rec).
		On("CONFLICT (project_id, schema_id) DO UPDATE SET active = EXCLUDED.active").
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to install schema to project", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// markDiscoveredSchemaReviewed flips a pending discovered pack to reviewed
// (installed) so a later discovery run reconciles into a fresh pending pack
// instead of mutating the one that is now active.
func (r *Repository) markDiscoveredSchemaReviewed(ctx context.Context, db bun.IDB, packID uuid.UUID) error {
	_, err := db.NewUpdate().
		Table("kb.graph_schemas").
		Set("pending_review = ?", false).
		Set("updated_at = now()").
		Where("id = ?", packID).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to mark discovered schema reviewed", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// deactivateOtherDiscoveredAssignments deactivates any other installed
// discovered-pack assignment for a project, keeping exactly one active auto
// pack. Manual packs are never touched.
func (r *Repository) deactivateOtherDiscoveredAssignments(ctx context.Context, db bun.IDB, projectID, keepSchemaID uuid.UUID) error {
	_, err := db.NewUpdate().
		Table("kb.project_schemas").
		Set("active = ?", false).
		Where("project_id = ?", projectID).
		Where("schema_id != ?", keepSchemaID).
		Where("schema_id IN (SELECT id FROM kb.graph_schemas WHERE source = 'discovered')").
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to deactivate other discovered assignments", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// ApplyRefusedError reports that the pending pack's object-type tree could not
// be proved, so the apply wrote nothing. It is a structural refusal, not a
// transient failure: the caller records the reason as the job's decision (the
// existing decline shape) so it is visible and is not retried forever, and it
// never bumps the schema generation.
type ApplyRefusedError struct {
	Reason string
}

func (e *ApplyRefusedError) Error() string { return e.Reason }

// ApplyDiscoveredSchema fences on the job's auto_applied flag, then proves the
// pending pack's object-type tree, materialises its types, reviews the pack,
// deactivates prior discovered assignments and installs it — all in one
// transaction, serialized per project with an advisory lock.
//
// Ordering inside the transaction: fence → read the filtered pack → validate and
// project (design D7/D5) → write rows → install. A refusal returns
// *ApplyRefusedError after rolling the transaction back, so the fence, the
// registry rows, the pack review and the assignment are all absent and the
// operator can see why; nothing else in the apply can observe a half-applied
// pack.
//
// It returns whether this call performed the install (the caller only bumps the
// schema generation when it did), so a replay or a concurrent run cannot
// re-apply an older pack or double-bump.
func (r *Repository) ApplyDiscoveredSchema(ctx context.Context, projectID, packID, jobID uuid.UUID, report JSONMap) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		r.log.Error("auto-apply: begin transaction", logger.Error(err))
		return false, apperror.ErrInternal.WithInternal(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.NewRaw("SELECT pg_advisory_xact_lock(hashtext(?))", "discovery-apply:"+projectID.String()).Exec(ctx); err != nil {
		r.log.Error("auto-apply: acquire advisory lock", logger.Error(err))
		return false, apperror.ErrInternal.WithInternal(err)
	}

	res, err := tx.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("auto_applied = ?", true).
		Set("applied_report = ?", report).
		Where("id = ?", jobID).
		Where("auto_applied = ?", false).
		Exec(ctx)
	if err != nil {
		r.log.Error("auto-apply: fence discovery job", logger.Error(err))
		return false, apperror.ErrInternal.WithInternal(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}

	// The pack read is inside the transaction and after filterDiscoveredPack's
	// rewrite, so the tree is proved over the definitions this apply installs —
	// the filtered, carried-over pack — not over the raw reconciled one.
	pack, err := r.getMemorySchema(ctx, tx, packID)
	if err != nil {
		return false, err
	}
	declarations, err := packDefinitions(pack.ObjectTypeSchemas)
	if err != nil {
		return false, err
	}

	// Validate and project under the same per-project tree lock every registry
	// write takes (schemas.LockTypeTree), so this validation cannot race a
	// concurrent create into committing a cycle. The discovery-apply lock above
	// is taken first and the tree lock second, and no other path takes them in
	// the opposite order, so the pair cannot deadlock.
	plan, err := schemas.PreparePackTypeTree(ctx, tx, projectID.String(), declarations)
	if err != nil {
		refusal, refused := errors.AsType[*schemas.TypeTreeRefusal](err)
		if !refused {
			// A read or lock failure is transient: leave the fence uncommitted and
			// report it as an error, so the apply is neither recorded as refused
			// nor retried as if the tree were the problem.
			return false, err
		}
		// Nothing has been written: the plan validates before it projects, and
		// the row writers below have not run. Roll the fence back with the rest
		// so a refused apply is not recorded as an attempt that installed.
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			r.log.Warn("auto-apply: roll back a refused apply", logger.Error(rbErr))
		}
		return false, &ApplyRefusedError{Reason: refusal.Error()}
	}

	registered, err := r.materialiseDiscoveredTypes(ctx, tx, projectID, packID, pack.UIConfigs, plan)
	if err != nil {
		return false, err
	}
	if len(registered) > 0 || len(plan.Projected) > 0 {
		report["registered_types"] = registered
		report["projected_types"] = plan.Projected
		if _, err := tx.NewUpdate().
			Model((*DiscoveryJob)(nil)).
			Set("applied_report = ?", report).
			Where("id = ?", jobID).
			Exec(ctx); err != nil {
			r.log.Error("auto-apply: record materialised types", logger.Error(err))
			return false, apperror.NewDatabase("record the materialised types", err)
		}
	}

	if err := r.markDiscoveredSchemaReviewed(ctx, tx, packID); err != nil {
		return false, err
	}
	if err := r.deactivateOtherDiscoveredAssignments(ctx, tx, projectID, packID); err != nil {
		return false, err
	}
	if err := r.installSchemaToProject(ctx, tx, projectID, packID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		r.log.Error("auto-apply: commit transaction", logger.Error(err))
		return false, apperror.ErrInternal.WithInternal(err)
	}
	return true, nil
}

// packDefinitions renders a pack's stored object-type map as the definitions the
// tree gate takes. The map round-trips through JSONB unchanged, so a key the
// writer put in a definition — including a declared parent — reaches the gate.
func packDefinitions(objectTypeSchemas JSONMap) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(objectTypeSchemas))
	for name, raw := range objectTypeSchemas {
		encoded, err := json.Marshal(raw)
		if err != nil {
			return nil, apperror.NewInternal("encode a discovered type definition", err)
		}
		out[name] = encoded
	}
	return out, nil
}

// materialiseDiscoveredTypes writes one registry row for every accepted type the
// project does not hold yet, carrying the parent the tree gate normalised. The
// catalogue ancestors a declared parent needed were already written by the plan.
//
// A name the project already holds is left alone: apply is additive-only, so it
// never retypes, re-parents or removes a registered type. It returns the names it
// registered, so the apply can report what it materialised.
func (r *Repository) materialiseDiscoveredTypes(ctx context.Context, db bun.IDB, projectID, packID uuid.UUID, uiConfigs JSONMap, plan *schemas.PackTypePlan) ([]string, error) {
	registered := make([]string, 0, len(plan.Types))
	for _, t := range plan.Types {
		if t.Installed {
			continue
		}
		uiConfig := "{}"
		if cfg, ok := uiConfigs[t.Name]; ok {
			if encoded, err := json.Marshal(cfg); err == nil {
				uiConfig = string(encoded)
			}
		}
		if _, err := db.NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_id, json_schema, ui_config, extraction_config, enabled, parent_type, projected)
			VALUES (?, ?, 'template', ?, ?, ?, '{}', true, ?, false)
		`, projectID, t.Name, packID, string(t.Definition), uiConfig, nullableParent(t.Parent)).Exec(ctx); err != nil {
			r.log.Error("auto-apply: register discovered type",
				slog.String("type", t.Name), logger.Error(err))
			return nil, apperror.NewDatabase("register a discovered type", err)
		}
		registered = append(registered, t.Name)
	}
	return registered, nil
}

// nullableParent stores an empty parent as SQL NULL: only the reserved root has
// no parent, and an empty string is a value the reconciliation would have to
// clear.
func nullableParent(parent string) any {
	if strings.TrimSpace(parent) == "" {
		return nil
	}
	return parent
}

// MarkAutoApplied records the auto-apply decision on a discovery job, fenced on
// auto_applied=false so a replay cannot double-record. It returns whether this
// call performed the write (the caller only bumps the schema generation when it
// did).
func (r *Repository) MarkAutoApplied(ctx context.Context, jobID uuid.UUID, report JSONMap) (bool, error) {
	res, err := r.db.NewUpdate().
		Model((*DiscoveryJob)(nil)).
		Set("auto_applied = ?", true).
		Set("applied_report = ?", report).
		Where("id = ?", jobID).
		Where("auto_applied = ?", false).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to mark discovery job auto-applied", logger.Error(err))
		return false, apperror.ErrInternal.WithInternal(err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// MarkDiscoveredSchemaReviewed flips a pending discovered pack to reviewed
// (installed) so a later discovery run reconciles into a fresh pending pack
// instead of mutating the one that is now active.
func (r *Repository) MarkDiscoveredSchemaReviewed(ctx context.Context, packID uuid.UUID) error {
	return r.markDiscoveredSchemaReviewed(ctx, r.db, packID)
}

func (r *Repository) UpdateSchemaExtractionPrompts(ctx context.Context, schemaID uuid.UUID, prompts json.RawMessage) error {
	_, err := r.db.NewUpdate().
		Table("kb.graph_schemas").
		Set("extraction_prompts = ?", prompts).
		Set("updated_at = now()").
		Where("id = ?", schemaID).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to update schema extraction prompts", logger.Error(err))
		return apperror.ErrInternal.WithInternal(err)
	}
	return nil
}

// GetSchemaExtractionPrompts reads the stored extraction prompts for a schema
// (the raw JSON, or nil when none are stored yet). The discovery run compares
// the embedded `__fingerprint` against the freshly computed one so an unchanged
// schema skips regenerating the same hints.
func (r *Repository) GetSchemaExtractionPrompts(ctx context.Context, schemaID uuid.UUID) (json.RawMessage, error) {
	var row struct {
		ExtractionPrompts json.RawMessage `bun:"extraction_prompts,type:jsonb"`
	}
	err := r.db.NewSelect().
		Table("kb.graph_schemas").
		Column("extraction_prompts").
		Where("id = ?", schemaID).
		Scan(ctx, &row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		r.log.Error("failed to read schema extraction prompts", logger.Error(err))
		return nil, apperror.ErrInternal.WithInternal(err)
	}
	return row.ExtractionPrompts, nil
}

// GetDocumentContent fetches raw document text by ID without project-scope check.
// Used by schema enrichment to load document text when no project context is available.
func (r *Repository) GetDocumentContent(ctx context.Context, documentID string) string {
	var content string
	_ = r.db.NewRaw(
		`SELECT COALESCE(content, '') FROM kb.documents WHERE id = ? LIMIT 1`,
		documentID,
	).Scan(ctx, &content)
	return content
}
