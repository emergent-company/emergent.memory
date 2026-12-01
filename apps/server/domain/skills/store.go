package skills

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/embeddings"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/emergent-company/emergent.memory/pkg/pgutils"
)

// Embedder generates description embeddings for skills.
// *embeddings.Service implements this interface.
type Embedder interface {
	EmbedQuery(ctx context.Context, query string) ([]float32, error)
}

// RepositoryOption configures a Repository.
type RepositoryOption func(*Repository)

// WithEmbedder sets the embedding service used to generate description
// embeddings on every write path (Create/Update).
func WithEmbedder(e Embedder) RepositoryOption {
	return func(r *Repository) { r.embedder = e }
}

// WithMaxContentSize overrides the maximum allowed skill content size in bytes.
// Values <= 0 fall back to DefaultMaxContentSize.
func WithMaxContentSize(n int) RepositoryOption {
	return func(r *Repository) { r.maxContentSize = n }
}

// WithMaxFileBytes overrides the maximum allowed size of one file in a skill
// bundle. Values <= 0 fall back to DefaultMaxFileBytes.
func WithMaxFileBytes(n int) RepositoryOption {
	return func(r *Repository) { r.maxFileBytes = n }
}

// WithMaxBundleBytes overrides the maximum total size of a skill's file bundle.
// Values <= 0 fall back to DefaultMaxBundleBytes.
func WithMaxBundleBytes(n int) RepositoryOption {
	return func(r *Repository) { r.maxBundleBytes = n }
}

// WithMaxBundleFiles overrides the maximum number of files in a skill bundle.
// Values <= 0 fall back to DefaultMaxBundleFiles.
func WithMaxBundleFiles(n int) RepositoryOption {
	return func(r *Repository) { r.maxBundleFiles = n }
}

// WithNotifier installs the lifecycle announcer. Absent means this process has
// no notifications domain (the CLI, the dev MCP, unit tests), so writes are
// silent by design.
func WithNotifier(n SkillEventNotifier) RepositoryOption {
	return func(r *Repository) { r.notifier = n }
}

// Repository handles database operations for kb.skills.
type Repository struct {
	db             bun.IDB
	log            *slog.Logger
	embedder       Embedder // nil when embeddings are disabled/unavailable
	maxContentSize int
	maxFileBytes   int
	maxBundleBytes int
	maxBundleFiles int
	notifier       SkillEventNotifier // nil when the notifications domain is not loaded
}

// NewRepository creates a new skills repository.
func NewRepository(db bun.IDB, log *slog.Logger, opts ...RepositoryOption) *Repository {
	r := &Repository{
		db:             db,
		log:            log.With(logger.Scope("skills.repo")),
		maxContentSize: DefaultMaxContentSize,
		maxFileBytes:   DefaultMaxFileBytes,
		maxBundleBytes: DefaultMaxBundleBytes,
		maxBundleFiles: DefaultMaxBundleFiles,
	}
	for _, o := range opts {
		o(r)
	}
	return r
}

// MaxContentSize returns the configured content size cap (normalized to the
// default when unset).
func (r *Repository) MaxContentSize() int {
	return normalizeMaxContentSize(r.maxContentSize)
}

// MaxFileBytes returns the configured per-file size cap.
func (r *Repository) MaxFileBytes() int {
	return normalizeMaxFileBytes(r.maxFileBytes)
}

// MaxBundleBytes returns the configured bundle size cap.
func (r *Repository) MaxBundleBytes() int {
	return normalizeMaxBundleBytes(r.maxBundleBytes)
}

// MaxBundleFiles returns the configured bundle file-count cap.
func (r *Repository) MaxBundleFiles() int {
	return normalizeMaxBundleFiles(r.maxBundleFiles)
}

// computeContentHash returns the lowercase hex SHA-256 of the given content.
func computeContentHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// ensureMetadata guarantees a non-nil metadata object so jsonb writes never
// produce NULL into the NOT NULL metadata column.
func ensureMetadata(s *Skill) *SkillMetadata {
	if s.Metadata == nil {
		s.Metadata = &SkillMetadata{}
	}
	return s.Metadata
}

