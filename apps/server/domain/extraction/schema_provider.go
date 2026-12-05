// Package extraction provides object extraction job processing.
package extraction

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/embeddings"
	"github.com/emergent-company/emergent.memory/pkg/logger"
	"github.com/emergent-company/emergent.memory/pkg/typeretirement"
	"github.com/uptrace/bun"
)

// SchemaExtractionPrompts holds domain-specific extraction guidance stored with a schema pack.
// Written by the discovery agent after schema creation (Phase 7).
type SchemaExtractionPrompts struct {
	// DomainContext is injected into the entity extractor system prompt.
	DomainContext string `json:"domainContext,omitempty"`
	// TypeHints are per-type extraction hints keyed by type name.
	TypeHints map[string]string `json:"typeHints,omitempty"`
	// RelationshipHints are per-relationship-type extraction hints.
	RelationshipHints map[string]string `json:"relationshipHints,omitempty"`
	// NegativeExamples describes what NOT to extract (reduces false positives).
	NegativeExamples []string `json:"negativeExamples,omitempty"`
}

// ClassificationSignals are written back to a document after domain classification.
type ClassificationSignals struct {
	// MatchedSchemaID is the schema pack that matched (if any).
	MatchedSchemaID *string `json:"matchedSchemaId,omitempty"`
	// MatchedSchemaName is the name of the matched schema pack.
	MatchedSchemaName *string `json:"matchedSchemaName,omitempty"`
	// HeuristicKeywords are keywords that contributed to classification.
	HeuristicKeywords []string `json:"heuristicKeywords,omitempty"`
	// LLMReason is a short explanation from the LLM classifier.
	LLMReason string `json:"llmReason,omitempty"`
	// ClassifiedAt is the time the classification was performed.
	ClassifiedAt string `json:"classifiedAt,omitempty"`
}

// Scan implements sql.Scanner for SchemaExtractionPrompts.
func (p *SchemaExtractionPrompts) Scan(value any) error {
	if value == nil {
		return nil
	}
	switch v := value.(type) {
	case []byte:
		return json.Unmarshal(v, p)
	case string:
		return json.Unmarshal([]byte(v), p)
	default:
		return fmt.Errorf("unsupported type for SchemaExtractionPrompts: %T", value)
	}
}

// Value implements driver.Valuer for SchemaExtractionPrompts.
func (p SchemaExtractionPrompts) Value() (any, error) {
	return json.Marshal(p)
}

// GraphMemorySchema represents a memory schema from kb.graph_schemas.
// Memory schemas are GLOBAL resources shared across all organizations.
type GraphMemorySchema struct {
	bun.BaseModel `bun:"kb.graph_schemas,alias:gtp"`

	ID                      string                   `bun:"id,pk,type:uuid"`
	Name                    string                   `bun:"name,notnull"`
	Version                 string                   `bun:"version,notnull"`
	ParentVersionID         *string                  `bun:"parent_version_id,type:uuid"`
	Draft                   bool                     `bun:"draft,default:false"`
	Description             *string                  `bun:"description"`
	Author                  *string                  `bun:"author"`
	License                 *string                  `bun:"license"`
	RepositoryURL           *string                  `bun:"repository_url"`
	DocumentationURL        *string                  `bun:"documentation_url"`
	Source                  *string                  `bun:"source"` // manual, discovered, imported, system
	DiscoveryJobID          *string                  `bun:"discovery_job_id,type:uuid"`
	PendingReview           bool                     `bun:"pending_review,default:false"`
	ObjectTypeSchemas       json.RawMessage          `bun:"object_type_schemas,type:jsonb,notnull"`
	RelationshipTypeSchemas json.RawMessage          `bun:"relationship_type_schemas,type:jsonb,default:'{}'"`
	UIConfigs               JSON                     `bun:"ui_configs,type:jsonb,default:'{}'"`
	ExtractionPrompts       *SchemaExtractionPrompts `bun:"extraction_prompts,type:jsonb,default:'{}'"`
	SQLViews                JSONArray                `bun:"sql_views,type:jsonb,default:'[]'"`
	Signature               *string                  `bun:"signature"`
	Checksum                *string                  `bun:"checksum"`
	PublishedAt             time.Time                `bun:"published_at,default:now()"`
	DeprecatedAt            *time.Time               `bun:"deprecated_at"`
	SupersededBy            *string                  `bun:"superseded_by"`
	CreatedAt               time.Time                `bun:"created_at,default:now()"`
	UpdatedAt               time.Time                `bun:"updated_at,default:now()"`
}

// ProjectMemorySchema represents a memory schema installation for a project.
// Maps kb.project_schemas table.
type ProjectMemorySchema struct {
	bun.BaseModel `bun:"kb.project_schemas,alias:ptp"`

	ID             string                      `bun:"id,pk,type:uuid"`
	ProjectID      string                      `bun:"project_id,notnull,type:uuid"`
	SchemaID       string                      `bun:"schema_id,notnull,type:uuid"`
	InstalledAt    time.Time                   `bun:"installed_at,default:now()"`
	InstalledBy    *string                     `bun:"installed_by,type:uuid"`
	Active         bool                        `bun:"active,default:true"`
	Customizations *MemorySchemaCustomizations `bun:"customizations,type:jsonb,default:'{}'"`
	CreatedAt      time.Time                   `bun:"created_at,default:now()"`
	UpdatedAt      time.Time                   `bun:"updated_at,default:now()"`

	// Joined fields
	MemorySchema *GraphMemorySchema `bun:"rel:belongs-to,join:schema_id=id"`
}

// MemorySchemaCustomizations holds installation-specific customizations.
type MemorySchemaCustomizations struct {
	EnabledTypes    []string       `json:"enabledTypes,omitempty"`
	DisabledTypes   []string       `json:"disabledTypes,omitempty"`
	SchemaOverrides map[string]any `json:"schemaOverrides,omitempty"`
}

