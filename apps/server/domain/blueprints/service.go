package blueprints

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"time"

	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/domain/skills"
	"github.com/emergent-company/emergent.memory/domain/superadmin"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/crypto"
	"github.com/emergent-company/emergent.memory/pkg/embeddings"
	"github.com/emergent-company/emergent.memory/pkg/githubfetch"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// AgentRepo is the subset of agents.Repository used by blueprint apply.
// Satisfied by *agents.Repository via fx injection; defined as an interface so
// the dependency can be optional (nil-safe) when the agents feature is disabled.
type AgentRepo interface {
	FindDefinitionByName(ctx context.Context, projectID, name string) (*agents.AgentDefinition, error)
	UpdateDefinition(ctx context.Context, def *agents.AgentDefinition) error
	CreateDefinition(ctx context.Context, def *agents.AgentDefinition) error
	DeleteDefinition(ctx context.Context, id string) error

	// Runtime kb.agents methods (thin wrappers over the concrete
	// *agents.Repository). Used by apply to create-or-update the reaction agent
	// bound to a definition, and by Unapply to delete blueprint-owned agents.
	FindAgentByName(ctx context.Context, projectID, name string) (*agents.Agent, error)
	CreateAgent(ctx context.Context, agent *agents.Agent) error
	CreateRuntimeAgentForDefinition(ctx context.Context, agent *agents.Agent) (*agents.Agent, error)
	// FindRuntimeAgentForDefinition resolves the row that owns a definition's
	// link, so an update that loses that link to another row can recover onto
	// the winner instead of surfacing the unique violation (#789).
	FindRuntimeAgentForDefinition(ctx context.Context, projectID, definitionID string) (*agents.Agent, error)
	UpdateAgent(ctx context.Context, agent *agents.Agent) error
	DeleteAgentsBySourceBlueprint(ctx context.Context, projectID, blueprintID string) (int, error)
}

// Service handles business logic for blueprints
type Service struct {
	repo        *Repository
	schemasSvc  *schemas.Service
	schemasRepo *schemas.Repository
	skillsRepo  *skills.Repository
	graphSvc    *graph.Service
	agentRepo   AgentRepo // optional; nil when the agents feature is off

	// superadmin gates writes to the platform-global blueprint catalogue
	// (project_id IS NULL); nil when the superadmin module is absent.
	superadmin *superadmin.Repository

	// fetcher downloads + safely extracts GitHub repository archives for
	// ImportFromGitHub. Injectable so tests can stub the network and limits.
	fetcher *githubfetch.Fetcher

	// encryptor encrypts/decrypts project-scoped GitHub PATs at rest. nil when
	// no encryption key is configured (inert — PAT storage is then refused).
	encryptor *crypto.Encryptor

	// minCronIntervalMinutes is the configured AGENT_MIN_CRON_INTERVAL_MINUTES
	// floor (0 = unset, so each agent falls back to the built-in floor: 15
	// minutes, or 5 when it declares a triggerCondition). Apply uses the same
	// floor as the agents API and trigger service so it can never persist a
	// schedule the trigger service refuses (#354).
	minCronIntervalMinutes int

	// catalogEmbedder powers semantic catalog type resolution. Nil means
	// lexical-only; wired by the fx module when the embeddings service is on.
	catalogEmbedder catalog.TextEmbedder

	log *slog.Logger
}

// ServiceParams bundles dependencies for NewService.
type ServiceParams struct {
	fx.In

	Repo        *Repository
	SchemasSvc  *schemas.Service
	SchemasRepo *schemas.Repository
	SkillsRepo  *skills.Repository
	GraphSvc    *graph.Service
	Log         *slog.Logger

	// Optional — only wired when the agents feature is enabled.
	AgentRepo AgentRepo `optional:"true"`

	// Optional — nil when the superadmin feature module is not loaded; global
	// blueprint writes then fail closed (absence of the dependency is not
	// permission).
	Superadmin *superadmin.Repository `optional:"true"`

	// Embeddings powers semantic catalog type resolution (optional; nil means
	// lexical-only).
	Embeddings *embeddings.Service `optional:"true"`

	// Cfg provides the GitHub PAT encryption key (with fallback to the LLM
	// provider key) and the update-check scheduler schedules.
	Cfg *config.Config
}

