package schemaregistry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// errTypeNotFound reports that no registry row addresses the requested
// spelling. GetTypeByName returns it for a spelling with no live row, and the
// version-history read uses it to tell "the live type is absent" (fall back to
// the archived spelling) from any other failure.
var errTypeNotFound = errors.New("type not found")

// Repository handles database operations for the schema registry
type Repository struct {
	db bun.IDB
	// catalogue is the shipped vocabulary the write path validates a parent
	// against and projects a missing ancestor from (design D5, D7). It is a
	// dependency rather than a per-request load: the same value feeds the
	// ancestry reconciliation, so the two cannot disagree.
	catalogue Catalogue
	// catalogueNodes is catalogue rendered once as the tree validator's input.
	catalogueNodes []schemas.TypeNode
	// tree is the reconciler whose resolveAncestor the write path calls, so a
	// registry create projects a catalogue parent's chain through the same code
	// the reconciliation does instead of a second projection.
	tree *TreeReconciler
	// audit records schema mutations in the project journal. Optional: it is
	// attached by the server's fx graph (journal.Module provides the sink) and
	// absent in a CLI or a test that builds the repository by hand.
	audit graph.EventSink
	// enqueuer re-queues objects for embedding. A merge changes every retyped
	// object's type, which is part of the embedding text, so the stored vectors
	// are stale until it runs. Optional for the same reason as audit.
	enqueuer graph.EmbeddingEnqueuer
}

// RepositoryOption attaches an optional dependency to a Repository. It exists so
// the two side-effect sinks a merge needs can be wired by the fx graph without
// making every caller (a CLI, a test) construct them.
type RepositoryOption func(*Repository)

// WithEventSink makes the repository record schema mutations through sink.
func WithEventSink(sink graph.EventSink) RepositoryOption {
	return func(r *Repository) { r.audit = sink }
}

// WithEmbeddingEnqueuer makes the repository re-queue retyped objects for
// embedding.
func WithEmbeddingEnqueuer(enqueuer graph.EmbeddingEnqueuer) RepositoryOption {
	return func(r *Repository) { r.enqueuer = enqueuer }
}

