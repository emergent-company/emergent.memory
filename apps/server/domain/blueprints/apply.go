package blueprints

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
	extractionagents "github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/sandbox"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/domain/skills"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/emergent-company/emergent.memory/pkg/pgutils"
)

// ApplyOptions controls blueprint apply behavior.
type ApplyOptions struct {
	// Force is accepted for API compatibility; currently unused.
	Force bool `json:"force,omitempty"`
	// ModelOverrides maps an agent name to a `provider/model` reference (or an
	// empty string to select the project default). Applied at apply time, in
	// memory, over the stored manifest; when non-empty it is also persisted
	// per-project (keyed by blueprint name) after a successful apply.
	ModelOverrides map[string]string `json:"modelOverrides,omitempty"`
	// MergeTypeConflicts allows apply to proceed when an incoming pack declares
	// an object type name already registered in the project. Without it, apply
	// blocks with 409 before materializing anything.
	MergeTypeConflicts bool `json:"mergeTypeConflicts,omitempty"`
	// SkillProvenance stamps provenance on skills CREATED by this apply. The
	// marketplace install path supplies an explicit override (source=marketplace,
	// source_url = <issuer>/listings/<slug>); when nil, a server-side apply
	// defaults to source=blueprint, matching the CLI applier. Existing skills
	// keep their stored provenance.
	SkillProvenance *SkillProvenance `json:"-"`
}

// SkillProvenance carries the provenance written onto skills created by an
// apply (source plus, for marketplace installs, the listing URL).
type SkillProvenance struct {
	Source    string
	SourceURL string
}

// ApplyPreview is the read-only result of previewing a blueprint apply: the
// object-type collisions that would block (or require merge confirmation), with
// property-level detail.
type ApplyPreview struct {
	RequiresMerge bool                           `json:"requiresMerge"`
	Conflicts     []schemas.MergePreviewConflict `json:"conflicts"`
}

// ApplyCounts reports per-entity-type materialization counts.
type ApplyCounts struct {
	Created int `json:"created"`
	Updated int `json:"updated"`
	Skipped int `json:"skipped"`
}

// ApplyResult is the response from Apply.
//
// NOTE: apply is NOT atomic — there is no cross-domain rollback. A failure in
// any step aborts the apply at that point, leaving earlier steps already
// materialized. Each step is idempotent (create-or-update by name / key), so a
// re-apply converges to the same end state; a failed apply should simply be
// retried after fixing the manifest.
type ApplyResult struct {
	BlueprintID   string      `json:"blueprintId"`
	BlueprintName string      `json:"blueprintName"`
	Version       string      `json:"version"`
	Checksum      string      `json:"checksum"`
	Packs         ApplyCounts `json:"packs"`
	Agents        ApplyCounts `json:"agents"`
	Skills        ApplyCounts `json:"skills"`
	Seed          ApplyCounts `json:"seed"`
	// TypeConflicts lists the object-type collisions that were accepted via
	// MergeTypeConflicts. Empty on a conflict-free apply.
	TypeConflicts []schemas.MergePreviewConflict `json:"typeConflicts,omitempty"`
}