// NewService creates a new blueprints service
func NewService(p ServiceParams) *Service {
	s := &Service{
		repo:            p.Repo,
		schemasSvc:      p.SchemasSvc,
		schemasRepo:     p.SchemasRepo,
		skillsRepo:      p.SkillsRepo,
		graphSvc:        p.GraphSvc,
		agentRepo:       p.AgentRepo,
		superadmin:      p.Superadmin,
		catalogEmbedder: p.Embeddings,
		fetcher:         githubfetch.New(),
		log:             p.Log.With(logger.Scope("blueprints.svc")),
	}
	s.initEncryptor(p.Cfg)
	if p.Cfg != nil && p.Cfg.AgentSafeguards.MinCronIntervalMinutes > 0 {
		s.minCronIntervalMinutes = p.Cfg.AgentSafeguards.MinCronIntervalMinutes
	}
	return s
}

// minCronInterval returns the configured AGENT_MIN_CRON_INTERVAL_MINUTES
// safeguard, passing an unset 0 straight through. It mirrors the agents
// create/update handlers, whose callers hand MinCronIntervalForConfig the raw
// configured value: 0 must reach that function so a conditional agent keeps its
// lower 5-minute floor. Resolving 0 to DefaultMinCronIntervalMinutes here would
// make that branch unreachable and reject a */10 conditional agent the agents
// API accepts (#1958). Using the SAME floor as the trigger service is what
// makes this gate trustworthy — a looser one would let apply persist a schedule
// the service refuses (the #354 symptom), a stricter one would reject valid
// blueprints.
func (s *Service) minCronInterval() int {
	return s.minCronIntervalMinutes
}

// initEncryptor builds the GitHub PAT encryptor from GITHUB_TOKEN_ENCRYPTION_KEY,
// falling back to the LLM provider encryption key. Inert (nil) when no key is
// configured — PAT storage is then refused rather than stored unencrypted.
func (s *Service) initEncryptor(cfg *config.Config) {
	if cfg == nil {
		return
	}
	key := cfg.GitHubTokenEncryptionKey
	if key == "" {
		key = cfg.LLMProvider.EncryptionKey
	}
	if key == "" {
		return
	}
	enc, err := crypto.NewEncryptor(key)
	if err != nil {
		s.log.Error("failed to initialize github token encryptor", logger.Error(err))
		return
	}
	s.encryptor = enc
}

// AuthorizeGlobalBlueprintWrite enforces superadmin_full for a write to the
// platform-global blueprint catalogue (project_id IS NULL). It is the single
// authority decision shared by the REST handler and the MCP blueprint-create /
// blueprint-publish tools, so the two entrypoints cannot drift (issue #1041).
// A nil superadmin module (feature disabled) fails closed: the absence of the
// dependency is not permission, so the write is refused rather than let through.
// Callers invoke it only after determining the addressed write targets the
// global catalogue (project-scoped writes are unchanged).
func (s *Service) AuthorizeGlobalBlueprintWrite(ctx context.Context) error {
	if s.superadmin == nil {
		return apperror.ErrForbidden
	}
	user, err := auth.RequireUser(ctx)
	if err != nil {
		return err
	}
	ok, err := s.superadmin.IsSuperadminFull(ctx, user.ID)
	if err != nil {
		return apperror.NewInternal("failed to check superadmin status", err)
	}
	if !ok {
		return apperror.ErrForbidden
	}
	return nil
}

// guardMutable rejects mutations of global blueprints. Global (project_id IS
// NULL) blueprints are shared built-ins and immutable; a caller must fork a
// version (NewVersion, which clones into their private scope) to change one.
func guardMutable(bp *Blueprint) error {
	if bp.ProjectID == nil {
		return apperror.ErrConflict.WithMessage("global blueprints are immutable; fork a version instead")
	}
	return nil
}