// withOptions attaches optional dependencies to an existing repository. It is
// the decorator's entry point: fx builds the repository, then the module hands it
// the sinks the rest of the graph provides.
func (r *Repository) withOptions(opts ...RepositoryOption) *Repository {
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// NewRepository creates a new schema registry repository
func NewRepository(db bun.IDB, catalogue Catalogue, opts ...RepositoryOption) *Repository {
	r := &Repository{
		db:             db,
		catalogue:      catalogue,
		catalogueNodes: catalogue.typeNodes(),
		tree:           NewTreeReconciler(db, catalogue),
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// TypePropertyNames returns, for every object type registered in the project,
// the property names declared in its json_schema. It backs scope-key reference
// resolution at type create/update time (issue #1148).
func (r *Repository) TypePropertyNames(ctx context.Context, projectID string) (map[string]map[string]struct{}, error) {
	type row struct {
		TypeName   string          `bun:"type_name"`
		JSONSchema json.RawMessage `bun:"json_schema"`
	}
	var rows []row
	if err := r.db.NewRaw(`
		SELECT type_name, json_schema
		FROM kb.project_object_schema_registry
		WHERE project_id = ?
		  AND superseded_at IS NULL
	`, projectID).Scan(ctx, &rows); err != nil {
		return nil, err
	}
	out := make(map[string]map[string]struct{}, len(rows))
	for _, row := range rows {
		out[row.TypeName] = schemas.TypeSchemaPropertyNames(row.JSONSchema)
	}
	return out, nil
}

// GetProjectTypes returns all types for a project with optional filtering
func (r *Repository) GetProjectTypes(ctx context.Context, projectID string, query ListTypesQuery) ([]SchemaRegistryEntryDTO, error) {
	// Validate project exists and get org context
	var project Project
	err := r.db.NewSelect().
		Model(&project).
		Where("id = ?", projectID).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("project not found: %s", projectID)
	}

	// Build the query with GROUP BY for object counts
	sql := `
		SELECT 
			ptr.id,
			ptr.type_name as type,
			ptr.source,
			ptr.schema_id,
			ptr.schema_version,
			ptr.json_schema,
			ptr.ui_config,
			ptr.extraction_config,
			ptr.enabled,
			ptr.discovery_confidence,
			ptr.description,
			ptr.namespace,
			ptr.created_by,
			ptr.created_at,
			ptr.updated_at,
			ptr.parent_type,
			ptr.projected,
			tp.name as schema_name,
			COUNT(go.id) FILTER (WHERE go.deleted_at IS NULL) as object_count
		FROM kb.project_object_schema_registry ptr
		LEFT JOIN kb.graph_schemas tp ON ptr.schema_id = tp.id
		LEFT JOIN kb.graph_objects go ON go.type = ptr.type_name 
			AND go.project_id = ptr.project_id 
			AND go.deleted_at IS NULL
		WHERE ptr.project_id = ?
		  AND ptr.superseded_at IS NULL
	`

	args := []interface{}{projectID}
	argIdx := 2

	if query.EnabledOnly {
		sql += " AND ptr.enabled = true"
	}

	if query.Source != "" && query.Source != "all" {
		sql += fmt.Sprintf(" AND ptr.source = $%d", argIdx)
		args = append(args, query.Source)
		argIdx++
	}

	if query.Search != "" {
		sql += fmt.Sprintf(" AND (ptr.type_name ILIKE $%d OR ptr.description ILIKE $%d)", argIdx, argIdx)
		args = append(args, "%"+query.Search+"%")
		argIdx++
	}

	// Namespace filtering: default hides namespaced types; pass specific namespace to see only that ns; "all" shows everything
	if query.Namespace == "" {
		sql += " AND ptr.namespace IS NULL"
	} else if query.Namespace != "all" {
		sql += fmt.Sprintf(" AND ptr.namespace = $%d", argIdx)
		args = append(args, query.Namespace)
	}
	// "all" → no namespace filter

	sql += `
		GROUP BY ptr.id, ptr.type_name, ptr.source, ptr.schema_id, 
			ptr.schema_version, ptr.json_schema, ptr.ui_config, 
			ptr.extraction_config, ptr.enabled, ptr.discovery_confidence, 
			ptr.description, ptr.namespace, ptr.created_by, ptr.created_at, ptr.updated_at,
			ptr.parent_type, ptr.projected, tp.name
		ORDER BY ptr.type_name
	`

	var rows []SchemaRegistryRowDTO
	_, err = r.db.NewRaw(sql, args...).Exec(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("failed to query types: %w", err)
	}

	// Convert to DTOs
	result := make([]SchemaRegistryEntryDTO, len(rows))
	for i, row := range rows {
		result[i] = row.ToDTO()
	}

	// Also pull types from installed schema packs (blueprint-installed schemas
	// write to kb.project_schemas but may not populate project_object_schema_registry).
	// Merge in any types not already present in the registry result.
	packTypes, packErr := r.getTypesFromInstalledPacks(ctx, projectID)
	if packErr == nil && len(packTypes) > 0 {
		existing := make(map[string]bool, len(result))
		for _, r := range result {
			existing[r.Type] = true
		}

		// Collect new type names to fetch counts in one query
		var newTypes []string
		for _, pt := range packTypes {
			if !existing[pt.Type] {
				newTypes = append(newTypes, pt.Type)
			}
		}

		// Fetch object counts for new types in one query
		objectCounts := make(map[string]int)
		if len(newTypes) > 0 {
			type countRow struct {
				Type  string `bun:"type"`
				Count int    `bun:"count"`
			}
			var counts []countRow
			_, _ = r.db.NewRaw(`
				SELECT type, COUNT(*) as count
				FROM kb.graph_objects
				WHERE project_id = ? AND type = ANY(?) AND deleted_at IS NULL
				GROUP BY type
			`, projectID, newTypes).Exec(ctx, &counts)
			for _, c := range counts {
				objectCounts[c.Type] = c.Count
			}
		}

		for _, pt := range packTypes {
			if !existing[pt.Type] {
				pt.ObjectCount = objectCounts[pt.Type]
				result = append(result, pt)
				// Packs are read newest-first, so the first definition of a
				// type name is the effective one (last install wins); later
				// packs must not append a duplicate row for the same name.
				existing[pt.Type] = true
			}
		}

		// Re-sort by type name
		for i := 1; i < len(result); i++ {
			for j := i; j > 0 && result[j].Type < result[j-1].Type; j-- {
				result[j], result[j-1] = result[j-1], result[j]
			}
		}
	}

	return result, nil
}

// getTypesFromInstalledPacks returns SchemaRegistryEntryDTOs derived from
// schema packs installed on the project (via kb.project_schemas).
// These are types that exist in the schema definition but may not have been
// individually registered in kb.project_object_schema_registry.
func (r *Repository) getTypesFromInstalledPacks(ctx context.Context, projectID string) ([]SchemaRegistryEntryDTO, error) {
	type packRow struct {
		SchemaID          string          `bun:"schema_id"`
		SchemaName        string          `bun:"schema_name"`
		ObjectTypeSchemas json.RawMessage `bun:"object_type_schemas"`
		UIConfigs         json.RawMessage `bun:"ui_configs"`
	}

	var packs []packRow
	_, err := r.db.NewRaw(`
		SELECT ps.schema_id, gs.name as schema_name,
		       gs.object_type_schemas, gs.ui_configs
		FROM kb.project_schemas ps
		JOIN kb.graph_schemas gs ON gs.id = ps.schema_id
		WHERE ps.project_id = ? AND ps.active = true AND ps.removed_at IS NULL
		ORDER BY ps.installed_at DESC, ps.created_at DESC, ps.id DESC
	`, projectID).Exec(ctx, &packs)
	if err != nil {
		return nil, err
	}

	// objectTypeSchema is the per-type definition stored in the pack JSON array
	type objectTypeSchema struct {
		Name        string                 `json:"name"`
		Label       string                 `json:"label"`
		Description string                 `json:"description"`
		Properties  map[string]interface{} `json:"properties"`
	}

	var result []SchemaRegistryEntryDTO
	now := time.Now()

	for _, pack := range packs {
		if len(pack.ObjectTypeSchemas) == 0 {
			continue
		}

		// Parse ui_configs map: typeName → {color, icon, ...}
		var uiConfigs map[string]map[string]interface{}
		if len(pack.UIConfigs) > 0 {
			_ = json.Unmarshal(pack.UIConfigs, &uiConfigs)
		}

		// Object type schemas may be a JSON array or a JSON object (map)
		var objectTypes []objectTypeSchema
		if err := json.Unmarshal(pack.ObjectTypeSchemas, &objectTypes); err != nil {
			// Try as map
			var objectMap map[string]objectTypeSchema
			if err2 := json.Unmarshal(pack.ObjectTypeSchemas, &objectMap); err2 == nil {
				for name, ot := range objectMap {
					ot.Name = name
					objectTypes = append(objectTypes, ot)
				}
			}
		}

		schemaID := pack.SchemaID
		schemaName := pack.SchemaName

		for _, ot := range objectTypes {
			if ot.Name == "" {
				continue
			}

			uiConfig := map[string]interface{}{}
			if cfg, ok := uiConfigs[ot.Name]; ok {
				uiConfig = cfg
			}

			// Build a minimal JSON schema from the type definition
			jsonSchema, _ := json.Marshal(map[string]interface{}{
				"type":        "object",
				"description": ot.Description,
				"properties":  ot.Properties,
			})

			desc := ot.Description
			result = append(result, SchemaRegistryEntryDTO{
				Type:          ot.Name,
				Source:        "template",
				SchemaID:      &schemaID,
				SchemaName:    &schemaName,
				SchemaVersion: 1,
				JSONSchema:    json.RawMessage(jsonSchema),
				UIConfig:      uiConfig,
				Enabled:       true,
				Description:   &desc,
				CreatedAt:     now,
				UpdatedAt:     now,
			})
		}
	}

	return result, nil
}

// GetTypeByName returns a specific type by name with relationships
func (r *Repository) GetTypeByName(ctx context.Context, projectID, typeName string) (*SchemaRegistryEntryDTO, error) {
	// Validate project exists
	var project Project
	err := r.db.NewSelect().
		Model(&project).
		Where("id = ?", projectID).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("project not found: %s", projectID)
	}

	sql := `
		SELECT 
			ptr.id,
			ptr.type_name as type,
			ptr.source,
			ptr.schema_id,
			ptr.schema_version,
			ptr.json_schema,
			ptr.ui_config,
			ptr.extraction_config,
			ptr.enabled,
			ptr.discovery_confidence,
			ptr.description,
			ptr.namespace,
			ptr.created_by,
			ptr.created_at,
			ptr.updated_at,
			ptr.parent_type,
			ptr.projected,
			tp.name as schema_name,
			COUNT(go.id) FILTER (WHERE go.deleted_at IS NULL) as object_count
		FROM kb.project_object_schema_registry ptr
		LEFT JOIN kb.graph_schemas tp ON ptr.schema_id = tp.id
		LEFT JOIN kb.graph_objects go ON go.type = ptr.type_name 
			AND go.project_id = ptr.project_id 
			AND go.deleted_at IS NULL
		WHERE ptr.project_id = ? AND ptr.type_name = ?
		  AND ptr.superseded_at IS NULL
		GROUP BY ptr.id, ptr.type_name, ptr.source, ptr.schema_id, 
			ptr.schema_version, ptr.json_schema, ptr.ui_config, 
			ptr.extraction_config, ptr.enabled, ptr.discovery_confidence, 
			ptr.description, ptr.namespace, ptr.created_by, ptr.created_at, ptr.updated_at,
			ptr.parent_type, ptr.projected, tp.name
	`

	var rows []SchemaRegistryRowDTO
	_, err = r.db.NewRaw(sql, projectID, typeName).Exec(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("failed to query type: %w", err)
	}

	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: %s", errTypeNotFound, typeName)
	}

	dto := rows[0].ToDTO()

	// Get relationships for this type
	outgoing, incoming, err := r.getRelationshipsForType(ctx, projectID, typeName)
	if err != nil {
		// Log but don't fail - relationships are optional
		fmt.Printf("Warning: failed to get relationships for type %s: %v\n", typeName, err)
	}
	dto.OutgoingRelationships = outgoing
	dto.IncomingRelationships = incoming

	return &dto, nil
}