// Apply materializes a blueprint's manifest into concrete memory entities:
// schema packs (create-or-skip globally, ALWAYS assigned to the project),
// agent definitions (create-or-update by name), global skills (create-or-update
// by name), and seed graph objects (key-based upsert) and relationships.
//
// NOT atomic: packs/agents/skills fail fast on the first material error, and
// seed errors are best-effort (recorded in the result counts). Each step is
// idempotent, so re-applying converges; retry after fixing the manifest.
func (s *Service) Apply(ctx context.Context, blueprintID, projectID, userID string, opts ApplyOptions) (*ApplyResult, error) {
	bp, err := s.repo.GetByID(ctx, projectID, blueprintID)
	if err != nil {
		return nil, err
	}
	if bp.Status != StatusDraft && bp.Status != StatusPublished {
		return nil, apperror.ErrConflict.WithMessage("deprecated blueprints cannot be applied")
	}

	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil, apperror.NewBadRequest("invalid projectId")
	}

	var manifest BlueprintManifest
	if err := json.Unmarshal(bp.Manifest, &manifest); err != nil {
		return nil, apperror.NewBadRequest("blueprint manifest is not valid JSON: " + err.Error())
	}

	// Resolve effective model overrides BEFORE validation/materialization:
	// stored per-project overrides for (projectID, bp.Name) merged with the
	// request's explicit overrides (explicit wins), then applied to the
	// in-memory manifest. Precedence: explicit request > stored per-project >
	// manifest pinned. An empty override value clears the model name (project
	// default).
	storedOverrides, err := s.repo.ListModelOverrides(ctx, projectID, bp.Name)
	if err != nil {
		return nil, err
	}
	effectiveOverrides := make(map[string]string, len(storedOverrides)+len(opts.ModelOverrides))
	for name, model := range storedOverrides {
		effectiveOverrides[name] = model
	}
	for name, model := range opts.ModelOverrides {
		effectiveOverrides[name] = model
	}
	applyModelOverrides(&manifest, effectiveOverrides)

	// Static validation BEFORE any materialization: a malformed agent model
	// reference (e.g. a bare name missing the provider prefix) must fail with
	// 400 and ZERO rows created, rather than materializing packs first and
	// leaving a half-applied blueprint behind. Every other apply step is
	// untouched.
	if err := s.validateManifest(&manifest); err != nil {
		return nil, err
	}

	// Object-type collision gate: computed read-only BEFORE any materialization.
	// A same-pack re-apply/update is ignored by schemas.PreviewMerge; anything
	// else needs an explicit merge confirmation.
	typeConflicts, err := s.PreviewManifestConflicts(ctx, projectID, bp.Manifest, bp.Origin)
	if err != nil {
		return nil, err
	}
	if len(typeConflicts) > 0 && !opts.MergeTypeConflicts {
		return nil, apperror.NewConflict("object type name conflicts require merge confirmation").
			WithDetails(map[string]any{"conflicts": typeConflicts})
	}

	var actorID *uuid.UUID
	if uid, err := uuid.Parse(userID); err == nil {
		actorID = &uid
	}

	result := &ApplyResult{
		BlueprintID:   bp.ID,
		BlueprintName: bp.Name,
		Version:       bp.Version,
		Checksum:      bp.Checksum,
		TypeConflicts: typeConflicts,
	}

	// Packs: create-or-skip by (name, version); assign runs on EVERY apply so
	// any project applying the blueprint gets the pack's types registered.
	result.Packs, err = s.applyPacks(ctx, projectID, blueprintID, userID, bp.Origin, manifest.Packs)
	if err != nil {
		return nil, err
	}

	// Agents: create-or-update by name (skipped entirely if repo not wired).
	result.Agents, err = s.applyAgents(ctx, projectID, blueprintID, bp.Name, manifest.Agents)
	if err != nil {
		return nil, err
	}

	// Skills: create-or-update by name (global scope: project_id NULL, org_id NULL).
	result.Skills, err = s.applySkills(ctx, manifest.Skills, skillProvenanceOrDefault(opts.SkillProvenance))
	if err != nil {
		return nil, err
	}

	// Seed: idempotent object upserts then relationships (best-effort, non-fatal).
	result.Seed = s.applySeed(ctx, projectUUID, actorID, manifest.Seed)

	// Record the application (provenance) only after all materialization steps
	// succeeded. A partial apply that errors out returns before this, so it is
	// never recorded; a retry converges and then records.
	if err := s.recordApplication(ctx, bp, projectID, userID); err != nil {
		return nil, err
	}

	// Persist explicit request overrides after a fully successful apply (the
	// same provenance point as recordApplication). Stored overrides are already
	// in the store; only the explicit request map is upserted.
	if len(opts.ModelOverrides) > 0 {
		if err := s.repo.UpsertModelOverrides(ctx, projectID, bp.Name, opts.ModelOverrides); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// PreviewApply computes the read-only object-type merge preview for a
// blueprint's stored manifest. It never materializes anything.
func (s *Service) PreviewApply(ctx context.Context, blueprintID, projectID string) (*ApplyPreview, error) {
	bp, err := s.repo.GetByID(ctx, projectID, blueprintID)
	if err != nil {
		return nil, err
	}

	conflicts, err := s.PreviewManifestConflicts(ctx, projectID, bp.Manifest, bp.Origin)
	if err != nil {
		return nil, err
	}
	return &ApplyPreview{
		RequiresMerge: len(conflicts) > 0,
		Conflicts:     conflicts,
	}, nil
}

// PreviewManifestConflicts returns the object-type collisions between a
// blueprint manifest's packs and the project's registered types. Shared by
// apply, import preview, update preview, and the MCP preview tool. Same-pack
// names are already ignored by schemas.PreviewMerge.
func (s *Service) PreviewManifestConflicts(ctx context.Context, projectID string, manifest json.RawMessage, origin string) ([]schemas.MergePreviewConflict, error) {
	var m BlueprintManifest
	if err := json.Unmarshal(manifest, &m); err != nil {
		return nil, apperror.NewBadRequest("blueprint manifest is not valid JSON: " + err.Error())
	}
	if len(m.Packs) == 0 {
		return nil, nil
	}

	// A builtin blueprint's packs are global (project_id NULL); every other
	// origin produces project-scoped packs. This scope is what lets PreviewMerge
	// distinguish a same-name version bump from a cross-scope fork (#338).
	var packSource *string
	if origin == OriginBuiltin {
		src := "builtin"
		packSource = &src
	}

	packs := make([]schemas.MergePreviewPack, 0, len(m.Packs))
	for _, p := range m.Packs {
		objectTypes, err := json.Marshal(p.ObjectTypes)
		if err != nil {
			return nil, apperror.NewBadRequest("invalid objectTypes in pack " + p.Name)
		}
		packs = append(packs, schemas.MergePreviewPack{Name: p.Name, ObjectTypes: objectTypes, Source: packSource})
	}

	if s.schemasSvc == nil {
		return nil, apperror.NewInternal("schema service is not configured", nil)
	}
	preview, err := s.schemasSvc.PreviewMerge(ctx, projectID, packs)
	if err != nil {
		return nil, err
	}
	return preview.Conflicts, nil
}

// applyModelOverrides rewrites each manifest agent whose Name is a key in
// overrides, setting/replacing Model.Name (creating Model if nil) and
// preserving any existing temperature/maxTokens/enableThinking tuning. An empty
// override value clears the model name (project default).
func applyModelOverrides(m *BlueprintManifest, overrides map[string]string) {
	if len(overrides) == 0 {
		return
	}
	for i := range m.Agents {
		override, ok := overrides[m.Agents[i].Name]
		if !ok {
			continue
		}
		if m.Agents[i].Model == nil {
			m.Agents[i].Model = &AgentModelManifest{}
		}
		m.Agents[i].Model.Name = override
	}
}

// validateManifest statically validates a manifest's agents, packs, and skills
// WITHOUT any database writes, so a malformed manifest returns 400 before any
// pack/agent/skill is materialized. Each check mirrors the exact validation the
// corresponding write path performs, so an error here is indistinguishable from
// an error mid-apply — except that nothing has been created yet.
func (s *Service) validateManifest(m *BlueprintManifest) error {
	for _, am := range m.Agents {
		if am.Name == "" {
			return apperror.NewBadRequest("agent name is required")
		}
		if am.Visibility != "" {
			if _, ok := agents.NormalizeVisibility(agents.AgentVisibility(am.Visibility)); !ok {
				return apperror.NewBadRequest("agent visibility must be one of project, external, internal")
			}
		}
		if am.Model != nil {
			// Route the model reference through the same shared funnel the write
			// path uses (#1465). An empty model name is allowed (provider default).
			if err := agents.NormalizeAgentModelConfig(&agents.ModelConfig{Name: am.Model.Name, Provider: ""}); err != nil {
				return apperror.NewBadRequest(fmt.Sprintf("agent %q: %v", am.Name, err))
			}
		}
		// A trigger condition or concurrency block is part of the agent's
		// scheduling behaviour, so it is validated here too (the same function
		// the agents API and MCP tool use). Apply must not store an agent whose
		// condition can never fire.
		if err := agents.ValidateAgentConfig(am.Config); err != nil {
			return apperror.NewBadRequest(fmt.Sprintf("agent %q: %v", am.Name, err))
		}
		// A declared cronSchedule on a schedule-triggered agent must pass the
		// SAME validator the agents create handler runs (#354): standard 5-field
		// parse plus the minimum interval. The runtime trigger service refuses a
		// schedule it cannot parse, so without this the server-side apply stores
		// an enabled agent that silently never fires. Reaction/manual agents keep
		// the value unused, so they are skipped — exactly like the agents API and
		// `memory blueprints validate` (#320) do.
		if am.DeclaresScheduleTrigger() && am.CronSchedule != "" {
			if err := agents.ValidateCronInterval(am.CronSchedule, agents.MinCronIntervalForConfig(am.Config, s.minCronInterval())); err != nil {
				return apperror.NewBadRequest(fmt.Sprintf(
					"agent %q: invalid cronSchedule: %v (runtime agents use standard 5-field cron — minute hour day-of-month month day-of-week; a seconds field is not accepted)",
					am.Name, err))
			}
		}
	}
	for _, p := range m.Packs {
		if p.Name == "" || p.Version == "" {
			return apperror.NewBadRequest("pack name and version are required")
		}
		// A board type's initialStatus is the lane a newly created item lands in
		// (#422). Reject an initialStatus that is not one of the type's own
		// allowed statuses before any pack is materialized, the same way the
		// other pack-shape errors are surfaced as a 400 before writes.
		for _, ot := range p.ObjectTypes {
			cfg := extractionagents.ObjectTypeWorkConfig{
				BoardEnabled:    ot.BoardEnabled,
				AllowedStatuses: ot.AllowedStatuses,
				InitialStatus:   ot.InitialStatus,
			}
			if err := cfg.Validate(); err != nil {
				return apperror.NewBadRequest(fmt.Sprintf("pack %q type %q: %v", p.Name, ot.Name, err))
			}
		}
	}
	for _, sm := range m.Skills {
		if err := skills.ValidateCreateSkill(skills.CreateSkillDTO{
			Name:        sm.Name,
			Description: sm.Description,
			Content:     sm.Content,
		}, s.skillsRepo.MaxContentSize()); err != nil {
			return err
		}
	}
	return nil
}

// applyPacks materializes schema packs, scoped by the blueprint's origin.
//
//   - origin='builtin': reuse (or defensively recreate) the GLOBAL
//     source='builtin' pack by (name, version) — project_id NULL — then assign.
//   - origin='user'/'import': reuse (or create) a PROJECT-SCOPED pack only
//     (project_id = projectID). The cross-project GetPackByNameVersion lookup is
//     deliberately NOT used here: it let project B silently reuse project A's
//     pack — the bug behind "appears/succeeds in one project, fails in others".
//
// AssignPack runs on every apply so a second project applying a builtin
// blueprint still gets the pack's types registered. Merge=true is additive and
// idempotent; AutoUninstall lets the migration worker soft-delete a previous
// version's assignment after a successful migration.
func (s *Service) applyPacks(ctx context.Context, projectID, blueprintID, userID, origin string, packs []PackManifest) (ApplyCounts, error) {
	var counts ApplyCounts
	for _, p := range packs {
		if p.Name == "" || p.Version == "" {
			return counts, apperror.NewBadRequest("pack name and version are required")
		}

		pack, created, err := s.resolvePack(ctx, projectID, origin, p)
		if err != nil {
			return counts, err
		}
		if created {
			counts.Created++
		} else {
			counts.Skipped++
		}

		// ALWAYS assign (idempotent; Merge=true additive). AutoUninstall makes
		// the migration worker soft-delete the previous version's assignment
		// after a successful migration, so the compiled schema view does not
		// keep duplicated types from every installed version.
		if _, err := s.schemasSvc.AssignPack(ctx, projectID, userID, &schemas.AssignPackRequest{
			SchemaID:          pack.ID,
			Merge:             true,
			SourceBlueprintID: &blueprintID,
			AutoUninstall:     true,
		}); err != nil {
			return counts, err
		}
		// Record this blueprint's dependency claim on the pack (idempotent).
		if err := s.repo.AddPackClaim(ctx, blueprintID, projectID, pack.ID); err != nil {
			return counts, err
		}
	}
	return counts, nil
}

// resolvePack returns the schema pack a blueprint apply should assign for one
// manifest pack, scoped by the blueprint's origin. The bool reports whether the
// pack was newly created (vs reused).
func (s *Service) resolvePack(ctx context.Context, projectID, origin string, p PackManifest) (*schemas.GraphMemorySchema, bool, error) {
	if origin == OriginBuiltin {
		_, err := s.schemasRepo.GetBuiltinPackByNameVersion(ctx, p.Name, p.Version)
		switch {
		case err == nil:
			// Built-in schema packs are created on first apply and are never
			// reseeded on boot (see BuiltinSeeder), so refresh the global row
			// from the manifest here. Without this, a pack whose content changed
			// under the same version — a property label, a description, a type —
			// would keep serving its first-published definitions forever, and the
			// re-apply that was supposed to pick the change up would report
			// success while changing nothing.
			refreshed, uerr := upsertBuiltinSchemaPack(ctx, s.schemasRepo.DB(), p)
			if uerr != nil {
				return nil, false, uerr
			}
			return refreshed, false, nil
		case isNotFound(err):
			// Defensive: the seeder normally creates this on boot. Recreate it
			// so a missing seeded pack cannot block apply.
			pack, err := upsertBuiltinSchemaPack(ctx, s.schemasRepo.DB(), p)
			if err != nil {
				return nil, false, err
			}
			return pack, true, nil
		default:
			return nil, false, err
		}
	}

	// origin='user'/'import': project-scoped only.
	pack, err := s.schemasRepo.GetProjectPackByNameVersion(ctx, projectID, p.Name, p.Version)
	switch {
	case err == nil:
		if uerr := s.updateExistingPack(ctx, projectID, pack, p); uerr != nil {
			return nil, false, uerr
		}
		return pack, false, nil
	case isNotFound(err):
		pack, err = s.createProjectPack(ctx, projectID, p)
		if err != nil {
			return nil, false, err
		}
		return pack, true, nil
	default:
		return nil, false, err
	}
}

// packSchemaJSON marshals a pack's object types and (expanded) relationship
// types into the exact JSON shape the schema registry stores, so the built-in
// seeder and the apply path produce identical payloads.
//
// It also returns the pack's top-level ui_configs map (type name → UI config)
// built from the pack-level uiConfigs block overlaid with each object type's
// inline `ui:` block (inline wins). Appearance lives in a schema-level
// ui_configs map keyed by type name in the registry, so a pack that declares
// either form must have it promoted here or the icons/colours never reach the
// registry (issue #291).
func packSchemaJSON(p PackManifest) (objectTypes, relationshipTypes, uiConfigs json.RawMessage, err error) {
	objectTypes, err = json.Marshal(p.ObjectTypes)
	if err != nil {
		return nil, nil, nil, apperror.NewBadRequest("invalid objectTypes in pack " + p.Name)
	}
	expandedRels, err := expandRelationshipTypes(p.RelationshipTypes)
	if err != nil {
		return nil, nil, nil, err
	}
	relationshipTypes, err = json.Marshal(expandedRels)
	if err != nil {
		return nil, nil, nil, apperror.NewBadRequest("invalid relationshipTypes in pack " + p.Name)
	}

	ui := make(map[string]json.RawMessage, len(p.UIConfigs)+len(p.ObjectTypes))
	for typeName, cfg := range p.UIConfigs {
		if typeName == "" || len(cfg) == 0 {
			continue
		}
		ui[typeName] = cfg
	}
	for _, ot := range p.ObjectTypes {
		if ot.Name == "" || len(ot.UI) == 0 {
			continue
		}
		raw, uerr := json.Marshal(ot.UI)
		if uerr != nil {
			return nil, nil, nil, apperror.NewBadRequest("invalid ui block for object type " + ot.Name)
		}
		ui[ot.Name] = raw
	}
	if len(ui) == 0 {
		return objectTypes, relationshipTypes, nil, nil
	}
	uiConfigs, err = json.Marshal(ui)
	if err != nil {
		return nil, nil, nil, apperror.NewBadRequest("invalid ui_configs in pack " + p.Name)
	}
	return objectTypes, relationshipTypes, uiConfigs, nil
}

// createProjectPack creates a project-scoped schema pack via the schemas
// service (same path the pre-scoping apply used), returning the created row.
func (s *Service) createProjectPack(ctx context.Context, projectID string, p PackManifest) (*schemas.GraphMemorySchema, error) {
	objectTypes, relationshipTypes, uiConfigs, err := packSchemaJSON(p)
	if err != nil {
		return nil, err
	}
	return s.schemasSvc.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name:                         p.Name,
		Version:                      p.Version,
		Description:                  &p.Description,
		Author:                       &p.Author,
		Migrations:                   p.Migrations,
		ObjectTypeSchemasSnake:       objectTypes,
		RelationshipTypeSchemasSnake: relationshipTypes,
		UIConfigsSnake:               uiConfigs,
	})
}