// embedDescription generates an embedding for the given text via the configured
// embedder. On failure (or when no embedder is configured) it logs a warning
// and returns nil — embedding generation is non-fatal for the skill write.
func (r *Repository) embedDescription(ctx context.Context, text string) []float32 {
	if text == "" || r.embedder == nil {
		return nil
	}
	vec, err := r.embedder.EmbedQuery(ctx, text)
	if err != nil {
		// A missing/unusable embedding configuration is logged once per project
		// by the embedding service; only real provider failures are worth a
		// per-write warning.
		if !embeddings.IsNotConfigured(err) {
			r.log.Warn("skills: failed to generate description embedding (skill will have no embedding)",
				logger.Error(err),
			)
		}
		return nil
	}
	return vec
}

// FindAll returns skills for listing. Exactly one of projectID or orgID should be set:
//   - projectID non-nil: returns only project-scoped skills for that project.
//   - orgID non-nil: returns only org-scoped skills for that org.
//   - both nil: returns only global skills (project_id IS NULL AND org_id IS NULL).
func (r *Repository) FindAll(ctx context.Context, projectID *string, orgID *string) ([]*Skill, error) {
	var skills []*Skill
	q := r.db.NewSelect().Model(&skills)
	switch {
	case projectID != nil:
		q = q.Where("s.project_id = ?", *projectID)
	case orgID != nil:
		q = q.Where("s.org_id = ? AND s.project_id IS NULL", *orgID)
	default:
		q = q.Where("s.project_id IS NULL AND s.org_id IS NULL")
	}
	q = q.OrderExpr("s.name ASC")
	if err := q.Scan(ctx); err != nil {
		return nil, apperror.NewInternal("failed to list skills", err)
	}
	return skills, nil
}

// FindForAgent returns the merged set of global + org-scoped + project-scoped skills for a
// given project. Resolution order (project wins over org wins over global):
//  1. Fetch all rows where project_id = projectID OR (org_id = orgID AND project_id IS NULL) OR
//     (project_id IS NULL AND org_id IS NULL)
//  2. De-duplicate by name: first occurrence wins when ordered project → org → global.
//
// Archived skills are excluded: agents never load or retrieve them. Use
// FindForProjectListing for a management view that can include them.
//
// If orgID is empty, org-scoped skills are not included.
func (r *Repository) FindForAgent(ctx context.Context, projectID string, orgID string) ([]*Skill, error) {
	return r.findMergedForProject(ctx, projectID, orgID, false)
}

// FindForProjectListing returns the same merged, de-duplicated set as
// FindForAgent, optionally including archived skills. It exists for the skills
// management UI: archived skills must stay visible and restorable there, while
// FindForAgent/FindRelevant keep excluding them from agent retrieval.
func (r *Repository) FindForProjectListing(ctx context.Context, projectID string, orgID string, includeArchived bool) ([]*Skill, error) {
	return r.findMergedForProject(ctx, projectID, orgID, includeArchived)
}

func (r *Repository) findMergedForProject(ctx context.Context, projectID string, orgID string, includeArchived bool) ([]*Skill, error) {
	var all []*Skill

	q := r.db.NewSelect().Model(&all)
	if !includeArchived {
		q = q.Where("COALESCE(s.metadata->>'lifecycle_state', '') <> ?", SkillLifecycleArchived)
	}
	if orgID != "" {
		q = q.Where(
			"s.project_id = ? OR (s.org_id = ? AND s.project_id IS NULL) OR (s.project_id IS NULL AND s.org_id IS NULL)",
			projectID, orgID,
		)
	} else {
		q = q.Where(
			"s.project_id = ? OR (s.project_id IS NULL AND s.org_id IS NULL)",
			projectID,
		)
	}

	// Sort so project rows appear first, then org rows, then global (NULL sorts last).
	// Use CASE to define priority: project=1, org=2, global=3.
	q = q.OrderExpr(`
		CASE
			WHEN s.project_id IS NOT NULL THEN 1
			WHEN s.org_id IS NOT NULL THEN 2
			ELSE 3
		END ASC, s.name ASC`)

	if err := q.Scan(ctx); err != nil {
		return nil, apperror.NewInternal("failed to list agent skills", err)
	}

	// De-duplicate: first occurrence of each name wins (project > org > global).
	seen := make(map[string]struct{}, len(all))
	result := make([]*Skill, 0, len(all))
	for _, s := range all {
		if _, ok := seen[s.Name]; ok {
			continue
		}
		seen[s.Name] = struct{}{}
		result = append(result, s)
	}
	return result, nil
}