// GetTypeVersionHistory returns the persisted version history for a type.
// The active snapshot is the one whose schema_version matches the current
// registry row. History may be empty for types never captured by the trigger.
//
// Versions are selected by registry_id — the stable identity of a registered
// type — not by type_name. A version row keeps the spelling that was in force
// when it was written, and an operator repair may carry another registry row's
// history onto this one without rewriting it (#1236). Filtering by type_name
// would silently drop those carried versions from the history, so instead
// every version exposes its stored type_name and a client can show when the
// spelling changed.
//
// A retired type is addressable here under the archived spelling RetireType
// returned, even though the definition read (GET .../types/<name>) stays
// live-only and answers 404 for it (#1319). Retirement exists to keep the
// definition history for audit, and the archived spelling is the only name that
// addresses the retired row, so this read resolves it by exact spelling without
// letting a retired row resolve as a live type anywhere else.
func (r *Repository) GetTypeVersionHistory(ctx context.Context, projectID, typeName string) (*ObjectTypeHistoryResponse, error) {
	// Resolve the registry row the history belongs to. GetTypeByName keeps its
	// live-only rule; when it reports the type absent, the archived spelling may
	// still address a retired row, which is the one read allowed to see it.
	var (
		registryID     string
		currentVersion int
	)
	current, err := r.GetTypeByName(ctx, projectID, typeName)
	if err != nil {
		if !errors.Is(err, errTypeNotFound) {
			return nil, err
		}
		retired, retiredErr := r.getRetiredTypeVersionSubject(ctx, projectID, typeName)
		if retiredErr != nil {
			return nil, retiredErr
		}
		registryID, currentVersion = retired.ID, retired.SchemaVersion
	} else {
		registryID, currentVersion = current.ID, current.SchemaVersion
	}

	rows, err := r.getTypeVersionRows(ctx, projectID, registryID)
	if err != nil {
		return nil, err
	}

	for i := range rows {
		rows[i].Active = rows[i].SchemaVersion == currentVersion
	}

	return &ObjectTypeHistoryResponse{
		ProjectID:      projectID,
		TypeName:       typeName,
		CurrentVersion: currentVersion,
		Versions:       rows,
	}, nil
}

// registryVersionSubject is the identity and stored version of the registry row
// a version-history read addresses. Nothing else is needed from the row: the
// versions are selected by its stable id, and the active snapshot is the one
// whose schema_version matches the row's.
type registryVersionSubject struct {
	ID            string `bun:"id"`
	SchemaVersion int    `bun:"schema_version"`
}