// Scan implements sql.Scanner for MemorySchemaCustomizations.
func (c *MemorySchemaCustomizations) Scan(value any) error {
	if value == nil {
		return nil
	}
	switch v := value.(type) {
	case []byte:
		return json.Unmarshal(v, c)
	case string:
		return json.Unmarshal([]byte(v), c)
	default:
		return fmt.Errorf("unsupported type for MemorySchemaCustomizations: %T", value)
	}
}

// Value implements driver.Valuer for MemorySchemaCustomizations.
func (c MemorySchemaCustomizations) Value() (any, error) {
	return json.Marshal(c)
}

// MemorySchemaProvider implements SchemaProvider by loading schemas
// from memory schemas assigned to a project.
type MemorySchemaProvider struct {
	db               bun.IDB
	embeddingService EmbeddingService
	log              *slog.Logger
}

// NewMemorySchemaProvider creates a new memory schema provider.
func NewMemorySchemaProvider(db bun.IDB, log *slog.Logger) *MemorySchemaProvider {
	return &MemorySchemaProvider{
		db:  db,
		log: log.With(logger.Scope("memory-schema-provider")),
	}
}

// WithEmbeddingService sets the embedding service used to pre-compute schema
// pack embeddings during GetInstalledSchemaSummaries.
func (p *MemorySchemaProvider) WithEmbeddingService(svc EmbeddingService) *MemorySchemaProvider {
	p.embeddingService = svc
	return p
}

// GetProjectSchemas loads and merges schemas from all active memory schemas for a project.
// Later schemas override earlier ones for the same type.
//
// "Active" is not enough on its own: installing a newer version of a pack
// retires the older assignment by setting removed_at without touching active
// (see schemas.SupersedeAssignments). A read that filtered active alone kept
// merging the superseded version's object types alongside the new one, so this
// query filters both liveness signals.
//
// The ORDER BY is the precedence half (design D10). Both this read and
// GetCompiledTypesByProject merge contributions last-wins over the same
// assignment order, and without it "last" was whatever the database happened to
// return — so the two paths could name different winners for a type two packs
// declare, and the extraction allowlist disagreed with the compiled view about
// which definition a name has. installed_at, created_at, id is
// GetCompiledTypesByProject's order exactly (schemas/repository.go), not a
// second rule.
//
// The merged declarations are then resolved through schemas.ResolveTypeSet, the
// same resolution the compiled read fills its Ancestors/ResolvedProperties from,
// so an offered type carries its inherited properties and nobody down this path
// re-derives the walk. The resolver's definition universe is every name the
// active assignments declare, unfiltered by customizations.disabledTypes: a
// disabled ancestor still contributes its properties to a child while never
// being offered itself (design D10).
//
// The project's type registry `enabled` flag is the other half of that rule and
// applies to the offered set the same way a per-assignment disabledTypes does
// (#1586): a live registry row with enabled = false removes its declared name
// from what extraction is offered, folded case like the registry's uniqueness
// index. The definition universe still holds the name, so a disabled ancestor
// keeps contributing its properties to its children — exactly the rule
// disabledTypes keeps. A declared name with no live registry row is still
// offered: the registry is a per-project overlay on the pack's declarations, not
// a precondition for them.
//
// Both enable/disable filters are offered-set filters only. The parity gate opts
// out of them (schemaReadOptions.includeDisabled) because the compiled read does
// not model enablement at all; see that type.
func (p *MemorySchemaProvider) GetProjectSchemas(
	ctx context.Context,
	projectID string,
) (*ExtractionSchemas, error) {
	return p.getProjectSchemas(ctx, projectID, schemaReadOptions{})
}

// schemaReadOptions are the internal knobs of the extraction read. The public
// GetProjectSchemas uses the zero value, so every caller that serves extraction
// keeps the enable/disable rule below. The parity gate is the one caller that
// sets includeDisabled.
type schemaReadOptions struct {
	// includeDisabled keeps a name the enable/disable axis would otherwise
	// withhold from the offered set: a per-assignment customizations
	// enabledTypes/disabledTypes entry, or a live registry row with
	// enabled = false.
	//
	// The parity gate sets it because enablement is an extraction-offer concern
	// (design D10) that the compiled read does not model for a pack-declared type:
	// schemas.Repository.GetCompiledTypesByProject never reads customizations, and
	// a pack declaration carries no enabled field, so a project that legitimately
	// turned a type off would otherwise be reported as an offered-set divergence
	// on every CLI run and every startup sweep. (The authored-row enabled flag is
	// the exception: both reads filter it identically, so a switched-off authored
	// type is offered by neither and needs no exemption.)
	//
	// Ignoring the axis is not the same as removing the type from the
	// comparison: a disabled type is still compared on its parent, ancestors and
	// effective properties, so a real divergence on it still fails. Exempting the
	// offered-set entry alone would hide exactly that.
	includeDisabled bool
}

