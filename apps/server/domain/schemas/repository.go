package schemas

import (
	"bytes"
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/emergent-company/emergent.memory/pkg/schemanorm"
	"github.com/emergent-company/emergent.memory/pkg/typeretirement"
)

// Repository handles database operations for schemas
type Repository struct {
	db  bun.IDB
	log *slog.Logger
	// typeTrees memoises the resolved type tree per project. It is a value, so
	// a Repository built as a literal still works; the map is created on first
	// store.
	typeTrees typeTreeCache
}

// NewRepository creates a new schemas repository
func NewRepository(db bun.IDB, log *slog.Logger) *Repository {
	return &Repository{
		db:  db,
		log: log.With(logger.Scope("schemas.repo")),
	}
}

// GetCompiledTypesByProject returns compiled object and relationship types for a project.
// Project-assigned packs are compiled ordered by install date ascending, so a later
// install of the same type name shadows an earlier one.
func (r *Repository) GetCompiledTypesByProject(ctx context.Context, projectID string) (*CompiledTypesResponse, error) {
	response := &CompiledTypesResponse{
		Root:              compiledRootType(),
		ObjectTypes:       []ObjectTypeSchema{},
		RelationshipTypes: []RelationshipTypeSchema{},
	}

	// Track seen type names; later installs override earlier ones (mark earlier as shadowed)
	seenObjIdx := map[string]int{} // typeName → index in response.ObjectTypes
	// For relationships, the key is "name|sourceType|targetType" because the same relationship
	// name can legitimately appear multiple times with different source/target type pairs.
	// Cross-pack shadowing only applies to the exact same (name, source, target) triple.
	seenRelIdx := map[string]int{} // "name|sourceType|targetType" → index in response.RelationshipTypes

	// Get all active schemas for the project, ordered by install date ascending
	// (so later installs have higher priority; shadowing detected by seeing a name twice)
	var projectPacks []ProjectMemorySchema
	err := r.db.NewSelect().
		Model(&projectPacks).
		Relation("MemorySchema").
		Where("ptp.project_id = ?", projectID).
		Where("ptp.active = true").
		Where("ptp.removed_at IS NULL").
		Order("ptp.installed_at ASC").
		Order("ptp.created_at ASC").
		Order("ptp.id ASC").
		Scan(ctx)
	if err != nil {
		r.log.Error("failed to get project schemas", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	// Compile types from all active packs
	for _, pp := range projectPacks {
		if pp.MemorySchema == nil {
			continue
		}
		r.compilePack(pp.MemorySchema, response, seenObjIdx, seenRelIdx)
	}

	// A type authored in the project's own registry has no pack to declare it,
	// so the pack walk above never reaches it and this view disagreed with the
	// extraction read about the project's offered set (#1645): extraction offers
	// an authored type and this read did not, so object forms and type pickers
	// could not resolve its properties while extraction wrote objects of it. Add
	// those rows before the retirement filter and the tree resolution, the same
	// place the projected rows are added, so a parent edge and inherited
	// properties resolve.
	if err := r.addProjectAuthoredTypes(ctx, projectID, response, seenObjIdx); err != nil {
		return nil, err
	}

	// A type the project's registry holds only because a descendant needed its
	// ancestor chain has no pack to declare it, so the pack walk above never
	// reaches it. Add those rows before the retirement filter and the tree
	// resolution: the filter must be able to hide one, and a descendant's
	// Ancestors must walk through it (task 4.7, design D3/D5).
	if err := r.addProjectedAncestors(ctx, projectID, response, seenObjIdx); err != nil {
		return nil, err
	}

	// A retired type is still declared by the pack that contributes it, because
	// retirement archives the registry row and leaves the pack's JSON alone. The
	// pack declaration must not re-offer what an operator retired (#1327), so the
	// declared names a retirement still hides are dropped from the compiled view.
	// Filtering before applyTypeTree also keeps the derived hierarchy from
	// resolving against types this view no longer offers.
	if err := r.dropRetiredObjectTypes(ctx, projectID, response); err != nil {
		return nil, err
	}

	r.applyTypeTree(ctx, projectID, response)

	// A pack installed before #1515 still declares the reserved root, because a
	// stored pack is not rewritten and the write-time guard (reserved_root_
	// declaration.go) only refuses new declarations. The root is implicit and
	// its catalogue definition is carried separately as Root, so it is not an
	// installed compiled type: every compiled read below
	// (the Schema page, the agent/board type pickers, the object preview) would
	// otherwise offer the reserved root as an ordinary selectable type, and a
	// picker that writes an allowlist then sends it back to a write that refuses
	// it (agents.ValidateObjectTypesAllowlist, #1570). Drop it after the tree has
	// resolved, so the ancestry and the resolved property set of every real type
	// are unchanged and only the entry the view offers goes away.
	response.ObjectTypes = dropReservedRootObjectType(response.ObjectTypes)

	return response, nil
}

// compiledRootType builds the compiled view's implicit-root descriptor from the
// shipped catalogue. The root has no registry row, so it does not come from the
// project's packs; it is always the catalogue's own Thing declaration. A
// catalogue load failure omits the descriptor rather than failing every
// compiled-types read — readers then fall back to their previous behaviour.
func compiledRootType() *RootTypeSchema {
	cat, err := catalog.Load()
	if err != nil {
		return nil
	}
	for _, t := range cat.Types {
		if t.Name != RootTypeName {
			continue
		}
		root := &RootTypeSchema{
			Name:        t.Name,
			Label:       t.Label,
			Description: t.Description,
			Required:    append([]string(nil), t.Required...),
		}
		if len(t.Properties) > 0 {
			if raw, err := json.Marshal(t.Properties); err == nil {
				root.Properties = raw
			}
		}
		if len(t.UI) > 0 {
			if raw, err := json.Marshal(t.UI); err == nil {
				root.UI = raw
			}
		}
		return root
	}
	return nil
}

// dropReservedRootObjectType removes the reserved root from the compiled object
// types. It is the read-side half of the rule the write paths enforce: the root
// is implicit in every project, is not installable and cannot be created
// (ValidateCreateTypeName) or named in an object-type allowlist
// (agents.ValidateObjectTypesAllowlist), so a compiled view must not offer it.
//
// A stale declaration arrives from a pack installed before #1515. The
// reconciliation pass removes both halves of that state (the stored declaration,
// through the ordinary pack update, and the registry row it materialised) —
// object-type-hierarchy task 2.14 — but this filter stays: a compiled view is
// derived from stored packs, and a read must not depend on a backfill having
// run. It is the read-side guard, not a substitute for converging the state.
//
// Matching is the exact reserved spelling modulo surrounding space, the same
// rule as the write refusal. Case is deliberately NOT folded: a live project
// type spelled differently from the root only in case (design D3/D8, task 2.10)
// is a type of its own, and hiding it would remove a legitimate picker entry.
func dropReservedRootObjectType(objectTypes []ObjectTypeSchema) []ObjectTypeSchema {
	kept := objectTypes[:0]
	for _, objectType := range objectTypes {
		if strings.TrimSpace(objectType.Name) == RootTypeName {
			continue
		}
		kept = append(kept, objectType)
	}
	return kept
}

// registryTypeRow is one live kb.project_object_schema_registry row as the
// compiled read consumes it: a name, the parent edge the tree resolver walks and
// the stored JSON Schema definition.
type registryTypeRow struct {
	TypeName   string          `bun:"type_name"`
	ParentType *string         `bun:"parent_type"`
	JSONSchema json.RawMessage `bun:"json_schema"`
}

// addProjectAuthoredTypes appends the project's live project-authored registry
// rows to the compiled view. The registry create path stores an authored type as
// source 'custom' with no schema_id and projected false
// (schemaregistry.Repository.CreateType), so no pack declares it and the pack
// walk never reaches it. Extraction already offers those rows
// (extraction.MemorySchemaProvider.GetProjectSchemas, #1588), and the compiled
// view is what object forms, type pickers and citation metadata read, so the
// two reads must agree about the project's offered set (#1645).
//
// The predicates mirror the extraction read exactly: a live, unprojected custom
// row that is enabled. A pack-contributed row (schema_id set) is not read here —
// the assigned pack declares it and the pack walk already has it — and a
// projected row is scaffolding, read by addProjectedAncestors instead. `enabled`
// filters the offer on both reads: a type an operator switched off is not
// offered anywhere.
func (r *Repository) addProjectAuthoredTypes(ctx context.Context, projectID string, response *CompiledTypesResponse, seenObjIdx map[string]int) error {
	var rows []registryTypeRow
	if err := r.db.NewRaw(`
		SELECT type_name, parent_type, json_schema
		FROM kb.project_object_schema_registry
		WHERE project_id = ?
		  AND source = 'custom'
		  AND schema_id IS NULL
		  AND superseded_at IS NULL
		  AND enabled = true
		  AND projected = false
		ORDER BY type_name
	`, projectID).Scan(ctx, &rows); err != nil {
		r.log.Error("failed to read project-authored types", logger.Error(err))
		return apperror.NewDatabase("read project-authored types", err)
	}
	appendRegistryRows(rows, false, response, seenObjIdx)
	return nil
}

// addProjectedAncestors appends the project's live projected registry rows to the
// compiled view, so an ancestor materialised only to make a descendant's chain
// resolvable has a compiled entry of its own and is distinguishable from a type
// the project requested or authored (design D3, D5; task 4.7).
//
// A projected row is written when a write introduces a type whose parent resolves
// only in the shipped catalogue: the whole chain below the reserved root is
// materialised with source 'catalog', the catalogue definition and the planned
// parent. The catalogue path therefore has no projected row to read — #1515
// stopped the catalogue install declaring the root and the ancestors it does
// declare are pack declarations with projected = false — so this read matters on
// the paths that do write one: the discovery apply and a registry create/update.
//
// A name a pack declares is left to the pack: a declared type is never projected,
// and the pack's definition wins over the catalogue's copy of the same name
// (design D5). That is why a declared name is skipped rather than appended and
// shadowed — shadowing would drop the pack's entry from the resolver and let the
// projected copy answer for it.
//
// Only live rows are read (superseded_at IS NULL): a retired row is not a live
// type, so a projection retirement stamps cannot reappear here.
func (r *Repository) addProjectedAncestors(ctx context.Context, projectID string, response *CompiledTypesResponse, seenObjIdx map[string]int) error {
	var rows []registryTypeRow
	if err := r.db.NewRaw(`
		SELECT type_name, parent_type, json_schema
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND projected = true AND superseded_at IS NULL
		ORDER BY type_name
	`, projectID).Scan(ctx, &rows); err != nil {
		r.log.Error("failed to read projected ancestors", logger.Error(err))
		return apperror.NewDatabase("read projected ancestors", err)
	}
	appendRegistryRows(rows, true, response, seenObjIdx)
	return nil
}

// appendRegistryRows appends live registry rows the pack walk cannot reach to the
// compiled view. A name a pack declares is left to the pack: a pack declaration
// is never authored or projected, and the pack's definition wins over the
// registry's copy of the same name (design D5). That is why a declared name is
// skipped rather than appended and shadowed — shadowing would drop the pack's
// entry from the resolver and let the registry's copy answer for it. Matching is
// case-insensitive because the registry's uniqueness folds case, even though pack
// shadowing itself is exact-spelling.
//
// projected marks the entries it appends: a projection is ancestor scaffolding,
// not a declaration, and the response keeps the two distinguishable so a reader
// (and the parity gate) can compare offered sets on the same footing (design D5).
func appendRegistryRows(rows []registryTypeRow, projected bool, response *CompiledTypesResponse, seenObjIdx map[string]int) {
	declared := make(map[string]bool, len(seenObjIdx))
	for name := range seenObjIdx {
		declared[strings.ToLower(name)] = true
	}

	for _, row := range rows {
		typeName := strings.TrimSpace(row.TypeName)
		if typeName == "" {
			continue
		}
		folded := strings.ToLower(typeName)
		if declared[folded] {
			continue
		}
		declared[folded] = true
		seenObjIdx[typeName] = len(response.ObjectTypes)
		response.ObjectTypes = append(response.ObjectTypes, compiledEntryFromRegistryRow(typeName, row, projected))
	}
}

// compiledEntryFromRegistryRow converts one registry row into the compiled entry
// the registry reads append. The row's json_schema is the type's definition, so
// its properties and required list are whatever the row carries, and the parent
// comes from the column, not a "parent" key: the column is the edge the resolver
// walks (see LoadTypeTreeState).
func compiledEntryFromRegistryRow(typeName string, row registryTypeRow, projected bool) ObjectTypeSchema {
	entry := ObjectTypeSchema{Name: typeName, Projected: projected}
	if len(row.JSONSchema) > 0 {
		var def struct {
			Description string          `json:"description"`
			Properties  json.RawMessage `json:"properties"`
			Required    []string        `json:"required"`
		}
		if err := json.Unmarshal(row.JSONSchema, &def); err == nil {
			entry.Description = def.Description
			entry.Properties = def.Properties
			entry.Required = def.Required
		}
	}
	if row.ParentType != nil {
		entry.Parent = strings.TrimSpace(*row.ParentType)
	}
	return entry
}

// dropRetiredObjectTypes removes the compiled object types whose declared name a
// project retirement still hides. A name the project has declared live again is
// not hidden (pkg/typeretirement.HiddenNames), so re-creating a retired spelling
// through the write API keeps today's behaviour.
func (r *Repository) dropRetiredObjectTypes(ctx context.Context, projectID string, response *CompiledTypesResponse) error {
	hidden, err := typeretirement.HiddenNames(ctx, r.db, projectID)
	if err != nil {
		r.log.Error("failed to read retired type names", logger.Error(err))
		return apperror.NewDatabase("read retired type names", err)
	}
	response.ObjectTypes = filterRetiredObjectTypes(response.ObjectTypes, hidden)
	return nil
}

// filterRetiredObjectTypes keeps the compiled object types the project still
// offers. hidden is keyed by folded declared name (pkg/typeretirement.HiddenNames),
// so a declaration that differs from the retired spelling only in case is hidden
// as well — matching the registry's case-insensitive uniqueness.
func filterRetiredObjectTypes(objectTypes []ObjectTypeSchema, hidden map[string]string) []ObjectTypeSchema {
	if len(hidden) == 0 {
		return objectTypes
	}
	kept := objectTypes[:0]
	for _, objectType := range objectTypes {
		if _, retired := hidden[strings.ToLower(objectType.Name)]; retired {
			continue
		}
		kept = append(kept, objectType)
	}
	return kept
}

// applyTypeTree fills the resolved hierarchy on the compiled types. It never
// fails the read: the dark phase must not make an existing project's compiled
// types unreachable because a pack declares a chain the tree cannot resolve
// (the migration's tree assertion is the enforcement point). A resolver that
// cannot be built or applied is logged and leaves the derived fields unset,
// which reads exactly like the pre-change flat view.
func (r *Repository) applyTypeTree(ctx context.Context, projectID string, response *CompiledTypesResponse) {
	if len(response.ObjectTypes) == 0 {
		return
	}

	nodes := compileTypeNodes(response.ObjectTypes)
	fingerprint := typeSetFingerprint(nodes)
	generation, generationKnown := r.projectSchemaGeneration(ctx, projectID)

	if generationKnown {
		if cached, ok := r.typeTrees.get(projectID, generation, fingerprint); ok {
			if err := applyTypeInheritance(cached, response.ObjectTypes); err != nil {
				r.log.Warn("failed to apply cached compiled type tree",
					slog.String("projectId", projectID), logger.Error(err))
			}
			return
		}
	}

	resolver, err := NewTypeTreeResolver(nodes)
	if err != nil {
		r.log.Warn("failed to resolve compiled type tree",
			slog.String("projectId", projectID), logger.Error(err))
		return
	}
	if generationKnown {
		r.typeTrees.put(projectID, generation, fingerprint, resolver)
	}
	if err := applyTypeInheritance(resolver, response.ObjectTypes); err != nil {
		r.log.Warn("failed to apply compiled type tree",
			slog.String("projectId", projectID), logger.Error(err))
	}
}

// projectSchemaGeneration reads the project's schema generation counter, which
// is the cache key's invalidation half. A project row that cannot be read (a
// unit fixture with no project, or a database that is mid-migration) yields
// false, and the caller simply builds the resolver without caching it rather
// than failing the read.
func (r *Repository) projectSchemaGeneration(ctx context.Context, projectID string) (int64, bool) {
	var generation int64
	err := r.db.NewRaw("SELECT schema_generation FROM kb.projects WHERE id = ?", projectID).Scan(ctx, &generation)
	if err != nil {
		return 0, false
	}
	return generation, true
}

// compilePack compiles one graph schema pack's object and relationship types into
// the response, applying cross-pack shadowing.
func (r *Repository) compilePack(tp *GraphMemorySchema, response *CompiledTypesResponse, seenObjIdx, seenRelIdx map[string]int) {
	// Type-level UI config may be declared either inline per type (a "ui"
	// key inside the object type schema, as blueprint manifests write it)
	// or in the pack's top-level ui_configs map (typeName → {icon, color}),
	// which the schema registry surfaces today. Prefer the inline form and
	// fall back to ui_configs so both conventions reach the compiled view.
	uiConfigs := map[string]json.RawMessage{}
	if len(tp.UIConfigs) > 0 {
		if err := json.Unmarshal(tp.UIConfigs, &uiConfigs); err != nil {
			uiConfigs = map[string]json.RawMessage{}
			r.log.Warn("failed to parse ui_configs", logger.Error(err))
		}
	}

	// Parse object type schemas (supports both array and map storage formats)
	if len(tp.ObjectTypeSchemas) > 0 {
		objectTypes := parseObjectTypeSchemas(tp.ObjectTypeSchemas, tp.ID, tp.Name, tp.Version)
		if objectTypes == nil {
			r.log.Warn("failed to parse object type schemas",
				slog.String("packId", tp.ID))
		} else {
			applyUIConfigFallback(objectTypes, uiConfigs)
			for i := range objectTypes {
				if prevIdx, seen := seenObjIdx[objectTypes[i].Name]; seen {
					// Mark the earlier one as shadowed
					response.ObjectTypes[prevIdx].Shadowed = true
				}
				seenObjIdx[objectTypes[i].Name] = len(response.ObjectTypes)
				response.ObjectTypes = append(response.ObjectTypes, objectTypes[i])
			}
		}
	}

	// Parse relationship type schemas
	if len(tp.RelationshipTypeSchemas) > 0 {
		relTypes := parseRelationshipTypeSchemas(tp.RelationshipTypeSchemas, tp.ID, tp.Name, tp.Version)
		if relTypes == nil {
			r.log.Warn("failed to parse relationship type schemas",
				slog.String("packId", tp.ID))
		} else {
			for i := range relTypes {
				relKey := relTypes[i].Name + "|" + relTypes[i].SourceType + "|" + relTypes[i].TargetType
				if prevIdx, seen := seenRelIdx[relKey]; seen {
					response.RelationshipTypes[prevIdx].Shadowed = true
				}
				seenRelIdx[relKey] = len(response.RelationshipTypes)
				response.RelationshipTypes = append(response.RelationshipTypes, relTypes[i])
			}
		}
	}
}

// applyUIConfigFallback fills each object type's ui metadata and description from
// the pack's top-level ui_configs map (typeName → {icon, color, description}) when
// the type declares none of its own. ui_configs entries whose raw value is a JSON
// null are treated as absent.
//
// The description fallback is what makes an already-installed pack serve type
// descriptions: discovery runs before #1806 wrote a description into ui_configs
// but not into the object definition, and a pack is not re-generated to pick up
// the fix. The compiled view is the read every consumer goes through, so the
// definition's own description still wins when it has one.
func applyUIConfigFallback(objectTypes []ObjectTypeSchema, uiConfigs map[string]json.RawMessage) {
	for i := range objectTypes {
		cfg, ok := uiConfigs[objectTypes[i].Name]
		if !ok || isNullJSON(cfg) {
			continue
		}
		if len(objectTypes[i].UI) == 0 {
			objectTypes[i].UI = cfg
		}
		if objectTypes[i].Description == "" {
			var meta struct {
				Description string `json:"description"`
			}
			if err := json.Unmarshal(cfg, &meta); err == nil {
				objectTypes[i].Description = strings.TrimSpace(meta.Description)
			}
		}
	}
}

// isNullJSON reports whether raw is the JSON literal null, ignoring surrounding
// whitespace. An explicit "ui": null must be treated as absent so it neither
// blocks the ui_configs fallback nor leaks "ui":null into the compiled output.
func isNullJSON(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// GetAvailablePacks returns schemas available for a project to install.
// Only returns schemas owned by this project that are not yet installed.
//
// Deprecated schemas are excluded: this catalog is a picker (GET
// /api/schemas/projects/:id/available, the schema-list-available tool and the
// CLI blueprint applier all install from it), so offering a retired pack here
// would invite new installs of something the registry has withdrawn. Installed
// packs stay visible through GetInstalledPacks regardless of deprecation, so a
// project that already uses a pack does not lose sight of it (#24).
func (r *Repository) GetAvailablePacks(ctx context.Context, projectID string) ([]MemorySchemaListItem, error) {
	// Get IDs of packs already installed for this project
	var installedIDs []string
	err := r.db.NewSelect().
		Model((*ProjectMemorySchema)(nil)).
		Column("schema_id").
		Where("project_id = ?", projectID).
		Scan(ctx, &installedIDs)
	if err != nil {
		r.log.Error("failed to get installed pack IDs", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	// Get packs not installed for this project, scoped to project
	var packs []MemorySchemaListItem
	q := r.db.NewSelect().
		Model((*GraphMemorySchema)(nil)).
		Column("id", "name", "version", "description", "author")

	if len(installedIDs) > 0 {
		q = q.Where("id NOT IN (?)", bun.In(installedIDs))
	}

	q = q.Where("project_id = ?", projectID)
	// Retired packs are not installable candidates (#24).
	q = q.Where("deprecated_at IS NULL")

	err = q.Order("name ASC").Scan(ctx, &packs)
	if err != nil {
		r.log.Error("failed to get available packs", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	if packs == nil {
		return []MemorySchemaListItem{}, nil
	}
	return packs, nil
}

// ListSchemaPacks returns the schema catalog strictly scoped to a project —
// only rows whose project_id equals projectID. Rows with a NULL project_id
// (builtin/shared schemas) are never returned; they surface only through the
// installed-packs join. This mirrors the MCP schema-list tool so REST consumers
// can bypass the MCP handshake. Rows are ordered by updated_at DESC and
// paginated; total ignores limit/offset.
func (r *Repository) ListSchemaPacks(ctx context.Context, projectID, search string, limit, offset int, includeDeprecated bool) ([]SchemaListInfo, int, error) {
	if projectID == "" {
		return nil, 0, apperror.NewBadRequest("projectId is required")
	}

	rows := make([]SchemaListInfo, 0)
	q := r.db.NewSelect().
		TableExpr("kb.graph_schemas").
		Column("id", "name", "version", "description", "project_id", "source", "created_at", "updated_at").
		Where("project_id = ?", projectID)
	if search != "" {
		q = q.Where("name ILIKE ? OR description ILIKE ?", "%"+search+"%", "%"+search+"%")
	}
	if !includeDeprecated {
		q = q.Where("deprecated_at IS NULL")
	}
	if err := q.Order("updated_at DESC").Limit(limit).Offset(offset).Scan(ctx, &rows); err != nil {
		r.log.Error("failed to list schema packs", logger.Error(err))
		return nil, 0, apperror.NewInternal("failed to list schema packs", err)
	}

	var total int
	countQ := r.db.NewSelect().
		TableExpr("kb.graph_schemas").
		Where("project_id = ?", projectID)
	if search != "" {
		countQ = countQ.Where("name ILIKE ? OR description ILIKE ?", "%"+search+"%", "%"+search+"%")
	}
	if !includeDeprecated {
		countQ = countQ.Where("deprecated_at IS NULL")
	}
	if err := countQ.ColumnExpr("COUNT(*)").Scan(ctx, &total); err != nil {
		r.log.Warn("failed to count schema packs", logger.Error(err))
		total = len(rows)
	}

	return rows, total, nil
}

// GetInstalledPacks returns schemas installed for a project
func (r *Repository) GetInstalledPacks(ctx context.Context, projectID string) ([]InstalledSchemaItem, error) {
	var results []struct {
		ID                string                 `bun:"id"`
		SchemaID          string                 `bun:"schema_id"`
		Name              string                 `bun:"name"`
		Version           string                 `bun:"version"`
		Description       *string                `bun:"description"`
		Active            bool                   `bun:"active"`
		InstalledAt       time.Time              `bun:"installed_at"`
		Customizations    map[string]interface{} `bun:"customizations,type:jsonb"`
		ExtractionPrompts json.RawMessage        `bun:"extraction_prompts,type:jsonb"`
	}

	err := r.db.NewRaw(`
		SELECT ptp.id, ptp.schema_id, gtp.name, gtp.version, gtp.description,
			   ptp.active, ptp.installed_at, ptp.customizations, gtp.extraction_prompts
		FROM kb.project_schemas ptp
		JOIN kb.graph_schemas gtp ON gtp.id = ptp.schema_id
		WHERE ptp.project_id = ?
		  AND ptp.removed_at IS NULL
		ORDER BY ptp.installed_at DESC
	`, projectID).Scan(ctx, &results)
	if err != nil {
		r.log.Error("failed to get installed packs", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	packs := make([]InstalledSchemaItem, len(results))
	for i, r := range results {
		packs[i] = InstalledSchemaItem{
			ID:                r.ID,
			SchemaID:          r.SchemaID,
			Name:              r.Name,
			Version:           r.Version,
			Description:       r.Description,
			Active:            r.Active,
			InstalledAt:       r.InstalledAt,
			Customizations:    r.Customizations,
			ExtractionPrompts: r.ExtractionPrompts,
		}
	}
	return packs, nil
}

// GetAssignmentHistory returns all schema assignments for a project (including removed ones).
func (r *Repository) GetAssignmentHistory(ctx context.Context, projectID string) ([]SchemaHistoryItem, error) {
	var results []struct {
		ID          string     `bun:"id"`
		SchemaID    string     `bun:"schema_id"`
		Name        string     `bun:"name"`
		Version     string     `bun:"version"`
		Active      bool       `bun:"active"`
		InstalledAt time.Time  `bun:"installed_at"`
		RemovedAt   *time.Time `bun:"removed_at"`
	}

	err := r.db.NewRaw(`
		SELECT ptp.id, ptp.schema_id, gtp.name, gtp.version, ptp.active,
			   ptp.installed_at, ptp.removed_at
		FROM kb.project_schemas ptp
		JOIN kb.graph_schemas gtp ON gtp.id = ptp.schema_id
		WHERE ptp.project_id = ?
		ORDER BY ptp.installed_at DESC
	`, projectID).Scan(ctx, &results)
	if err != nil {
		r.log.Error("failed to get assignment history", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	items := make([]SchemaHistoryItem, len(results))
	for i, r := range results {
		items[i] = SchemaHistoryItem{
			ID:          r.ID,
			SchemaID:    r.SchemaID,
			Name:        r.Name,
			Version:     r.Version,
			Active:      r.Active,
			InstalledAt: r.InstalledAt,
			RemovedAt:   r.RemovedAt,
		}
	}
	return items, nil
}

// packClaimRow is one joined row of kb.blueprint_pack_claims with its pack and
// applied-blueprint metadata. Each (pack, blueprint) pair is one row.
type packClaimRow struct {
	SchemaID         string `bun:"schema_id"`
	Name             string `bun:"name"`
	Version          string `bun:"version"`
	BlueprintID      string `bun:"blueprint_id"`
	BlueprintName    string `bun:"blueprint_name"`
	BlueprintVersion string `bun:"blueprint_version"`
}

// groupPackClaims folds joined rows into pack-centric claims, preserving the
// input row order (the query orders by pack name ASC, blueprint name ASC).
// The returned slice is non-nil so an empty result marshals to JSON [].
func groupPackClaims(rows []packClaimRow) []PackBlueprintClaim {
	claims := make([]PackBlueprintClaim, 0, len(rows))
	idxBySchema := make(map[string]int, len(rows))
	for _, row := range rows {
		idx, ok := idxBySchema[row.SchemaID]
		if !ok {
			claims = append(claims, PackBlueprintClaim{
				SchemaID:   row.SchemaID,
				Name:       row.Name,
				Version:    row.Version,
				Blueprints: []ClaimingBlueprint{},
			})
			idx = len(claims) - 1
			idxBySchema[row.SchemaID] = idx
		}
		claims[idx].Blueprints = append(claims[idx].Blueprints, ClaimingBlueprint{
			BlueprintID: row.BlueprintID,
			Name:        row.BlueprintName,
			Version:     row.BlueprintVersion,
		})
	}
	return claims
}

// ListPackClaims returns, for a project, the mapping between compiled schema
// packs and the applied blueprints that claim them. Only packs with at least
// one applied blueprint claim are returned, ordered by pack name then blueprint
// name. Returns an empty (non-nil) slice when there are no claims.
func (r *Repository) ListPackClaims(ctx context.Context, projectID string) ([]PackBlueprintClaim, error) {
	var rows []packClaimRow
	err := r.db.NewRaw(`
		SELECT bpc.schema_id, gs.name, gs.version,
		       bpa.blueprint_id, bp.name AS blueprint_name, bpa.version AS blueprint_version
		FROM kb.blueprint_pack_claims bpc
		JOIN kb.graph_schemas gs ON gs.id = bpc.schema_id
		JOIN kb.blueprint_applications bpa
		     ON bpa.blueprint_id = bpc.blueprint_id AND bpa.project_id = bpc.project_id
		JOIN kb.blueprints bp ON bp.id = bpa.blueprint_id
		WHERE bpc.project_id = ?
		  AND bpa.status = 'applied'
		ORDER BY gs.name ASC, bp.name ASC
	`, projectID).Scan(ctx, &rows)
	if err != nil {
		r.log.Error("failed to list pack claims", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	return groupPackClaims(rows), nil
}

// PreviewMerge computes a read-only merge preview for one or more incoming
// packs against the project's object-type registry. It never writes: no
// registry rows, assignments, or packs are changed.
//
// For every incoming type name that already exists in the project, a conflict
// is reported unless the existing registry row is owned by a schema with the
// same name as the incoming pack (a same-pack re-apply/update is not a
// collision). A manual registry row with no schema_id still collides; its
// existing schema name/version are simply empty.
//
// The same rule applies WITHIN one request: two packs in the same blueprint
// declaring the same type name is a collision even before either is installed,
// so the second pack's declaration is reported against the first.
func (r *Repository) PreviewMerge(ctx context.Context, projectID string, packs []MergePreviewPack) (*MergePreviewResult, error) {
	result := &MergePreviewResult{Conflicts: []MergePreviewConflict{}}

	// claimed records, per type name, which pack in THIS request declared it
	// first. Two packs in one blueprint declaring the same type collide even on
	// a first install (nothing is registered yet), so the intra-manifest check
	// must not depend on the registry.
	type incomingClaim struct {
		pack   string
		schema json.RawMessage
	}
	claimed := map[string]incomingClaim{}

	for _, pack := range packs {
		typeMap, err := parseIncomingObjectTypesStrict(pack.GetObjectTypes())
		if err != nil {
			return nil, err
		}

		for typeName, incomingSchema := range typeMap {
			if prior, ok := claimed[typeName]; ok && prior.pack != pack.Name {
				conflict := MergePreviewConflict{
					TypeName:           typeName,
					IncomingPackName:   pack.Name,
					ExistingSchema:     prior.schema,
					ExistingSchemaName: prior.pack,
					IncomingSchema:     incomingSchema,
				}
				if merged, added, propConflicts, mergeErr := mergeSchemas(prior.schema, incomingSchema); mergeErr == nil {
					conflict.MergedSchema = merged
					sort.Strings(added)
					sort.Slice(propConflicts, func(i, j int) bool {
						return propConflicts[i].Property < propConflicts[j].Property
					})
					conflict.AddedProperties = added
					conflict.ConflictingProperties = propConflicts
				}
				result.Conflicts = append(result.Conflicts, conflict)
				continue
			}
			claimed[typeName] = incomingClaim{pack: pack.Name, schema: incomingSchema}

			var row struct {
				JSONSchema     json.RawMessage `bun:"json_schema"`
				SchemaID       *string         `bun:"schema_id"`
				SchemaName     *string         `bun:"schema_name"`
				SchemaVersion  *string         `bun:"schema_version"`
				OwnerProjectID *string         `bun:"owner_project_id"`
			}
			err := r.db.NewRaw(`
				SELECT por.json_schema,
				       por.schema_id,
				       gs.name AS schema_name,
				       gs.version AS schema_version,
				       gs.project_id AS owner_project_id
				FROM kb.project_object_schema_registry por
				LEFT JOIN kb.graph_schemas gs ON gs.id = por.schema_id
				WHERE por.project_id = ? AND lower(por.type_name) = lower(?)
				  AND por.superseded_at IS NULL
				LIMIT 1
			`, projectID, typeName).Scan(ctx, &row)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				r.log.Error("failed to read registry row for merge preview", logger.Error(err))
				return nil, apperror.NewDatabase("preview merge: read schema registry", err)
			}

			// Same pack re-applied (possibly a new version) in the same scope: not
			// a collision. A cross-scope same-name pack (a project-scoped copy of a
			// builtin, or vice versa) is a fork and must be reported (#338).
			sameName := row.SchemaName != nil && *row.SchemaName == pack.Name
			sameScope := samePackScope(row.OwnerProjectID, pack.Source)
			if sameName && sameScope {
				continue
			}

			conflict := MergePreviewConflict{
				TypeName:         typeName,
				IncomingPackName: pack.Name,
				ExistingSchema:   row.JSONSchema,
				IncomingSchema:   incomingSchema,
			}
			if row.SchemaID != nil {
				conflict.ExistingSchemaID = *row.SchemaID
			}
			if row.SchemaName != nil {
				conflict.ExistingSchemaName = *row.SchemaName
			}
			if row.SchemaVersion != nil {
				conflict.ExistingSchemaVersion = *row.SchemaVersion
			}

			merged, added, propConflicts, mergeErr := mergeSchemas(row.JSONSchema, incomingSchema)
			if mergeErr != nil {
				r.log.Warn("failed to merge schemas for preview",
					slog.String("typeName", typeName),
					logger.Error(mergeErr))
			} else {
				conflict.MergedSchema = merged
			}
			// Sort property lists so the preview is deterministic — mergeSchemas
			// iterates maps, whose order is random.
			sort.Strings(added)
			sort.Slice(propConflicts, func(i, j int) bool {
				return propConflicts[i].Property < propConflicts[j].Property
			})
			conflict.AddedProperties = added
			conflict.ConflictingProperties = propConflicts

			result.Conflicts = append(result.Conflicts, conflict)
		}
	}

	sort.Slice(result.Conflicts, func(i, j int) bool {
		if result.Conflicts[i].TypeName != result.Conflicts[j].TypeName {
			return result.Conflicts[i].TypeName < result.Conflicts[j].TypeName
		}
		return result.Conflicts[i].IncomingPackName < result.Conflicts[j].IncomingPackName
	})
	result.RequiresMerge = len(result.Conflicts) > 0
	return result, nil
}

// MigrateTypes renames object/edge types and/or property keys across live graph data.
// When req.DryRun is true the transaction is rolled back after counting affected rows.
func (r *Repository) MigrateTypes(ctx context.Context, projectID string, req *MigrateRequest) (*MigrateResponse, error) {
	resp := &MigrateResponse{DryRun: req.DryRun}

	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Process type renames
		for _, tr := range req.TypeRenames {
			// Update kb.graph_objects.type
			var objCount int
			err := tx.NewRaw(`
				WITH updated AS (
					UPDATE kb.graph_objects
					SET type = ?, updated_at = NOW()
					WHERE project_id = ? AND type = ?
					RETURNING 1
				) SELECT COUNT(*) FROM updated
			`, tr.To, projectID, tr.From).Scan(ctx, &objCount)
			if err != nil {
				return fmt.Errorf("rename type %s objects: %w", tr.From, err)
			}

			// Update kb.graph_relationships.type
			var edgeCount int
			err = tx.NewRaw(`
				WITH updated AS (
					UPDATE kb.graph_relationships
					SET type = ?
					WHERE project_id = ? AND type = ?
					RETURNING 1
				) SELECT COUNT(*) FROM updated
			`, tr.To, projectID, tr.From).Scan(ctx, &edgeCount)
			if err != nil {
				return fmt.Errorf("rename type %s edges: %w", tr.From, err)
			}

			resp.TypeRenameResults = append(resp.TypeRenameResults, TypeRenameResult{
				From:            tr.From,
				To:              tr.To,
				ObjectsAffected: objCount,
				EdgesAffected:   edgeCount,
			})
		}

		// Process property renames
		for _, pr := range req.PropertyRenames {
			var objCount int
			err := tx.NewRaw(`
				WITH updated AS (
					UPDATE kb.graph_objects
					SET properties = (properties - ?) || jsonb_build_object(?, properties->?),
					    updated_at = NOW()
					WHERE project_id = ? AND type = ? AND properties->? IS NOT NULL
					RETURNING 1
				) SELECT COUNT(*) FROM updated
			`, pr.From, pr.To, pr.From, projectID, pr.TypeName, pr.From).Scan(ctx, &objCount)
			if err != nil {
				return fmt.Errorf("rename property %s.%s: %w", pr.TypeName, pr.From, err)
			}

			resp.PropertyRenameResults = append(resp.PropertyRenameResults, PropertyRenameResult{
				TypeName:        pr.TypeName,
				From:            pr.From,
				To:              pr.To,
				ObjectsAffected: objCount,
			})
		}

		if req.DryRun {
			return fmt.Errorf("dry_run_rollback")
		}
		return nil
	})

	if err != nil && err.Error() == "dry_run_rollback" {
		return resp, nil
	}
	if err != nil {
		r.log.Error("failed to migrate types", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	return resp, nil
}

// AssignPack assigns a schema to a project
func (r *Repository) AssignPack(ctx context.Context, projectID, userID string, req *AssignPackRequest) (*ProjectMemorySchema, error) {
	// Check if schema exists
	packExists, err := r.db.NewSelect().
		Model((*GraphMemorySchema)(nil)).
		Where("id = ?", req.SchemaID).
		Exists(ctx)
	if err != nil {
		r.log.Error("failed to check schema existence", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	if !packExists {
		return nil, apperror.ErrNotFound.WithMessage("schema not found")
	}

	// Check if already assigned (only non-removed assignments count)
	exists, err := r.db.NewSelect().
		Model((*ProjectMemorySchema)(nil)).
		Where("project_id = ?", projectID).
		Where("schema_id = ?", req.SchemaID).
		Where("removed_at IS NULL").
		Exists(ctx)
	if err != nil {
		r.log.Error("failed to check pack assignment", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	if exists {
		return nil, apperror.ErrBadRequest.WithMessage("schema already assigned to project")
	}

	assignment := &ProjectMemorySchema{
		ProjectID:   projectID,
		SchemaID:    req.SchemaID,
		Active:      true,
		InstalledAt: time.Now(),
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}

	_, err = r.db.NewInsert().Model(assignment).Returning("id").Exec(ctx)
	if err != nil {
		r.log.Error("failed to assign pack", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	return assignment, nil
}

// parseObjectTypeSchemas parses objectTypeSchemas JSON (array or map format) into
// a slice of ObjectTypeSchema, setting SchemaID/Name/Version on each entry.
// It delegates format detection to parseObjectTypeSchemasToMap, then extracts the
// label/description fields from each entry's raw JSON into the typed struct.
func parseObjectTypeSchemas(data json.RawMessage, packID, packName, packVersion string) []ObjectTypeSchema {
	typeMap := parseObjectTypeSchemasToMap(data)
	if typeMap == nil {
		return nil
	}

	result := make([]ObjectTypeSchema, 0, len(typeMap))
	for typeName, raw := range typeMap {
		var def struct {
			Parent            string          `json:"parent"`
			Label             string          `json:"label"`
			Description       string          `json:"description"`
			Properties        json.RawMessage `json:"properties"`
			Required          []string        `json:"required"`
			UI                json.RawMessage `json:"ui"`
			BoardEnabled      bool            `json:"boardEnabled"`
			AllowedStatuses   []string        `json:"allowedStatuses"`
			InitialStatus     string          `json:"initialStatus"`
			SkipEmbeddings    bool            `json:"skipEmbeddings"`
			SkipExtraction    bool            `json:"skipExtraction"`
			ExcludeFromSearch bool            `json:"excludeFromSearch"`
		}
		_ = json.Unmarshal(raw, &def)
		if isNullJSON(def.UI) {
			def.UI = nil
		}
		result = append(result, ObjectTypeSchema{
			Name:              typeName,
			Parent:            def.Parent,
			Label:             def.Label,
			Description:       def.Description,
			Properties:        def.Properties,
			Required:          def.Required,
			UI:                def.UI,
			SchemaID:          packID,
			SchemaName:        packName,
			SchemaVersion:     packVersion,
			BoardEnabled:      def.BoardEnabled,
			AllowedStatuses:   def.AllowedStatuses,
			InitialStatus:     def.InitialStatus,
			SkipEmbeddings:    def.SkipEmbeddings,
			SkipExtraction:    def.SkipExtraction,
			ExcludeFromSearch: def.ExcludeFromSearch,
		})
	}
	return result
}

// parseObjectTypeSchemasToMap converts the stored objectTypeSchemas JSON into a
// map of typeName → raw JSON schema, supporting both storage formats:
//
//   - Array format (user files): [{name, label, description, properties, ...}, ...]
//     The "properties" sub-object becomes the registered json_schema for each type.
//
//   - Map format (blueprint seeds): {typeName: {label, description, properties, ...}, ...}
func parseObjectTypeSchemasToMap(data json.RawMessage) map[string]json.RawMessage {
	return schemanorm.ObjectTypeSchemasToMap(data)
}

// previewObjectTypesShapeHint is the actionable half of the 400 returned when
// an incoming merge-preview pack's objectTypes value cannot be read.
const previewObjectTypesShapeHint = `objectTypes must be a JSON array of {"name","label","properties",...} objects or a JSON object mapping type names to schema objects, for example [{"name":"Person","properties":{"name":{"type":"string"}}}]`

func invalidObjectTypes(detail string) error {
	if detail == "" {
		return apperror.NewBadRequest(previewObjectTypesShapeHint)
	}
	return apperror.NewBadRequest(detail + "; " + previewObjectTypesShapeHint)
}

// parseIncomingObjectTypesStrict parses objectTypes at the PreviewMerge request
// boundary. parseObjectTypeSchemasToMap must keep tolerating legacy storage junk
// on read paths; this variant is only for incoming data, where a value that is
// present but unreadable is a client bug and must not look like "no object
// types" (which would fail the pre-mutation collision check open).
//
// Absent/empty values (nil, empty RawMessage, JSON null, [], {}) return an empty
// map and no error. Both accepted shapes stay read-compatible: an array of
// {"name",...} objects and a map of type name → schema. Array entries are
// validated rather than dropped, so a partially malformed array names the bad
// entry instead of silently previewing a subset of the caller's types.
func parseIncomingObjectTypesStrict(data json.RawMessage) (map[string]json.RawMessage, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]json.RawMessage{}, nil
	}

	switch trimmed[0] {
	case '[':
		var entries []json.RawMessage
		if err := json.Unmarshal(trimmed, &entries); err != nil {
			return nil, invalidObjectTypes("objectTypes is not valid JSON")
		}
		if len(entries) == 0 {
			return map[string]json.RawMessage{}, nil
		}
		for i, entry := range entries {
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(entry, &obj); err != nil || obj == nil {
				return nil, invalidObjectTypes(fmt.Sprintf("objectTypes entry %d must be a JSON object", i+1))
			}

			// Validate every string field the tolerant array decoder reads, so
			// a bad label/description is reported with its position and key
			// instead of falling through to the catch-all "array could not be
			// read" after the normaliser fails. RawMessage fields cannot fail
			// to decode, so they need no type check here.
			for _, field := range []string{"name", "label", "description"} {
				raw, ok := obj[field]
				if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
					if field == "name" {
						return nil, invalidObjectTypes(fmt.Sprintf(`objectTypes entry %d is missing a non-empty string "name"`, i+1))
					}
					continue
				}
				var value string
				if err := json.Unmarshal(raw, &value); err != nil {
					return nil, invalidObjectTypes(fmt.Sprintf(`objectTypes entry %d has an invalid %q field: expected a string`, i+1, field))
				}
				if field == "name" && value == "" {
					return nil, invalidObjectTypes(fmt.Sprintf(`objectTypes entry %d has an empty "name"`, i+1))
				}
			}
		}
		// The same refusal the install applies: a preview must not report a
		// plan for a pack whose declarations collide when case is folded
		// (#1289).
		if err := refuseInvalidTypeDeclarations(trimmed); err != nil {
			return nil, err
		}
		typeMap := schemanorm.ObjectTypeSchemasToMap(trimmed)
		if typeMap == nil {
			// Unreachable after validating every entry, but do not silently
			// downgrade to "no types" if the normaliser disagrees.
			return nil, invalidObjectTypes("objectTypes array could not be read")
		}
		return typeMap, nil

	case '{':
		var objMap map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &objMap); err != nil {
			return nil, invalidObjectTypes("objectTypes is not valid JSON")
		}
		if len(objMap) == 0 {
			return map[string]json.RawMessage{}, nil
		}
		for name, raw := range objMap {
			var schema map[string]json.RawMessage
			if err := json.Unmarshal(raw, &schema); err != nil || schema == nil {
				return nil, invalidObjectTypes(fmt.Sprintf("objectTypes[%q] must be a JSON object schema", name))
			}
		}
		if err := refuseInvalidTypeDeclarations(trimmed); err != nil {
			return nil, err
		}
		return objMap, nil

	default:
		return nil, invalidObjectTypes("objectTypes must be a JSON array or object")
	}
}

// parseRelationshipTypeSchemas parses relationship_type_schemas JSON which may
// be stored as either a JSON object (map of name → definition) or a JSON array.
// It normalises the various source/target field naming conventions into the
// canonical SourceType / TargetType (singular) compiled output.
func parseRelationshipTypeSchemas(data json.RawMessage, packID, packName, packVersion string) []RelationshipTypeSchema {
	// Try JSON object format first (most common in seeds)
	var objMap map[string]json.RawMessage
	if err := json.Unmarshal(data, &objMap); err == nil && len(objMap) > 0 {
		var result []RelationshipTypeSchema
		for name, raw := range objMap {
			var def relTypeRaw
			if err := json.Unmarshal(raw, &def); err != nil {
				continue
			}
			result = append(result, RelationshipTypeSchema{
				Name:          name,
				Label:         def.Label,
				Description:   def.Description,
				SourceType:    firstNonEmpty(def.SourceType, joinTypes(def.SourceTypes), joinTypes(def.FromTypes), joinTypes(def.SnakeSourceTypes), def.Source),
				TargetType:    firstNonEmpty(def.TargetType, joinTypes(def.TargetTypes), joinTypes(def.ToTypes), joinTypes(def.SnakeTargetTypes), def.Target),
				SchemaID:      packID,
				SchemaName:    packName,
				SchemaVersion: packVersion,
			})
		}
		return result
	}

	// Try JSON array format
	var arr []RelationshipTypeSchema
	if err := json.Unmarshal(data, &arr); err == nil {
		for i := range arr {
			arr[i].SchemaID = packID
			arr[i].SchemaName = packName
			arr[i].SchemaVersion = packVersion
		}
		return arr
	}

	return nil
}

// relTypeRaw captures all known field-name variants for relationship type schemas.
type relTypeRaw struct {
	Label            string   `json:"label"`
	Description      string   `json:"description"`
	SourceType       string   `json:"sourceType"`
	TargetType       string   `json:"targetType"`
	SourceTypes      []string `json:"sourceTypes"`
	TargetTypes      []string `json:"targetTypes"`
	FromTypes        []string `json:"fromTypes"`
	ToTypes          []string `json:"toTypes"`
	Source           string   `json:"source"`
	Target           string   `json:"target"`
	SnakeSourceTypes []string `json:"source_types"`
	SnakeTargetTypes []string `json:"target_types"`
}

// joinTypes returns the first element of a string slice, or empty string.
// Compiled output uses singular SourceType/TargetType so we take the first.
func joinTypes(types []string) string {
	if len(types) > 0 {
		return types[0]
	}
	return ""
}

// firstNonEmpty returns the first non-empty string argument.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// UpdateAssignment updates a pack assignment (e.g., active status).
//
// Only live assignments are mutable: a retired row (removed_at set) is invisible
// to every liveness read, so flipping its active flag would reintroduce the
// active/removed_at disagreement this table now keeps in sync. Bringing a
// retired assignment back is a re-assignment, which clears removed_at.
func (r *Repository) UpdateAssignment(ctx context.Context, projectID, assignmentID string, req *UpdateAssignmentRequest) error {
	q := r.db.NewUpdate().
		Model((*ProjectMemorySchema)(nil)).
		Where("id = ?", assignmentID).
		Where("project_id = ?", projectID).
		Where("removed_at IS NULL").
		Set("updated_at = ?", time.Now())

	if req.Active != nil {
		q = q.Set("active = ?", *req.Active)
	}

	result, err := q.Exec(ctx)
	if err != nil {
		r.log.Error("failed to update assignment", logger.Error(err))
		return apperror.ErrDatabase.WithInternal(err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return apperror.ErrNotFound.WithMessage("assignment not found")
	}

	return nil
}

// DeleteAssignment soft-deletes a pack assignment from a project by setting
// removed_at. active is cleared in the same write: retired rows must not stay
// visible to the reads that still filter active alone (the invariant is
// documented on ProjectMemorySchema).
//
// The pack's live registry rows are removed in the same transaction. An
// uninstall must stop offering the types the pack contributed, not merely hide
// the assignment: leaving the rows made an uninstalled pack's types look like
// types the project already tracks to the next discovery run and kept the pack's
// definitions alive in every registry read (issue #1792). Only rows this pack
// contributes go — a project-authored row (schema_id NULL) and another pack's
// rows are untouched.
//
// A row is kept when another live assignment's pack still declares the same
// type name. Cross-pack sharing is supported (refuseShadowedParentConflict
// allows a second pack to declare a name another installed pack owns, and the
// registry row names whichever pack owned it last), so schema_id alone does not
// prove the type is gone: uninstalling the owner would otherwise drop a
// declaration a remaining pack still contributes, leaving discovery's
// existing-types prompt and graph validation without the type (#2020). The
// write takes the per-project type-tree lock every registry writer takes, so it
// cannot race an install or a tree reconciliation.
func (r *Repository) DeleteAssignment(ctx context.Context, projectID, assignmentID string) error {
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Take the type-tree lock BEFORE touching project_schemas. Every other
		// registry writer takes it first and updates the assignment row second
		// (AssignPackWithTypes), so the reverse order here let a concurrent
		// uninstall and install of the same pack deadlock on the same row.
		if err := LockTypeTree(ctx, tx, projectID); err != nil {
			return err
		}

		var schemaID string
		err := tx.NewRaw(`
			UPDATE kb.project_schemas
			SET removed_at = NOW(), active = false, updated_at = NOW()
			WHERE id = ? AND project_id = ? AND removed_at IS NULL
			RETURNING schema_id::text
		`, assignmentID, projectID).Scan(ctx, &schemaID)
		// bun's Scan leaves the destination untouched when the UPDATE matched no
		// row, so an already-retired (or foreign) assignment id arrives here as
		// no error and an empty string. Retirement is terminal: report not found
		// instead of a successful no-op.
		if errors.Is(err, sql.ErrNoRows) || (err == nil && schemaID == "") {
			return apperror.ErrNotFound.WithMessage("assignment not found")
		}
		if err != nil {
			return apperror.ErrDatabase.WithInternal(err)
		}
		return deleteAssignmentRegistryRowsTx(ctx, tx, projectID, schemaID)
	})
	if err != nil {
		r.log.Error("failed to delete assignment", logger.Error(err))
	}
	return err
}

// projectPackDeclaredTypeNames returns the folded object type names the
// project's other live pack assignments declare, skipping excludedSchemaID (the
// pack being uninstalled). The retired assignment is already stamped removed_at
// by the caller, so removed_at IS NULL excludes it by construction; the schema
// id guard mirrors "the pack being uninstalled" for any other assignment row
// that still names it. Declarations are stored in either the array or the map
// form of kb.graph_schemas.object_type_schemas, which schemanorm parses the same
// way every other reader does.
func projectPackDeclaredTypeNames(ctx context.Context, q bun.IDB, projectID, excludedSchemaID string) ([]string, error) {
	var packs []struct {
		ObjectTypeSchemas json.RawMessage `bun:"object_type_schemas"`
	}
	if err := q.NewRaw(`
		SELECT gs.object_type_schemas
		FROM kb.project_schemas ps
		JOIN kb.graph_schemas gs ON gs.id = ps.schema_id
		WHERE ps.project_id = ?
		  AND ps.removed_at IS NULL
		  AND ps.active = true
		  AND ps.schema_id <> ?
	`, projectID, excludedSchemaID).Scan(ctx, &packs); err != nil {
		return nil, apperror.NewDatabase("read the remaining packs' declared types", err)
	}

	seen := make(map[string]bool, len(packs))
	names := make([]string, 0, len(packs))
	for _, pack := range packs {
		for _, name := range schemanorm.DeclaredTypeNames(pack.ObjectTypeSchemas) {
			folded := strings.ToLower(strings.TrimSpace(name))
			if folded == "" || seen[folded] {
				continue
			}
			seen[folded] = true
			names = append(names, folded)
		}
	}
	return names, nil
}

// GetActiveAssignment returns the active (non-removed) pack assignment for a
// project and schema, or nil when no active assignment exists.
func (r *Repository) GetActiveAssignment(ctx context.Context, projectID, schemaID string) (*ProjectMemorySchema, error) {
	var a ProjectMemorySchema
	err := r.db.NewSelect().
		Model(&a).
		Where("project_id = ?", projectID).
		Where("schema_id = ?", schemaID).
		Where("removed_at IS NULL").
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		r.log.Error("failed to get active assignment", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	return &a, nil
}

// DeleteAssignmentIfOwned soft-deletes a pack assignment only when this
// blueprint is the effective owner and no other applied blueprint still claims
// the pack. Returns true when the assignment was removed, false when left in
// place (manual, shared, or already removed).
//
// The retirement takes the same per-project type-tree lock and, when the
// assignment is removed, drops the pack's live registry rows through
// deleteAssignmentRegistryRowsTx. A blueprint unapply is the other uninstall
// path: without this the retired assignment left the pack's types registered,
// claimed by uq_object_schema_registry_project_type_lower, so a later install
// of another pack declaring the same name collided (#2021, same lifecycle gap
// as #1792 on the DELETE path).
func (r *Repository) DeleteAssignmentIfOwned(ctx context.Context, projectID, schemaID, blueprintID string) (bool, error) {
	removed := false
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Same lock ordering as DeleteAssignment and AssignPackWithTypes: take
		// the type-tree lock before touching project_schemas, or a concurrent
		// uninstall and install of the same pack can deadlock on the row.
		if err := LockTypeTree(ctx, tx, projectID); err != nil {
			return err
		}
		res, err := tx.NewRaw(`
			UPDATE kb.project_schemas ps
			SET removed_at = now(), active = false, updated_at = now()
			WHERE ps.project_id = ? AND ps.schema_id = ? AND ps.removed_at IS NULL
			  AND ps.source_blueprint_id IS NOT NULL
			  AND (
			      ps.source_blueprint_id = ?
			      OR NOT EXISTS (
			          SELECT 1 FROM kb.blueprint_applications bpa
			          WHERE bpa.project_id = ps.project_id
			            AND bpa.blueprint_id = ps.source_blueprint_id
			            AND bpa.status = 'applied'
			      )
			  )
			  AND NOT EXISTS (
			      SELECT 1 FROM kb.blueprint_pack_claims bpc
			      WHERE bpc.project_id = ps.project_id
			        AND bpc.schema_id = ps.schema_id
			  )
		`, projectID, schemaID, blueprintID).Exec(ctx)
		if err != nil {
			return apperror.ErrDatabase.WithInternal(err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
		removed = true
		return deleteAssignmentRegistryRowsTx(ctx, tx, projectID, schemaID)
	})
	if err != nil {
		r.log.Error("failed to delete assignment if owned", logger.Error(err))
		return false, err
	}
	return removed, nil
}

// deleteAssignmentRegistryRowsTx removes the live kb.project_object_schema_registry
// rows a pack contributed, once its assignment has been retired in the same
// transaction. Both uninstall paths (manual DELETE and blueprint unapply) call
// it so a retired pack stops offering its types, instead of leaving rows that
// keep the type name claimed by uq_object_schema_registry_project_type_lower
// and visible to every registry read (#1792, #2021).
//
// The caller must hold the project's type-tree lock: this is a registry write.
// Only rows no remaining live assignment installs go: the NOT EXISTS guard keeps
// another live assignment of the same pack (were one ever possible) and the
// schema_id predicate keeps a project-authored row (schema_id NULL) and another
// pack's rows untouched. Sharing the guard across both paths is deliberate: the
// definition of "still contributed" lives here, not in each retirement caller.
//
// A row is also kept when another live assignment's pack still declares the same
// type name. Cross-pack sharing is supported (refuseShadowedParentConflict
// allows a second pack to declare a name another installed pack owns, and the
// registry row names whichever pack owned it last), so schema_id alone does not
// prove the type is gone: uninstalling the owner would otherwise drop a
// declaration a remaining pack still contributes, leaving discovery's
// existing-types prompt and graph validation without the type (#2020).
func deleteAssignmentRegistryRowsTx(ctx context.Context, tx bun.Tx, projectID, schemaID string) error {
	// The assignment has already been retired by the caller, so this read sees
	// every other live assignment in the project; a shared type name a remaining
	// pack brings keeps its row (#2020), while a row only the uninstalled pack
	// contributed is still removed (#1792).
	declared, err := projectPackDeclaredTypeNames(ctx, tx, projectID, schemaID)
	if err != nil {
		return err
	}
	remove := tx.NewRaw(`
		DELETE FROM kb.project_object_schema_registry r
		WHERE r.project_id = ?
		  AND r.schema_id = ?
		  AND r.superseded_at IS NULL
		  AND NOT EXISTS (
		      SELECT 1 FROM kb.project_schemas ps
		      WHERE ps.project_id = r.project_id
		        AND ps.schema_id = r.schema_id
		        AND ps.removed_at IS NULL
		        AND ps.active = true
		  )
	`, projectID, schemaID)
	if len(declared) > 0 {
		remove = tx.NewRaw(`
			DELETE FROM kb.project_object_schema_registry r
			WHERE r.project_id = ?
			  AND r.schema_id = ?
			  AND r.superseded_at IS NULL
			  AND lower(r.type_name) NOT IN (?)
			  AND NOT EXISTS (
			      SELECT 1 FROM kb.project_schemas ps
			      WHERE ps.project_id = r.project_id
			        AND ps.schema_id = r.schema_id
			        AND ps.removed_at IS NULL
			        AND ps.active = true
			  )
		`, projectID, schemaID, bun.In(declared))
	}
	if _, err := remove.Exec(ctx); err != nil {
		return apperror.NewDatabase("remove the uninstalled pack's types", err)
	}
	return nil
}

// packChecksum fingerprints a pack's definition so a content change is
// detectable without diffing every field. It covers the four definition blobs
// in a stable shape (the same inputs the API exposes).
func packChecksum(objectTypeSchemas, relationshipTypeSchemas, uiConfigs, extractionPrompts json.RawMessage) string {
	content := map[string]json.RawMessage{
		"object_type_schemas":       objectTypeSchemas,
		"relationship_type_schemas": relationshipTypeSchemas,
		"ui_configs":                uiConfigs,
		"extraction_prompts":        extractionPrompts,
	}
	b, _ := json.Marshal(content)
	sum := md5.Sum(b)
	return hex.EncodeToString(sum[:])
}

// CreatePack creates a new schema scoped to the given project
func (r *Repository) CreatePack(ctx context.Context, projectID string, req *CreatePackRequest) (*GraphMemorySchema, error) {
	objectTypeSchemas := req.GetObjectTypeSchemas()
	relationshipTypeSchemas := req.GetRelationshipTypeSchemas()
	uiConfigs := req.GetUIConfigs()
	extractionPrompts := req.GetExtractionPrompts()

	checksum := packChecksum(objectTypeSchemas, relationshipTypeSchemas, uiConfigs, extractionPrompts)

	source := req.Source
	if source == "" {
		source = "manual"
	}
	now := time.Now()

	pack := &GraphMemorySchema{
		Name:                    req.Name,
		Version:                 req.Version,
		Description:             req.Description,
		Author:                  req.Author,
		Source:                  &source,
		License:                 req.License,
		RepositoryURL:           req.RepositoryURL,
		DocumentationURL:        req.DocumentationURL,
		ObjectTypeSchemas:       objectTypeSchemas,
		RelationshipTypeSchemas: relationshipTypeSchemas,
		UIConfigs:               uiConfigs,
		ExtractionPrompts:       extractionPrompts,
		Migrations:              req.Migrations,
		Checksum:                &checksum,
		ProjectID:               &projectID,
		Draft:                   false,
		PublishedAt:             &now,
		CreatedAt:               now,
		UpdatedAt:               now,
	}

	_, err := r.db.NewInsert().Model(pack).Returning("id, created_at, updated_at, published_at").Exec(ctx)
	if err != nil {
		r.log.Error("failed to create schema", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	return pack, nil
}

// GetPack returns a schema by ID if the caller owns it (same project)
func (r *Repository) GetPack(ctx context.Context, packID, projectID string) (*GraphMemorySchema, error) {
	var pack GraphMemorySchema
	err := r.db.NewSelect().
		Model(&pack).
		Where("id = ?", packID).
		Where("project_id = ?", projectID).
		Scan(ctx)
	if err != nil {
		r.log.Error("failed to get schema", logger.Error(err))
		return nil, apperror.ErrNotFound.WithMessage("schema not found")
	}
	return &pack, nil
}

// GetAssignablePack returns a schema visible to the given project: owned by the
// project or a global builtin (source='builtin'). Any other schema — another
// project's, or a NULL-project non-builtin — is a 404. This is the same
// template-visibility filter the schema-get tool uses, shared by the MCP
// schema-assign seam so a caller cannot install a schema it cannot see
// (issue #1114/#1041).
func (r *Repository) GetAssignablePack(ctx context.Context, packID, projectID string) (*GraphMemorySchema, error) {
	var pack GraphMemorySchema
	err := r.db.NewSelect().
		Model(&pack).
		Where("id = ?", packID).
		Where("(project_id = ? OR source = 'builtin')", projectID).
		Scan(ctx)
	if err != nil {
		r.log.Error("failed to get assignable schema", logger.Error(err))
		return nil, apperror.NewNotFound("schema", packID)
	}
	return &pack, nil
}

// UpdatePack partially updates a schema the caller owns.
// Only non-nil / non-empty fields in req are applied.
func (r *Repository) UpdatePack(ctx context.Context, packID, projectID string, req *UpdatePackRequest) (*GraphMemorySchema, error) {
	// Fetch current record with ownership check
	var pack GraphMemorySchema
	err := r.db.NewSelect().Model(&pack).Where("id = ?", packID).Where("project_id = ?", projectID).Scan(ctx)
	if err != nil {
		return nil, apperror.ErrNotFound.WithMessage("schema not found")
	}

	q := r.db.NewUpdate().Model(&pack).Where("id = ?", packID).Set("updated_at = ?", time.Now())

	if req.Name != nil {
		pack.Name = *req.Name
		q = q.Set("name = ?", *req.Name)
	}
	if req.Version != nil {
		pack.Version = *req.Version
		q = q.Set("version = ?", *req.Version)
	}
	if req.Description != nil {
		pack.Description = req.Description
		q = q.Set("description = ?", *req.Description)
	}
	if req.Author != nil {
		pack.Author = req.Author
		q = q.Set("author = ?", *req.Author)
	}
	if req.License != nil {
		pack.License = req.License
		q = q.Set("license = ?", *req.License)
	}
	if req.RepositoryURL != nil {
		pack.RepositoryURL = req.RepositoryURL
		q = q.Set("repository_url = ?", *req.RepositoryURL)
	}
	if req.DocumentationURL != nil {
		pack.DocumentationURL = req.DocumentationURL
		q = q.Set("documentation_url = ?", *req.DocumentationURL)
	}
	if req.Source != nil {
		pack.Source = req.Source
		q = q.Set("source = ?", *req.Source)
	}
	if len(req.ObjectTypeSchemas) > 0 {
		pack.ObjectTypeSchemas = req.ObjectTypeSchemas
		q = q.Set("object_type_schemas = ?", req.ObjectTypeSchemas)
	}
	if len(req.RelationshipTypeSchemas) > 0 {
		pack.RelationshipTypeSchemas = req.RelationshipTypeSchemas
		q = q.Set("relationship_type_schemas = ?", req.RelationshipTypeSchemas)
	}
	if len(req.UIConfigs) > 0 {
		pack.UIConfigs = req.UIConfigs
		q = q.Set("ui_configs = ?", req.UIConfigs)
	}
	if len(req.ExtractionPrompts) > 0 {
		pack.ExtractionPrompts = req.ExtractionPrompts
		q = q.Set("extraction_prompts = ?", req.ExtractionPrompts)
	}
	if req.Migrations != nil {
		pack.Migrations = req.Migrations
		q = q.Set("migrations = ?", req.Migrations)
	}
	// Every update recomputes the fingerprint: the definition changes on a
	// provider reconcile (and on any API edit), and a stale checksum would lie
	// about the content it describes.
	checksum := packChecksum(pack.ObjectTypeSchemas, pack.RelationshipTypeSchemas, pack.UIConfigs, pack.ExtractionPrompts)
	pack.Checksum = &checksum
	q = q.Set("checksum = ?", checksum)

	if _, err := q.Returning("updated_at").Exec(ctx); err != nil {
		r.log.Error("failed to update schema", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	return &pack, nil
}

// DeletePack deletes a schema the caller owns from the registry.
// Returns an error if the pack is assigned to any projects.
func (r *Repository) DeletePack(ctx context.Context, packID, projectID string) error {
	// Ownership/existence oracle first: a schema the caller does not own
	// (foreign or nonexistent) is a 404, matching the REST convention. Only
	// after ownership is confirmed do we reject an owned-but-assigned schema
	// with 400 (issue #1116). Previously the assignment check ran first, so a
	// foreign schema that happened to be assigned anywhere leaked a 400.
	if _, err := r.GetPack(ctx, packID, projectID); err != nil {
		return err
	}

	// Check if assigned to any projects
	assignedCount, err := r.db.NewSelect().
		Model((*ProjectMemorySchema)(nil)).
		Where("schema_id = ?", packID).
		Count(ctx)
	if err != nil {
		r.log.Error("failed to check pack assignments", logger.Error(err))
		return apperror.ErrDatabase.WithInternal(err)
	}
	if assignedCount > 0 {
		return apperror.ErrBadRequest.WithMessage("cannot delete schema that is assigned to projects")
	}

	result, err := r.db.NewDelete().
		Model((*GraphMemorySchema)(nil)).
		Where("id = ?", packID).
		Where("project_id = ?", projectID).
		Exec(ctx)
	if err != nil {
		r.log.Error("failed to delete schema", logger.Error(err))
		return apperror.ErrDatabase.WithInternal(err)
	}

	rowsAffected, _ := result.RowsAffected()
	if rowsAffected == 0 {
		return apperror.ErrNotFound.WithMessage("schema not found")
	}

	return nil
}

// typeAction is a precomputed registry write for a single object type. It is
// shared by AssignPackWithTypes and RestoreTypeRegistryTx so the install/merge
// SQL lives in exactly one place.
type typeAction struct {
	name           string
	incomingSchema json.RawMessage
	action         string // "install", "skip", "merge", "replace", or "restore"
	conflict       *SchemaConflict
	mergedSchema   json.RawMessage
	// parent is the parent the written row stores, already resolved to the
	// spelling the registry holds and defaulted for a create (design D7). Empty
	// means the reserved root has none. nil leaves the stored edge alone, which is
	// what a restore of a pack that declares no parent does.
	parent *string
	// shadowed is set for a cross-pack "skip": the incoming pack's declaration
	// shadows the registry owner in the last-wins read paths (#338).
	shadowed *ShadowedType
	// ownedParent is the parent the shadowed row already stores, read with the
	// owner. A skip is only allowed when it matches the declared parent, and the
	// comparison runs after the tree plan has resolved that parent (task 3.4).
	ownedParent string
	// repointFromSchemaID is set on a cross-pack "skip" whose registry row is
	// owned by a pack in the same registry scope: the incoming declaration wins
	// the last-wins read paths, so the writer re-points the row's schema_id at the
	// incoming pack (bumping schema_version so the previous owner stays in the
	// type's version history) instead of leaving the registry naming a pack that
	// no longer provides the definition (#1589). Empty means the row keeps its
	// owner: a project-authored row, or a cross-scope fork that only a merge may
	// take over (#338).
	repointFromSchemaID string
	// ownedSchemaIDs scopes a "restore" action to registry rows owned by one of
	// these schema IDs, so types installed by unrelated packs are left alone.
	ownedSchemaIDs []string
	// archivedTypeName is set for a "retired" action: the spelling the archived
	// registry row carries. The install writes no row for it, so the history row
	// keeps the type retired (#1327).
	archivedTypeName string
	// overProjected is set on an "install" whose name the project already holds as
	// a structural projection (design D5): the row exists, so the writer updates it
	// with the pack's declaration and clears the flag instead of inserting a
	// second row (task 4.8).
	overProjected bool
}

// nullableUUID renders an empty user ID as SQL NULL so inserts into a uuid
// column succeed when no user is available (e.g. a programmatic rollback).
func nullableUUID(id string) any {
	if id == "" {
		return nil
	}
	return id
}

// samePackScope reports whether the owning pack (identified by its project_id)
// and an incoming pack (identified by its source) are in the same registry
// scope: both builtin (project_id NULL) or both project-scoped. A same-name
// version bump stays in the same scope, so it replaces; a project-scoped copy
// of a builtin (or vice versa) is a cross-scope fork and needs Merge=true. This
// is the only fork case that is distinguishable without a lineage column (#338).
func samePackScope(ownerProjectID *string, incomingSource *string) bool {
	incomingBuiltin := incomingSource != nil && *incomingSource == "builtin"
	return (ownerProjectID == nil) == incomingBuiltin
}

// refuseInvalidTypeDeclarations is the install-path gate for the type names a
// stored pack declares. It applies the two rules the write path already
// enforces: every declared spelling must pass ValidateTypeName (so no archive
// marker and no leading/trailing whitespace), and no two spellings may collide
// when case is folded. A padded name is not the name it looks like — the
// registry's uniqueness folds case, not space, so " Gadget" and "Gadget" would
// be two live rows, and a child whose parent is "Gadget" would resolve to no
// row (#1307). Both refusals are 400-shaped: the pack, not the request, is what
// has to be fixed.
//
// PreviewMerge runs the same gate over the incoming pack's declarations, so a
// preview never reports a plan the install will refuse (#1303).
func refuseInvalidTypeDeclarations(objectTypeSchemas json.RawMessage) error {
	if err := refuseCaseVariantTypeDeclarations(objectTypeSchemas); err != nil {
		return err
	}
	invalid := invalidTypeDeclarations(objectTypeSchemas)
	if len(invalid) == 0 {
		return nil
	}
	problems := make([]string, len(invalid))
	for i, declaration := range invalid {
		problems[i] = fmt.Sprintf("object type %q: %v", declaration.name, declaration.err)
	}
	return apperror.NewBadRequest("invalid schema definitions: " + strings.Join(problems, "; "))
}

// invalidTypeDeclaration is one declared spelling ValidateTypeName refuses.
type invalidTypeDeclaration struct {
	name string
	err  error
}

// invalidTypeDeclarations returns the declared spellings ValidateTypeName
// refuses, in declaration order, with the reason for each. Two callers want
// different things from the same scan: the install gate turns each into a
// validation problem, and the restore restores the padded ones anyway (#1324, a
// rollback reproduces what the project held) and names them in one warning, so
// the padding stays visible without one log line per name. A spelling carrying
// the archive marker never reaches that warning: the restore refuses it up
// front (refuseArchiveMarkedTypeDeclarations), because a live registry row
// cannot carry the marker.
func invalidTypeDeclarations(objectTypeSchemas json.RawMessage) []invalidTypeDeclaration {
	var invalid []invalidTypeDeclaration
	for _, name := range schemanorm.DeclaredTypeNames(objectTypeSchemas) {
		if err := ValidateTypeName(name); err != nil {
			invalid = append(invalid, invalidTypeDeclaration{name: name, err: err})
		}
	}
	return invalid
}

// refuseArchiveMarkedTypeDeclarations is the restore's refusal for a from-pack
// that declares a spelling carrying TypeNameArchiveMarker. Padding is restored
// verbatim (#1324), but the marker is not: it is how a retired row's archived
// spelling is recognised (retire.go), and the registry's CHECK rejects a live
// row that carries it (00330), so inserting the pack's declaration would fail
// the constraint and roll back the whole object-data rollback after the
// operator was told the types were being restored. Refuse before any write,
// naming the spelling and the reason, so the rollback fails legibly.
func refuseArchiveMarkedTypeDeclarations(objectTypeSchemas json.RawMessage) error {
	var marked []string
	for _, name := range schemanorm.DeclaredTypeNames(objectTypeSchemas) {
		if strings.Contains(name, TypeNameArchiveMarker) {
			marked = append(marked, name)
		}
	}
	if len(marked) == 0 {
		return nil
	}
	declarations := make([]string, len(marked))
	for i, name := range marked {
		declarations[i] = fmt.Sprintf("object type %q", name)
	}
	return apperror.NewBadRequest(fmt.Sprintf(
		"a rollback cannot restore this pack's types as written: %s contains %q, which is reserved for archived type spellings. "+
			"A live registry row cannot carry the archive marker, so restoring this declaration would fail the registry's constraint "+
			"and abort the rollback; the from-pack version has to be replaced by one that declares the live type name.",
		strings.Join(declarations, ", "), TypeNameArchiveMarker))
}

// planTypeActions computes the per-type registry writes an install performs by
// reading the project's registry through q. AssignPackWithTypes calls it twice:
// once outside the transaction for the preview the dry-run returns, and again
// inside the write transaction after LockTypeTree, so every definition the
// install writes is derived from the rows the lock protects. Re-reading only the
// tree edges would still let a merge computed from a pre-lock row overwrite a
// concurrent UpdateType (#1345).
func (r *Repository) planTypeActions(
	ctx context.Context,
	q bun.IDB,
	projectID string,
	pack *GraphMemorySchema,
	objectTypeSchemas map[string]json.RawMessage,
	retired map[string]string,
	req *AssignPackRequest,
) ([]typeAction, error) {
	var actions []typeAction

	// MergeTypes is the per-type form of Merge: a caller that must not merge
	// every same-named type (catalog install) names only the collisions it
	// accepted. Merge=true still covers every type.
	mergeTypes := make(map[string]bool, len(req.MergeTypes))
	for _, n := range req.MergeTypes {
		mergeTypes[n] = true
	}

	for typeName, incomingSchema := range objectTypeSchemas {
		// A retired declaration is not re-materialised. The archived row keeps
		// the type's history and the readers filter the pack's declaration
		// (pkg/typeretirement), so the only way this install could resurrect it
		// is by writing a new live row here; it does not (#1327).
		if archived, isRetired := retired[strings.ToLower(typeName)]; isRetired {
			actions = append(actions, typeAction{
				name:             typeName,
				incomingSchema:   incomingSchema,
				action:           "retired",
				archivedTypeName: archived,
			})
			continue
		}

		// Read the existing registry entry and the pack that owns it (schema_id
		// -> graph_schemas). Ownership — and therefore the replace/skip decision
		// below — is by name + registry scope (builtin vs project), the same
		// signal PreviewMerge uses. The lookup folds case because the registry's
		// uniqueness does (uq_object_schema_registry_project_type_lower): a pack
		// declaring "Person" must see the row a project already holds as
		// "person", or the insert below would fail the unique index and abort
		// the whole install. Retired rows are excluded: a preserved history row
		// is not a live type, so it never wins the ownership decision. The
		// uniqueness index is partial on the same predicate (00352), which is
		// what lets a re-install write a fresh live row beside the archived one
		// instead of failing the way #1803 reported.
		var existingRow struct {
			JSONSchema     json.RawMessage `bun:"json_schema"`
			SchemaID       *string         `bun:"schema_id"`
			SchemaName     *string         `bun:"schema_name"`
			OwnerProjectID *string         `bun:"owner_project_id"`
			ParentType     *string         `bun:"parent_type"`
			Projected      bool            `bun:"projected"`
		}
		scanErr := q.NewRaw(`
			SELECT por.json_schema, por.schema_id, gs.name AS schema_name,
			       gs.project_id AS owner_project_id, por.parent_type, por.projected
			FROM kb.project_object_schema_registry por
			LEFT JOIN kb.graph_schemas gs ON gs.id = por.schema_id
			WHERE por.project_id = ? AND lower(por.type_name) = lower(?)
			  AND por.superseded_at IS NULL
			ORDER BY por.updated_at DESC, por.id DESC
			LIMIT 1
		`, projectID, typeName).Scan(ctx, &existingRow)

		typeExists := scanErr == nil

		// A projected row is not a declaration (design D5): it exists only so a
		// descendant's ancestor chain resolves, so a pack that names the type is a
		// request for it, not a shadow of another pack's ownership. The install
		// writes the pack's definition over the projection and clears the flag
		// (task 4.8); the merge/ownership rules below are about a declaration
		// somebody authored, which this row is not.
		if !typeExists || existingRow.Projected {
			actions = append(actions, typeAction{
				name:           typeName,
				incomingSchema: incomingSchema,
				action:         "install",
				overProjected:  existingRow.Projected,
			})
			continue
		}

		// The pack owns the type — and a same-name version bump replaces the
		// definition with no merge confirmation — when it shares the owner's name
		// AND registry scope (#294). Scope distinguishes the one fork case that
		// is observable without a lineage column: a project-scoped pack reusing a
		// builtin's name (or vice versa). A cross-scope same-name pack falls
		// through to merge/skip and needs Merge=true (#338). Migration hints are
		// an optional upgrade signal, not a lineage gate, so they do not affect
		// this decision.
		sameName := existingRow.SchemaName != nil && *existingRow.SchemaName == pack.Name
		sameScope := samePackScope(existingRow.OwnerProjectID, pack.Source)
		if sameName && sameScope {
			actions = append(actions, typeAction{
				name:           typeName,
				incomingSchema: incomingSchema,
				action:         "replace",
			})
			continue
		}

		// Type exists and is owned by another pack — compute the conflict diff
		// regardless (needed for dry-run + merge output).
		existing := existingRow.JSONSchema
		merged, added, propConflicts, mergeErr := mergeSchemas(existing, incomingSchema)
		conflict := SchemaConflict{
			TypeName:              typeName,
			ExistingSchema:        existing,
			IncomingSchema:        incomingSchema,
			ConflictingProperties: propConflicts,
			AddedProperties:       added,
		}
		if mergeErr == nil && (req.Merge || mergeTypes[typeName] || req.DryRun) {
			conflict.MergedSchema = merged
		}

		if req.Merge || mergeTypes[typeName] {
			actions = append(actions, typeAction{
				name:           typeName,
				incomingSchema: incomingSchema,
				action:         "merge",
				conflict:       &conflict,
				mergedSchema:   merged,
			})
		} else {
			// The newest assignment makes the read paths resolve the type from
			// this pack's declaration. That is only the documented shadow when
			// the two declarations agree on the parent; the refusal for a
			// disagreeing one runs after the tree plan, where the declared
			// parent is resolved (task 3.4).
			//
			// The registry must then name the pack whose declaration is in force
			// (#1589). When the row belongs to a pack in the same registry scope,
			// the writer re-points schema_id at this pack and bumps the type's
			// version, which records the previous owner in the type's history.
			// The stored definition itself is untouched: a skip writes no
			// definition, and a project-authored row has no pack owner to move
			// to. A cross-scope same-name fork keeps its owner deliberately — the
			// registry row is not captured without an explicit merge (#338).
			var owned string
			if existingRow.ParentType != nil {
				owned = *existingRow.ParentType
			}
			shadowed := &ShadowedType{
				TypeName:          typeName,
				ShadowingPack:     pack.Name,
				ShadowingSchemaID: pack.ID,
			}
			if existingRow.SchemaName != nil {
				shadowed.RegistryOwnerPack = *existingRow.SchemaName
			}
			if existingRow.SchemaID != nil {
				shadowed.RegistryOwnerSchemaID = *existingRow.SchemaID
			}
			action := typeAction{
				name:           typeName,
				incomingSchema: incomingSchema,
				action:         "skip",
				conflict:       &conflict,
				shadowed:       shadowed,
				ownedParent:    owned,
			}
			if existingRow.SchemaID != nil && *existingRow.SchemaID != pack.ID && sameScope {
				action.repointFromSchemaID = *existingRow.SchemaID
				shadowed.RegistryOwnerMoved = true
			}
			actions = append(actions, action)
		}
	}

	return actions, nil
}

// plannedInstallDeclarations is the declarations an install plans its type tree
// over: the pack's declarations minus the names a project retirement still
// hides. A retired declaration is not part of the tree the install writes,
// because its archived row is deliberately absent; planning against it would
// validate or project ancestors for a type the project has stopped offering
// (#1327). A name the project has declared live again is not hidden, so
// re-creating the spelling keeps working.
func plannedInstallDeclarations(objectTypeSchemas map[string]json.RawMessage, retiredNames map[string]string) map[string]json.RawMessage {
	if len(retiredNames) == 0 {
		return objectTypeSchemas
	}
	planned := make(map[string]json.RawMessage, len(objectTypeSchemas))
	for typeName, incomingSchema := range objectTypeSchemas {
		if _, isRetired := retiredNames[strings.ToLower(typeName)]; isRetired {
			continue
		}
		planned[typeName] = incomingSchema
	}
	return planned
}

// effectiveInstallDefinitions splits a per-type plan into the definitions the tree
// gate must prove: the merged schema a merge writes, the stored row a skip
// preserves, and a preserved marker for the types this install writes no row for.
// An install and a replace write the pack's declaration, which the plan already
// receives, so they need no entry here.
func effectiveInstallDefinitions(actions []typeAction) (map[string]json.RawMessage, map[string]bool) {
	effective := make(map[string]json.RawMessage, len(actions))
	preserved := make(map[string]bool, len(actions))
	for _, a := range actions {
		switch a.action {
		case "merge":
			if len(a.mergedSchema) > 0 {
				effective[a.name] = a.mergedSchema
			}
		case "skip":
			// Keep the stored definition in the tree, so the pack's other types
			// still inherit what the project holds, and mark it preserved so only
			// its edge is proved.
			if a.conflict != nil {
				effective[a.name] = a.conflict.ExistingSchema
			}
			preserved[strings.ToLower(a.name)] = true
		}
	}
	return effective, preserved
}

// recordActionSummary reports what a per-type plan does on the install result.
// AssignPackWithTypes records the preview plan for the dry-run return and records
// the locked plan again after the write, so the reported decisions are the ones
// the install persisted. Every slice is reset first, so the second call reports
// the locked plan alone rather than appending to the preview's.
func recordActionSummary(result *AssignPackResult, actions []typeAction) {
	result.InstalledTypes = result.InstalledTypes[:0]
	result.ReplacedTypes = result.ReplacedTypes[:0]
	result.SkippedTypes = result.SkippedTypes[:0]
	result.ShadowedTypes = result.ShadowedTypes[:0]
	result.MergedTypes = result.MergedTypes[:0]
	result.RetiredTypes = result.RetiredTypes[:0]
	result.Conflicts = result.Conflicts[:0]
	for _, a := range actions {
		switch a.action {
		case "install":
			result.InstalledTypes = append(result.InstalledTypes, a.name)
		case "replace":
			result.ReplacedTypes = append(result.ReplacedTypes, a.name)
		case "skip":
			result.SkippedTypes = append(result.SkippedTypes, a.name)
			if a.shadowed != nil {
				result.ShadowedTypes = append(result.ShadowedTypes, *a.shadowed)
			}
			result.Conflicts = append(result.Conflicts, *a.conflict)
		case "merge":
			result.MergedTypes = append(result.MergedTypes, a.name)
			result.Conflicts = append(result.Conflicts, *a.conflict)
		case "retired":
			result.RetiredTypes = append(result.RetiredTypes, a.name)
		}
	}
}

// AssignPackWithTypes assigns a schema to a project AND populates the type registry.
// When req.DryRun is true, no database changes are made — only the preview is returned.
//
// The registry follows one precedence rule, shared with the compiled-types view
// and graph validation: the newest install defines a type. Re-assigning an
// installed pack is idempotent and refreshes the types it owns (an upgrade);
// types owned by another pack are skipped unless req.Merge (every type) or
// req.MergeTypes (the named ones) asks for them, in which case they are
// additively merged and the incoming pack becomes the owner. A skip that leaves
// the read paths resolving the incoming declaration also moves the registry
// row's owner to this pack when the row belongs to a pack in the same scope, so
// the registry names the owner of the definition in force (#1589).
func (r *Repository) AssignPackWithTypes(ctx context.Context, projectID, userID string, req *AssignPackRequest) (*AssignPackResult, error) {
	// Get the full schema
	var pack GraphMemorySchema
	err := r.db.NewSelect().
		Model(&pack).
		Where("id = ?", req.SchemaID).
		Scan(ctx)
	if err != nil {
		r.log.Error("failed to get schema", logger.Error(err))
		return nil, apperror.ErrNotFound.WithMessage("schema not found")
	}

	// Check if already assigned (only consider active/non-removed assignments).
	// A re-assign is NOT an error: assigning an already-installed pack is the
	// idempotent "refresh this pack's definitions" operation, and it is how an
	// upgrade reaches the type registry. Types this pack owns are replaced;
	// types owned by other packs still follow the merge/conflict rules below.
	var existingAssignment ProjectMemorySchema
	alreadyAssigned := false
	err = r.db.NewSelect().
		Model(&existingAssignment).
		Where("project_id = ?", projectID).
		Where("schema_id = ?", req.SchemaID).
		Where("removed_at IS NULL").
		Scan(ctx)
	if err == nil {
		alreadyAssigned = true
	}

	// Look for a soft-deleted assignment to reactivate (re-assign after unapply
	// must update the existing row rather than insert, since the (project_id,
	// schema_id) unique constraint does not cover removed rows).
	var softDeleted ProjectMemorySchema
	hasSoftDeleted := false
	if !alreadyAssigned {
		err = r.db.NewSelect().
			Model(&softDeleted).
			Where("project_id = ?", projectID).
			Where("schema_id = ?", req.SchemaID).
			Where("removed_at IS NOT NULL").
			Order("updated_at DESC").
			Limit(1).
			Scan(ctx)
		if err == nil {
			hasSoftDeleted = true
		}
	}

	// Parse object type schemas.
	// Schemas stored from user files use an array of {name, label, properties, ...}.
	// Schemas stored from blueprint seeds use a map of name → definition.
	// Both formats are supported here.
	objectTypeSchemas := parseObjectTypeSchemasToMap(pack.ObjectTypeSchemas)
	if objectTypeSchemas == nil && len(pack.ObjectTypeSchemas) > 0 {
		r.log.Warn("failed to parse object type schemas for type registration",
			slog.String("packId", pack.ID))
	}

	// The declared names the project's retirement record still hides. A retired
	// row is archived, so the per-type lookup below (which reads live rows) would
	// treat the declaration as new and write a fresh live row — silently undoing
	// the retirement. The plan therefore records a "retired" action for those
	// names and writes nothing for them (#1327). A name the project has declared
	// live again is not hidden, so re-creating the spelling keeps working.
	//
	// This read is the preview's: retirement takes the same per-project advisory
	// lock as the install (takeTreeLock), so the write re-reads it inside the
	// transaction below rather than trusting a value that can be stale by the
	// time it holds the lock (#1345).
	retiredNames, err := typeretirement.HiddenNames(ctx, r.db, projectID)
	if err != nil {
		r.log.Error("failed to read retired type names", logger.Error(err))
		return nil, apperror.NewDatabase("read retired type names", err)
	}

	plannedDeclarations := plannedInstallDeclarations(objectTypeSchemas, retiredNames)

	// Refuse a stored pack whose declared type names the write path would not
	// accept: a padded spelling is a second live registry row that no parent
	// lookup resolves (#1307), and a case-folded collision makes the stored
	// definition depend on map iteration order (#1289). A pack row can predate
	// the write-time guard (a builtin raw insert, or a pack created before the
	// rule existed), so the install re-checks what it is about to write.
	// Checked before the dry-run return, because a preview of a plan this
	// install will refuse is not a preview of anything.
	if err := refuseInvalidTypeDeclarations(pack.ObjectTypeSchemas); err != nil {
		return nil, err
	}

	// Parse ui_configs and extraction_prompts
	var uiConfigs map[string]json.RawMessage
	if len(pack.UIConfigs) > 0 {
		if err := json.Unmarshal(pack.UIConfigs, &uiConfigs); err != nil {
			r.log.Warn("failed to parse ui_configs", logger.Error(err))
		}
	}
	var extractionPrompts map[string]json.RawMessage
	if len(pack.ExtractionPrompts) > 0 {
		if err := json.Unmarshal(pack.ExtractionPrompts, &extractionPrompts); err != nil {
			r.log.Warn("failed to parse extraction_prompts", logger.Error(err))
		}
	}

	// Build result scaffold
	result := &AssignPackResult{
		DryRun:           req.DryRun,
		SchemaID:         pack.ID,
		SchemaName:       pack.Name,
		InstalledTypes:   []string{},
		SkippedTypes:     []string{},
		ShadowedTypes:    []ShadowedType{},
		MergedTypes:      []string{},
		ReplacedTypes:    []string{},
		RetiredTypes:     []string{},
		Conflicts:        []SchemaConflict{},
		AlreadyInstalled: alreadyAssigned,
	}

	// Re-assigning an installed pack must still reconcile the type registry:
	// an upgrade re-writes the pack row (same schema_id, new content) so the
	// project's registry would otherwise keep serving the first install's
	// definitions forever. Fall through to the per-type plan below instead of
	// returning early; the plan is idempotent for unchanged definitions.
	if alreadyAssigned {
		// Stamp the owning blueprint onto an existing assignment so blueprint
		// unapply can remove it; a pre-existing row may have been assigned
		// outside any blueprint (source_blueprint_id IS NULL). Only stamp when
		// the assignment is unowned or already owned by this blueprint's name
		// family (a version upgrade), mirroring applyAgents: never overwrite a
		// different blueprint's ownership. DeleteAssignmentIfOwned's claims
		// guard remains the real correctness gate.
		if req.SourceBlueprintID != nil && !req.DryRun {
			if _, err := r.db.NewRaw(`
				UPDATE kb.project_schemas ps
				SET source_blueprint_id = ?, updated_at = now()
				WHERE ps.id = ?
				  AND (
				      ps.source_blueprint_id IS NULL
				      OR EXISTS (
				          SELECT 1
				          FROM kb.blueprints owner, kb.blueprints incoming
				          WHERE owner.id = ps.source_blueprint_id
				            AND incoming.id = ?
				            AND owner.name = incoming.name
				      )
				  )
			`, req.SourceBlueprintID, existingAssignment.ID, req.SourceBlueprintID).Exec(ctx); err != nil {
				r.log.Error("failed to stamp source blueprint on existing assignment", logger.Error(err))
				return nil, apperror.ErrDatabase.WithInternal(err)
			}
		}
		result.AssignmentID = existingAssignment.ID
	}

	// Pre-compute per-type actions: install / skip / merge / replace. This read is
	// the preview: it runs before the transaction and the tree lock, so it feeds
	// the dry-run return and the early refusal only. The write re-reads and
	// re-plans inside the transaction (#1323, #1345).
	actions, err := r.planTypeActions(ctx, r.db, projectID, &pack, objectTypeSchemas, retiredNames, req)
	if err != nil {
		return nil, err
	}

	// Prove the type tree this install would leave behind, over the definitions it
	// actually writes rather than the raw declarations (design D7), and project the
	// catalogue ancestors a declared parent needs (design D5). A merge stores the
	// merged definition, where the existing declaration wins a conflicting property,
	// so validating the incoming declaration would refuse an install whose effective
	// tree is valid. A skip stores nothing at all: the tree gate proves only that
	// its declared parent resolves and the tree stays acyclic — re-validating a
	// stored definition nothing writes would let a project whose live row already
	// carries a conflict (a state with no write-path gate before #1318) refuse an
	// unrelated pack's install of that name (#1325).
	effective, preserved := effectiveInstallDefinitions(actions)
	// All gates above run before the dry-run return: a preview of a plan this
	// install would refuse is not a preview of anything (#1303).
	//
	// This plan also feeds the refusal below, but it is a preview only: it runs
	// outside the write transaction and lock, so it must never be the plan the
	// write persists. That plan is recomputed inside RunInTx, under the
	// per-project advisory lock, from the tree the lock protects (#1323).
	treePlan, err := planInstallTypeTree(ctx, r.db, projectID, plannedDeclarations, effective, preserved, false)
	if err != nil {
		return nil, err
	}

	// A cross-pack shadow is only the documented precedence when the two
	// declarations agree on the parent. A shadow with a different parent would
	// leave the project resolving a type the stored tree places somewhere else,
	// and a later tree write would then validate against one answer and read
	// another. Refuse it, naming both parents, so the pack that owns the name is
	// changed deliberately (install with merge) rather than silently contradicted
	// (task 3.4). The same refusal runs again inside the write transaction over
	// the locked plan.
	if err := refuseShadowedParentConflict(pack.Name, actions, treePlan); err != nil {
		return nil, err
	}

	// Populate result summary from the preview plan (the dry-run answer).
	recordActionSummary(result, actions)

	// A projected ancestor is part of what this install materialises: report it, so
	// a caller can tell an ancestor it did not name from one it did (design D5).
	result.ProjectedTypes = treePlan.projectedNames()

	// Dry-run: return preview without touching the database
	if req.DryRun {
		return result, nil
	}

	// Execute in a transaction
	now := time.Now()
	assignment := &ProjectMemorySchema{
		ProjectID:         projectID,
		SchemaID:          req.SchemaID,
		Active:            true,
		InstalledAt:       now,
		SourceBlueprintID: req.SourceBlueprintID,
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	// The write re-reads and re-plans inside the transaction, under the
	// per-project tree lock, so both the tree it validates and the definitions it
	// writes are the ones the lock protects: a concurrent CreateType, UpdateType
	// or batch write serializes on the same key and cannot move an edge or change
	// a documented type between the proof and the rows (design D7, #1323, #1345).
	// The plan above is only the preview.
	var lockedPlan *installTreePlan
	var lockedActions []typeAction
	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := LockTypeTree(ctx, tx, projectID); err != nil {
			return err
		}
		// Re-read the registry and re-derive every definition this transaction
		// writes, not just the tree edges it proves. A concurrent UpdateType that
		// won the lock before this install would otherwise leave the install
		// writing the merge it computed from the pre-lock row over the update
		// (#1345).
		//
		// The retirement record is re-read for the same reason: retirement takes
		// this lock too, so a retirement that landed after the preview read is
		// invisible to it, and planning from that stale record would write a live
		// row for a type the project just retired — the resurrection #1327 exists
		// to stop.
		lockedRetired, err := typeretirement.HiddenNames(ctx, tx, projectID)
		if err != nil {
			r.log.Error("failed to read retired type names under the tree lock", logger.Error(err))
			return apperror.NewDatabase("read retired type names", err)
		}
		lockedDeclarations := plannedInstallDeclarations(objectTypeSchemas, lockedRetired)
		planned, err := r.planTypeActions(ctx, tx, projectID, &pack, objectTypeSchemas, lockedRetired, req)
		if err != nil {
			return err
		}
		effective, preserved := effectiveInstallDefinitions(planned)
		plan, err := planInstallTypeTree(ctx, tx, projectID, lockedDeclarations, effective, preserved, false)
		if err != nil {
			return err
		}
		if err := refuseShadowedParentConflict(pack.Name, planned, plan); err != nil {
			return err
		}
		// The parent each action's row stores is the spelling the locked plan
		// resolves, not the pack's and not the preview's.
		for i := range planned {
			planned[i].parent = parentPtr(plan.parentOf(planned[i].name))
		}
		lockedPlan = plan
		lockedActions = planned
		switch {
		case alreadyAssigned:
			// A re-assign refreshes the pack's definitions; bump installed_at so
			// the refreshed pack is the newest assignment in the last-wins
			// ordering used by the compiled-types and graph-validation reads.
			// Re-activate too: assigning a pack is a request to use it, and an
			// assignment deactivated through UpdateAssignment would otherwise
			// refresh the registry while staying invisible to compiled types.
			if _, err := tx.NewUpdate().
				Model((*ProjectMemorySchema)(nil)).
				Set("active = ?", true).
				Set("installed_at = ?", now).
				Set("updated_at = ?", now).
				Where("id = ?", existingAssignment.ID).
				Exec(ctx); err != nil {
				return err
			}
			assignment.ID = existingAssignment.ID
		case hasSoftDeleted:
			if _, err := tx.NewUpdate().
				Model((*ProjectMemorySchema)(nil)).
				Set("removed_at = ?", nil).
				Set("active = ?", true).
				Set("installed_at = ?", now).
				Set("updated_at = ?", now).
				Set("source_blueprint_id = ?", req.SourceBlueprintID).
				Where("id = ?", softDeleted.ID).
				Exec(ctx); err != nil {
				return err
			}
			assignment.ID = softDeleted.ID
		default:
			if _, err := tx.NewInsert().Model(assignment).Returning("id").Exec(ctx); err != nil {
				return err
			}
		}

		// The catalogue ancestors a declared parent needs are rows too: write them
		// first, so the pack's own rows land in a tree whose parents already exist
		// (design D5). They are projected, not installed, and never overwrite a
		// live row.
		if err := writeProjectedAncestors(ctx, tx, projectID, lockedPlan); err != nil {
			return err
		}
		return r.assignPackWithTypesTx(ctx, tx, projectID, userID, req.SchemaID, lockedActions, uiConfigs, extractionPrompts, now)
	})

	if err != nil {
		// A tree refusal is the caller's input, not a database failure: preserve
		// the apperror the in-transaction plan or gate returned so the handler
		// still answers 400/409 instead of masking it as a 500.
		if _, ok := errors.AsType[*apperror.Error](err); ok {
			return nil, err
		}
		r.log.Error("failed to assign pack with types", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}

	// Report the plan the write actually persisted, not the preview's: under
	// contention the two can differ (a parent may have been installed between
	// them), and the caller is told what this install materialised.
	result.ProjectedTypes = lockedPlan.projectedNames()
	// The per-type decisions are the locked plan's too: a type another writer
	// installed while this install waited is reported as the install wrote it.
	recordActionSummary(result, lockedActions)
	result.AssignmentID = assignment.ID
	return result, nil
}

// appendDeclaredConfigColumns extends an UPDATE's SET list with the config
// columns the incoming pack actually declares for typeName. Columns the pack
// does not mention are left alone, so a refresh or a cross-pack merge never
// wipes a per-project customisation of a type whose pack carries no ui/extraction
// data for it.
func appendDeclaredConfigColumns(
	set string,
	args []any,
	typeName string,
	uiConfigs, extractionPrompts map[string]json.RawMessage,
	uiJSON, extractionJSON string,
) (string, []any) {
	if _, ok := uiConfigs[typeName]; ok {
		set += ", ui_config = ?"
		args = append(args, uiJSON)
	}
	if _, ok := extractionPrompts[typeName]; ok {
		set += ", extraction_config = ?"
		args = append(args, extractionJSON)
	}
	return set, args
}

// assignPackWithTypesTx applies precomputed per-type registry actions inside an
// existing transaction. AssignPackWithTypes and RestoreTypeRegistryTx share it
// so install/merge/restore semantics live in one place. Callers own the
// surrounding transaction; this never opens a nested one.
func (r *Repository) assignPackWithTypesTx(
	ctx context.Context,
	tx bun.Tx,
	projectID, userID, schemaID string,
	actions []typeAction,
	uiConfigs, extractionPrompts map[string]json.RawMessage,
	now time.Time,
) error {
	for _, a := range actions {
		uiConfigJSON := ""
		if uiConfigs != nil {
			if cfg, ok := uiConfigs[a.name]; ok {
				uiConfigJSON = string(cfg)
			}
		}
		extractionConfigJSON := ""
		if extractionPrompts != nil {
			if cfg, ok := extractionPrompts[a.name]; ok {
				extractionConfigJSON = string(cfg)
			}
		}
		if uiConfigJSON == "" {
			uiConfigJSON = "{}"
		}
		if extractionConfigJSON == "" {
			extractionConfigJSON = "{}"
		}

		switch a.action {
		case "install":
			if a.overProjected {
				// The live row exists only as a structural projection (design D5),
				// so this install names the type: write the pack's declaration over
				// it and clear the flag (task 4.8). The source becomes the pack's
				// like an inserted install row; the definition columns are the ones
				// the INSERT below sets. schema_version is left alone, matching the
				// replace writer, which also replaces a definition in place.
				//
				// The parent is written too, and deliberately differs from the other
				// adoption writers. An install is authoritative over the tree its
				// pack declares — the same rule the "replace" action below follows
				// when a re-install carries a different parent — so the adopted row's
				// edge follows the declaration. The discovery apply and the batch
				// writer (create-schema) keep the stored edge instead: neither is an
				// install of a declared tree (discovery's pack is derived, and the
				// project's tree is not the pack's to rewrite per D14; the batch
				// caller named a type, not a new parent for it). Pinned by
				// TestPackInstallReparentsTheAdoptedProjection.
				//
				// `AND projected` is the same guard the create/adopt and discovery
				// writers carry: a concurrent write that already adopted the row must
				// not have its definition overwritten. Every writer takes the
				// per-project tree lock, so it cannot race in practice; the guard
				// keeps that from becoming an assumption, and a rewrite of zero rows
				// is a stale plan and fails loudly rather than silently skipping.
				res, err := tx.NewRaw(`
					UPDATE kb.project_object_schema_registry
					SET source = 'template', schema_id = ?, json_schema = ?, ui_config = ?,
					    extraction_config = ?, enabled = true, created_by = ?, parent_type = ?,
					    projected = false, updated_at = ?
					WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
					  AND projected = true
				`, schemaID, string(a.incomingSchema), uiConfigJSON, extractionConfigJSON,
					nullableUUID(userID), nullableParent(actionParent(a)), now, projectID, a.name).Exec(ctx)
				if err != nil {
					return err
				}
				adopted, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if adopted != 1 {
					return fmt.Errorf("adopt projected type %q: rewrote %d rows, want the one planned projection", a.name, adopted)
				}
				continue
			}
			_, err := tx.NewRaw(`
				INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_id, json_schema, ui_config, extraction_config, enabled, created_by, parent_type)
				VALUES (?, ?, 'template', ?, ?, ?, ?, true, ?, ?)
			`, projectID, a.name, schemaID, string(a.incomingSchema), uiConfigJSON, extractionConfigJSON, nullableUUID(userID), nullableParent(actionParent(a))).Exec(ctx)
			if err != nil {
				return err
			}

		case "replace":
			// The pack owns the type (an upgrade): the incoming definition is
			// authoritative, so removed properties are removed too, and the type
			// is re-enabled — re-installing a pack is a request for its types to
			// be available, and a stale per-type disable would otherwise leave an
			// upgraded type invisible. Config columns the pack does not declare
			// keep their current value: a per-project customisation
			// (schemaregistry.UpdateType) must not be wiped by a version bump
			// that carries no appearance/extraction data.
			//
			// The parent is written too: a re-install whose pack declares a
			// different parent is a re-parent, and the trigger records it as a new
			// version because parent_type is in the snapshot condition. An
			// unchanged parent writes the same value and fires nothing.
			set := "json_schema = ?, schema_id = ?, parent_type = ?, enabled = true, updated_at = ?"
			args := []any{string(a.incomingSchema), schemaID, nullableParent(actionParent(a)), now}
			set, args = appendDeclaredConfigColumns(set, args, a.name, uiConfigs, extractionPrompts, uiConfigJSON, extractionConfigJSON)
			args = append(args, projectID, a.name)
			// The name match folds case, like the uniqueness it mirrors
			// (uq_object_schema_registry_project_type_lower): the row the
			// action was computed from may spell the name differently, and an
			// exact-case UPDATE would then affect nothing while the install
			// still reported success. The liveness predicate mirrors the read
			// that planned the action (#1259): a preserved row may share the
			// declared spelling (the uniqueness index is partial on the same
			// predicate, 00352), so without it this UPDATE could rewrite the
			// archived history row rather than the live one the plan named. It
			// is the defensive half of the planning read, held here so the
			// write and the plan agree by construction.
			if _, err := tx.NewRaw(`
				UPDATE kb.project_object_schema_registry
				SET `+set+`
				WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
			`, args...).Exec(ctx); err != nil {
				return err
			}

		case "merge":
			if len(a.mergedSchema) > 0 {
				// The merged definition becomes the effective one and ownership
				// moves to the pack just installed, so all read paths (registry,
				// compiled types, graph validation) agree that the newest
				// install defines the type. Existing property definitions still
				// win over incoming ones (mergeSchemas), so a merge is additive.
				set := "json_schema = ?, schema_id = ?, parent_type = ?, enabled = true, updated_at = ?"
				args := []any{string(a.mergedSchema), schemaID, nullableParent(actionParent(a)), now}
				set, args = appendDeclaredConfigColumns(set, args, a.name, uiConfigs, extractionPrompts, uiConfigJSON, extractionConfigJSON)
				args = append(args, projectID, a.name)
				// Folded for the same reason as the replace above: the merged
				// row may hold the name in another case. The liveness predicate
				// is there for the same reason too: only the live row takes the
				// merged definition (#1259).
				if _, err := tx.NewRaw(`
					UPDATE kb.project_object_schema_registry
					SET `+set+`
					WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
				`, args...).Exec(ctx); err != nil {
					return err
				}
			}

		case "restore":
			// Rewrite the row only when it belongs to one of the migration's
			// schemas; a type installed by an unrelated pack must not be
			// clobbered.
			updated, err := restoreOwnedRegistryRowTx(ctx, tx, projectID, schemaID, a, uiConfigJSON, extractionConfigJSON, now)
			if err != nil {
				return err
			}
			if updated {
				continue
			}
			// No owned row exists. Insert only when the type is not registered
			// at all, so restoring never creates a duplicate type_name row or
			// shadows another pack's type.
			var count int
			if err := tx.NewRaw(`
				SELECT COUNT(*) FROM kb.project_object_schema_registry
				WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
			`, projectID, a.name).Scan(ctx, &count); err != nil {
				return err
			}
			if count == 0 {
				_, err := tx.NewRaw(`
					INSERT INTO kb.project_object_schema_registry
					(project_id, type_name, source, schema_id, json_schema, ui_config, extraction_config, enabled, created_by, parent_type)
					VALUES (?, ?, 'template', ?, ?, ?, ?, true, ?, ?)
				`, projectID, a.name, schemaID, string(a.incomingSchema), uiConfigJSON, extractionConfigJSON, nullableUUID(userID), nullableParent(actionParent(a))).Exec(ctx)
				if err != nil {
					return err
				}
			}

		case "skip":
			if a.repointFromSchemaID != "" {
				// The incoming declaration wins the read paths, so the registry
				// row must name this pack instead of the one whose definition the
				// newest assignment superseded (#1589). Bumping schema_version
				// makes the version trigger record the handover: the previous
				// version keeps the old schema_id, the new one carries this pack's.
				// The definition columns are untouched — a skip writes no
				// definition — and the expected owner in the predicate makes a
				// stale plan fail loudly instead of moving a row another writer has
				// since re-owned.
				res, err := tx.NewRaw(`
					UPDATE kb.project_object_schema_registry
					SET schema_id = ?, schema_version = schema_version + 1, updated_at = ?
					WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
					  AND schema_id = ?
				`, schemaID, now, projectID, a.name, a.repointFromSchemaID).Exec(ctx)
				if err != nil {
					return err
				}
				moved, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if moved != 1 {
					return fmt.Errorf("re-point shadowed type %q: rewrote %d rows, want the one planned registry row", a.name, moved)
				}
				r.log.Info("type already registered, registry ownership moved to the newest declaration",
					slog.String("typeName", a.name),
					slog.String("projectId", projectID),
					slog.String("previousOwnerSchemaId", a.repointFromSchemaID))
				continue
			}
			r.log.Info("type already registered, skipping",
				slog.String("typeName", a.name),
				slog.String("projectId", projectID))
		}
	}
	return nil
}

// restoreOwnedRegistryRowTx updates the registry row for a.name when it is
// owned by one of the action's schemas. Returns true when a row was rewritten.
func restoreOwnedRegistryRowTx(
	ctx context.Context,
	tx bun.Tx,
	projectID, schemaID string,
	a typeAction,
	uiConfigJSON, extractionConfigJSON string,
	now time.Time,
) (bool, error) {
	ids := make([]string, 0, len(a.ownedSchemaIDs))
	for _, id := range a.ownedSchemaIDs {
		if id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return false, nil
	}
	res, err := tx.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET json_schema = ?,
		    ui_config = ?,
		    extraction_config = ?,
		    schema_id = ?,
		    parent_type = COALESCE(?, parent_type),
		    enabled = true,
		    updated_at = ?
		WHERE project_id = ?
		  AND type_name = ?
		  AND schema_id IN (?)
	`, string(a.incomingSchema), uiConfigJSON, extractionConfigJSON, schemaID, nullableParent(actionParent(a)), now, projectID, a.name, bun.In(ids)).Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// RestoreTypeRegistryTx restores the project's type registry to the from-pack
// state for the types owned by this from/to schema pair.
//
// Reconciliation is driven by schema ownership, not by name alone:
//
//  1. Every template registry row owned by FROM or TO (schema_id IN
//     {from.ID, to.ID}) whose type_name is not part of the from-pack is
//     deleted. This removes to-only additions AND rows left behind by an
//     in-place type rename, where MigrateTypes changes the row's type_name
//     while leaving its schema_id pointing at the original owner. The old
//     name+to-pack-ID predicate could not see such a row: the from-pack
//     restore looked it up under the old name, and the row's (renamed) name
//     was not in the to-only set.
//  2. The from-pack's types are (re)written via the shared restore writer,
//     adopting any owned row that already carries the from name and inserting
//     only when the name is otherwise unregistered.
//
// It is transaction-aware: the caller MUST invoke it inside the same
// transaction as the property-data restore so the rollback is atomic — this
// method never opens its own transaction. Rows owned by other packs/schemas
// are never modified or removed.
func (r *Repository) RestoreTypeRegistryTx(ctx context.Context, tx bun.Tx, projectID, userID string, fromPack, toPack *GraphMemorySchema) error {
	if fromPack == nil || toPack == nil {
		return fmt.Errorf("from and to packs are required")
	}

	now := time.Now()

	// A restore re-instates the from-pack version verbatim as part of an
	// object-data rollback, so it is not an install of new user input: the
	// recorded pack row is immutable and the operator has no way to edit a bad
	// declaration out of it. Running the whole install name gate here would
	// abort the rollback for a project that stored a padded name before the
	// write-time guard existed (#1324), with no remedy. The gate's rules are
	// therefore separated, because they fail differently:
	//
	//   * a padded spelling is restored verbatim and named in a warning. The
	//     row comes back exactly as the pack declared it, which is what a
	//     rollback means, and refusing it would strand the project.
	//   * a spelling carrying the archive marker is refused before any write.
	//     Unlike padding it cannot be stored: the registry's CHECK rejects a
	//     live row carrying the marker, so the insert would abort the whole
	//     rollback after the operator was told the types were restored. The
	//     marker also has to stay unambiguous for readers resolving archived
	//     spellings, so the refusal is the only legible answer (#1363).
	//   * a pair of declarations differing only in case is still refused. The
	//     registry's uniqueness folds case, so only one of the two can be
	//     written, and choosing by map order would silently drop a definition
	//     while this function reports the pack restored verbatim.
	if err := refuseArchiveMarkedTypeDeclarations(fromPack.ObjectTypeSchemas); err != nil {
		return err
	}
	if err := refuseCaseVariantTypeDeclarations(fromPack.ObjectTypeSchemas); err != nil {
		// The rollback converts an *apperror.Error back to the caller unchanged,
		// dropping any fmt.Errorf wrapper on the way, so the context an operator
		// needs has to be in the app error's own message: the gate's text says
		// "declare the type under a single spelling", which is impossible for a
		// historic pack version nobody can edit.
		appErr, ok := errors.AsType[*apperror.Error](err)
		if !ok {
			return err
		}
		return &apperror.Error{
			HTTPStatus: appErr.HTTPStatus,
			Code:       appErr.Code,
			Message: "a rollback cannot restore this pack's types as written: two of its declarations differ " +
				"only in case and the registry holds one row per type ignoring case, so restoring both is " +
				"impossible and restoring one would silently drop the other definition. " + appErr.Message,
			Internal: appErr.Internal,
		}
	}
	if invalid := invalidTypeDeclarations(fromPack.ObjectTypeSchemas); len(invalid) > 0 {
		names := make([]string, len(invalid))
		for i, declaration := range invalid {
			names[i] = declaration.name
		}
		r.log.Warn("restoring a type registry with type names the install path would refuse; restoring them verbatim",
			slog.String("projectId", projectID),
			slog.String("schemaId", fromPack.ID),
			slog.String("typeNames", strings.Join(names, ", ")))
	}

	actions, fromTypeNames := buildRestoreTypeRegistryPlan(fromPack, toPack)

	var uiConfigs map[string]json.RawMessage
	if len(fromPack.UIConfigs) > 0 {
		if err := json.Unmarshal(fromPack.UIConfigs, &uiConfigs); err != nil {
			r.log.Warn("failed to parse ui_configs during registry restore", logger.Error(err))
		}
	}
	var extractionPrompts map[string]json.RawMessage
	if len(fromPack.ExtractionPrompts) > 0 {
		if err := json.Unmarshal(fromPack.ExtractionPrompts, &extractionPrompts); err != nil {
			r.log.Warn("failed to parse extraction_prompts during registry restore", logger.Error(err))
		}
	}

	// Step 1: remove owned rows that are not part of the from-pack. Done before
	// the restore so a renamed row cannot linger alongside the re-created
	// original.
	if err := deleteOwnedRegistryRowsTx(ctx, tx, projectID, fromPack.ID, toPack.ID, fromTypeNames); err != nil {
		return fmt.Errorf("remove superseded registry rows: %w", err)
	}

	// Step 2: (re)write the from-pack's types. Rows owned by other packs that
	// share a name are never touched (the restore writer is scoped to
	// ownedSchemaIDs) and prevent an unsafe duplicate insert.
	if err := r.assignPackWithTypesTx(ctx, tx, projectID, userID, fromPack.ID, actions, uiConfigs, extractionPrompts, now); err != nil {
		return fmt.Errorf("restore from-pack types: %w", err)
	}

	return nil
}

// deleteOwnedRegistryRowsTx deletes template registry rows owned by either
// schema of the from/to pair whose type_name is not part of the from-pack.
// When fromTypeNames is empty every owned row is removed. Rows owned by other
// schemas are never touched.
func deleteOwnedRegistryRowsTx(ctx context.Context, tx bun.Tx, projectID, fromID, toID string, fromTypeNames []string) error {
	owned := bun.In([]string{fromID, toID})
	if len(fromTypeNames) == 0 {
		_, err := tx.NewRaw(`
			DELETE FROM kb.project_object_schema_registry
			WHERE project_id = ? AND schema_id IN (?) AND source = 'template'
		`, projectID, owned).Exec(ctx)
		return err
	}
	_, err := tx.NewRaw(`
		DELETE FROM kb.project_object_schema_registry
		WHERE project_id = ? AND schema_id IN (?) AND source = 'template' AND type_name NOT IN (?)
	`, projectID, owned, bun.In(fromTypeNames)).Exec(ctx)
	return err
}

// buildRestoreTypeRegistryPlan derives the registry writes needed to restore
// the from-pack state: one "restore" action per from-pack type, plus the list
// of from-pack type names that defines which owned rows survive the
// reconciliation delete. It is pure so the selection logic is unit-testable
// without a database.
func buildRestoreTypeRegistryPlan(fromPack, toPack *GraphMemorySchema) (actions []typeAction, fromTypeNames []string) {
	if fromPack == nil || toPack == nil {
		return nil, nil
	}
	fromTypes := parseObjectTypeSchemasToMap(fromPack.ObjectTypeSchemas)

	actions = make([]typeAction, 0, len(fromTypes))
	fromTypeNames = make([]string, 0, len(fromTypes))
	for name, schemaJSON := range fromTypes {
		action := typeAction{
			name:           name,
			incomingSchema: schemaJSON,
			action:         "restore",
			ownedSchemaIDs: []string{fromPack.ID, toPack.ID},
		}
		// The from-pack's declared parent comes back with its definition. An
		// omitted parent leaves the stored edge alone: a restore re-instates a
		// previous version, it does not re-prove the tree.
		if node := TypeNodeFromDefinition(name, schemaJSON); node.Parent != "" {
			action.parent = parentPtr(node.Parent)
		}
		actions = append(actions, action)
		fromTypeNames = append(fromTypeNames, name)
	}
	return actions, fromTypeNames
}

// mergeSchemas additively merges incomingSchema properties into existingSchema.
// New properties from incoming are added; existing properties are never overwritten.
// Returns the merged schema, the list of added property names, and any property-level conflicts.
func mergeSchemas(existing, incoming json.RawMessage) (merged json.RawMessage, added []string, conflicts []PropertyConflict, err error) {
	var existingMap map[string]json.RawMessage
	var incomingMap map[string]json.RawMessage

	if err = json.Unmarshal(existing, &existingMap); err != nil {
		return nil, nil, nil, err
	}
	if err = json.Unmarshal(incoming, &incomingMap); err != nil {
		return nil, nil, nil, err
	}

	// Work on the "properties" sub-object if present (JSON Schema draft-07 style)
	existingProps, _ := extractProperties(existingMap)
	incomingProps, _ := extractProperties(incomingMap)

	mergedProps := make(map[string]json.RawMessage, len(existingProps))
	for k, v := range existingProps {
		mergedProps[k] = v
	}

	for propName, incomingDef := range incomingProps {
		if existingDef, exists := mergedProps[propName]; exists {
			// Conflict: same property name — existing wins
			conflicts = append(conflicts, PropertyConflict{
				Property:    propName,
				ExistingDef: existingDef,
				IncomingDef: incomingDef,
				Resolution:  "existing_wins",
			})
		} else {
			mergedProps[propName] = incomingDef
			added = append(added, propName)
		}
	}

	// Reconstruct merged schema
	mergedMap := make(map[string]json.RawMessage, len(existingMap))
	for k, v := range existingMap {
		mergedMap[k] = v
	}
	if len(mergedProps) > 0 {
		propsBytes, marshalErr := json.Marshal(mergedProps)
		if marshalErr != nil {
			return nil, nil, nil, marshalErr
		}
		mergedMap["properties"] = propsBytes
	}
	// A scope-key declaration is schema metadata (like a label). Existing wins;
	// otherwise adopt the incoming declaration so an assignment/merge carries it
	// into the registry (issue #1148).
	if _, has := mergedMap["scopeKey"]; !has {
		if _, hasSnake := mergedMap["scope_key"]; !hasSnake {
			if v, ok := incomingMap["scopeKey"]; ok {
				mergedMap["scopeKey"] = v
			} else if v, ok := incomingMap["scope_key"]; ok {
				mergedMap["scope_key"] = v
			}
		}
	}

	merged, err = json.Marshal(mergedMap)
	return merged, added, conflicts, err
}

// extractProperties pulls the "properties" key from a JSON Schema map.
// Returns nil map if key is absent or not an object.
func extractProperties(schemaMap map[string]json.RawMessage) (map[string]json.RawMessage, bool) {
	raw, ok := schemaMap["properties"]
	if !ok {
		return map[string]json.RawMessage{}, false
	}
	var props map[string]json.RawMessage
	if err := json.Unmarshal(raw, &props); err != nil {
		return map[string]json.RawMessage{}, false
	}
	return props, true
}

// ---------------------------------------------------------------------------
// DB accessor (task 4.x prerequisite)
// ---------------------------------------------------------------------------

// DB returns the underlying database handle for use by cross-domain orchestrators.
func (r *Repository) DB() bun.IDB {
	return r.db
}

// ---------------------------------------------------------------------------
// Migration-aware pack accessors (tasks 4.1–4.2)
// ---------------------------------------------------------------------------

// GetPackByID returns a schema by ID without ownership checks.
// Used internally by migration orchestration where ownership is already verified.
func (r *Repository) GetPackByID(ctx context.Context, packID string) (*GraphMemorySchema, error) {
	var pack GraphMemorySchema
	err := r.db.NewSelect().
		Model(&pack).
		Where("id = ?", packID).
		Scan(ctx)
	if err != nil {
		return nil, apperror.ErrNotFound.WithMessage("schema not found")
	}
	return &pack, nil
}

// GetPackByNameVersion returns a schema by (name, version) from the global registry.
func (r *Repository) GetPackByNameVersion(ctx context.Context, name, version string) (*GraphMemorySchema, error) {
	var pack GraphMemorySchema
	err := r.db.NewSelect().
		Model(&pack).
		Where("name = ?", name).
		Where("version = ?", version).
		Limit(1).
		Scan(ctx)
	if err != nil {
		return nil, apperror.ErrNotFound.WithMessage("schema not found")
	}
	return &pack, nil
}

// GetBuiltinPackByNameVersion returns the global builtin schema (source='builtin')
// by (name, version). Backed by the graph_schemas_builtin_name_version_key
// partial unique index. Used by blueprint apply for origin='builtin' packs.
func (r *Repository) GetBuiltinPackByNameVersion(ctx context.Context, name, version string) (*GraphMemorySchema, error) {
	var pack GraphMemorySchema
	err := r.db.NewSelect().
		Model(&pack).
		Where("name = ?", name).
		Where("version = ?", version).
		Where("source = 'builtin'").
		Limit(1).
		Scan(ctx)
	if err != nil {
		return nil, apperror.NewNotFound("schema", name)
	}
	return &pack, nil
}

// GetProjectPackByNameVersion returns a project-scoped schema (project_id =
// projectID) by (name, version). Used by blueprint apply for origin='user'/'import'
// packs, which must never reuse another project's pack.
func (r *Repository) GetProjectPackByNameVersion(ctx context.Context, projectID, name, version string) (*GraphMemorySchema, error) {
	var pack GraphMemorySchema
	err := r.db.NewSelect().
		Model(&pack).
		Where("project_id = ?", projectID).
		Where("name = ?", name).
		Where("version = ?", version).
		Limit(1).
		Scan(ctx)
	if err != nil {
		return nil, apperror.NewNotFound("schema", name)
	}
	return &pack, nil
}

// GetLatestProjectPackByName returns the project-scoped pack with this name,
// newest first, regardless of version. Provider packs are code-owned and
// reconciled in place, so name (not name+version) identifies the one row.
func (r *Repository) GetLatestProjectPackByName(ctx context.Context, projectID, name string) (*GraphMemorySchema, error) {
	var pack GraphMemorySchema
	err := r.db.NewSelect().
		Model(&pack).
		Where("project_id = ?", projectID).
		Where("name = ?", name).
		Order("created_at DESC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		return nil, apperror.NewNotFound("schema", name)
	}
	return &pack, nil
}

// SupersedeAssignments soft-deletes every other active assignment of the same
// pack name in the project, leaving only currentSchemaID active. Called when a
// newer version of a pack is installed (or a no-migration version bump) so the
// compiled schema view does not keep duplicated types from older versions.
// Mirror of blueprints.SupersedeApplications, at the schema-assignment level.
func (r *Repository) SupersedeAssignments(ctx context.Context, projectID, schemaName, currentSchemaID string) error {
	_, err := r.db.NewRaw(`
		UPDATE kb.project_schemas
		SET removed_at = NOW(), active = false, updated_at = NOW()
		WHERE project_id = ?
		  AND schema_id <> ?
		  AND removed_at IS NULL
		  AND schema_id IN (SELECT id FROM kb.graph_schemas WHERE name = ?)
	`, projectID, currentSchemaID, schemaName).Exec(ctx)
	if err != nil {
		r.log.Error("failed to supersede schema assignments", logger.Error(err))
		return apperror.ErrDatabase.WithInternal(err)
	}
	return nil
}

// GetInstalledSchemasByName returns all active installed schema records for a
// project that match the given schema name (across all versions).
// Task 4.3.
func (r *Repository) GetInstalledSchemasByName(ctx context.Context, projectID, schemaName string) ([]GraphMemorySchema, error) {
	var packs []GraphMemorySchema
	// Use Model(&packs) so only the struct's mapped columns are selected —
	// graph_schemas has extra columns (e.g. discovery_job_id) not mapped on
	// GraphMemorySchema, which a SELECT gs.* would fail to scan.
	err := r.db.NewSelect().
		Model(&packs).
		Join("JOIN kb.project_schemas AS ps ON ps.schema_id = gtp.id").
		Where("ps.project_id = ?", projectID).
		Where("ps.removed_at IS NULL").
		Where("gtp.name = ?", schemaName).
		Order("ps.installed_at DESC").
		Scan(ctx)
	if err != nil {
		r.log.Error("failed to get installed schemas by name", logger.Error(err))
		return nil, apperror.ErrDatabase.WithInternal(err)
	}
	if packs == nil {
		return []GraphMemorySchema{}, nil
	}
	return packs, nil
}

// ---------------------------------------------------------------------------
// CreatePack / UpdatePack — Migrations column support (task 4.1)
// ---------------------------------------------------------------------------

// CreatePackWithMigrations creates a new schema including the optional Migrations JSONB column.
// This method is used internally; the public-facing CreatePack delegates here.
// NOTE: repository.CreatePack is updated to forward Migrations from the request.
// We achieve this by patching the pack struct after construction.

// ---------------------------------------------------------------------------
// Migration job CRUD (tasks 4.4–4.7)
// ---------------------------------------------------------------------------

// CreateMigrationJob inserts a new schema_migration_jobs record.
func (r *Repository) CreateMigrationJob(ctx context.Context, job *SchemaMigrationJob) error {
	chainJSON, err := json.Marshal(job.Chain)
	if err != nil {
		return fmt.Errorf("marshal chain: %w", err)
	}
	err = r.db.NewRaw(`
		INSERT INTO kb.schema_migration_jobs
		(project_id, from_schema_id, to_schema_id, chain, status, risk_level,
		 objects_migrated, objects_failed, auto_uninstall, created_at)
		VALUES (uuid(?), uuid(?), uuid(?), ?, ?, ?,
		        ?, ?, ?, ?)
		RETURNING id
	`, job.ProjectID, job.FromSchemaID, job.ToSchemaID, string(chainJSON),
		job.Status, job.RiskLevel,
		job.ObjectsMigrated, job.ObjectsFailed, job.AutoUninstall, job.CreatedAt).
		Scan(ctx, &job.ID)
	if err != nil {
		r.log.Error("failed to create migration job", logger.Error(err))
		return apperror.ErrDatabase.WithInternal(err)
	}
	return nil
}

// GetMigrationJob returns a migration job by ID.
func (r *Repository) GetMigrationJob(ctx context.Context, jobID string) (*SchemaMigrationJob, error) {
	var job SchemaMigrationJob
	err := r.db.NewSelect().
		Model(&job).
		Where("id = ?", jobID).
		Scan(ctx)
	if err != nil {
		return nil, apperror.ErrNotFound.WithMessage("migration job not found")
	}
	return &job, nil
}

// UpdateMigrationJob updates a migration job's mutable fields.
func (r *Repository) UpdateMigrationJob(ctx context.Context, job *SchemaMigrationJob) error {
	q := r.db.NewUpdate().
		Model(job).
		Where("id = ?", job.ID).
		Set("status = ?", job.Status).
		Set("objects_migrated = ?", job.ObjectsMigrated).
		Set("objects_failed = ?", job.ObjectsFailed)

	if job.Error != nil {
		q = q.Set("error = ?", *job.Error)
	}
	if job.StartedAt != nil {
		q = q.Set("started_at = ?", job.StartedAt)
	}
	if job.CompletedAt != nil {
		q = q.Set("completed_at = ?", job.CompletedAt)
	}
	if job.RiskLevel != "" {
		q = q.Set("risk_level = ?", job.RiskLevel)
	}

	_, err := q.Exec(ctx)
	if err != nil {
		r.log.Error("failed to update migration job", logger.Error(err))
		return apperror.ErrDatabase.WithInternal(err)
	}
	return nil
}

// FindActiveMigrationJob returns the first pending or running migration job for
// the given project/from/to schema combination. Used for deduplication.
func (r *Repository) FindActiveMigrationJob(ctx context.Context, projectID, fromSchemaID, toSchemaID string) (*SchemaMigrationJob, error) {
	var job SchemaMigrationJob
	err := r.db.NewSelect().
		Model(&job).
		Where("project_id = ?", projectID).
		Where("from_schema_id = ?", fromSchemaID).
		Where("to_schema_id = ?", toSchemaID).
		Where("status IN (?)", bun.In([]string{"pending", "running"})).
		Order("created_at ASC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		// No active job found — not an error for the caller
		return nil, nil //nolint:nilerr
	}
	return &job, nil
}

// FindMigrationJobByToPackVersion returns the most recent migration job in the
// project whose target pack (kb.graph_schemas) carries the given human version.
// It returns (nil, nil) when no matching job exists.
//
// kb.schema_migration_jobs is the table that persists from_schema_id and
// to_schema_id. kb.schema_migration_runs stores human version strings instead,
// so it cannot resolve schema IDs on its own.
func (r *Repository) FindMigrationJobByToPackVersion(ctx context.Context, projectID, toVersion string) (*SchemaMigrationJob, error) {
	if toVersion == "" {
		return nil, nil
	}
	var job SchemaMigrationJob
	err := r.db.NewSelect().
		Model(&job).
		Join("JOIN kb.graph_schemas AS gs ON gs.id = smj.to_schema_id").
		Where("smj.project_id = ?", projectID).
		Where("gs.version = ?", toVersion).
		OrderExpr("(smj.status = 'completed') DESC").
		Order("smj.created_at DESC").
		Order("smj.id DESC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		r.log.Error("failed to find migration job by to-pack version", logger.Error(err))
		return nil, apperror.NewInternal("failed to find migration job by to-pack version", err)
	}
	return &job, nil
}

// FindMigrationRunFromVersion returns the from_version recorded by the most
// recent kb.schema_migration_runs row in the project whose to_version matches.
// It returns ("", nil) when no matching run exists.
func (r *Repository) FindMigrationRunFromVersion(ctx context.Context, projectID, toVersion string) (string, error) {
	if toVersion == "" {
		return "", nil
	}
	var fromVersion string
	err := r.db.NewRaw(`
		SELECT from_version
		FROM kb.schema_migration_runs
		WHERE project_id = ? AND to_version = ?
		ORDER BY started_at DESC
		LIMIT 1
	`, projectID, toVersion).Scan(ctx, &fromVersion)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		r.log.Error("failed to find migration run by to-version", logger.Error(err))
		return "", apperror.NewInternal("failed to find migration run by to-version", err)
	}
	return fromVersion, nil
}

// GetProjectPackByVersion returns an active pack assigned to the project whose
// human version matches. Used to resolve a migration's to-pack when only
// version-only run records are available.
func (r *Repository) GetProjectPackByVersion(ctx context.Context, projectID, version string) (*GraphMemorySchema, error) {
	var pack GraphMemorySchema
	err := r.db.NewSelect().
		Model(&pack).
		Join("JOIN kb.project_schemas AS ps ON ps.schema_id = gtp.id").
		Where("ps.project_id = ?", projectID).
		Where("ps.removed_at IS NULL").
		Where("gtp.version = ?", version).
		Order("ps.installed_at DESC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, apperror.NewNotFound("pack version", version)
		}
		r.log.Error("failed to get project pack by version", logger.Error(err))
		return nil, apperror.NewInternal("failed to get project pack by version", err)
	}
	return &pack, nil
}