// FindRelevant performs cosine similarity search against description embeddings.
// Returns the topK most relevant skills for the given project (global + org + project-scoped).
// The index on kb.skills.description_embedding is HNSW (idx_skills_embedding_hnsw,
// migration 00170): HNSW needs no probe tuning, so no ivfflat.probes setting is
// applied. Only considers skills with a non-NULL description_embedding.
func (r *Repository) FindRelevant(ctx context.Context, projectID string, orgID string, vec []float32, topK int) ([]*Skill, error) {
	vectorStr := pgutils.FormatVector(vec)

	var skills []*Skill
	q := r.db.NewSelect().
		Model(&skills).
		Where("s.description_embedding IS NOT NULL").
		Where("COALESCE(s.metadata->>'lifecycle_state', '') <> ?", SkillLifecycleArchived)

	if orgID != "" {
		q = q.Where(
			"s.project_id = ? OR (s.org_id = ? AND s.project_id IS NULL) OR (s.project_id IS NULL AND s.org_id IS NULL)",
			projectID, orgID,
		)
	} else {
		q = q.Where(
			"s.project_id = ? OR (s.project_id IS NULL AND s.org_id IS NULL)",
			projectID,
		)
	}

	q = q.OrderExpr("s.description_embedding <=> ?::vector ASC, s.id ASC", vectorStr).
		Limit(topK)

	if err := q.Scan(ctx); err != nil {
		return nil, apperror.NewInternal("failed to find relevant skills", err)
	}

	return skills, nil
}

// AgentDefinitionName resolves the display name of the agent definition with the
// given id, scoped to projectID. The foreground MCP skill tools stamp
// Metadata.Author from it so a lifecycle announcement names the producing agent
// instead of the bare skill. kb.agent_definitions sits outside this repository's
// own table (as kb.organization_memberships does), but the project filter lives
// here: routing the read through this method keeps raw SQL out of domain/mcp and
// makes a definition in another project resolve to "" rather than leak a name
// the caller's project cannot see.
func (r *Repository) AgentDefinitionName(ctx context.Context, projectID string, id uuid.UUID) (string, error) {
	if projectID == "" {
		return "", nil
	}
	var name string
	err := r.db.NewSelect().
		TableExpr("kb.agent_definitions").
		Column("name").
		Where("id = ?", id).
		Where("project_id = ?", projectID).
		Limit(1).
		Scan(ctx, &name)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", apperror.NewInternal("failed to resolve agent definition name", err)
	}
	return name, nil
}

// FindByID returns a single skill by its UUID.
func (r *Repository) FindByID(ctx context.Context, id uuid.UUID) (*Skill, error) {
	skill := new(Skill)
	err := r.db.NewSelect().
		Model(skill).
		Where("s.id = ?", id).
		Scan(ctx)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, apperror.NewNotFound("skill", id.String())
		}
		return nil, apperror.NewInternal("failed to get skill", err)
	}
	return skill, nil
}

// IsUserOrgMember reports whether the given user is a member of the given
// organization, consulting kb.organization_memberships. It is the authoritative
// membership source for skills org/project authorization (issue #849): the
// caller's org must be derived from real membership, never from a
// request-controlled path parameter. Mirrors domain/provider.Repository.
// IsUserOrgMember (issue #844).
func (r *Repository) IsUserOrgMember(ctx context.Context, orgID, userID string) (bool, error) {
	exists, err := r.db.NewSelect().
		TableExpr("kb.organization_memberships").
		Where("organization_id = ?", orgID).
		Where("user_id = ?", userID).
		Exists(ctx)

	if err != nil {
		r.log.Error("failed to check org membership",
			logger.Error(err),
			slog.String("orgID", orgID),
			slog.String("userID", userID))
		return false, apperror.ErrDatabase.WithInternal(err)
	}
	return exists, nil
}

// AuthorizeSkillAccess enforces tier-based read authority for a single skill
// addressed by id. It is the single source of truth shared by the REST
// GetSkill route and the MCP skill-get/skill-update/skill-delete tools, so the
// two entrypoints cannot drift. A global skill (project_id IS NULL AND org_id
// IS NULL) is platform catalogue accessible to any authenticated caller. An
// org-scoped skill requires membership of the skill's org; a project-scoped
// skill requires membership of the project's owning org (resolved server-side,
// never from a caller-supplied path/header). Returns nil on access, a 404
// apperror when the caller lacks authority over the addressed skill (so the
// response does not leak the skill's existence), and 401 when no authenticated
// user is present.
func (r *Repository) AuthorizeSkillAccess(ctx context.Context, skill *Skill) error {
	if skill.ProjectID == nil && skill.OrgID == nil {
		return nil // global catalogue: accessible to any authenticated caller
	}

	user, err := auth.RequireUser(ctx)
	if err != nil {
		return err
	}

	if skill.OrgID != nil {
		ok, err := r.IsUserOrgMember(ctx, *skill.OrgID, user.ID)
		if err != nil {
			return err
		}
		if !ok {
			return apperror.NewNotFound("skill", skill.ID.String())
		}
		return nil
	}

	orgID, err := r.GetOrgIDForProject(ctx, *skill.ProjectID)
	if err != nil {
		return err
	}
	ok, err := r.IsUserOrgMember(ctx, orgID, user.ID)
	if err != nil {
		return err
	}
	if !ok {
		return apperror.NewNotFound("skill", skill.ID.String())
	}
	return nil
}