// getRetiredTypeVersionSubject resolves a retired type by its archived spelling.
//
// GetTypeByName stays live-only on purpose: a retired row is not a type
// definition for consumers, so GET .../types/<archived spelling> remains a 404.
// The version history is the one read that addresses a retired row, because
// keeping the definitions reachable for audit is the point of a retirement. The
// lookup is an exact spelling match — the archived name RetireType returned —
// and it filters superseded_at IS NOT NULL, so it can never turn a live spelling
// into a retired one.
func (r *Repository) getRetiredTypeVersionSubject(ctx context.Context, projectID, typeName string) (*registryVersionSubject, error) {
	var rows []registryVersionSubject
	_, err := r.db.NewRaw(`
		SELECT id::text AS id, schema_version
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ?
		  AND superseded_at IS NOT NULL
	`, projectID, typeName).Exec(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("failed to query retired type: %w", err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%w: %s", errTypeNotFound, typeName)
	}
	return &rows[0], nil
}

// getTypeVersionRows reads every persisted version snapshot of one registry
// row, newest first. The registry_id key is what makes a version written under
// an earlier spelling of the type name part of the same history.
func (r *Repository) getTypeVersionRows(ctx context.Context, projectID, registryID string) ([]ObjectTypeVersionDTO, error) {
	var rows []ObjectTypeVersionDTO
	_, err := r.db.NewRaw(`
		SELECT registry_id,
		       type_name,
		       schema_version,
		       json_schema,
		       ui_config,
		       extraction_config,
		       enabled,
		       description,
		       namespace,
		       created_by,
		       created_at,
		       parent_type
		FROM kb.project_object_schema_registry_versions
		WHERE project_id = ? AND registry_id = ?
		ORDER BY schema_version DESC
	`, projectID, registryID).Exec(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("failed to query type version history: %w", err)
	}
	if rows == nil {
		rows = []ObjectTypeVersionDTO{}
	}
	return rows, nil
}

// getRelationshipsForType returns the outgoing and incoming relationships for a type.
//
// A superseded pack is retired by setting removed_at, not by clearing active
// (see schemas.SupersedeAssignments), so the liveness filter must include both:
// filtering active alone kept listing the old pack's relationships beside the
// new version's.
func (r *Repository) getRelationshipsForType(ctx context.Context, projectID, typeName string) ([]RelationshipTypeInfo, []RelationshipTypeInfo, error) {
	// Get all live memory schemas for this project with their relationship schemas
	sql := `
		SELECT tp.relationship_type_schemas
		FROM kb.project_schemas ptp
		JOIN kb.graph_schemas tp ON ptp.schema_id = tp.id
		WHERE ptp.project_id = ? AND ptp.active = true AND ptp.removed_at IS NULL
	`

	var results []struct {
		RelationshipTypeSchemas json.RawMessage `bun:"relationship_type_schemas"`
	}
	_, err := r.db.NewRaw(sql, projectID).Exec(ctx, &results)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to query memory schemas: %w", err)
	}

	liveEdgeTypes, retiredEdgeTypes, err := r.edgeTypeOfferings(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}

	outgoing := []RelationshipTypeInfo{}
	incoming := []RelationshipTypeInfo{}
	seenOutgoing := make(map[string]bool)
	seenIncoming := make(map[string]bool)

	for _, row := range results {
		if row.RelationshipTypeSchemas == nil {
			continue
		}

		var schemas map[string]RelationshipSchema
		if err := json.Unmarshal(row.RelationshipTypeSchemas, &schemas); err != nil {
			continue
		}

		for relType, schema := range schemas {
			if edgeTypeSuppressed(relType, liveEdgeTypes, retiredEdgeTypes) {
				continue
			}
			sourceTypes := schema.GetSourceTypes()
			targetTypes := schema.GetTargetTypes()

			// Check if this type is a source (outgoing relationships)
			if contains(sourceTypes, typeName) && !seenOutgoing[relType] {
				seenOutgoing[relType] = true
				info := RelationshipTypeInfo{
					Type:        relType,
					TargetTypes: targetTypes,
				}
				if schema.Label != "" {
					info.Label = &schema.Label
				}
				if schema.Description != "" {
					info.Description = &schema.Description
				}
				if schema.InverseType != "" {
					info.InverseType = &schema.InverseType
				}
				outgoing = append(outgoing, info)
			}

			// Check if this type is a target (incoming relationships)
			if contains(targetTypes, typeName) && !seenIncoming[relType] {
				seenIncoming[relType] = true
				info := RelationshipTypeInfo{
					Type:        relType,
					SourceTypes: sourceTypes,
				}
				if schema.Label != "" {
					info.Label = &schema.Label
				}
				if schema.InverseLabel != "" {
					info.InverseLabel = &schema.InverseLabel
				}
				if schema.Description != "" {
					info.Description = &schema.Description
				}
				incoming = append(incoming, info)
			}
		}
	}

	return outgoing, incoming, nil
}

// GetTypeStats returns statistics for a project's schema registry
func (r *Repository) GetTypeStats(ctx context.Context, projectID string) (*SchemaRegistryStats, error) {
	// Validate project exists
	var project Project
	err := r.db.NewSelect().
		Model(&project).
		Where("id = ?", projectID).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("project not found: %s", projectID)
	}

	sql := `
		SELECT 
			COUNT(DISTINCT ptr.id) as total_types,
			COUNT(DISTINCT ptr.id) FILTER (WHERE ptr.enabled = true) as enabled_types,
			COUNT(DISTINCT ptr.id) FILTER (WHERE ptr.source = 'template') as template_types,
			COUNT(DISTINCT ptr.id) FILTER (WHERE ptr.source = 'custom') as custom_types,
			COUNT(DISTINCT ptr.id) FILTER (WHERE ptr.source = 'discovered') as discovered_types,
			COUNT(go.id) FILTER (WHERE go.deleted_at IS NULL) as total_objects,
			COUNT(DISTINCT go.type) FILTER (WHERE go.deleted_at IS NULL) as types_with_objects
		FROM kb.project_object_schema_registry ptr
		LEFT JOIN kb.graph_objects go ON go.type = ptr.type_name 
			AND go.project_id = ptr.project_id
		WHERE ptr.project_id = ?
		  AND ptr.superseded_at IS NULL
	`

	var stats SchemaRegistryStats
	_, err = r.db.NewRaw(sql, projectID).Exec(ctx, &stats)
	if err != nil {
		return nil, fmt.Errorf("failed to query stats: %w", err)
	}

	return &stats, nil
}

// contains checks if a slice contains a string
func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}