// updateExistingPack syncs an already-existing project pack's definition
// (description + object/relationship type schemas) with the current manifest.
// This propagates source cleanups (e.g. removed template hints from type
// descriptions) to the registry without requiring a version bump. Only the
// owning project can update; a non-owner returns ErrNotFound (benign).
func (s *Service) updateExistingPack(ctx context.Context, projectID string, pack *schemas.GraphMemorySchema, p PackManifest) error {
	objectTypes, relationshipTypes, uiConfigs, err := packSchemaJSON(p)
	if err != nil {
		return err
	}
	_, err = s.schemasSvc.UpdatePack(ctx, pack.ID, projectID, &schemas.UpdatePackRequest{
		Description:             &p.Description,
		ObjectTypeSchemas:       objectTypes,
		RelationshipTypeSchemas: relationshipTypes,
		UIConfigs:               uiConfigs,
		Migrations:              p.Migrations,
	})
	return err
}

// maxExpandedRelationshipTypesPerPack bounds the number of singular
// relationship-type definitions a single pack may expand into via plural
// sourceTypes/targetTypes cross-products. The expansion allocates one
// RelationshipTypeDef per (source, target) pair before the schemas service
// validates anything, so an unbounded cross-product is a memory-exhaustion
// vector: a manifest declaring 5 000 source types × 5 000 target types would
// materialize ~25 million definitions (multiple GB) and the GitHub-import path
// accepts archives up to 200 MiB, so an imported pack could trigger it.
//
// 10 000 is generous for hand-authored packs (an all-to-all relationship over
// 100 object types is already an extreme case; typical packs expand to tens of
// entries) while keeping the worst-case allocation in the low single-digit MB.
// Exceeding the budget is reported as a 400 before anything is allocated.
const maxExpandedRelationshipTypesPerPack = 10_000