// AuthorizeSkillWrite enforces tier-based authority for mutating a single skill
// addressed by id (the MCP skill-update/skill-delete tools). Org- and
// project-scoped skills reuse AuthorizeSkillAccess (membership of the skill's
// org / owning org). A global skill is refused: global writes require
// superadmin_full, which the project-scoped MCP surface does not hold — this
// mirrors the REST CreateGlobalSkill/UpdateGlobalSkill/DeleteGlobalSkill
// requireSuperadminFull gate.
func (r *Repository) AuthorizeSkillWrite(ctx context.Context, skill *Skill) error {
	if skill.ProjectID == nil && skill.OrgID == nil {
		return apperror.ErrForbidden
	}
	return r.AuthorizeSkillAccess(ctx, skill)
}

// GetOrgIDForProject looks up the organization ID for a given project.
func (r *Repository) GetOrgIDForProject(ctx context.Context, projectID string) (string, error) {
	var orgID string
	err := r.db.NewSelect().
		TableExpr("kb.projects").
		Column("organization_id").
		Where("id = ?", projectID).
		Scan(ctx, &orgID)

	if err != nil {
		if err == sql.ErrNoRows {
			return "", apperror.ErrNotFound.WithMessage("project not found")
		}
		r.log.Error("failed to get org ID for project",
			logger.Error(err),
			slog.String("projectID", projectID))
		return "", apperror.ErrDatabase.WithInternal(err)
	}
	return orgID, nil
}

// OrgExists reports whether orgID names an organisation. An import naming an
// organisation scope has to answer 404 for an id that is not one, rather than
// 403 for "not a member of nothing".
func (r *Repository) OrgExists(ctx context.Context, orgID string) (bool, error) {
	exists, err := r.db.NewSelect().
		TableExpr("kb.orgs").
		Where("id = ?", orgID).
		Exists(ctx)
	if err != nil {
		return false, apperror.NewInternal("failed to check organization existence", err)
	}
	return exists, nil
}

// Create inserts a new skill. Always uses Bun ORM for the INSERT (excluding the vector
// column to avoid pgx binding issues with vector(768)), then issues a separate raw UPDATE
// to set description_embedding when an embedding was generated.
//
// The content hash is always computed server-side from s.Content — any caller-provided
// content_hash is overwritten. The description embedding is generated here so every
// write path (REST, MCP, CLI, blueprint) shares the same behavior; embedding failure is
// non-fatal and leaves the embedding null.
func (r *Repository) Create(ctx context.Context, s *Skill) error {
	embedding := r.prepareCreate(ctx, s)
	if err := r.createTx(ctx, r.db, s, embedding); err != nil {
		return err
	}
	r.announce(ctx, SkillEventCreated, s)
	return nil
}

// CreateWithFiles inserts a skill and its whole file bundle in one transaction:
// a failure leaves neither the skill nor its files. This is the blueprint
// ingestion path, where a skill without its scripts would be a broken skill.
//
// A nil files slice is a plain create (no bundle described, so no
// metadata.files_hash); a non-nil slice, including an empty one, records the
// bundle and its hash.
func (r *Repository) CreateWithFiles(ctx context.Context, s *Skill, files []SkillFile) error {
	var hash string
	if files != nil {
		var err error
		if hash, err = r.prepareFiles(s.ID, files); err != nil {
			return err
		}
	}
	embedding := r.prepareCreate(ctx, s)
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := r.createTx(ctx, tx, s, embedding); err != nil {
			return err
		}
		if files == nil {
			return nil
		}
		return r.replaceFilesTx(ctx, tx, s.ID, files, hash)
	})
	if err != nil {
		return err
	}
	r.announce(ctx, SkillEventCreated, s)
	return nil
}