func (p *MemorySchemaProvider) getProjectSchemas(
	ctx context.Context,
	projectID string,
	opts schemaReadOptions,
) (*ExtractionSchemas, error) {
	var assignments []ProjectMemorySchema
	err := p.db.NewSelect().
		Model(&assignments).
		Relation("MemorySchema").
		Where("ptp.project_id = ?", projectID).
		Where("ptp.active = true").
		Where("ptp.removed_at IS NULL").
		Order("ptp.installed_at ASC").
		Order("ptp.created_at ASC").
		Order("ptp.id ASC").
		Scan(ctx)

	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("query project memory schemas: %w", err)
	}

	declared, offered, relationshipSchemas := mergeSchemaAssignments(assignments, opts)

	// A type authored in the project's own registry has no pack to declare it, so
	// the assignment merge above never sees it. Union those rows into both views
	// before the retirement filter and the tree resolution, so a custom type is
	// offered to extraction and its parent edge is walked by the same resolver
	// the pack declarations use (#1588).
	authored, err := p.projectAuthoredTypes(ctx, projectID)
	if err != nil {
		return nil, err
	}
	mergeProjectAuthoredTypes(authored, declared, offered)

	// A projected registry row is not a declaration either, but it is a real
	// definition with a real parent edge: a child whose only ancestor is a
	// projection must inherit that ancestor's properties, exactly as the
	// compiled read resolves it (schemas.Repository.addProjectedAncestors).
	// Union those rows into the definition universe only — never the offered
	// set — before the retirement filter and the tree resolution, so a retired
	// projection is dropped the same way and a child's Ancestors walk through
	// it (task 6.2, design D5).
	projected, err := p.projectedAncestorTypes(ctx, projectID)
	if err != nil {
		return nil, err
	}
	mergeProjectedAncestorTypes(projected, declared)

	// A retired type is still declared by the pack that contributes it:
	// retirement archives the registry row and leaves the pack's JSON alone. The
	// extraction and validation reads below take those declarations at face
	// value, so the declared names a retirement still hides are removed here
	// before the model can be offered a type the project stopped offering (#1327).
	// The definition universe is filtered too, not just the offered set: the
	// compiled read filters retired types before it resolves its tree
	// (dropRetiredObjectTypes), so keeping one here would let it contribute
	// properties the compiled view does not resolve.
	hidden, err := typeretirement.HiddenNames(ctx, p.db, projectID)
	if err != nil {
		return nil, fmt.Errorf("read retired type names: %w", err)
	}
	for typeName := range declared {
		if _, retired := hidden[strings.ToLower(typeName)]; retired {
			delete(declared, typeName)
		}
	}
	for typeName := range offered {
		if _, retired := hidden[strings.ToLower(typeName)]; retired {
			delete(offered, typeName)
		}
	}

	// A type's registry `enabled` flag is the toggle an operator flips on the
	// type itself, and the Schema page hides a disabled row (the list defaults
	// to enabled_only). Before #1586 it stopped there: the offered set came from
	// the packs alone, so a disabled type disappeared from the list while
	// extraction kept emitting it. The offered set honours the flag here, so
	// "off" means the same thing on both surfaces. Like a per-assignment
	// disabledTypes entry this filters the offer, not the definition universe: a
	// disabled ancestor still contributes its properties to its children.
	if !opts.includeDisabled {
		disabled, err := p.disabledRegistryTypeNames(ctx, projectID)
		if err != nil {
			return nil, fmt.Errorf("read disabled type names: %w", err)
		}
		dropDisabledOfferedTypeNames(offered, disabled)
	}

	objectSchemas := resolveOfferedSchemas(p.log, projectID, declared, offered)

	p.log.Info("loaded project schemas",
		slog.String("project_id", projectID),
		slog.Int("memory_schemas", len(assignments)),
		slog.Int("object_types", len(objectSchemas)),
		slog.Int("relationship_types", len(relationshipSchemas)))

	return &ExtractionSchemas{
		ObjectSchemas:       objectSchemas,
		RelationshipSchemas: relationshipSchemas,
	}, nil
}

// mergeSchemaAssignments folds the project's live assignments, in precedence
// order, into two views of the object types:
//
//   - declared is the definition universe: every name an active assignment
//     declares, with the last assignment's definition winning. Overrides are
//     applied here because they are part of that assignment's definition.
//   - offered is the set of names the assignments contribute after each
//     assignment's own enabled/disabled filter — the union of the filtered
//     contributions, which is the rule customizations.disabledTypes keeps (a
//     name one assignment disables is still offered when another contributes
//     it). Precedence still decides the definition.
//
// Relationship types carry no inheritance, so they are merged under the same
// per-assignment filter in one pass.
//
// opts.includeDisabled skips the per-assignment filter, so every declared name
// is also offered. That is the parity read's view: it compares against a
// compiled read that never reads customizations (see schemaReadOptions).
func mergeSchemaAssignments(assignments []ProjectMemorySchema, opts schemaReadOptions) (
	declared map[string]agents.ObjectSchema,
	offered map[string]struct{},
	relationshipSchemas map[string]agents.RelationshipSchema,
) {
	declared = make(map[string]agents.ObjectSchema)
	offered = make(map[string]struct{})
	relationshipSchemas = make(map[string]agents.RelationshipSchema)

	for _, assignment := range assignments {
		if assignment.MemorySchema == nil {
			continue
		}

		schema := assignment.MemorySchema

		// Apply customizations
		enabledTypes := make(map[string]bool)
		disabledTypes := make(map[string]bool)
		var schemaOverrides map[string]any

		if assignment.Customizations != nil {
			for _, t := range assignment.Customizations.EnabledTypes {
				enabledTypes[t] = true
			}
			for _, t := range assignment.Customizations.DisabledTypes {
				disabledTypes[t] = true
			}
			schemaOverrides = assignment.Customizations.SchemaOverrides
		}

		// Merge object type declarations. A name is always declared (the
		// definition universe ignores the per-assignment filter); it is offered
		// only by an assignment that contributes it.
		objSchemas := parseObjectTypeSchemas(schema.ObjectTypeSchemas)
		applyUIConfigDescriptions(objSchemas, schema.UIConfigs)
		for typeName, objSchema := range objSchemas {
			if overrides, ok := schemaOverrides[typeName]; ok {
				objSchema = applySchemaOverrides(objSchema, overrides)
			}
			declared[typeName] = objSchema

			if !opts.includeDisabled {
				if disabledTypes[typeName] {
					continue
				}
				if len(enabledTypes) > 0 && !enabledTypes[typeName] {
					continue
				}
			}
			offered[typeName] = struct{}{}
		}

		// Merge relationship type schemas
		relSchemas := parseRelationshipTypeSchemas(schema.RelationshipTypeSchemas)
		for typeName, relSchema := range relSchemas {
			if !opts.includeDisabled {
				// Skip disabled types
				if disabledTypes[typeName] {
					continue
				}
				// If enabledTypes is set, only include those types
				if len(enabledTypes) > 0 && !enabledTypes[typeName] {
					continue
				}
			}

			relationshipSchemas[typeName] = relSchema
		}
	}

	return declared, offered, relationshipSchemas
}