// expandRelationshipTypes flattens plural sourceTypes/targetTypes declarations
// into singular SourceType/TargetType entries for the schemas service, whose
// relationship contract is singular-only (see
// schemas.Service.validateSchemaDefinitions). The stored blueprint manifest may
// keep the plural fields (round-trip), but the payload sent to the schemas
// service must be singular-only.
//
//   - A def with plural source and/or target types yields the cross-product of
//     GetSourceTypes() × GetTargetTypes() as singular entries, preserving
//     Name/Label/Description/Properties/Required.
//   - A def with only singular fields passes through unchanged (one entry).
//   - A def with neither source nor target yields one empty entry (matching the
//     pre-expansion behaviour) so the schemas validator still reports a precise
//     missing-field error rather than silently dropping the relationship.
//
// The total expansion for the pack is pre-computed and rejected with a 400
// bad_request when it exceeds maxExpandedRelationshipTypesPerPack, so the
// cross-product is never materialized. The returned error identifies the
// offending definition.
func expandRelationshipTypes(defs []RelationshipTypeDef) ([]RelationshipTypeDef, error) {
	// First pass: compute the total expanded size without allocating any
	// output, and reject budget overruns before the blowup can happen.
	total := int64(0)
	for i, d := range defs {
		count := expandedRelationshipTypeCount(d)
		total += count
		if total > maxExpandedRelationshipTypesPerPack {
			ident := d.Name
			if ident == "" {
				ident = fmt.Sprintf("#%d", i)
			}
			return nil, apperror.NewBadRequest(fmt.Sprintf(
				"relationship types expand to %d definitions, exceeding the limit of %d per pack (definition %q expands to %d); reduce the sourceTypes/targetTypes cross-product",
				total, maxExpandedRelationshipTypesPerPack, ident, count))
		}
	}

	// Second pass: the budget is known to hold, so this allocation is bounded.
	out := make([]RelationshipTypeDef, 0, int(total))
	for _, d := range defs {
		srcs := d.GetSourceTypes()
		tgts := d.GetTargetTypes()

		// Only expand when both sides resolve to at least one type; otherwise
		// pass the singular fields through unchanged so malformed defs keep the
		// existing validation surface.
		if len(srcs) == 0 || len(tgts) == 0 {
			out = append(out, RelationshipTypeDef{
				Name:        d.Name,
				Label:       d.Label,
				Description: d.Description,
				SourceType:  d.SourceType,
				TargetType:  d.TargetType,
				Properties:  d.Properties,
				Required:    d.Required,
			})
			continue
		}

		for _, src := range srcs {
			for _, tgt := range tgts {
				out = append(out, RelationshipTypeDef{
					Name:        d.Name,
					Label:       d.Label,
					Description: d.Description,
					SourceType:  src,
					TargetType:  tgt,
					Properties:  d.Properties,
					Required:    d.Required,
				})
			}
		}
	}
	return out, nil
}

// expandedRelationshipTypeCount reports how many singular entries a single
// relationship definition expands into: the source×target cross-product, or 1
// for a pass-through (singular or empty) definition. The product is computed in
// int64 so a pathological input cannot overflow.
func expandedRelationshipTypeCount(d RelationshipTypeDef) int64 {
	srcs := d.GetSourceTypes()
	tgts := d.GetTargetTypes()
	if len(srcs) == 0 || len(tgts) == 0 {
		return 1
	}
	return int64(len(srcs)) * int64(len(tgts))
}

// applyAgents creates or updates agent definitions by name within the project.
// The update path mutates the EXISTING definition in place, overwriting only
// manifest-driven fields and preserving unmanaged fields (AutoLoadSkills,
// MaxSessionEvents, ACPConfig, ProductID, Enabled, ID, and timestamps).
// BannedTools is manifest-driven on create and preserve-when-omitted on
// update. Requires the agents repository to be wired via SetAgentRepo;
// otherwise the step is skipped with a warning and all entries counted as
// skipped.
func (s *Service) applyAgents(ctx context.Context, projectID, blueprintID, bpName string, agentManifests []AgentManifest) (ApplyCounts, error) {
	var counts ApplyCounts
	if s.agentRepo == nil {
		if len(agentManifests) > 0 {
			s.log.Warn("agents repository not wired; skipping agent materialization",
				slog.Int("count", len(agentManifests)))
		}
		counts.Skipped = len(agentManifests)
		return counts, nil
	}

	// Pre-validate every manifest's object-type allowlist before materializing
	// any agent. applyAgents is not transactional, so refusing mid-loop would
	// leave the earlier agents written; "refuse the whole apply" must mean no
	// writes. The reserved root means all types, which an empty allowlist
	// already expresses.
	for _, am := range agentManifests {
		if err := agents.ValidateObjectTypesAllowlist(agents.ObjectTypesFromConfig(am.Config)); err != nil {
			return counts, apperror.NewBadRequest(fmt.Sprintf("agent %q: %s", am.Name, apperror.PublicMessage(err)))
		}
	}

	for _, am := range agentManifests {
		if am.Name == "" {
			return counts, apperror.NewBadRequest("agent name is required")
		}
		if am.Visibility != "" {
			v, ok := agents.NormalizeVisibility(agents.AgentVisibility(am.Visibility))
			if !ok {
				return counts, apperror.NewBadRequest("agent visibility must be one of project, external, internal")
			}
			am.Visibility = string(v)
		}

		existing, err := s.agentRepo.FindDefinitionByName(ctx, projectID, am.Name)
		if err != nil {
			return counts, apperror.ErrDatabase.WithInternal(err)
		}
		if existing != nil {
			switch {
			case existing.SourceBlueprintID == nil:
				// Manual/pre-existing — update in place and leave ownership
				// untouched (do not claim pre-existing definitions).
			case *existing.SourceBlueprintID == blueprintID:
				// Re-apply of the same blueprint version — update in place.
			default:
				// Claimed by another blueprint row. A newer version of the SAME
				// blueprint is a new row with a new id, so compare by name: same
				// name family = upgrade (adopt it), otherwise skip and do not
				// overwrite another blueprint's agent.
				owner, err := s.repo.GetByID(ctx, projectID, *existing.SourceBlueprintID)
				switch {
				case err != nil && isNotFound(err):
					// The owning blueprint row no longer exists. Treat it as
					// unowned and do not overwrite.
					counts.Skipped++
					continue
				case err != nil:
					// Lookup failed for a transient reason: surface it instead
					// of silently skipping the agent and still recording the
					// blueprint as applied.
					return counts, apperror.ErrDatabase.WithInternal(err)
				case owner.Name != bpName:
					counts.Skipped++
					continue
				}
				// Re-point ownership so unapplying this version still deletes the
				// agent (Unapply matches on SourceBlueprintID).
				existing.SourceBlueprintID = &blueprintID
			}
			if err := applyAgentManifestToExisting(existing, &am); err != nil {
				return counts, err
			}
			if err := s.agentRepo.UpdateDefinition(ctx, existing); err != nil {
				return counts, apperror.ErrDatabase.WithInternal(err)
			}
			if _, err := s.ensureRuntimeAgent(ctx, projectID, blueprintID, existing, &am); err != nil {
				return counts, err
			}
			counts.Updated++
		} else {
			def, err := buildAgentDefinition(&am, projectID)
			if err != nil {
				return counts, err
			}
			def.SourceBlueprintID = &blueprintID
			if err := s.agentRepo.CreateDefinition(ctx, def); err != nil {
				return counts, apperror.ErrDatabase.WithInternal(err)
			}
			if _, err := s.ensureRuntimeAgent(ctx, projectID, blueprintID, def, &am); err != nil {
				return counts, err
			}
			counts.Created++
		}
	}
	return counts, nil
}