// prepareCreate applies the server-owned fields Create and CreateWithFiles
// share, and returns the description embedding (nil when unavailable).
func (r *Repository) prepareCreate(ctx context.Context, s *Skill) []float32 {
	ensureMetadata(s)
	s.Metadata.ContentHash = computeContentHash(s.Content)
	// files_hash is server-owned: CreateWithFiles records the real bundle hash,
	// so a value supplied on create is discarded rather than trusted.
	s.Metadata.FilesHash = ""
	return r.embedDescription(ctx, s.Description)
}

// Update applies partial updates to an existing skill. When content changes the
// content hash is recomputed server-side; all other provenance fields are
// preserved verbatim. When the description changes a fresh embedding is
// generated (non-fatal on failure — the old embedding is cleared as stale).
func (r *Repository) Update(ctx context.Context, id uuid.UUID, dto *UpdateSkillDTO) (*Skill, error) {
	existing, err := r.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	descriptionChanged := applyUpdateFields(existing, dto)

	var embedding []float32
	if descriptionChanged {
		embedding = r.embedDescription(ctx, existing.Description)
	}
	if err := r.updateTx(ctx, r.db, existing, descriptionChanged, embedding); err != nil {
		return nil, err
	}
	// One announcement per call, on the single exit: the three write shapes above
	// (embedding, no embedding, plain update) must not each announce.
	r.announce(ctx, SkillEventUpdated, existing)
	return existing, nil
}

// UpdateWithFiles applies an update and replaces the whole file bundle in one
// transaction. Used by blueprint ingestion, where the manifest's directory tree
// is authoritative: a file the tree no longer carries must disappear.
//
// A nil files slice means the caller did not describe a bundle, so the stored
// files are left untouched; an empty, non-nil slice is authoritative and
// clears them. Use ReplaceFiles to delete a bundle explicitly. The distinction
// exists because a JSON blueprint manifest without a `files` key must not
// silently wipe a skill's scripts, while a directory import must.
func (r *Repository) UpdateWithFiles(ctx context.Context, id uuid.UUID, dto *UpdateSkillDTO, files []SkillFile) (*Skill, error) {
	return r.updateWithFiles(ctx, id, "", dto, files)
}

// RenameWithFiles is UpdateWithFiles with a rename in the same transaction. The
// import path is the only caller: a source owns its skill's name, so a source that
// renamed a skill must move the row it already installed rather than insert a
// second row carrying the same origin_id. Sharing one transaction with the
// replacement is what stops a row being left named for content it does not hold.
func (r *Repository) RenameWithFiles(ctx context.Context, id uuid.UUID, name string, dto *UpdateSkillDTO, files []SkillFile) (*Skill, error) {
	if name == "" {
		return nil, apperror.NewBadRequest("a rename needs a name")
	}
	return r.updateWithFiles(ctx, id, name, dto, files)
}

// updateWithFiles is the shared body of UpdateWithFiles and RenameWithFiles; an
// empty name leaves the row's name alone.
func (r *Repository) updateWithFiles(ctx context.Context, id uuid.UUID, name string, dto *UpdateSkillDTO, files []SkillFile) (*Skill, error) {
	var hash string
	if files != nil {
		var err error
		if hash, err = r.prepareFiles(id, files); err != nil {
			return nil, err
		}
	}
	existing, err := r.FindByID(ctx, id)
	if err != nil {
		return nil, err
	}
	descriptionChanged := applyUpdateFields(existing, dto)
	if name != "" {
		existing.Name = name
	}

	var embedding []float32
	if descriptionChanged {
		embedding = r.embedDescription(ctx, existing.Description)
	}
	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if name != "" {
			if err := r.renameTx(ctx, tx, id, name); err != nil {
				return err
			}
		}
		if err := r.updateTx(ctx, tx, existing, descriptionChanged, embedding); err != nil {
			return err
		}
		if files == nil {
			return nil
		}
		return r.replaceFilesTx(ctx, tx, id, files, hash)
	})
	if err != nil {
		return nil, err
	}
	r.announce(ctx, SkillEventUpdated, existing)
	return existing, nil
}

// renameTx writes a new name inside a transaction. The per-tier name index is what
// refuses a collision that raced the caller's own check, and wrapDBError turns that
// into the same 409 a duplicate create answers.
func (r *Repository) renameTx(ctx context.Context, exec bun.IDB, id uuid.UUID, name string) error {
	if _, err := exec.ExecContext(ctx, `UPDATE kb.skills SET name = ? WHERE id = ?`, name, id); err != nil {
		return r.wrapDBError(fmt.Sprintf("failed to rename skill %s", id), err)
	}
	return nil
}