// CreateType registers a new custom object type for a project.
//
// The tree is validated, and the declared parent's catalogue chain projected, in
// the same transaction as the insert (design D7, D5): a create that would break
// the tree writes nothing, and a create under an uninstalled catalogue type
// projects its ancestors before it reports success. This is the first request
// path that writes parent_type.
func (r *Repository) CreateType(ctx context.Context, projectID, userID string, req *CreateTypeRequest) (*ProjectObjectSchemaRegistry, error) {
	var entry *ProjectObjectSchemaRegistry
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Validate project exists
		if err := r.requireProject(ctx, tx, projectID); err != nil {
			return err
		}
		// The create-time name rule is the one the HTTP handler applies — the
		// shared spelling rule plus the refusal of the reserved root (#1555) —
		// enforced here so a caller that reaches the repository directly (an
		// internal path, a test, a future MCP write) cannot store a spelling the
		// tree cannot resolve, nor create the root row the root's implicitness
		// makes impossible to remove (design D3). apperror keeps this a 400 rather
		// than a 500 whatever the caller is.
		if err := schemas.ValidateCreateTypeName(req.TypeName); err != nil {
			return apperror.NewBadRequest(err.Error())
		}
		if err := takeTreeLock(ctx, tx, projectID); err != nil {
			return err
		}

		wt, err := r.loadWriteTree(ctx, tx, projectID)
		if err != nil {
			return err
		}

		// A create names a type the project does not hold — except when the row it
		// holds is a structural projection. A projected row is not a declaration
		// (design D5): it exists only so a descendant's ancestor chain resolves, so
		// an explicit create of that name takes the row over and writes the
		// requested definition with projected cleared (task 4.8). Any other live
		// row is refused, as before; the case-insensitive unique index is the
		// guarantee underneath and isDuplicateTypeName maps its violation below.
		adoptProjected := false
		if wt.holds(req.TypeName) {
			adoptProjected = wt.isProjected(req.TypeName)
			if !adoptProjected {
				return fmt.Errorf("type already exists: %s", req.TypeName)
			}
		}

		properties, required := decodeTypeDefinition(req.JSONSchema)
		declared, named := trimmedParent(req.Parent)
		node := schemas.TypeNode{
			Name:       req.TypeName,
			Parent:     declared,
			Properties: properties,
			Required:   required,
		}
		if !named && req.TypeName != schemas.RootTypeName {
			// A create that names no parent is a child of the reserved root (D7).
			// The root itself is the one type that may have none.
			node.Parent = schemas.RootTypeName
		}

		// Validate the tree this create leaves behind and project the catalogue
		// chain its parent needs, through the one implementation every write path
		// shares (schemas.PlanTypeTree, design D10). The plan's write carries the
		// resolved parent, so the row stores the spelling the resolver walks.
		plan, err := schemas.PlanTypeTree(wt.state.Nodes, r.catalogueNodes, []schemas.TypeNode{node})
		if err != nil {
			return err
		}
		write, err := singleWrite(plan.Writes)
		if err != nil {
			return err
		}
		if err := schemas.WriteProjectedAncestors(ctx, tx, projectID, r.catalogue.view(), plan.Ancestors); err != nil {
			return err
		}
		parent := write.Parent
		projected := plan.ProjectedNames()

		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}

		now := time.Now()
		if adoptProjected {
			// Write the request over the projection. The row keeps its stored
			// spelling: a case-variant create folds onto the existing row (the
			// uniqueness it mirrors), and renaming would leave every descendant's
			// stored edge naming a spelling no live row holds. schema_version is
			// left alone — a projection is written at the version it carries, and
			// the definition change is recorded at that version by the snapshot
			// trigger, whose condition ignores `projected` and `updated_at`.
			adopt := tx.NewUpdate().
				Model((*ProjectObjectSchemaRegistry)(nil)).
				Set("source = ?", "custom").
				Set("schema_id = ?", nil).
				Set("json_schema = ?", string(req.JSONSchema)).
				Set("ui_config = ?", jsonValue(req.UIConfig)).
				Set("extraction_config = ?", jsonValue(req.ExtractionConfig)).
				Set("enabled = ?", enabled).
				Set("description = ?", req.Description).
				Set("namespace = ?", req.Namespace).
				Set("created_by = ?", userID).
				Set("parent_type = ?", nullableParent(parent)).
				Set("projected = ?", false).
				Set("updated_at = ?", now).
				Where("project_id = ?", projectID).
				Where("lower(type_name) = lower(?)", req.TypeName).
				Where("superseded_at IS NULL").
				Where("projected = ?", true)
			if _, err := adopt.Exec(ctx); err != nil {
				return fmt.Errorf("failed to create type: %w", err)
			}

			entry = &ProjectObjectSchemaRegistry{}
			if err := tx.NewSelect().
				Model(entry).
				Where("project_id = ?", projectID).
				Where("lower(type_name) = lower(?)", req.TypeName).
				Where("superseded_at IS NULL").
				Scan(ctx); err != nil {
				return fmt.Errorf("failed to fetch adopted type: %w", err)
			}
			entry.ProjectedAncestors = projected
			return nil
		}

		entry = &ProjectObjectSchemaRegistry{
			ID:                 uuid.New().String(),
			ProjectID:          projectID,
			TypeName:           req.TypeName,
			Source:             "custom",
			SchemaVersion:      1,
			JSONSchema:         req.JSONSchema,
			UIConfig:           req.UIConfig,
			ExtractionConfig:   req.ExtractionConfig,
			Enabled:            enabled,
			Description:        req.Description,
			Namespace:          req.Namespace,
			CreatedBy:          &userID,
			CreatedAt:          now,
			UpdatedAt:          now,
			ParentType:         nullableParent(parent),
			ProjectedAncestors: projected,
		}

		// Write the row with `enabled` named explicitly. The entity tags the
		// column `default:true`, and bun omits a zero-valued field that carries
		// a `default` tag from the INSERT — so a struct-model insert would send
		// no `enabled` column and the database default `true` would apply over a
		// request's `enabled: false` (#1650). The tag is right for every writer
		// that does not mention the column, and this is the one create that can
		// legitimately carry `false`, so the insert names the column rather than
		// dropping the tag (which would make an unset Enabled write `false`
		// instead of taking the column default).
		_, err = tx.NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(id, project_id, type_name, source, schema_version, json_schema,
				 ui_config, extraction_config, enabled, description, namespace,
				 created_by, created_at, updated_at, parent_type, projected)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			entry.ID, entry.ProjectID, entry.TypeName, entry.Source, entry.SchemaVersion,
			string(entry.JSONSchema), jsonValue(entry.UIConfig), jsonValue(entry.ExtractionConfig),
			entry.Enabled, entry.Description, entry.Namespace, userID,
			entry.CreatedAt, entry.UpdatedAt, entry.ParentType, entry.Projected,
		).Exec(ctx)
		if err != nil {
			if isDuplicateTypeName(err) {
				// The pre-check above is a race window, not a guard: a concurrent
				// create, or one that landed between this request's read and its
				// insert, still reaches the index. Reporting the same conflict here
				// keeps the handler's 409 mapping instead of turning a name
				// collision into a 500.
				return fmt.Errorf("type already exists: %s", req.TypeName)
			}
			return fmt.Errorf("failed to create type: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return entry, nil
}

// requireProject turns an absent project into the message the handler maps to a
// 400, inside the caller's transaction.
func (r *Repository) requireProject(ctx context.Context, q bun.IDB, projectID string) error {
	var project Project
	if err := q.NewSelect().Model(&project).Where("id = ?", projectID).Scan(ctx); err != nil {
		return fmt.Errorf("project not found: %s", projectID)
	}
	return nil
}

// takeTreeLock serializes type-tree writes for one project, against each other
// and against the ancestry reconciliation, which takes the same key. Without it
// two concurrent creates could each validate a tree that does not yet contain the
// other and commit a cycle that only the next startup refuses.
//
// The key lives in the schemas package so the pack install path (which validates
// and writes a whole tree) takes the very same lock instead of a parallel one.
func takeTreeLock(ctx context.Context, q bun.IDB, projectID string) error {
	return schemas.LockTypeTree(ctx, q, projectID)
}

// nullableParent stores an empty parent as SQL NULL: the reserved root is the only
// type with no parent, and every other row's edge is non-empty.
func nullableParent(parent string) *string {
	if parent == "" {
		return nil
	}
	return &parent
}

// jsonValue passes a JSON column's document to a write, or SQL NULL when the
// request carried none, so an absent ui_config/extraction_config is an absence
// rather than the empty string a jsonb column refuses.
func jsonValue(raw json.RawMessage) any {
	if len(raw) == 0 {
		return nil
	}
	return string(raw)
}

// singleWrite enforces the one-write contract the create/update paths call
// PlanTypeTree with, so a validator change cannot turn a write into a silent
// no-op.
func singleWrite(writes []schemas.TypeNode) (schemas.TypeNode, error) {
	if len(writes) != 1 {
		return schemas.TypeNode{}, fmt.Errorf("type tree validation returned %d writes for a single-type request", len(writes))
	}
	return writes[0], nil
}

// isDuplicateTypeName reports whether err is the per-project, case-insensitive
// name-uniqueness violation added by the hierarchy migration
// (uq_object_schema_registry_project_type_lower).
func isDuplicateTypeName(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pgErr.Code != "23505" {
		return false
	}
	return pgErr.ConstraintName == "uq_object_schema_registry_project_type_lower"
}

// UpdateType updates an existing type in the project schema registry.
//
// A parent the request names is validated and persisted in the same transaction
// as the rest of the update (design D7). A re-parent bumps schema_version so the
// trigger records the new edge as a new version instead of overwriting the
// snapshot already held at the current one (design D14). An update that omits
// the parent preserves the stored edge, which the validator fills in; a
// whitespace-only parent reads as omitted.
func (r *Repository) UpdateType(ctx context.Context, projectID, typeName string, req *UpdateTypeRequest) (*ProjectObjectSchemaRegistry, error) {
	var entry ProjectObjectSchemaRegistry
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Validate project exists
		if err := r.requireProject(ctx, tx, projectID); err != nil {
			return err
		}
		if err := takeTreeLock(ctx, tx, projectID); err != nil {
			return err
		}

		wt, err := r.loadWriteTree(ctx, tx, projectID)
		if err != nil {
			return err
		}
		stored, ok := wt.stored(typeName)
		if !ok {
			return fmt.Errorf("type not found: %s", typeName)
		}

		// The definition the update leaves in force: the request's when it carries
		// one, the stored one otherwise. Both the property-compatibility check and
		// the returned write set need it.
		properties, required := stored.Properties, stored.Required
		if len(req.JSONSchema) > 0 {
			properties, required = decodeTypeDefinition(req.JSONSchema)
		}
		declared, named := trimmedParent(req.Parent)

		// A stored row with no parent is one the reconciliation has not repaired
		// yet: it backfills at startup, and a pack install or an MCP write that
		// lands afterwards leaves parent_type NULL until the next run. This update
		// did not create that state, so it is not refused for it — the missing edge
		// is the reconciliation's finding (schemas.ValidateTypeTree says the same of
		// a break elsewhere in the project), and refusing here would make such a
		// type un-updatable until the next restart. Everything else is validated: a
		// named parent is an edge this request proposes, and a stored edge is the
		// one it preserves.
		treeInPlay := named || strings.TrimSpace(stored.Parent) != ""

		parent := stored.Parent
		var projected []string
		var plan schemas.TypeTreePlan
		if treeInPlay {
			node := schemas.TypeNode{Name: typeName, Parent: declared, Properties: properties, Required: required}
			// Validate and plan through the one implementation every write path
			// shares (PlanTypeTree, design D10).
			plan, err = schemas.PlanTypeTree(wt.state.Nodes, r.catalogueNodes, []schemas.TypeNode{node})
			if err != nil {
				return err
			}
			write, err := singleWrite(plan.Writes)
			if err != nil {
				return err
			}
			// The stored edge is preserved when the request names no parent, and the
			// validator has already resolved the edge it will keep.
			parent = write.Parent
		}

		// Only a real change is written, so a description-only update of a canonical
		// edge touches no parent and writes no version row.
		parentChanged := parent != stored.Parent
		if parentChanged {
			// The plan's ancestors are the catalogue chain the resolved edge needs;
			// nothing is projected when the edge is unchanged.
			if err := schemas.WriteProjectedAncestors(ctx, tx, projectID, r.catalogue.view(), plan.Ancestors); err != nil {
				return err
			}
			projected = plan.ProjectedNames()
		}

		q := tx.NewUpdate().
			Model((*ProjectObjectSchemaRegistry)(nil)).
			Where("project_id = ?", projectID).
			Where("type_name = ?", typeName).
			// An update addresses the live type only: a preserved history row
			// must never be edited as if it were current (#1259).
			Where("superseded_at IS NULL").
			Set("updated_at = ?", time.Now())

		hasUpdates := false
		bumpVersion := false

		if req.Description != nil {
			q = q.Set("description = ?", *req.Description)
			hasUpdates = true
		}
		if req.Namespace != nil {
			if *req.Namespace == "" {
				q = q.Set("namespace = NULL")
			} else {
				q = q.Set("namespace = ?", *req.Namespace)
			}
			hasUpdates = true
		}
		if len(req.JSONSchema) > 0 {
			q = q.Set("json_schema = ?", string(req.JSONSchema))
			bumpVersion = true
			hasUpdates = true
		}
		if len(req.UIConfig) > 0 {
			q = q.Set("ui_config = ?", string(req.UIConfig))
			hasUpdates = true
		}
		if len(req.ExtractionConfig) > 0 {
			q = q.Set("extraction_config = ?", string(req.ExtractionConfig))
			hasUpdates = true
		}
		if req.Enabled != nil {
			q = q.Set("enabled = ?", *req.Enabled)
			hasUpdates = true
		}
		if parentChanged {
			if parent == "" {
				q = q.Set("parent_type = NULL")
			} else {
				q = q.Set("parent_type = ?", parent)
			}
			// A re-parent changes the type's effective property set, and
			// parent_type is in the snapshot trigger's condition, so the trigger
			// writes a version row. Bumping the version is what keeps that row from
			// overwriting the snapshot already recorded at the current version.
			bumpVersion = true
			hasUpdates = true
		} else if named {
			// The request named the parent the row already has. That is a no-op, not
			// a missing field: a client that sends only an unchanged parent should
			// not be told the request carried no update.
			hasUpdates = true
		}

		if !hasUpdates {
			return fmt.Errorf("no update fields provided")
		}
		// A write that names a type the project holds only as a structural
		// projection takes the row over: the update is an explicit request, so the
		// flag is cleared and the row stops being hidden from the reads that mark
		// it (design D5, task 4.8). The flag is not in the snapshot trigger's
		// condition, so clearing alone, with no definition change, records no
		// version row.
		if wt.isProjected(typeName) {
			q = q.Set("projected = false")
		}
		if bumpVersion {
			q = q.Set("schema_version = schema_version + 1")
		}

		result, err := q.Exec(ctx)
		if err != nil {
			return fmt.Errorf("failed to update type: %w", err)
		}
		rowsAffected, _ := result.RowsAffected()
		if rowsAffected == 0 {
			return fmt.Errorf("type not found: %s", typeName)
		}

		// Fetch and return the updated entry
		if err := tx.NewSelect().
			Model(&entry).
			Where("project_id = ?", projectID).
			Where("type_name = ?", typeName).
			Where("superseded_at IS NULL").
			Scan(ctx); err != nil {
			return fmt.Errorf("failed to fetch updated type: %w", err)
		}
		entry.ProjectedAncestors = projected
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &entry, nil
}

// DeleteType removes a live type from the project schema registry.
//
// A type that still has live children is refused (plan task 3.6): its children
// keep a parent edge naming it, so deleting it would leave every one of them
// pointing at a type no live row holds, and the next reconciliation would repair
// the orphans by re-projecting or adopting them — changing their effective
// property set without the caller asking. The child set is answered by
// schemas.ResolveTypeName over the project's live rows (see liveChildrenOf), the
// same spelling rule the write path normalises with, so a child stored under
// another case is a child of the row it resolves to (design D8).
//
// The check and the delete run in one transaction under the per-project advisory
// lock the create/update paths take, so a child cannot be created between them.
//
// Deleting a leaf removes the row, and the version history cascades with it:
// kb.project_object_schema_registry_versions.registry_id is ON DELETE CASCADE
// (00149). A leaf whose history must survive is retired instead (RetireType):
// retirement renames the row to an archived spelling, stamps it, and keeps every
// version row, so the delete is only for a leaf whose history may go.
func (r *Repository) DeleteType(ctx context.Context, projectID, typeName string) error {
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Validate project exists
		if err := r.requireProject(ctx, tx, projectID); err != nil {
			return err
		}
		if err := takeTreeLock(ctx, tx, projectID); err != nil {
			return err
		}

		rows, err := loadLiveTreeRows(ctx, tx, projectID)
		if err != nil {
			return err
		}
		live := make(map[string]string, len(rows))
		var target *treeRow
		for i := range rows {
			live[rows[i].Folded] = rows[i].TypeName
			if rows[i].TypeName == typeName {
				target = &rows[i]
			}
		}
		// Only a live row is deletable. A retired row is addressed by its archived
		// spelling, and deleting it would cascade away exactly the history the
		// retirement keeps.
		if target == nil {
			return fmt.Errorf("type not found: %s", typeName)
		}

		children := liveChildrenOf(*target, rows, live, r.catalogue.Spelling)
		if len(children) > 0 {
			return deleteRefusal(target.TypeName, children)
		}

		result, err := tx.NewDelete().
			Model((*ProjectObjectSchemaRegistry)(nil)).
			Where("project_id = ?", projectID).
			Where("id = ?", target.ID).
			Where("superseded_at IS NULL").
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("failed to delete type: %w", err)
		}

		rowsAffected, _ := result.RowsAffected()
		if rowsAffected == 0 {
			return fmt.Errorf("type not found: %s", typeName)
		}

		return nil
	})
}