// applyUIConfigDescriptions fills each type's description from the pack's
// top-level ui_configs map when the object definition carries none. Discovery
// runs before #1806 wrote a description into ui_configs but not into the object
// definition, and an installed pack is not regenerated to pick up the fix; the
// extraction prompt reads this definition, so without the fallback those packs
// would keep offering bare type names. A definition's own description wins.
func applyUIConfigDescriptions(objSchemas map[string]agents.ObjectSchema, uiConfigs JSON) {
	if len(uiConfigs) == 0 {
		return
	}
	for typeName, objSchema := range objSchemas {
		if strings.TrimSpace(objSchema.Description) != "" {
			continue
		}
		cfg, ok := uiConfigs[typeName]
		if !ok {
			continue
		}
		meta, ok := cfg.(map[string]interface{})
		if !ok {
			continue
		}
		description, _ := meta["description"].(string)
		if description = strings.TrimSpace(description); description != "" {
			objSchema.Description = description
			objSchemas[typeName] = objSchema
		}
	}
}

// projectAuthoredType is one live registry definition the project holds without
// a pack declaration in the assignment set: a project-authored row (source
// 'custom', no schema_id, projected false) or a projected ancestor row
// (projected true). The HTTP registry create path writes the first shape
// (schemaregistry.Repository.CreateType) and the tree writers project the
// second, so both carry a JSON Schema object in json_schema and their parent
// edge in the parent_type column the tree resolver walks.
type projectAuthoredType struct {
	TypeName   string          `bun:"type_name"`
	ParentType *string         `bun:"parent_type"`
	JSONSchema json.RawMessage `bun:"json_schema"`
}

// projectAuthoredTypes reads the project's live project-authored types.
//
// A row is live when it is unretired (superseded_at IS NULL) and enabled, and it
// is a declaration only when it is not a projection: a projected row exists so a
// descendant's ancestor chain resolves and is never offered (design D5, task
// 6.2). A pack-contributed row (schema_id set) is not read here — the assigned
// pack declares it and mergeSchemaAssignments already has it.
func (p *MemorySchemaProvider) projectAuthoredTypes(ctx context.Context, projectID string) ([]projectAuthoredType, error) {
	var rows []projectAuthoredType
	_, err := p.db.NewRaw(`
		SELECT type_name, parent_type, json_schema
		FROM kb.project_object_schema_registry
		WHERE project_id = ?
		  AND source = 'custom'
		  AND schema_id IS NULL
		  AND superseded_at IS NULL
		  AND enabled = true
		  AND projected = false
		ORDER BY type_name ASC
	`, projectID).Exec(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("query project-authored types: %w", err)
	}
	return rows, nil
}

// projectedAncestorTypes reads the project's live projected registry rows.
//
// A projected row exists only so a descendant's ancestor chain resolves (design
// D5, task 6.2): it is never offered, but its definition and parent edge are
// real and a declared child inherits them. This is the same set
// schemas.Repository.addProjectedAncestors reads for the compiled view, and the
// predicates are deliberately identical (projected = true, superseded_at IS
// NULL, no source filter, no enabled filter) so the two read paths resolve the
// tree over the same universe. In particular `enabled` is NOT filtered: the
// definition universe keeps a disabled name and only the offer is withheld
// (#1586), and the compiled read does the same.
func (p *MemorySchemaProvider) projectedAncestorTypes(ctx context.Context, projectID string) ([]projectAuthoredType, error) {
	var rows []projectAuthoredType
	_, err := p.db.NewRaw(`
		SELECT type_name, parent_type, json_schema
		FROM kb.project_object_schema_registry
		WHERE project_id = ?
		  AND projected = true
		  AND superseded_at IS NULL
		ORDER BY type_name ASC
	`, projectID).Exec(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("query projected ancestor types: %w", err)
	}
	return rows, nil
}

// mergeProjectedAncestorTypes unions the live projected rows into the declared
// universe only — never the offered set.
//
// A projected name is not a declaration: it exists so a descendant's chain
// resolves, and extraction must not offer it (design D5, task 6.2). Its
// definition and parent edge do enter the resolver's universe, which is what
// lets a child of a projected-only ancestor inherit that ancestor's properties
// instead of resolving to a bare name. The compiled read makes the same split
// in schemas.Repository.addProjectedAncestors, so the two read paths agree.
//
// A name the project already declares — a pack declaration or a project-authored
// row — is left to that declaration: the compiled read skips a projected row for
// a declared name so the pack's definition answers for it (design D5/D10).
// Matching is case-insensitive because the registry's uniqueness folds case.
func mergeProjectedAncestorTypes(
	rows []projectAuthoredType,
	declared map[string]agents.ObjectSchema,
) {
	claimed := make(map[string]bool, len(declared))
	for typeName := range declared {
		claimed[strings.ToLower(typeName)] = true
	}
	for _, row := range rows {
		typeName := strings.TrimSpace(row.TypeName)
		if typeName == "" {
			continue
		}
		folded := strings.ToLower(typeName)
		if claimed[folded] {
			continue
		}
		declared[typeName] = projectAuthoredObjectSchema(typeName, row.ParentType, row.JSONSchema)
		claimed[folded] = true
	}
}

// mergeProjectAuthoredTypes unions the project-authored rows into the declared
// universe and the offered set.
//
// A name an assigned pack already declares is left to the pack: the compiled
// read gives the pack's definition for that name (a registry row never shadows a
// pack declaration), and the extraction allowlist must name the same definition
// the compiled view does (design D10). Matching is case-insensitive because the
// registry's uniqueness folds case, the same rule the compiled read uses when it
// decides whether a projected copy is shadowed.
func mergeProjectAuthoredTypes(
	rows []projectAuthoredType,
	declared map[string]agents.ObjectSchema,
	offered map[string]struct{},
) {
	claimed := make(map[string]bool, len(declared))
	for typeName := range declared {
		claimed[strings.ToLower(typeName)] = true
	}
	for _, row := range rows {
		typeName := strings.TrimSpace(row.TypeName)
		if typeName == "" {
			continue
		}
		folded := strings.ToLower(typeName)
		if claimed[folded] {
			continue
		}
		declared[typeName] = projectAuthoredObjectSchema(typeName, row.ParentType, row.JSONSchema)
		offered[typeName] = struct{}{}
		claimed[folded] = true
	}
}