// skillProvenanceOrDefault returns the provenance to stamp on skills created by
// an apply. An explicit override (the marketplace install path) wins; otherwise
// the apply is itself the provenance, so a server-side blueprint apply stamps
// source=blueprint exactly as the CLI applier does. Without this default the
// created skills carried no metadata.source at all.
func skillProvenanceOrDefault(p *SkillProvenance) *SkillProvenance {
	if p != nil {
		return p
	}
	return &SkillProvenance{Source: skills.SourceBlueprint}
}

// applySkills creates or updates global skills by name (project_id NULL,
// org_id NULL). Both paths run the exported skills validation (name pattern,
// non-empty description/content, content size cap). Updates preserve
// provenance metadata unless the manifest explicitly provides new metadata.
//
// The skill row and its file bundle are written in one transaction. The
// manifest's directory tree is authoritative for the bundle: re-applying a
// blueprint whose skill lost a file deletes that file.
func (s *Service) applySkills(ctx context.Context, skillManifests []SkillManifest, provenance *SkillProvenance) (ApplyCounts, error) {
	var counts ApplyCounts
	existing, err := s.skillsRepo.FindAll(ctx, nil, nil)
	if err != nil {
		return counts, apperror.ErrDatabase.WithInternal(err)
	}
	byName := make(map[string]*skills.Skill, len(existing))
	for _, sk := range existing {
		byName[sk.Name] = sk
	}

	maxContentSize := s.skillsRepo.MaxContentSize()
	for _, sm := range skillManifests {
		if cur := byName[sm.Name]; cur != nil {
			// Merge onto what is stored, not onto an empty record: a manifest
			// that names a license must not erase the install provenance the
			// marketplace path stamped, and an absent field means "unchanged".
			md := mergeSkillMetadata(cur.Metadata, sm)
			dto := &skills.UpdateSkillDTO{
				Description: &sm.Description,
				Content:     &sm.Content,
			}
			if md != nil {
				dto.Metadata = md
			}
			if err := skills.ValidateUpdateSkill(*dto, maxContentSize); err != nil {
				return counts, err
			}
			files, replace := SkillFiles(sm.Files)
			var err error
			if replace {
				_, err = s.skillsRepo.UpdateWithFiles(ctx, cur.ID, dto, files)
			} else {
				_, err = s.skillsRepo.Update(ctx, cur.ID, dto)
			}
			if err != nil {
				return counts, err
			}
			counts.Updated++
			continue
		}

		md := mergeSkillMetadata(nil, sm)
		if err := skills.ValidateCreateSkill(skills.CreateSkillDTO{
			Name:        sm.Name,
			Description: sm.Description,
			Content:     sm.Content,
		}, maxContentSize); err != nil {
			return counts, err
		}

		if provenance != nil {
			if md == nil {
				md = &skills.SkillMetadata{}
			}
			// Install provenance is authoritative: a marketplace install's
			// created skills are stamped source=marketplace and its listing URL.
			md.Source = provenance.Source
			md.SourceURL = provenance.SourceURL
		}

		skill := &skills.Skill{
			Name:        sm.Name,
			Description: sm.Description,
			Content:     sm.Content,
			Metadata:    md,
			// nil ProjectID/OrgID = global scope
		}
		files, _ := SkillFiles(sm.Files)
		if err := s.skillsRepo.CreateWithFiles(ctx, skill, files); err != nil {
			return counts, err
		}
		counts.Created++
	}
	return counts, nil
}

// buildSeedObjectRequest constructs the CreateGraphObjectRequest for a seed
// object record. Status and Assignee are forwarded when non-empty.
func buildSeedObjectRequest(o SeedObjectRecord) graph.CreateGraphObjectRequest {
	item := graph.CreateGraphObjectRequest{
		Type:       o.Type,
		Key:        &o.Key,
		Properties: o.Properties,
		Labels:     o.Labels,
	}
	if o.Name != "" {
		item.Name = &o.Name
	}
	if o.Status != "" {
		item.Status = &o.Status
	}
	if o.Assignee != "" {
		item.Assignee = &o.Assignee
	}
	return item
}

// applySeed materializes seed graph objects and relationships. Both are
// best-effort: per-item failures and unresolvable relationship endpoints are
// counted as skipped rather than failing the apply. Objects use key-based
// upsert (CreateOrUpdate): identical objects are no-ops, differing objects get
// a new version.
func (s *Service) applySeed(ctx context.Context, projectID uuid.UUID, actorID *uuid.UUID, seed *SeedManifest) ApplyCounts {
	var counts ApplyCounts
	if seed == nil {
		return counts
	}

	// Objects — idempotent key-based upsert. Objects without a Key are skipped
	// (a key is required for upsert semantics; creating keyless duplicates on
	// re-apply is worse than skipping).
	for _, o := range seed.Objects {
		if o.Key == "" {
			s.log.Warn("seed object without key skipped", slog.String("type", o.Type))
			counts.Skipped++
			continue
		}
		item := buildSeedObjectRequest(o)

		_, created, err := s.graphSvc.CreateOrUpdate(ctx, projectID, &item, actorID)
		if err != nil {
			s.log.Warn("seed object upsert failed", slog.String("key", o.Key), logger.Error(err))
			counts.Skipped++
			continue
		}
		if created {
			counts.Created++
		} else {
			// CreateOrUpdate's bool distinguishes created vs not-created only:
			// an unchanged no-op and a genuine new-version update both report
			// false, so both count as "updated" here.
			counts.Updated++
		}
	}

	// Relationships (endpoints referenced by seed object keys)
	if len(seed.Relationships) > 0 {
		created, skipped := s.applySeedRelationships(ctx, projectID, actorID, seed.Relationships)
		counts.Created += created
		counts.Skipped += skipped
	}

	return counts
}