// edgeTypeOfferings reads which relationship type names the project's edge
// registry still offers. `kb.graph_schemas.relationship_type_schemas` is the pack
// declaration and cannot be edited, so an edge retirement is expressed here: a
// retired row's archived spelling suppresses the declared name, while a live row
// with the same folded name keeps it (a re-declaration after a retirement is a
// new type). This is the edge registry's counterpart to the object side's
// pkg/typeretirement filter.
func (r *Repository) edgeTypeOfferings(ctx context.Context, projectID string) (map[string]struct{}, []string, error) {
	spellings, err := loadEdgeRegistrySpellings(ctx, r.db, projectID)
	if err != nil {
		return nil, nil, err
	}
	live := make(map[string]struct{}, len(spellings))
	retired := make([]string, 0, len(spellings))
	for _, spelling := range spellings {
		folded := strings.ToLower(spelling.TypeName)
		if spelling.SupersededAt == nil {
			live[folded] = struct{}{}
			continue
		}
		retired = append(retired, folded)
	}
	return live, retired, nil
}

// edgeTypeSuppressed reports whether a declared relationship type name is retired
// and has no live re-declaration.
func edgeTypeSuppressed(name string, live map[string]struct{}, retired []string) bool {
	folded := strings.ToLower(strings.TrimSpace(name))
	if folded == "" {
		return false
	}
	if _, ok := live[folded]; ok {
		return false
	}
	for _, archived := range retired {
		if archived == folded || strings.HasPrefix(archived, folded+archiveInfix) {
			return true
		}
	}
	return false
}