// projectAuthoredObjectSchema converts one project-authored registry row to the
// definition extraction carries. The registry stores the type's JSON Schema
// object (properties and required at the top level) and its parent edge in the
// parent_type column, so the conversion is the same one parseObjectTypeSchemas
// makes for a pack declaration, plus the column edge.
func projectAuthoredObjectSchema(typeName string, parentType *string, raw json.RawMessage) agents.ObjectSchema {
	schema := agents.ObjectSchema{Name: typeName}
	if parentType != nil {
		schema.Parent = strings.TrimSpace(*parentType)
	}
	if len(raw) == 0 {
		return schema
	}
	// A definition the tree cannot read is not a tree question: the write-time
	// validator treats such a type as declaring no properties, and so does this
	// read rather than failing extraction for the project.
	var def struct {
		Description string                    `json:"description"`
		Properties  map[string]map[string]any `json:"properties"`
		Required    []string                  `json:"required"`
	}
	if err := json.Unmarshal(raw, &def); err != nil {
		return schema
	}
	schema.Description = def.Description
	schema.Required = def.Required
	if len(def.Properties) > 0 {
		schema.Properties = make(map[string]agents.PropertyDef, len(def.Properties))
		for propName, propMap := range def.Properties {
			propDef := agents.PropertyDefFromMap(propMap)
			if dv, ok := propMap["default"]; ok {
				propDef.Default = dv
			}
			schema.Properties[propName] = propDef
		}
	}
	return schema
}

// resolveOfferedSchemas turns the declared universe into the schemas extraction
// is offered: parent, ancestors and effective (inherited) properties come from
// the shared resolver, and only the offered names are returned.
//
// The reserved root is resolved over — a stale pack declaration of it still
// contributes its properties to its children — and then dropped from the
// offered set, the same post-resolution split the compiled read makes
// (schemas.Repository.GetCompiledTypesByProject). It is implicit, declares
// nothing a caller may name, and a write that carries it is refused, so it must
// never be offered as an extractable type.
//
// A tree the resolver refuses does not fail the read. The compiled read makes
// the same choice (schemas.Repository.applyTypeTree logs and leaves the derived
// fields unset) so a legacy project whose pack declares a chain the write gates
// would refuse keeps extracting against its own declarations instead of losing
// extraction entirely.
func resolveOfferedSchemas(
	log *slog.Logger,
	projectID string,
	declared map[string]agents.ObjectSchema,
	offered map[string]struct{},
) map[string]agents.ObjectSchema {
	objectSchemas := make(map[string]agents.ObjectSchema, len(offered))
	if len(offered) == 0 {
		return objectSchemas
	}

	names := make([]string, 0, len(declared))
	for typeName := range declared {
		names = append(names, typeName)
	}
	// The resolver walks parents, not declaration order, and the merge is
	// child-first regardless; sorting only makes the input reproducible.
	sort.Strings(names)

	types := make([]schemas.ObjectTypeSchema, 0, len(names))
	for _, typeName := range names {
		objSchema := declared[typeName]
		props, err := marshalPropertyDefs(objSchema.Properties)
		if err != nil {
			log.Warn("failed to encode object type properties for resolution",
				slog.String("project_id", projectID),
				slog.String("type", typeName),
				logger.Error(err))
			continue
		}
		types = append(types, schemas.ObjectTypeSchema{
			Name:       typeName,
			Parent:     objSchema.Parent,
			Properties: props,
			Required:   objSchema.Required,
		})
	}

	resolved, err := schemas.ResolveTypeSet(types)
	if err != nil {
		log.Warn("failed to resolve project type tree; offering declared properties only",
			slog.String("project_id", projectID),
			logger.Error(err))
		resolved = nil
	}

	for typeName := range offered {
		objSchema, ok := declared[typeName]
		if !ok {
			continue
		}
		// The reserved root stays in the resolution universe above — a stale
		// pack declaration of it still contributes properties to its children —
		// but it is never offered as an extractable type. A pack installed
		// before #1515 still declares it (a stored pack is not rewritten, and
		// the write-time guard only refuses new declarations), and the compiled
		// read drops it after resolving for the same reason. Matching is the
		// exact reserved spelling modulo surrounding space, case NOT folded:
		// a project type spelled differently only in case is a type of its own
		// (design D3/D8) and stays.
		if strings.TrimSpace(typeName) == schemas.RootTypeName {
			continue
		}
		if eff, ok := resolved[typeName]; ok {
			objSchema.Parent = strings.TrimSpace(objSchema.Parent)
			objSchema.Ancestors = eff.Ancestors
			objSchema.Properties = propertyDefsFromRaw(eff.Properties)
			objSchema.Required = eff.Required
		}
		objectSchemas[typeName] = objSchema
	}
	return objectSchemas
}

// marshalPropertyDefs encodes decoded property definitions back to the JSON
// declarations the tree resolver merges. agents.PropertyDef models every field
// PropertyDefFromMap reads (type, description, default, items, bounds, format,
// enum), so the round trip is lossless for the declarations this package keeps.
func marshalPropertyDefs(props map[string]agents.PropertyDef) (json.RawMessage, error) {
	if len(props) == 0 {
		return nil, nil
	}
	return json.Marshal(props)
}

// propertyDefsFromRaw decodes the resolver's effective property declarations.
// A declaration that does not decode is skipped rather than failing the read:
// the input came from marshalling PropertyDef values, so a decode failure is a
// code fault, not a project's data.
func propertyDefsFromRaw(raw map[string]json.RawMessage) map[string]agents.PropertyDef {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]agents.PropertyDef, len(raw))
	for name, def := range raw {
		var decoded agents.PropertyDef
		if err := json.Unmarshal(def, &decoded); err != nil {
			continue
		}
		out[name] = decoded
	}
	return out
}