// applySeedRelationships resolves relationship endpoints by object key
// (optionally disambiguated by srcType/dstType) and bulk-creates them with
// Upsert semantics. Relationships whose src or dst key cannot be resolved are
// skipped (counted), never fatal.
func (s *Service) applySeedRelationships(ctx context.Context, projectID uuid.UUID, actorID *uuid.UUID, rels []SeedRelationshipRecord) (int, int) {
	created, skipped := 0, 0
	keyCache := map[string]*uuid.UUID{} // "type\x00key" → canonical object id
	keyOnlyWarned := false

	resolve := func(key, typ string) *uuid.UUID {
		if key == "" {
			return nil
		}
		cacheKey := typ + "\x00" + key
		if id, ok := keyCache[cacheKey]; ok {
			return id
		}
		params := graph.ListParams{
			ProjectID: projectID,
			Key:       &key,
			Limit:     1,
		}
		if typ != "" {
			// Type + key is unambiguous.
			params.Type = &typ
		} else if !keyOnlyWarned {
			// Fall back to key-only resolution, but warn once per apply.
			s.log.Warn("seed relationship endpoint without srcType/dstType; resolving by key only")
			keyOnlyWarned = true
		}
		objs, err := s.graphSvc.GetRepository().List(ctx, params)
		if err != nil || len(objs) == 0 {
			return nil
		}
		id := objs[0].CanonicalID
		keyCache[cacheKey] = &id
		return &id
	}

	var items []graph.CreateGraphRelationshipRequest
	for _, r := range rels {
		srcID := resolve(r.SrcKey, r.SrcType)
		dstID := resolve(r.DstKey, r.DstType)
		if srcID == nil || dstID == nil {
			skipped++
			continue
		}
		items = append(items, graph.CreateGraphRelationshipRequest{
			Type:       r.Type,
			SrcID:      *srcID,
			DstID:      *dstID,
			Properties: r.Properties,
			Upsert:     true, // idempotent create-or-skip on (type, src, dst)
		})
	}

	if len(items) > 0 {
		resp, err := s.graphSvc.BulkCreateRelationships(ctx, projectID, &graph.BulkCreateRelationshipsRequest{Items: items}, actorID)
		if err != nil {
			s.log.Warn("seed relationship bulk create failed", logger.Error(err))
			skipped += len(items)
		} else {
			created += resp.Success
			skipped += resp.Failed
		}
	}
	return created, skipped
}

// buildAgentDefinition converts an AgentManifest into a fresh
// agents.AgentDefinition for the CREATE path. Empty model Name means provider
// default. Visibility and dispatch mode fall back to the domain defaults when
// omitted in the manifest. Enabled defaults to true.
func buildAgentDefinition(m *AgentManifest, projectID string) (*agents.AgentDefinition, error) {
	visibility := agents.AgentVisibility(m.Visibility)
	if visibility == "" {
		visibility = agents.VisibilityProject
	}
	dispatchMode := agents.AgentDispatchMode(m.DispatchMode)
	if dispatchMode == "" {
		dispatchMode = agents.DispatchModeSync
	}

	// Write-path secret handling: a blueprint workspace config must never persist
	// a plaintext git token — it must use git_token_secret_ref. No existing config
	// on the create path, so a literal is rejected outright (#1844).
	if m.WorkspaceConfig != nil {
		if errs := sandbox.NormalizeSandboxConfigForWrite(m.WorkspaceConfig, nil); len(errs) > 0 {
			return nil, apperror.NewBadRequest(fmt.Sprintf("agent %q: workspace config rejected: %s", m.Name, strings.Join(errs, "; ")))
		}
	}

	def := &agents.AgentDefinition{
		ProjectID:      projectID,
		Name:           m.Name,
		Tools:          m.Tools,
		BannedTools:    m.BannedTools,
		Skills:         m.Skills,
		Enabled:        true,
		Visibility:     visibility,
		Config:         m.Config,
		SandboxConfig:  m.WorkspaceConfig,
		DispatchMode:   dispatchMode,
		MaxSteps:       m.MaxSteps,
		DefaultTimeout: m.DefaultTimeout,
	}
	def.DefaultQueue = m.DefaultQueue
	if def.DefaultQueue == "" {
		def.DefaultQueue = agents.DefaultQueueName
	}
	if m.IsDefault != nil {
		def.IsDefault = *m.IsDefault
	}
	if def.Tools == nil {
		def.Tools = []string{}
	}
	if def.BannedTools == nil {
		def.BannedTools = []string{}
	}
	if def.Skills == nil {
		def.Skills = []string{}
	}
	if m.Description != "" {
		def.Description = &m.Description
	}
	if m.SystemPrompt != "" {
		def.SystemPrompt = &m.SystemPrompt
	}
	if m.Model != nil {
		mc := &agents.ModelConfig{
			Name:           m.Model.Name,
			Temperature:    m.Model.Temperature,
			MaxTokens:      m.Model.MaxTokens,
			EnableThinking: m.Model.EnableThinking,
		}
		// Route the manifest reference through the same shared funnel the REST
		// and MCP write paths use (#1465), so a malformed model.name cannot be
		// persisted via a blueprint and only fail later at execution time. An
		// empty name means "use the provider default" and is allowed.
		if err := agents.NormalizeAgentModelConfig(mc); err != nil {
			return nil, apperror.NewBadRequest(fmt.Sprintf("agent %q: %v", m.Name, err))
		}
		def.Model = mc
	} else {
		// Empty ModelConfig.Name selects the provider default model.
		def.Model = &agents.ModelConfig{}
	}
	if len(m.ToolPolicies) > 0 {
		def.ToolPolicies = make(map[string]agents.ToolPolicy, len(m.ToolPolicies))
		for name, p := range m.ToolPolicies {
			def.ToolPolicies[name] = agents.ToolPolicy{
				Confirm: p.Confirm,
				Message: p.Message,
			}
		}
	}
	if ui := agentUIConfig(m.UI); ui != nil {
		def.UIConfig = ui
	}
	if err := applyWorkConfig(def, m); err != nil {
		return nil, err
	}
	// A manifest config is a definition write path: refuse the reserved root
	// here too, so a caller that builds a definition without going through
	// applyAgents cannot persist it. applyAgents pre-validates the whole list so
	// the failure happens before any write.
	if err := agents.ValidateObjectTypesAllowlist(def.ObjectTypes()); err != nil {
		return nil, apperror.NewBadRequest(fmt.Sprintf("agent %q: %s", m.Name, apperror.PublicMessage(err)))
	}
	return def, nil
}