// CreateBlueprint validates the request and creates a new blueprint draft in
// the scope given by req.ProjectID (nil = global, set = private).
func (s *Service) CreateBlueprint(ctx context.Context, req *CreateBlueprintRequest) (*Blueprint, error) {
	if req.Name == "" {
		return nil, apperror.ErrBadRequest.WithMessage("name is required")
	}
	if req.Version == "" {
		return nil, apperror.ErrBadRequest.WithMessage("version is required")
	}

	// Pre-check existence in the same scope the new row will occupy.
	scope := req.ProjectID
	if scope != nil && *scope == "" {
		scope = nil
	}
	exists, err := s.repo.ExistsByNameVersion(ctx, scope, req.Name, req.Version)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, apperror.ErrConflict.WithMessage("blueprint with name and version already exists")
	}

	now := time.Now()
	bp := &Blueprint{
		Name:                   req.Name,
		Version:                req.Version,
		Description:            req.Description,
		Author:                 req.Author,
		Status:                 StatusDraft,
		ProjectID:              req.ProjectID,
		Manifest:               req.Manifest,
		SourceKind:             req.SourceKind,
		SourceURL:              req.SourceURL,
		SourceRef:              req.SourceRef,
		SourceManifestChecksum: req.SourceManifestChecksum,
		Origin:                 req.Origin,
		CreatedAt:              now,
		UpdatedAt:              now,
	}
	// Origin is server-derived, never client-settable (the request field is
	// json:"-"): only the internal GitHub-import path may set "import" and only
	// the marketplace install path may set "market"; every other create path —
	// including a forged `origin` in a JSON body — is user-authored. Built-ins
	// are written by the seeder, not this path.
	if bp.Origin != OriginImport && bp.Origin != OriginMarket {
		bp.Origin = OriginUser
	}
	if bp.Manifest == nil {
		bp.Manifest = json.RawMessage("{}")
	}
	// Compute the canonical manifest checksum at create time (not only at
	// publish) so drift/compare works on a draft without requiring publish.
	bp.Checksum = manifestChecksum(bp.Manifest)

	if err := s.repo.Create(ctx, bp); err != nil {
		return nil, err
	}
	return bp, nil
}

// manifestChecksum returns the canonical sha256 content hash of a blueprint's
// JSON manifest. An empty manifest is treated as `{}` (the same default the
// create path stores), so a blank manifest hashes consistently rather than as
// the empty string. Shared by CreateBlueprint (so a draft carries a canonical
// checksum for drift comparison before publish) and PublishBlueprint.
func manifestChecksum(manifest json.RawMessage) string {
	if len(manifest) == 0 {
		manifest = json.RawMessage("{}")
	}
	sum := sha256.Sum256(manifest)
	return hex.EncodeToString(sum[:])
}

// GetBlueprint returns a blueprint by ID within the caller's read scope
// (global + own private).
func (s *Service) GetBlueprint(ctx context.Context, projectID, id string) (*Blueprint, error) {
	return s.repo.GetByID(ctx, projectID, id)
}

// ListBlueprints returns blueprints within the caller's read scope (global +
// own private), optionally filtered by name.
func (s *Service) ListBlueprints(ctx context.Context, projectID, nameFilter string) ([]Blueprint, error) {
	return s.repo.List(ctx, projectID, nameFilter)
}

// ListVersions returns all versions of a blueprint name within the caller's
// read scope (global + own private).
func (s *Service) ListVersions(ctx context.Context, projectID, name string) ([]Blueprint, error) {
	return s.repo.ListVersionsByName(ctx, projectID, name)
}

// UpdateBlueprint updates a draft blueprint's description, author, and
// manifest. Only the caller's own private drafts can be updated — global
// blueprints are immutable (fork a version instead).
func (s *Service) UpdateBlueprint(ctx context.Context, projectID, id string, req *UpdateBlueprintRequest) (*Blueprint, error) {
	bp, err := s.repo.GetByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	if err := guardMutable(bp); err != nil {
		return nil, err
	}
	if bp.Status != StatusDraft {
		return nil, apperror.ErrConflict.WithMessage("only draft blueprints can be updated")
	}

	if req.Description != nil {
		bp.Description = *req.Description
	}
	if req.Author != nil {
		bp.Author = *req.Author
	}
	if req.Manifest != nil {
		bp.Manifest = req.Manifest
	}

	if err := s.repo.Update(ctx, bp); err != nil {
		return nil, err
	}
	return bp, nil
}