// GetInstalledSchemaSummaries returns lightweight summaries of installed schema packs
// for use by the DocumentClassifier.
func (p *MemorySchemaProvider) GetInstalledSchemaSummaries(
	ctx context.Context,
	projectID string,
) ([]InstalledSchemaSummary, error) {
	var assignments []ProjectMemorySchema
	err := p.db.NewSelect().
		Model(&assignments).
		Relation("MemorySchema").
		Where("ptp.project_id = ?", projectID).
		Where("ptp.active = true").
		Where("ptp.removed_at IS NULL").
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("query schema summaries: %w", err)
	}

	// The declared names the project's retirement record still hides. The
	// classifier prompt lists the pack's declared types, so a retired type the
	// pack still declares would otherwise be suggested to the model and keep
	// being emitted (#1327).
	hidden, err := typeretirement.HiddenNames(ctx, p.db, projectID)
	if err != nil {
		return nil, fmt.Errorf("read retired type names: %w", err)
	}

	summaries := make([]InstalledSchemaSummary, 0, len(assignments))
	for _, a := range assignments {
		if a.MemorySchema == nil {
			continue
		}
		ms := a.MemorySchema
		desc := ""
		if ms.Description != nil {
			desc = *ms.Description
		}
		// Parse object type schemas once; pass the result to all helpers to avoid triple-parse.
		parsedObjTypes := parseObjectTypeSchemas(ms.ObjectTypeSchemas)
		// A retired declaration is not part of what this pack offers: drop it
		// before the keyword, prompt and embedding helpers read the map, so the
		// classifier never sees the type and its words do not pull documents
		// toward the pack.
		for typeName := range parsedObjTypes {
			if _, retired := hidden[strings.ToLower(typeName)]; retired {
				delete(parsedObjTypes, typeName)
			}
		}
		// Build keyword list from schema name and installed object type names.
		keywords := buildKeywordsFromParsed(ms, parsedObjTypes)
		var ep *SchemaExtractionPrompts
		if ms.ExtractionPrompts != nil {
			ep = ms.ExtractionPrompts
		}
		// Collect object type names for LLM prompt and per-type embeddings.
		typeNames := buildTypeNamesFromParsed(ms, parsedObjTypes)
		// CLI-installed schema packs may have empty object_type_schemas in
		// graph_schemas; their types live in kb.project_object_schema_registry.
		// Fall back to the registry so the LLM prompt still lists the pack's types.
		if len(typeNames) == 0 {
			regNames, regErr := p.registryTypeNames(ctx, projectID, ms.ID)
			if regErr != nil {
				p.log.Warn("failed to load registry type names for schema pack",
					slog.String("pack", ms.Name),
					logger.Error(regErr),
				)
			} else {
				typeNames = regNames
			}
		}
		// The prompt's type list is also fed by the pack's extraction-prompts
		// type hints, which need the same filter as the declarations above.
		typeNames = dropHiddenTypeNames(typeNames, hidden)
		summary := InstalledSchemaSummary{
			ID:                ms.ID,
			Name:              ms.Name,
			Description:       desc,
			Keywords:          keywords,
			TypeNames:         typeNames,
			ExtractionPrompts: ep,
		}
		// Compute pack-level embedding and per-type embeddings when available.
		if p.embeddingService != nil && p.embeddingService.IsEnabled() {
			embText := buildSchemaEmbeddingTextFromParsed(ms, parsedObjTypes)
			if embText != "" {
				emb, embErr := p.embeddingService.EmbedQuery(ctx, embText)
				if embErr != nil {
					if !embeddings.IsNotConfigured(embErr) {
						p.log.Warn("schema embedding failed, skipping vector classification for pack",
							slog.String("pack", ms.Name),
							logger.Error(embErr),
						)
					}
				} else {
					summary.Embedding = emb
				}
			}
			// Embed each object type name individually for Fix 3 (type-similarity matching).
			if len(typeNames) > 0 {
				typeEmbs := make(map[string][]float32, len(typeNames))
				for _, tn := range typeNames {
					te, teErr := p.embeddingService.EmbedQuery(ctx, tn)
					if teErr != nil {
						if !embeddings.IsNotConfigured(teErr) {
							p.log.Warn("type embedding failed",
								slog.String("pack", ms.Name),
								slog.String("type", tn),
								logger.Error(teErr),
							)
						}
						continue
					}
					typeEmbs[tn] = te
				}
				if len(typeEmbs) > 0 {
					summary.TypeEmbeddings = typeEmbs
				}
			}
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

// disabledRegistryTypeNames returns the declared type names whose live
// kb.project_object_schema_registry row is disabled, keyed by folded
// (lower-case) spelling. It is the read behind the registry `enabled` flag
// gating the extraction offered set (#1586).
//
// Only live rows count (superseded_at IS NULL): retirement archives the row and
// also stamps enabled = false, and a retired name is already handled by the
// retirement filter — reading the archived row here as well would keep hiding a
// name the project has since declared live again.
//
// Matching folds case because the registry's uniqueness index does
// (uq_object_schema_registry_project_type_lower, lower(type_name)): a row written
// as `Widget` disables a pack declaration spelled `widget`, which is the same
// type as far as every write and list read is concerned.
func (p *MemorySchemaProvider) disabledRegistryTypeNames(ctx context.Context, projectID string) (map[string]struct{}, error) {
	var rows []struct {
		TypeName string `bun:"type_name"`
	}
	_, err := p.db.NewRaw(`
		SELECT DISTINCT type_name
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND enabled = false AND superseded_at IS NULL
	`, projectID).Exec(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("query disabled registry type names: %w", err)
	}
	disabled := make(map[string]struct{}, len(rows))
	for _, r := range rows {
		disabled[strings.ToLower(r.TypeName)] = struct{}{}
	}
	return disabled, nil
}

// dropDisabledOfferedTypeNames removes the offered type names present in
// disabled, both keyed by folded spelling on the disabled side. It is the offered-set half of the registry
// `enabled` rule; the definition universe is deliberately left alone (see
// GetProjectSchemas).
func dropDisabledOfferedTypeNames(offered, disabled map[string]struct{}) {
	if len(disabled) == 0 {
		return
	}
	for typeName := range offered {
		if _, off := disabled[strings.ToLower(typeName)]; off {
			delete(offered, typeName)
		}
	}
}

// registryTypeNames returns the object type names registered for a schema pack in
// kb.project_object_schema_registry. CLI-installed packs store their types there
// (graph_schemas.object_type_schemas may be empty). Mirrors the registry writes in
// schemas/repository.go AssignPackWithTypes, which store schema_id = graph_schemas.id.
func (p *MemorySchemaProvider) registryTypeNames(ctx context.Context, projectID, schemaID string) ([]string, error) {
	var rows []struct {
		TypeName string `bun:"type_name"`
	}
	_, err := p.db.NewRaw(`
		SELECT type_name
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND schema_id = ? AND enabled = true AND superseded_at IS NULL
		ORDER BY type_name ASC
	`, projectID, schemaID).Exec(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("query registry type names: %w", err)
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.TypeName)
	}
	return names, nil
}

// dropHiddenTypeNames removes the type names a retirement still hides from a
// prompt's type list. The list is folded-name keyed on the hidden side because
// the registry's uniqueness folds case.
func dropHiddenTypeNames(names []string, hidden map[string]string) []string {
	if len(hidden) == 0 {
		return names
	}
	kept := names[:0]
	for _, name := range names {
		if _, retired := hidden[strings.ToLower(name)]; retired {
			continue
		}
		kept = append(kept, name)
	}
	return kept
}

// buildTypeNamesFromParsed returns the object type names defined in a schema pack,
// using a pre-parsed object type map.
func buildTypeNamesFromParsed(ms *GraphMemorySchema, parsed map[string]agents.ObjectSchema) []string {
	seen := map[string]bool{}
	var names []string
	for typeName := range parsed {
		if !seen[typeName] {
			seen[typeName] = true
			names = append(names, typeName)
		}
	}
	// Also include type hint keys from extraction prompts (may differ from schema types).
	if ms.ExtractionPrompts != nil {
		for k := range ms.ExtractionPrompts.TypeHints {
			if !seen[k] {
				seen[k] = true
				names = append(names, k)
			}
		}
	}
	return names
}

// buildKeywordsFromParsed extracts keyword signals from a schema pack's name and
// type list, using a pre-parsed object type map.
func buildKeywordsFromParsed(ms *GraphMemorySchema, parsed map[string]agents.ObjectSchema) []string {
	seen := map[string]bool{}
	var kws []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			kws = append(kws, s)
		}
	}
	// Schema name words.
	for _, word := range strings.Fields(ms.Name) {
		add(word)
	}
	// Object type names.
	for typeName := range parsed {
		add(typeName)
		// Also add individual words for compound types like "MedicalRecord".
		for _, w := range splitCamelCase(typeName) {
			add(w)
		}
	}
	return kws
}