// applyAgentManifestToExisting overwrites ONLY the manifest-driven fields on an
// existing agent definition for the UPDATE path. Everything not driven by the
// manifest — AutoLoadSkills, MaxSessionEvents, ACPConfig, ProductID, Enabled,
// ID, timestamps, and Name — is preserved untouched.
// Description/SystemPrompt/Visibility/DispatchMode are only set when
// the manifest provides a non-empty value (omitted = keep current); Tools,
// Skills, Config, SandboxConfig, IsDefault, MaxSteps, DefaultTimeout, and
// ToolPolicies are overwritten from the manifest. BannedTools is applied only
// when the manifest provides a non-empty list (preserve-when-omitted), so a
// user's manual banned-tool edits survive a re-apply that omits the field.
// Enabled is never set here.
func applyAgentManifestToExisting(def *agents.AgentDefinition, m *AgentManifest) error {
	if m.Description != "" {
		def.Description = &m.Description
	}
	if m.SystemPrompt != "" {
		def.SystemPrompt = &m.SystemPrompt
	}
	if m.Model != nil {
		mc := &agents.ModelConfig{
			Name:           m.Model.Name,
			Temperature:    m.Model.Temperature,
			MaxTokens:      m.Model.MaxTokens,
			EnableThinking: m.Model.EnableThinking,
		}
		// Reject a malformed manifest model.name before it reaches the
		// repository, mirroring the REST/MCP write paths (#1465).
		if err := agents.NormalizeAgentModelConfig(mc); err != nil {
			return apperror.NewBadRequest(fmt.Sprintf("agent %q: %v", m.Name, err))
		}
		def.Model = mc
	}
	def.Tools = m.Tools
	if def.Tools == nil {
		def.Tools = []string{}
	}
	if len(m.BannedTools) > 0 {
		def.BannedTools = m.BannedTools
	}
	def.Skills = m.Skills
	if def.Skills == nil {
		def.Skills = []string{}
	}
	if m.Visibility != "" {
		def.Visibility = agents.AgentVisibility(m.Visibility)
	}
	if m.DispatchMode != "" {
		def.DispatchMode = agents.AgentDispatchMode(m.DispatchMode)
	}
	if m.DefaultQueue != "" {
		def.DefaultQueue = m.DefaultQueue
	}
	// Optional pointer/map fields are applied only when the manifest provides
	// them; omitted means "keep current value" (preserve-when-omitted).
	if m.IsDefault != nil {
		def.IsDefault = *m.IsDefault
	}
	if m.MaxSteps != nil {
		def.MaxSteps = m.MaxSteps
	}
	if m.DefaultTimeout != nil {
		def.DefaultTimeout = m.DefaultTimeout
	}
	if m.Config != nil {
		def.Config = m.Config
	}
	// Validate the effective list (manifest config, or the preserved stored one
	// when the manifest omits config), so a legacy stored root cannot ride
	// through an unrelated re-apply. Matches the REST/MCP update paths.
	if err := agents.ValidateObjectTypesAllowlist(def.ObjectTypes()); err != nil {
		return apperror.NewBadRequest(fmt.Sprintf("agent %q: %s", m.Name, apperror.PublicMessage(err)))
	}
	if m.WorkspaceConfig != nil {
		// Write-path secret handling against the stored config: carry forward a
		// stored git token, restore placeholder echoes, and reject a newly-supplied
		// plaintext git token (#1844). def.SandboxConfig still holds the stored
		// value here (it has not been overwritten yet).
		if errs := sandbox.NormalizeSandboxConfigForWrite(m.WorkspaceConfig, def.SandboxConfig); len(errs) > 0 {
			return apperror.NewBadRequest(fmt.Sprintf("agent %q: workspace config rejected: %s", m.Name, strings.Join(errs, "; ")))
		}
		def.SandboxConfig = m.WorkspaceConfig
	}
	if len(m.ToolPolicies) > 0 {
		def.ToolPolicies = make(map[string]agents.ToolPolicy, len(m.ToolPolicies))
		for name, p := range m.ToolPolicies {
			def.ToolPolicies[name] = agents.ToolPolicy{
				Confirm: p.Confirm,
				Message: p.Message,
			}
		}
	}
	// UI is optional: applied only when the manifest carries a non-empty
	// icon/color; omitted = preserve the current ui_config.
	if ui := agentUIConfig(m.UI); ui != nil {
		def.UIConfig = ui
	}
	if err := applyWorkConfig(def, m); err != nil {
		return err
	}
	return nil
}

// applyWorkConfig unmarshals the manifest's raw workConfig map into the
// definition's typed agents.AgentWorkConfig. A nil/absent map is a no-op
// (preserve current value on update); a malformed map returns a BadRequest
// error naming the agent.
func applyWorkConfig(def *agents.AgentDefinition, m *AgentManifest) error {
	if m.WorkConfig == nil {
		return nil
	}
	raw, err := json.Marshal(m.WorkConfig)
	if err != nil {
		return apperror.NewBadRequest("invalid workConfig for agent " + m.Name)
	}
	if err := json.Unmarshal(raw, &def.WorkConfig); err != nil {
		return apperror.NewBadRequest("invalid workConfig for agent " + m.Name + ": " + err.Error())
	}
	return nil
}