// ListRelationshipTypes returns all relationship types from all active schemas for a project.
func (r *Repository) ListRelationshipTypes(ctx context.Context, projectID string) ([]RelationshipTypeInfo, error) {
	sql := `
		SELECT gs.relationship_type_schemas
		FROM kb.project_schemas ps
		JOIN kb.graph_schemas gs ON ps.schema_id = gs.id
		WHERE ps.project_id = ? AND ps.active = true AND ps.removed_at IS NULL
	`
	var results []struct {
		RelationshipTypeSchemas json.RawMessage `bun:"relationship_type_schemas"`
	}
	_, err := r.db.NewRaw(sql, projectID).Exec(ctx, &results)
	if err != nil {
		return nil, fmt.Errorf("failed to query relationship types: %w", err)
	}

	liveEdgeTypes, retiredEdgeTypes, err := r.edgeTypeOfferings(ctx, projectID)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]bool)
	out := []RelationshipTypeInfo{}
	for _, row := range results {
		if row.RelationshipTypeSchemas == nil {
			continue
		}
		var schemas map[string]RelationshipSchema
		if err := json.Unmarshal(row.RelationshipTypeSchemas, &schemas); err != nil {
			continue
		}
		for name, schema := range schemas {
			if seen[name] || edgeTypeSuppressed(name, liveEdgeTypes, retiredEdgeTypes) {
				continue
			}
			seen[name] = true
			info := RelationshipTypeInfo{Type: name}
			if schema.Label != "" {
				info.Label = &schema.Label
			}
			if schema.InverseLabel != "" {
				info.InverseLabel = &schema.InverseLabel
			}
			if schema.InverseType != "" {
				info.InverseType = &schema.InverseType
			}
			if schema.Description != "" {
				info.Description = &schema.Description
			}
			info.TargetTypes = schema.GetTargetTypes()
			info.SourceTypes = schema.GetSourceTypes()
			out = append(out, info)
		}
	}
	return out, nil
}