// PublishBlueprint transitions a draft to published, computing a sha256
// checksum over the raw JSON manifest bytes. The checksum is a content hash
// of the manifest for future apply/drift comparison; it is not verified on
// read (tamper detection is out of scope for this phase). Allowed on global
// blueprints — the gateway's built-in seed flow creates a global draft then
// publishes it.
func (s *Service) PublishBlueprint(ctx context.Context, projectID, id string) (*Blueprint, error) {
	bp, err := s.repo.GetByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	if bp.Status != StatusDraft {
		return nil, apperror.ErrConflict.WithMessage("only draft blueprints can be published")
	}

	checksum := manifestChecksum(bp.Manifest)

	if err := s.repo.UpdateStatus(ctx, id, StatusPublished, checksum); err != nil {
		return nil, err
	}
	bp.Status = StatusPublished
	bp.Checksum = checksum
	return bp, nil
}

// DeprecateBlueprint transitions any blueprint to deprecated (from any
// status). Allowed on global blueprints — deprecation is a lifecycle
// transition, not a content mutation.
func (s *Service) DeprecateBlueprint(ctx context.Context, projectID, id string) (*Blueprint, error) {
	bp, err := s.repo.GetByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}
	if bp.Status == StatusDeprecated {
		return bp, nil
	}

	if err := s.repo.UpdateStatus(ctx, id, StatusDeprecated, bp.Checksum); err != nil {
		return nil, err
	}
	bp.Status = StatusDeprecated
	return bp, nil
}

// NewVersion clones a blueprint into a new row with the given version, status
// draft. The source is read via the caller's read scope (global or own), but
// the clone is always private to the caller: ProjectID is set to the caller's
// project when non-empty, else nil (global).
func (s *Service) NewVersion(ctx context.Context, projectID, id, newVersion string) (*Blueprint, error) {
	if newVersion == "" {
		return nil, apperror.ErrBadRequest.WithMessage("version is required")
	}

	source, err := s.repo.GetByID(ctx, projectID, id)
	if err != nil {
		return nil, err
	}

	var cloneScope *string
	if projectID != "" {
		cloneScope = &projectID
	}
	exists, err := s.repo.ExistsByNameVersion(ctx, cloneScope, source.Name, newVersion)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, apperror.ErrConflict.WithMessage("blueprint with name and version already exists")
	}

	now := time.Now()
	clone := &Blueprint{
		Name:        source.Name,
		Version:     newVersion,
		Description: source.Description,
		Author:      source.Author,
		Status:      StatusDraft,
		ProjectID:   cloneScope,
		Manifest:    source.Manifest,
		Origin:      OriginUser,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if clone.Manifest == nil {
		clone.Manifest = json.RawMessage("{}")
	}

	if err := s.repo.Create(ctx, clone); err != nil {
		return nil, err
	}
	return clone, nil
}

// DeleteBlueprint deletes a blueprint. Global blueprints (project_id IS NULL,
// origin='builtin') stay immutable. A project-private blueprint may be deleted
// in any lifecycle status, but only while it has no applied application for the
// caller's project. On a successful delete its pack claims are cleared and any
// schema packs owned by this project that become orphaned (no remaining claim
// and no project_schemas assignment) are removed too.
func (s *Service) DeleteBlueprint(ctx context.Context, projectID, id string) error {
	bp, err := s.repo.GetByID(ctx, projectID, id)
	if err != nil {
		return err
	}
	if err := guardMutable(bp); err != nil {
		return err
	}

	// Reject deletion while the blueprint has a live application for the
	// caller's project; the caller must uninstall first. A superseded row (an
	// older version replaced by a newer apply) is still live — its packs/agents
	// may still be materialized — so only an explicitly "unapplied" record
	// permits deletion.
	app, err := s.repo.GetApplication(ctx, projectID, id)
	switch {
	case err == nil && app.Status != "unapplied":
		return apperror.ErrConflict.WithMessage("uninstall the blueprint before removing it from the registry")
	case err != nil && !isNotFound(err):
		return err
	}

	// Capture the schema packs this blueprint claimed BEFORE clearing the
	// claims, so orphan cleanup can target the exact packs it owned.
	schemaIDs, err := s.repo.ListPackClaimSchemaIDs(ctx, id)
	if err != nil {
		return err
	}
	// Clear claims first (kb.blueprint_pack_claims.blueprint_id is a
	// non-cascading FK, so the blueprint row cannot be deleted while claims
	// reference it).
	if err := s.repo.DeletePackClaimsForBlueprint(ctx, id); err != nil {
		return err
	}
	// Delete project-owned schema packs that are now orphaned (not referenced by
	// any remaining claim or any project_schemas assignment).
	if len(schemaIDs) > 0 {
		if _, err := s.repo.DeleteOrphanedProjectPacks(ctx, projectID, schemaIDs); err != nil {
			return err
		}
	}
	return s.repo.Delete(ctx, id)
}