// ensureRuntimeAgent creates-or-updates the runtime kb.agents row bound to the
// just-materialized definition when the manifest configures trigger behaviour
// (TriggerType, ReactionConfig, or CronSchedule). The runtime agent is what
// actually picks object-driven work up; the definition only describes it.
//
// The runtime agent uses the "agent-def:<defID>" strategy type (the pattern
// used elsewhere for runtime agents bound to a definition), stamps blueprint
// ownership into its config map, and defaults an empty trigger type to
// "reaction" (when a reaction config is present) or "schedule", and an empty
// cron schedule to the daily "0 0 * * *" default (the column is NOT NULL).
func (s *Service) ensureRuntimeAgent(ctx context.Context, projectID, blueprintID string, def *agents.AgentDefinition, m *AgentManifest) (*agents.Agent, error) {
	if m.TriggerType == "" && m.ReactionConfig == nil && m.CronSchedule == "" && len(def.WorkConfig.ObjectRules) == 0 {
		return nil, nil
	}

	// Work-pickup validation: a legacy work agent must declare a single object
	// type and a single pickup signal; a rules-based agent may declare multiple
	// types and derives its reaction config below.
	if err := agents.ValidateWorkPickupForDefinition(def, m.ReactionConfig); err != nil {
		return nil, apperror.NewBadRequest("invalid reactionConfig for agent " + m.Name + ": " + err.Error())
	}

	// The reaction config is a derived cache of the definition's rules: reuse
	// the one derivation the agents handler uses so a blueprint apply cannot
	// drop reviewer registration or the `updated` signal a review lane needs.
	hasRules := len(def.WorkConfig.ObjectRules) > 0
	reactionConfig := m.ReactionConfig
	derivedFromRules := false
	if reactionConfig == nil && hasRules {
		reactionConfig = agents.DeriveReactionConfig(def)
		derivedFromRules = reactionConfig != nil
	}

	triggerType := agents.AgentTriggerType(m.TriggerType)
	if triggerType == "" {
		if hasRules || reactionConfig != nil {
			triggerType = agents.TriggerTypeReaction
		} else {
			triggerType = agents.TriggerTypeSchedule
		}
	}
	cron := m.CronSchedule
	if cron == "" {
		cron = "0 0 * * *"
	}
	// Write-point guard (#354): the row below stores this cron verbatim and the
	// trigger service refuses a schedule it cannot parse, leaving an enabled
	// agent that never fires. Validate with the SAME validator the agents create
	// handler uses, before any read/write, so the blueprint apply path can never
	// persist a dead scheduled agent — including when the reaction trigger was
	// derived from objectRules rather than declared.
	if triggerType == agents.TriggerTypeSchedule {
		if err := agents.ValidateCronInterval(cron, agents.MinCronIntervalForConfig(m.Config, s.minCronInterval())); err != nil {
			return nil, apperror.NewBadRequest(fmt.Sprintf(
				"agent %q: invalid cronSchedule: %v (runtime agents use standard 5-field cron — minute hour day-of-month month day-of-week; a seconds field is not accepted)",
				m.Name, err))
		}
	}
	defID := def.ID

	existing, err := s.agentRepo.FindAgentByName(ctx, projectID, def.Name)
	if err != nil {
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	if existing != nil {
		// Ownership gate: adopt a pre-existing runtime agent only when it is
		// already stamped with this blueprint's ownership. A manual or
		// foreign-blueprint agent that merely shares the name (or even points
		// at the same definition) is never repurposed — hijacking it would
		// rebind its trigger config and later delete it on Unapply (mirroring
		// applyAgents' definition-ownership discipline).
		if bid, _ := existing.Config["sourceBlueprintId"].(string); bid != blueprintID {
			return nil, nil
		}

		row, err := s.stampRuntimeAgent(ctx, existing, blueprintID, defID, triggerType, reactionConfig, derivedFromRules, cron)
		if err == nil {
			return row, nil
		}
		if !pgutils.IsUniqueViolation(err) {
			return nil, apperror.NewDatabase("failed to update the runtime agent for blueprint apply", err)
		}
		// #789: the update lost the definition link to a row minted after this
		// blueprint row was orphaned (apply → definition deleted, FK set to
		// NULL → definition re-created through the agents API, which links a
		// runtime row of its own → re-apply). Recover exactly like the create
		// path: resolve the row that actually owns the link and gate the
		// manifest config on the same ownership stamp.
		winner, findErr := s.agentRepo.FindRuntimeAgentForDefinition(ctx, projectID, defID)
		if findErr != nil {
			return nil, apperror.NewDatabase("failed to resolve the runtime agent bound to the agent definition", findErr)
		}
		if winner == nil {
			// A unique violation with no winning row is an inconsistent bind
			// state; surface a legible conflict instead of ErrInternal.
			return nil, apperror.NewConflict(fmt.Sprintf(
				"agent %q: the agent definition link is held by another runtime agent that could not be resolved; remove the conflicting runtime agent and re-apply",
				m.Name))
		}
		if bid, _ := winner.Config["sourceBlueprintId"].(string); bid != blueprintID {
			// The winner belongs to another owner (a manual/API-created row or
			// another blueprint). Never repurpose it: writing this manifest's
			// config over it would rebind its trigger, and this blueprint's
			// Unapply would delete it. The definition keeps the winner's link
			// and the apply still succeeds, mirroring the create path.
			return nil, nil
		}
		return s.stampRuntimeAgent(ctx, winner, blueprintID, defID, triggerType, reactionConfig, derivedFromRules, cron)
	}

	agent := &agents.Agent{
		ProjectID:         projectID,
		Name:              def.Name,
		StrategyType:      "agent-def:" + def.ID,
		CronSchedule:      cron,
		Enabled:           true,
		TriggerType:       triggerType,
		ReactionConfig:    reactionConfig,
		AgentDefinitionID: &defID,
		Config:            map[string]any{"sourceBlueprintId": blueprintID},
	}
	// CreateRuntimeAgentForDefinition returns the winning row — the freshly
	// created candidate on success, or on a bind race the row that actually owns
	// the definition link. Apply the manifest config to that winner rather than
	// discarding it (mirroring syncDefinitionWorkTriggers' conflict branch):
	// without this, a create that lost a race would return a winner whose
	// triggerType/reactionConfig/enabled were silently never applied.
	winner, err := s.agentRepo.CreateRuntimeAgentForDefinition(ctx, agent)
	if err != nil {
		return nil, err
	}
	// Ownership gate (mirrors the existing-row branch above): when the create
	// lost a bind race, the winner is a row another binder already linked to
	// this definition. Never repurpose a row another blueprint owns — writing
	// this manifest's config over it would rebind its trigger and later make it
	// deletable by this blueprint's Unapply.
	if bid, _ := winner.Config["sourceBlueprintId"].(string); bid != blueprintID {
		return nil, nil
	}
	return s.stampRuntimeAgent(ctx, winner, blueprintID, defID, triggerType, reactionConfig, derivedFromRules, cron)
}

// stampRuntimeAgent applies the manifest's trigger configuration to row and
// persists it. The existing-row update, the create, and the #789 bind-race
// recovery all go through here so the three paths cannot drift on which fields
// the manifest owns.
func (s *Service) stampRuntimeAgent(ctx context.Context, row *agents.Agent, blueprintID, defID string, triggerType agents.AgentTriggerType, reactionConfig *agents.ReactionConfig, derivedFromRules bool, cron string) (*agents.Agent, error) {
	row.TriggerType = triggerType
	row.ReactionConfig = reactionConfig
	row.CronSchedule = cron
	row.Enabled = true
	row.StrategyType = "agent-def:" + defID
	row.AgentDefinitionID = &defID
	if row.Config == nil {
		row.Config = map[string]any{}
	}
	row.Config["sourceBlueprintId"] = blueprintID
	// Same marker syncDefinitionWorkTriggers writes: a config this apply
	// derived from the definition's rules may be cleared when those rules go,
	// while a manifest-declared config is left alone.
	agents.MarkReactionConfigDerived(row, derivedFromRules)
	return row, s.agentRepo.UpdateAgent(ctx, row)
}

// agentUIConfig marshals an AgentUIManifest into the opaque ui_config JSONB
// blob stored on agents.AgentDefinition.UIConfig. Returns nil when the block is
// absent or has no non-empty icon/color, so callers leave ui_config at the DB
// default '{}' (create) or preserve the existing value (update).
func agentUIConfig(ui *AgentUIManifest) json.RawMessage {
	if ui == nil {
		return nil
	}
	// Trim to match the web-UI editor semantics: whitespace-only values are
	// "not declared" rather than junk that would overwrite an existing
	// appearance on update.
	icon := strings.TrimSpace(ui.Icon)
	color := strings.TrimSpace(ui.Color)
	if icon == "" && color == "" {
		return nil
	}
	m := map[string]string{}
	if icon != "" {
		m["icon"] = icon
	}
	if color != "" {
		m["color"] = color
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return raw
}

// mergeSkillMetadata overlays a manifest's metadata onto a base record. On
// update the base is the skill's stored metadata, so every field the manifest
// does not name keeps its value: re-applying a blueprint must not erase
// provenance it never set (source, source_url, origin_id, pinned, the lifecycle
// state the curator maintains). On create the base is nil.
//
// Only the keys the manifest actually carries are overlaid — the frontmatter
// `metadata:` map plus the optional license / compatibility / allowed-tools
// fields. The opaque map is decoded through JSON into the typed record, so a
// nested or sequence value survives an import that does not understand it and
// an unknown key is ignored rather than fatal. Returns nil when the manifest
// describes nothing, which leaves an update's stored metadata untouched.
func mergeSkillMetadata(base *skills.SkillMetadata, sm SkillManifest) *skills.SkillMetadata {
	merged := map[string]any{}
	if base != nil {
		// base is our own record, so this round trip cannot fail on content.
		if raw, err := json.Marshal(base); err == nil {
			_ = json.Unmarshal(raw, &merged)
		}
	}
	for k, v := range sm.Metadata {
		merged[k] = v
	}
	if sm.License != "" {
		merged["license"] = sm.License
	}
	if sm.Compatibility != "" {
		merged["compatibility"] = sm.Compatibility
	}
	if len(sm.AllowedTools) > 0 {
		merged["allowed_tools"] = append([]string(nil), sm.AllowedTools...)
	}
	if len(merged) == 0 {
		return nil
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return nil
	}
	var md skills.SkillMetadata
	if err := json.Unmarshal(raw, &md); err != nil {
		return nil
	}
	return &md
}

// isNotFound reports whether err is an apperror with the not_found code.
func isNotFound(err error) bool {
	appErr, ok := errors.AsType[*apperror.Error](err)
	return ok && appErr.Code == apperror.ErrNotFound.Code
}