// buildSchemaEmbeddingTextFromParsed builds a text representation of a schema pack
// for embedding, using a pre-parsed object type map.
func buildSchemaEmbeddingTextFromParsed(ms *GraphMemorySchema, parsed map[string]agents.ObjectSchema) string {
	var parts []string
	parts = append(parts, ms.Name)
	if ms.Description != nil && *ms.Description != "" {
		parts = append(parts, *ms.Description)
	}
	if ms.ExtractionPrompts != nil {
		if ms.ExtractionPrompts.DomainContext != "" {
			parts = append(parts, ms.ExtractionPrompts.DomainContext)
		}
		typeNames := make([]string, 0, len(ms.ExtractionPrompts.TypeHints))
		for k := range ms.ExtractionPrompts.TypeHints {
			typeNames = append(typeNames, k)
		}
		if len(typeNames) > 0 {
			parts = append(parts, "Types: "+strings.Join(typeNames, ", "))
		}
	}
	// Also include object type names from the schema definition.
	for typeName := range parsed {
		parts = append(parts, typeName)
	}
	return strings.Join(parts, ". ")
}

// splitCamelCase splits a CamelCase or snake_case string into lowercase words.
func splitCamelCase(s string) []string {
	// Replace underscores/hyphens with space, then split on uppercase boundaries.
	s = strings.ReplaceAll(s, "_", " ")
	s = strings.ReplaceAll(s, "-", " ")
	var result []string
	var cur strings.Builder
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			if cur.Len() > 0 {
				result = append(result, strings.ToLower(cur.String()))
				cur.Reset()
			}
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		result = append(result, strings.ToLower(cur.String()))
	}
	return result
}

// parseObjectTypeSchemas converts object_type_schemas JSONB to a map of ObjectSchema.
// The column can be stored in two formats:
//   - Map format (blueprint seeds / epf-engine v3): {"TypeName": {label, description, properties, ...}, ...}
//   - Array format (user YAML / epf-cli generate): [{"name": "TypeName", ...}, ...]
func parseObjectTypeSchemas(raw json.RawMessage) map[string]agents.ObjectSchema {
	schemas := make(map[string]agents.ObjectSchema)
	if len(raw) == 0 {
		return schemas
	}

	// Normalise to map format regardless of which storage format the DB contains.
	normalized := normalizeObjectTypeSchemasToMap(raw)
	if normalized == nil {
		return schemas
	}

	for typeName, schemaMap := range normalized {
		schema := agents.ObjectSchema{
			Name: typeName,
		}

		if desc, ok := schemaMap["description"].(string); ok {
			schema.Description = desc
		}

		// The parent is the edge the type tree is resolved over. It is a pack
		// declaration (D10: the pack JSON stays the definition payload), so this
		// read has to carry it or the extraction set cannot resolve a type's
		// ancestors while the compiled view does.
		if parent, ok := schemaMap["parent"].(string); ok {
			schema.Parent = strings.TrimSpace(parent)
		}

		if props, ok := schemaMap["properties"].(map[string]any); ok {
			schema.Properties = make(map[string]agents.PropertyDef)
			for propName, propRaw := range props {
				propMap, ok := propRaw.(map[string]any)
				if !ok {
					continue
				}
				propDef := agents.PropertyDefFromMap(propMap)
				if dv, ok := propMap["default"]; ok {
					propDef.Default = dv
				}
				schema.Properties[propName] = propDef
			}
		}

		if req, ok := schemaMap["required"].([]any); ok {
			for _, r := range req {
				if s, ok := r.(string); ok {
					schema.Required = append(schema.Required, s)
				}
			}
		}

		if guidelines, ok := schemaMap["extraction_guidelines"].(string); ok {
			schema.ExtractionGuidelines = guidelines
		}

		schema.ApplyConfig(schemaMap)

		schemas[typeName] = schema
	}

	return schemas
}