// UpsertRelationshipType creates or replaces a single relationship type in all active schemas for a project.
// It writes into the first active schema found (or returns an error if none).
func (r *Repository) UpsertRelationshipType(ctx context.Context, projectID string, req *CreateRelationshipTypeRequest) (*RelationshipTypeInfo, error) {
	schemaID, schemas, err := r.loadActiveSchemaRelationships(ctx, projectID)
	if err != nil {
		return nil, err
	}

	rs := schemas[req.Name]
	if req.Label != "" {
		rs.Label = req.Label
	}
	if req.InverseLabel != "" {
		rs.InverseLabel = req.InverseLabel
	}
	if req.Description != "" {
		rs.Description = req.Description
	}
	if req.SourceType != "" {
		rs.SourceTypes = []string{req.SourceType}
	}
	if req.TargetType != "" {
		rs.TargetTypes = []string{req.TargetType}
	}
	// Start from the existing declaration and overlay the request's metadata:
	// fields the request does not carry (properties, required, inverseType)
	// must survive an upsert. Building a fresh RelationshipSchema here wiped
	// every declared property — including the enums write-time validation now
	// enforces (#535).
	schemas[req.Name] = rs

	if err := r.saveSchemaRelationships(ctx, schemaID, schemas); err != nil {
		return nil, err
	}

	info := RelationshipTypeInfo{Type: req.Name}
	if rs.Label != "" {
		info.Label = &rs.Label
	}
	if rs.InverseLabel != "" {
		info.InverseLabel = &rs.InverseLabel
	}
	if rs.Description != "" {
		info.Description = &rs.Description
	}
	if rs.InverseType != "" {
		info.InverseType = &rs.InverseType
	}
	info.SourceTypes = rs.SourceTypes
	info.TargetTypes = rs.TargetTypes
	return &info, nil
}

// DeleteRelationshipType removes a relationship type from all active schemas for a project.
func (r *Repository) DeleteRelationshipType(ctx context.Context, projectID, name string) error {
	schemaID, schemas, err := r.loadActiveSchemaRelationships(ctx, projectID)
	if err != nil {
		return err
	}
	if _, ok := schemas[name]; !ok {
		return fmt.Errorf("relationship type not found: %s", name)
	}
	delete(schemas, name)
	return r.saveSchemaRelationships(ctx, schemaID, schemas)
}

// loadActiveSchemaRelationships fetches the first active schema's relationship_type_schemas for a project.
func (r *Repository) loadActiveSchemaRelationships(ctx context.Context, projectID string) (string, map[string]RelationshipSchema, error) {
	sql := `
		SELECT gs.id, gs.relationship_type_schemas
		FROM kb.project_schemas ps
		JOIN kb.graph_schemas gs ON ps.schema_id = gs.id
		WHERE ps.project_id = ? AND ps.active = true AND ps.removed_at IS NULL
		LIMIT 1
	`
	var row struct {
		ID                      string          `bun:"id"`
		RelationshipTypeSchemas json.RawMessage `bun:"relationship_type_schemas"`
	}
	if err := r.db.NewRaw(sql, projectID).Scan(ctx, &row); err != nil {
		return "", nil, fmt.Errorf("no active schema for project: %w", err)
	}

	schemas := make(map[string]RelationshipSchema)
	if row.RelationshipTypeSchemas != nil {
		if err := json.Unmarshal(row.RelationshipTypeSchemas, &schemas); err != nil {
			return "", nil, fmt.Errorf("failed to parse relationship_type_schemas: %w", err)
		}
	}
	return row.ID, schemas, nil
}

// saveSchemaRelationships writes updated relationship_type_schemas back to kb.graph_schemas.
func (r *Repository) saveSchemaRelationships(ctx context.Context, schemaID string, schemas map[string]RelationshipSchema) error {
	data, err := json.Marshal(schemas)
	if err != nil {
		return fmt.Errorf("failed to marshal relationship_type_schemas: %w", err)
	}
	_, err = r.db.NewRaw(
		"UPDATE kb.graph_schemas SET relationship_type_schemas = ?, updated_at = ? WHERE id = ?",
		string(data), time.Now(), schemaID,
	).Exec(ctx)
	if err != nil {
		return fmt.Errorf("failed to save relationship_type_schemas: %w", err)
	}
	return nil
}