// applyUpdateFields mutates existing in place from dto and reports whether the
// description changed (and therefore needs a fresh embedding).
func applyUpdateFields(existing *Skill, dto *UpdateSkillDTO) bool {
	// files_hash is server-owned like content_hash: a metadata replacement must
	// not clear it (which would make the bundle look unhashed) or forge it.
	prevFilesHash := ""
	if existing.Metadata != nil {
		prevFilesHash = existing.Metadata.FilesHash
	}
	if dto.Description != nil {
		existing.Description = *dto.Description
	}
	if dto.Content != nil {
		existing.Content = *dto.Content
	}
	if dto.Metadata != nil {
		existing.Metadata = dto.Metadata
	}
	// content_hash is always server-computed and never trusted from callers
	// (it is the one metadata field the server owns and may overwrite).
	ensureMetadata(existing)
	existing.Metadata.ContentHash = computeContentHash(existing.Content)
	// files_hash is server-owned the same way and is written only by
	// replaceFilesTx. Restore it unconditionally: a caller-supplied value is
	// discarded whether or not the skill already had a bundle.
	existing.Metadata.FilesHash = prevFilesHash
	existing.UpdatedAt = time.Now()
	return dto.Description != nil
}

// createTx inserts an already-prepared skill on exec. Always Bun ORM for the
// INSERT (excluding the vector column to avoid pgx binding issues with
// vector(768)), then a separate raw UPDATE for description_embedding.
func (r *Repository) createTx(ctx context.Context, exec bun.IDB, s *Skill, embedding []float32) error {
	if _, err := exec.NewInsert().Model(s).ExcludeColumn("description_embedding").Exec(ctx); err != nil {
		return r.wrapDBError("failed to create skill", err)
	}
	if embedding != nil {
		if _, err := exec.ExecContext(ctx,
			`UPDATE kb.skills SET description_embedding = ?::vector WHERE id = ?`,
			pgutils.FormatVector(embedding), s.ID,
		); err != nil {
			return r.wrapDBError("failed to set skill embedding", err)
		}
	}
	return nil
}

// updateTx writes an already-mutated skill on exec. A nil embedding after a
// description change clears the old (stale) vector.
func (r *Repository) updateTx(ctx context.Context, exec bun.IDB, existing *Skill, descriptionChanged bool, embedding []float32) error {
	now := existing.UpdatedAt
	var writeErr error
	if descriptionChanged {
		if embedding != nil {
			_, writeErr = exec.ExecContext(ctx,
				`UPDATE kb.skills SET description = ?, content = ?, metadata = ?, description_embedding = ?::vector, updated_at = ? WHERE id = ?`,
				existing.Description, existing.Content, existing.Metadata, pgutils.FormatVector(embedding), now, existing.ID,
			)
		} else {
			_, writeErr = exec.ExecContext(ctx,
				`UPDATE kb.skills SET description = ?, content = ?, metadata = ?, description_embedding = NULL, updated_at = ? WHERE id = ?`,
				existing.Description, existing.Content, existing.Metadata, now, existing.ID,
			)
		}
	} else {
		_, writeErr = exec.NewUpdate().Model(existing).
			Column("description", "content", "metadata", "updated_at").
			Where("id = ?", existing.ID).
			Exec(ctx)
	}
	if writeErr != nil {
		return r.wrapDBError("failed to update skill", writeErr)
	}
	return nil
}