// ListApplied returns the blueprints applied to a project.
func (s *Service) ListApplied(ctx context.Context, projectID string) ([]AppliedBlueprint, error) {
	return s.repo.ListApplied(ctx, projectID)
}

// GetModelOverrides returns the stored model overrides for a (project,
// blueprint name) as an agent-name -> model map.
func (s *Service) GetModelOverrides(ctx context.Context, projectID, blueprintName string) (map[string]string, error) {
	return s.repo.ListModelOverrides(ctx, projectID, blueprintName)
}

// UpsertModelOverrides upserts the given model overrides for a (project,
// blueprint name) and returns the resulting stored map.
func (s *Service) UpsertModelOverrides(ctx context.Context, projectID, blueprintName string, overrides map[string]string) (map[string]string, error) {
	if err := s.repo.UpsertModelOverrides(ctx, projectID, blueprintName, overrides); err != nil {
		return nil, err
	}
	return s.repo.ListModelOverrides(ctx, projectID, blueprintName)
}

// recordApplication upserts the project's application record for a blueprint.
// It is the provenance write behind future drift detection and unapply; called
// only after a fully successful apply (packs/agents/skills/seed).
func (s *Service) recordApplication(ctx context.Context, bp *Blueprint, projectID, userID string) error {
	var appliedBy *string
	if userID != "" {
		appliedBy = &userID
	}
	if err := s.repo.RecordApplication(ctx, &BlueprintApplication{
		BlueprintID: bp.ID,
		ProjectID:   projectID,
		Version:     bp.Version,
		Checksum:    bp.Checksum,
		AppliedBy:   appliedBy,
		Status:      "applied",
		AppliedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}); err != nil {
		return err
	}
	// An upgrade applies a new version of the same name; supersede the previous
	// application so ListApplied shows only the latest.
	return s.repo.SupersedeApplications(ctx, projectID, bp.ID, bp.Name)
}