// normalizeSchemaToMap converts either storage format to map[typeName]map[string]any.
// Array format: [{"name": "TypeName", ...}, ...] → {"TypeName": {...}, ...}
// Map format:   {"TypeName": {...}, ...}          → unchanged
// Used for both object and relationship type schema columns.
func normalizeSchemaToMap(raw json.RawMessage) map[string]map[string]any {
	if len(raw) == 0 {
		return nil
	}

	// Try array format first.
	var arr []map[string]any
	if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
		result := make(map[string]map[string]any, len(arr))
		for _, item := range arr {
			name, _ := item["name"].(string)
			if name == "" {
				continue
			}
			result[name] = item
		}
		return result
	}

	// Try map format.
	var m map[string]map[string]any
	if json.Unmarshal(raw, &m) == nil {
		return m
	}

	return nil
}

// normalizeObjectTypeSchemasToMap is an alias for normalizeSchemaToMap for object type schemas.
func normalizeObjectTypeSchemasToMap(raw json.RawMessage) map[string]map[string]any {
	return normalizeSchemaToMap(raw)
}

// parseRelationshipTypeSchemas converts relationship_type_schemas JSONB to a map of RelationshipSchema.
// Handles multiple field naming conventions for source/target types:
//   - source_types / target_types (snake_case)
//   - sourceTypes / targetTypes (camelCase)
//   - fromTypes / toTypes (alternative camelCase)
//   - source / target (singular string)
//
// The column can be stored in map format ({"TypeName": {...}}) or array format
// ([{"name": "TypeName", ...}]); both are handled.
func parseRelationshipTypeSchemas(raw json.RawMessage) map[string]agents.RelationshipSchema {
	schemas := make(map[string]agents.RelationshipSchema)
	if len(raw) == 0 {
		return schemas
	}

	normalized := normalizeRelTypeSchemasToMap(raw)
	if normalized == nil {
		return schemas
	}

	for typeName, schemaMap := range normalized {
		schema := agents.RelationshipSchema{
			Name: typeName,
		}

		if desc, ok := schemaMap["description"].(string); ok {
			schema.Description = desc
		}

		schema.SourceTypes = parseTypesField(schemaMap, "source_types", "sourceTypes", "fromTypes", "source")
		schema.TargetTypes = parseTypesField(schemaMap, "target_types", "targetTypes", "toTypes", "target")

		if guidelines, ok := schemaMap["extraction_guidelines"].(string); ok {
			schema.ExtractionGuidelines = guidelines
		}

		// Relationship-level properties are declared in a pack (and preserved by
		// the CLI), so carry them into the schema the write path validates
		// against and the extraction prompt describes. Without this an edge
		// property such as `role` or `response_status` was silently untyped.
		if props, ok := schemaMap["properties"].(map[string]any); ok && len(props) > 0 {
			schema.Properties = make(map[string]agents.PropertyDef, len(props))
			for propName, raw := range props {
				if m, ok := raw.(map[string]any); ok {
					schema.Properties[propName] = agents.PropertyDefFromMap(m)
				}
			}
		}
		if required, ok := schemaMap["required"].([]any); ok {
			for _, item := range required {
				if s, ok := item.(string); ok {
					schema.Required = append(schema.Required, s)
				}
			}
		}

		schemas[typeName] = schema
	}

	return schemas
}

// normalizeRelTypeSchemasToMap converts either storage format to map[typeName]map[string]any.
func normalizeRelTypeSchemasToMap(raw json.RawMessage) map[string]map[string]any {
	return normalizeSchemaToMap(raw)
}

// parseTypesField extracts a []string from a schema map, trying multiple field names.
// Supports both array fields ([]any) and singular string fields.
func parseTypesField(schemaMap map[string]any, keys ...string) []string {
	for _, key := range keys {
		val, ok := schemaMap[key]
		if !ok {
			continue
		}
		// Array of strings
		if arr, ok := val.([]any); ok {
			var result []string
			for _, item := range arr {
				if s, ok := item.(string); ok {
					result = append(result, s)
				}
			}
			if len(result) > 0 {
				return result
			}
		}
		// Singular string
		if s, ok := val.(string); ok && s != "" {
			return []string{s}
		}
	}
	return nil
}

// applySchemaOverrides merges overrides into the base schema.
func applySchemaOverrides(base agents.ObjectSchema, overrides any) agents.ObjectSchema {
	overrideMap, ok := overrides.(map[string]any)
	if !ok {
		return base
	}

	// Override description
	if desc, ok := overrideMap["description"].(string); ok {
		base.Description = desc
	}

	// Merge properties
	if props, ok := overrideMap["properties"].(map[string]any); ok {
		if base.Properties == nil {
			base.Properties = make(map[string]agents.PropertyDef)
		}
		for propName, propRaw := range props {
			propMap, ok := propRaw.(map[string]any)
			if !ok {
				continue
			}
			propDef := base.Properties[propName]
			if t, ok := propMap["type"].(string); ok {
				propDef.Type = t
			}
			if d, ok := propMap["description"].(string); ok {
				propDef.Description = d
			}
			if _, ok := propMap["enum"]; ok {
				propDef.Enum = agents.PropertyDefFromMap(propMap).Enum
			}
			if items, ok := propMap["items"].(map[string]any); ok {
				itemDef := agents.PropertyDefFromMap(items)
				propDef.Items = &itemDef
			}
			base.Properties[propName] = propDef
		}
	}

	// Override required
	if req, ok := overrideMap["required"].([]any); ok {
		base.Required = nil
		for _, r := range req {
			if s, ok := r.(string); ok {
				base.Required = append(base.Required, s)
			}
		}
	}

	// Override extraction guidelines
	if guidelines, ok := overrideMap["extraction_guidelines"].(string); ok {
		base.ExtractionGuidelines = guidelines
	}

	return base
}