// RestoreSkill returns a skill to the active lifecycle state without replacing
// its metadata: only metadata.lifecycle_state changes (and metadata.pinned when
// pin is set). This is the explicit un-archive path for skills the curator aged;
// callers do not have to send whole metadata back. A human restore is activity,
// so updated_at moves and the curator's age clock restarts. Pinning is the
// durable form: the curator skips pinned skills entirely.
func (r *Repository) RestoreSkill(ctx context.Context, id uuid.UUID, pin bool) (*Skill, error) {
	query := `
		UPDATE kb.skills
		   SET metadata = jsonb_set(COALESCE(metadata, '{}'::jsonb), '{lifecycle_state}', to_jsonb(?::text), true),
		       updated_at = now()
		 WHERE id = ?`
	if pin {
		query = `
		UPDATE kb.skills
		   SET metadata = jsonb_set(
		           jsonb_set(COALESCE(metadata, '{}'::jsonb), '{lifecycle_state}', to_jsonb(?::text), true),
		           '{pinned}', 'true'::jsonb, true),
		       updated_at = now()
		 WHERE id = ?`
	}
	res, err := r.db.NewRaw(query, SkillLifecycleActive, id).Exec(ctx)
	if err != nil {
		return nil, r.wrapDBError("failed to restore skill", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, apperror.NewInternal("failed to read skill restore result", err)
	}
	if n == 0 {
		return nil, apperror.NewNotFound("skill", id.String())
	}
	return r.FindByID(ctx, id)
}

// Delete removes a skill by ID. Returns NotFound if the skill does not exist.
func (r *Repository) Delete(ctx context.Context, id uuid.UUID) error {
	result, err := r.db.NewDelete().
		Model((*Skill)(nil)).
		Where("id = ?", id).
		Exec(ctx)
	if err != nil {
		return apperror.NewInternal("failed to delete skill", err)
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return apperror.NewNotFound("skill", id.String())
	}
	return nil
}

// ──────────────────────────────────────────────
// Bundle files (kb.skill_files)
// ──────────────────────────────────────────────

// ListFiles returns the metadata of a skill's stored files, ordered by path.
// Contents are never read here: a list response must not carry every bundle's
// bytes.
func (r *Repository) ListFiles(ctx context.Context, skillID uuid.UUID) ([]SkillFileMeta, error) {
	var files []*SkillFile
	err := r.db.NewSelect().
		Model(&files).
		Column("path", "size", "mode", "sha256").
		Where("sf.skill_id = ?", skillID).
		OrderExpr("sf.path ASC").
		Scan(ctx)
	if err != nil {
		return nil, apperror.NewInternal("failed to list skill files", err)
	}
	metas := make([]SkillFileMeta, len(files))
	for i, f := range files {
		metas[i] = f.Meta()
	}
	return metas, nil
}

// FilesBySkillIDs returns file metadata for a page of skills in one query,
// keyed by skill id. A list handler must not issue one query per skill, and it
// must not read bytes.
func (r *Repository) FilesBySkillIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]SkillFileMeta, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var files []*SkillFile
	err := r.db.NewSelect().
		Model(&files).
		Column("skill_id", "path", "size", "mode", "sha256").
		Where("sf.skill_id IN (?)", bun.In(ids)).
		OrderExpr("sf.skill_id ASC, sf.path ASC").
		Scan(ctx)
	if err != nil {
		return nil, apperror.NewInternal("failed to list skill files", err)
	}
	out := make(map[uuid.UUID][]SkillFileMeta, len(ids))
	for _, f := range files {
		out[f.SkillID] = append(out[f.SkillID], f.Meta())
	}
	return out, nil
}

// ListFilesWithContent returns a skill's stored files including their bytes.
// It is the materialisation and export read path; every other caller should use
// ListFiles.
func (r *Repository) ListFilesWithContent(ctx context.Context, skillID uuid.UUID) ([]SkillFile, error) {
	var files []*SkillFile
	err := r.db.NewSelect().
		Model(&files).
		Where("sf.skill_id = ?", skillID).
		OrderExpr("sf.path ASC").
		Scan(ctx)
	if err != nil {
		return nil, apperror.NewInternal("failed to read skill files", err)
	}
	out := make([]SkillFile, len(files))
	for i, f := range files {
		out[i] = *f
	}
	return out, nil
}

// GetFile returns one stored file by its relative path.
func (r *Repository) GetFile(ctx context.Context, skillID uuid.UUID, filePath string) (*SkillFile, error) {
	if err := ValidateFilePath(filePath); err != nil {
		return nil, err
	}
	f := new(SkillFile)
	err := r.db.NewSelect().
		Model(f).
		Where("sf.skill_id = ?", skillID).
		Where("sf.path = ?", filePath).
		Scan(ctx)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, apperror.NewNotFound("skill file", filePath)
		}
		return nil, apperror.NewInternal("failed to get skill file", err)
	}
	return f, nil
}