// Unapply reverses an apply for a project: it hard-deletes the blueprint's
// agents (by name, project-scoped) and soft-removes the pack assignments
// (leaving the global pack), then marks the application record unapplied.
// Skills are skipped (global scope, shared across projects) and seed graph
// objects are skipped (no per-object provenance). NOT atomic — each step is
// idempotent (find-then-delete-by-id; already-absent counts as missing), so a
// retry after a mid-unapply crash converges. The record is marked unapplied
// last so GET /applied still lists it until the unapply completes.
func (s *Service) Unapply(ctx context.Context, blueprintID, projectID string) (*UnapplyResult, error) {
	bp, err := s.repo.GetByID(ctx, projectID, blueprintID)
	if err != nil {
		return nil, err
	}

	app, err := s.repo.GetApplication(ctx, projectID, blueprintID)
	if err != nil {
		return nil, err
	}

	result := &UnapplyResult{
		BlueprintID:   bp.ID,
		BlueprintName: bp.Name,
		Version:       bp.Version,
		Checksum:      app.Checksum,
		Status:        "unapplied",
	}

	if app.Status == "unapplied" {
		result.AlreadyUnapplied = true
		return result, nil
	}

	// Drift: applied checksum differs from the current blueprint checksum.
	result.Drift = app.Checksum != bp.Checksum

	var manifest BlueprintManifest
	if err := json.Unmarshal(bp.Manifest, &manifest); err != nil {
		return nil, apperror.ErrBadRequest.WithMessage("blueprint manifest is not valid JSON: " + err.Error())
	}

	// Agents: delete only definitions this blueprint created (source_blueprint_id
	// == this blueprint). Pre-existing/manual (nil) and other-blueprint-owned
	// definitions are skipped. Flag drift on owned definitions edited after apply.
	if s.agentRepo != nil {
		for _, am := range manifest.Agents {
			def, err := s.agentRepo.FindDefinitionByName(ctx, projectID, am.Name)
			if err != nil {
				return nil, err
			}
			if def == nil {
				result.Agents.Missing++
				continue
			}
			if def.SourceBlueprintID == nil || *def.SourceBlueprintID != blueprintID {
				result.Agents.Skipped++
				continue
			}
			if def.UpdatedAt.After(app.AppliedAt) {
				result.DriftedAgents = append(result.DriftedAgents, am.Name)
			}
			if err := s.agentRepo.DeleteDefinition(ctx, def.ID); err != nil {
				return nil, err
			}
			result.Agents.Removed++
		}

		// Runtime agents: delete any kb.agents rows this blueprint created,
		// matched on the ownership stamp in their config JSONB. Counted under
		// Agents.Removed (they are the runtime half of the definition). The
		// repository tears down each deleted agent's in-memory trigger
		// registrations as part of the delete, so they stop firing here too.
		if n, err := s.agentRepo.DeleteAgentsBySourceBlueprint(ctx, projectID, blueprintID); err != nil {
			return nil, err
		} else {
			result.Agents.Removed += n
		}
	} else if len(manifest.Agents) > 0 {
		result.Agents.Skipped = len(manifest.Agents)
	}

	// Packs: remove only assignments this blueprint owns and that no other
	// applied blueprint still claims. Shared and manual assignments are skipped.
	if len(manifest.Packs) > 0 {
		for _, p := range manifest.Packs {
			// Resolve the pack the SAME way apply materialized it: a built-in
			// blueprint owns the shared global source='builtin' pack, while a
			// user/import blueprint owns a project-scoped pack. An unscoped
			// lookup here could resolve another project's pack of the same
			// name+version and soft-delete the wrong assignment.
			var pack *schemas.GraphMemorySchema
			var err error
			if bp.Origin == OriginBuiltin {
				pack, err = s.schemasRepo.GetBuiltinPackByNameVersion(ctx, p.Name, p.Version)
			} else {
				pack, err = s.schemasRepo.GetProjectPackByNameVersion(ctx, projectID, p.Name, p.Version)
			}
			if err != nil {
				if isNotFound(err) {
					result.Packs.Missing++
					continue
				}
				return nil, err
			}
			// Release this blueprint's claim first (idempotent).
			if err := s.repo.DeletePackClaim(ctx, projectID, blueprintID, pack.ID); err != nil {
				return nil, err
			}
			assignment, err := s.schemasRepo.GetActiveAssignment(ctx, projectID, pack.ID)
			if err != nil {
				return nil, err
			}
			if assignment == nil {
				result.Packs.Missing++
				continue
			}
			removed, err := s.schemasRepo.DeleteAssignmentIfOwned(ctx, projectID, pack.ID, blueprintID)
			if err != nil {
				return nil, err
			}
			if removed {
				result.Packs.Removed++
			} else {
				result.Packs.Skipped++
			}
		}
	}

	// Skills: skipped (global scope, shared across projects/blueprints).
	for _, sk := range manifest.Skills {
		result.Skills.Skipped++
		result.SkippedSkills = append(result.SkippedSkills, sk.Name)
	}

	// Seed: skipped (no per-object provenance to attribute).
	if manifest.Seed != nil {
		result.Seed.Skipped = len(manifest.Seed.Objects) + len(manifest.Seed.Relationships)
	}

	// Mark the application record unapplied last (retry converges). The
	// applied_at guard detects a concurrent re-apply and returns conflict.
	if err := s.repo.MarkUnapplied(ctx, projectID, blueprintID, app.AppliedAt); err != nil {
		return nil, err
	}

	return result, nil
}