// ReplaceFiles replaces a skill's whole file set in one transaction: files
// absent from the new set are deleted, the new ones are upserted, and
// metadata.files_hash is updated. Replacing with an empty set clears the bundle.
//
// Replace, not upsert-each, is the contract: a re-import that drops a file must
// make it disappear, and a crash must not leave half a bundle. Passing files is
// how a body-only update stays possible — that path never calls this method, so
// the files are untouched.
//
// The returned hash is the bundle hash now stored in metadata.files_hash; it is
// the idempotency anchor for re-import.
func (r *Repository) ReplaceFiles(ctx context.Context, skillID uuid.UUID, files []SkillFile) (string, error) {
	hash, err := r.prepareFiles(skillID, files)
	if err != nil {
		return "", err
	}
	if err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return r.replaceFilesTx(ctx, tx, skillID, files, hash)
	}); err != nil {
		return "", err
	}
	return hash, nil
}

// prepareFiles validates and stamps a bundle, returning its hash. Validation
// runs before any transaction so a rejected bundle writes nothing.
func (r *Repository) prepareFiles(skillID uuid.UUID, files []SkillFile) (string, error) {
	if err := ValidateBundleFiles(files, r.MaxFileBytes(), r.MaxBundleBytes(), r.MaxBundleFiles()); err != nil {
		return "", err
	}
	for i := range files {
		files[i].Size = len(files[i].Content)
		files[i].SHA256 = FileSHA256(files[i].Content)
	}
	return BundleHash(files), nil
}

// replaceFilesTx is the transaction body shared by ReplaceFiles and the
// blueprint-ish *WithFiles paths: stale paths are deleted, the rest upserted,
// and metadata.files_hash recorded, all on exec.
func (r *Repository) replaceFilesTx(ctx context.Context, exec bun.IDB, skillID uuid.UUID, files []SkillFile, hash string) error {
	// The skill row is the anchor: verify it in-language (bun's Scan into a
	// scalar returns sql.ErrNoRows) so a stray skill_id cannot insert files
	// that dangle until the FK check fires with a confusing error.
	var exists bool
	if err := exec.NewSelect().TableExpr("kb.skills").ColumnExpr("true").
		Where("id = ?", skillID).Scan(ctx, &exists); err != nil {
		if err == sql.ErrNoRows {
			return apperror.NewNotFound("skill", skillID.String())
		}
		return apperror.NewInternal("failed to resolve skill for file update", err)
	}

	// The id is stamped here, not before the transaction: CreateWithFiles has no
	// skill id until its INSERT returns one.
	for i := range files {
		files[i].SkillID = skillID
	}

	del := exec.NewDelete().Model((*SkillFile)(nil)).Where("skill_id = ?", skillID)
	if len(files) > 0 {
		paths := make([]string, len(files))
		for i := range files {
			paths[i] = files[i].Path
		}
		del = del.Where("path NOT IN (?)", bun.In(paths))
	}
	if _, err := del.Exec(ctx); err != nil {
		return apperror.NewInternal("failed to remove stale skill files", err)
	}

	if len(files) > 0 {
		if _, err := exec.NewInsert().Model(&files).
			On("CONFLICT (skill_id, path) DO UPDATE SET content = EXCLUDED.content, size = EXCLUDED.size, mode = EXCLUDED.mode, sha256 = EXCLUDED.sha256").
			Exec(ctx); err != nil {
			return apperror.NewInternal("failed to write skill files", err)
		}
	}

	if _, err := exec.ExecContext(ctx,
		`UPDATE kb.skills
		    SET metadata = jsonb_set(COALESCE(metadata, '{}'::jsonb), '{files_hash}', to_jsonb(?::text), true)
		  WHERE id = ?`, hash, skillID); err != nil {
		return apperror.NewInternal("failed to record skill bundle hash", err)
	}
	return nil
}

// Count returns total number of skills accessible to an agent for a project (global + org + project).
func (r *Repository) Count(ctx context.Context, projectID string, orgID string) (int, error) {
	q := r.db.NewSelect().Model((*Skill)(nil))
	if orgID != "" {
		q = q.Where(
			"project_id = ? OR (org_id = ? AND project_id IS NULL) OR (project_id IS NULL AND org_id IS NULL)",
			projectID, orgID,
		)
	} else {
		q = q.Where("project_id = ? OR (project_id IS NULL AND org_id IS NULL)", projectID)
	}
	n, err := q.Count(ctx)
	if err != nil {
		return 0, apperror.NewInternal("failed to count skills", err)
	}
	return n, nil
}

// wrapDBError wraps a DB error, detecting unique constraint violations.
func (r *Repository) wrapDBError(msg string, err error) error {
	if pgutils.IsUniqueViolation(err) {
		return apperror.ErrConflict.WithMessage("a skill with this name already exists")
	}
	return apperror.NewInternal(msg, err)
}
