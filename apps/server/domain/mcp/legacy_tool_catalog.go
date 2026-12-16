package mcp

// The static per-verb tool catalog: the literal table of core tool
// definitions legacyToolDefinitions starts from before it appends the
// dynamic builders and handler-provided tools. It lives in its own file so
// the catalog is data rather than a 1,400-line body inside service.go.
//
// The order of staticLegacyToolCatalog's groups is the catalog order: tools
// are resolved and advertised in this sequence, so append new tools to the
// group that owns their resource rather than inserting a group in the middle.
// The groups are package functions (not a package-level var) so every call
// returns a fresh slice: callers such as legacyToolDefinitionsForProject
// replace entries in place and must not mutate shared state.

import (
	"fmt"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// staticLegacyToolCatalog returns the static portion of the per-verb tool
// catalog in catalog order.
func staticLegacyToolCatalog(entityQueryFullMaxLimit int) []ToolDefinition {
	groups := [][]ToolDefinition{
		staticProjectToolDefinitions(),
		staticGraphSchemaReadToolDefinitions(entityQueryFullMaxLimit),
		staticSchemaWriteToolDefinitions(),
		staticEntityWriteToolDefinitions(),
		staticGraphBranchToolDefinitions(),
		staticSearchToolDefinitions(entityQueryFullMaxLimit),
		staticGraphRelationshipToolDefinitions(),
		staticSchemaMigrationToolDefinitions(),
	}

	total := 0
	for _, g := range groups {
		total += len(g)
	}
	tools := make([]ToolDefinition, 0, total)
	for _, g := range groups {
		tools = append(tools, g...)
	}
	return tools
}

// staticProjectToolDefinitions is the project-management portion of the
// static per-verb tool catalog (project-get/list/use/update/create).
func staticProjectToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "project-get",
			Description: "Returns the project info document — a markdown document describing this knowledge base's purpose, goals, audience, and context. Call this to understand what this project is about before working with its data.",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
				Required:   []string{},
			},
		},
		{
			Name:         "project-list",
			OutputSchema: envelopeOutputSchema(),
			Description:  "List the projects the signed-in user belongs to over this MCP session. Returns each project's id, name, organization and role, and marks the session's active project. Use this before project action=use when you do not know which project_id to target.",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
				Required:   []string{},
			},
		},
		{
			Name:         "project-use",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Switch this MCP session's active project. project_id must be a project the signed-in user belongs to; membership is checked on every switch and re-checked on every later call. All later tool calls in this session use the selected project.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"project_id": {
						Type:        "string",
						Description: "UUID of the project to make active for this MCP session. Discover it with project action=list.",
					},
				},
				Required: []string{"project_id"},
			},
		},
		{
			Name:          "project-update",
			OutputSchema:  objectOutputSchema(),
			RequiredScope: "projects:write",
			Description:   "Set the project info document — the markdown describing this knowledge base's purpose, goals, audience, and context, which agents read via project-get and can inject as a knowledge-base context block. Replaces the current text. Propose the new text to the user before calling this.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"content": {
						Type:        "string",
						Description: "Full markdown content to store as the project info. Replaces the existing text (use an empty string to clear it).",
					},
				},
				Required: []string{"content"},
			},
		},
		{
			Name:         "project-create",
			OutputSchema: objectOutputSchema(),
			Description:  "Create a new project under the authenticated user's organization. Returns the new project's id, name, and orgId. If org_id is omitted it is resolved from the caller's authentication context.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"name": {
						Type:        "string",
						Description: "Name of the new project",
					},
					"org_id": {
						Type:        "string",
						Description: "UUID of the organization to create the project under. Optional — defaults to the caller's organization from auth context.",
					},
				},
				Required: []string{"name"},
			},
		},
	}
}

// staticGraphSchemaReadToolDefinitions is the read half of the schema and
// graph tool catalog: schema inspection, entity-type listing, entity query /
// history / search / edges. entityQueryFullMaxLimit is folded into the entity
// query descriptions so the advertised cap matches the enforced one.
func staticGraphSchemaReadToolDefinitions(entityQueryFullMaxLimit int) []ToolDefinition {
	return []ToolDefinition{
		{
			Name:         "schema-version",
			OutputSchema: objectOutputSchema(),
			Description:  "Get the current schema version and metadata. Returns version hash, timestamp, total types, and relationships.",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
				Required:   []string{},
			},
		},
		{
			Name:         "entity-type-list",
			OutputSchema: objectOutputSchema(),
			Description:  "List all available entity types in the knowledge graph with instance counts. Pass branch to see counts for a specific branch (e.g. \"plan/main\"); omit for main branch. By default only returns types with no namespace set. Pass namespace to filter by a specific namespace, or namespace=\"all\" to see all types regardless of namespace. Relationship types (type, from_type, to_type, count) are only returned when include_relationships=true; omit it for faster, cheaper calls.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"branch": {
						Type:        "string",
						Description: "Branch name or UUID to count entities on (e.g. \"plan/main\"). Omit for main branch.",
					},
					"namespace": {
						Type:        "string",
						Description: "Namespace filter. Omit to see only types with no namespace. Pass a specific namespace (e.g. \"system\") to see only that namespace. Pass \"all\" to see all types regardless of namespace.",
					},
					"include_relationships": {
						Type:        "boolean",
						Description: "When true, also compute relationship type counts (type, from_type, to_type, count) for the project. Default false. This aggregation is expensive on large graphs and is only needed for questions about relationship types.",
					},
				},
				Required: []string{},
			},
		},
		{
			Name:         "entity-query",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Query entity instances by type with pagination and filtering. Returns actual entity data from the knowledge graph. Pass include_properties=true (or a fields list) to return the properties blob; by default properties are omitted to bound large pages. Pass ids[] to fetch specific entities by id: either the canonical ID or the current version (physical) ID resolves, so an id copied from an object page works (bypasses type/pagination). Only live heads resolve — a superseded version id is reported in missing_ids with a warning rather than returned. Use branch parameter to query a specific branch (e.g. \"plan/main\"); omit for main branch.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"type_name": {
						Type:        "string",
						Description: "Filter by entity type (e.g. 'APIEndpoint'). Omit to return all entity types.",
					},
					"ids": {
						Type:        "array",
						Description: "Optional list of entity IDs to fetch directly: each may be the canonical ID or the current version (physical) ID — either resolves, matching the object page's URLs. Only live heads resolve, so a superseded version id comes back in missing_ids with a warning instead of as an entity. When provided, type_name and pagination params are ignored. ids[] already selects entities explicitly, so combining it with key_prefix is rejected (not silently ignored).",
						Items:       &PropertySchema{Type: "string"},
					},
					"branch": {
						Type:        "string",
						Description: "Optional branch name (e.g. \"plan/main\") or branch UUID to query. Omit to query the main branch.",
					},
					"limit": {
						Type:        "number",
						Description: fmt.Sprintf("Maximum number of results (default: 10, max: 200). When properties are requested (field_strategy=\"full\", include_properties=true, or a fields list) the effective limit is capped to %d to bound the returned properties payload; paginate with offset for more rows.", entityQueryFullMaxLimit),
						Minimum:     intPtr(1),
						Maximum:     intPtr(200),
						Default:     10,
					},
					"offset": {
						Type:        "number",
						Description: "Pagination offset for results (default: 0)",
						Minimum:     intPtr(0),
						Default:     0,
					},
					"sort_by": {
						Type:        "string",
						Description: "Field to sort by (default: \"created_at\")",
						Enum:        []string{"created_at", "updated_at", "name"},
						Default:     "created_at",
					},
					"sort_order": {
						Type:        "string",
						Description: "Sort direction (default: \"desc\")",
						Enum:        []string{"asc", "desc"},
						Default:     "desc",
					},
					"include_relationships": {
						Type:        "boolean",
						Description: "When true, each entity result includes its outgoing relationships (type, target_id, target_type, target_key). Eliminates the need for a separate traverse_graph call in simple cases.",
						Default:     false,
					},
					"fields": {
						Type:        "array",
						Description: "Optional list of property field names to return from the properties blob (e.g. [\"method\",\"path\"]). Supplying fields implies include_properties=true, so the requested properties are returned without also passing field_strategy=\"full\". id, key, name, type, created_at, updated_at are always returned for free — do not include them here.",
						Items:       &PropertySchema{Type: "string"},
					},
					"field_strategy": {
						Type:        "string",
						Description: "Controls property depth. compact=no properties (default unless include_properties=true or fields is supplied), full=all properties (or the requested fields subset).",
						Enum:        []string{"compact", "full"},
					},
					"include_properties": {
						Type:        "boolean",
						Description: "When true, return each entity's properties blob (projected to fields when supplied). Selects the full projection, whose effective limit is capped to bound the payload; paginate with offset for more rows. Default false for type/pagination queries (compact: no properties); the ids[] path returns properties by default, and include_properties=false opts it back into compact.",
					},
					"filters": {
						Type:        "object",
						Description: "Optional property equality filters as key-value pairs (e.g. {\"status\": \"delivered\", \"priority\": \"high\"}). Only objects whose properties match ALL filters are returned. Filters are applied within the type only; a property that is not unique to one entity identity (e.g. chapter_id, which repeats in every law) will match across documents. If the type's schema declares a scope key (e.g. LegalParagraph.law_ref_id), a filter on any non-identity property is rejected unless the declared scope key is included here (or an explicit key_prefix is supplied). Combine with key_prefix to scope such filters to a single parent document.",
					},
					"key_prefix": {
						Type:        "string",
						Description: "Optional key-prefix scope restricting results to entities whose canonical key starts with this prefix (e.g. \"lov/1997-06-13-44#\" to scope a LegalParagraph chapter_id filter to one law). Use with filters/type_name when a property value is not unique to one identity. Entity keys are the type's identity and are unique per type. Not allowed together with ids (rejected).",
					},
				},
				Required: []string{"type_name"},
			},
		},
		{
			Name:         "entity-history",
			OutputSchema: objectOutputSchema(),
			Description:  "Get the version history of an entity by canonical ID or key. Returns {entity_id, versions: [{version, physical_id, updated_at}], count} for the main branch; verbose=true adds canonical_id. This is a history listing only — it returns no properties, and entity-query's ids[] resolves live heads only, so a superseded physical_id there comes back in missing_ids instead of returning that version's properties.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"entity_id": {
						Type:        "string",
						Description: "The canonical UUID or key of the entity to get history for",
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, also return the entity's canonical_id. Default false.",
					},
				},
				Required: []string{"entity_id"},
			},
		},
		{
			Name:         "entity-search",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Search entities by text query over the full-text index (key, type, title, name, description). Returns the current version of each matching object only: soft-deleted objects are excluded, one hit per object, with the canonical object id plus the current version number, properties and updated_at. Matching is lexeme-based, not substring: query terms match whole indexed words (a composite key such as \"lov/1997-06-13-44\" is also searchable by its components), Norwegian stop words are ignored, and a stop-word-only query returns no results. By default only searches types with no namespace. Pass namespace to search a specific namespace, or namespace=\"all\" to search all.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"query": {
						Type:        "string",
						Description: "Search query text",
					},
					"branch": {
						Type:        "string",
						Description: "Optional branch name (e.g. \"plan/main\") or branch UUID to query. Omit to search the main graph; branches are only readable when the agent definition declares a branchScope that covers them.",
					},
					"type_name": {
						Type:        "string",
						Description: "Optional entity type filter",
					},
					"namespace": {
						Type:        "string",
						Description: "Namespace filter. Omit for types with no namespace. Pass specific namespace (e.g. \"system\") or \"all\" to include all namespaces.",
					},
					"limit": {
						Type:        "number",
						Description: "Maximum number of results (default: 10, max: 50)",
						Minimum:     intPtr(1),
						Maximum:     intPtr(50),
						Default:     10,
					},
				},
				Required: []string{"query"},
			},
		},
		{
			Name:         "entity-edges-get",
			OutputSchema: objectOutputSchema(),
			Description:  "Get all relationships (edges) for an entity. Returns incoming and outgoing relationships with connected entity information. Use this to traverse the graph and discover how entities are connected.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"entity_id": {
						Type:        "string",
						Description: "The UUID or key of the entity to get edges for",
					},
				},
				Required: []string{"entity_id"},
			},
		},
		{
			Name:         "schema-list",
			OutputSchema: objectOutputSchema(),
			Description:  "List the schema packs in the current project's catalog (id, name, version, project, source) — the same rows the REST GET /api/schemas/projects/:id route returns — with optional search and pagination. Deprecated packs are hidden by default; set include_deprecated to audit retirement. This is the project catalog, not the install picker (schema-list-available) or the assignment list (schema-list-installed).",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"search": {
						Type:        "string",
						Description: "Optional search term to filter schemas by name or description",
					},
					"include_deprecated": {
						Type:        "boolean",
						Description: "Include schemas that have been deprecated (default: false)",
						Default:     false,
					},
					"limit": {
						Type:        "number",
						Description: "Maximum number of results (default: 20, max: 100)",
						Minimum:     intPtr(1),
						Maximum:     intPtr(100),
						Default:     20,
					},
					"offset": {
						Type: "number",
						Description: "Number of results to skip (default: 0). The response echoes limit " +
							"and offset alongside total, so page through by advancing offset.",
						Minimum: intPtr(0),
						Default: 0,
					},
				},
				Required: []string{},
			},
		},
		{
			Name:         "schema-get",
			OutputSchema: objectOutputSchema(),
			Description:  "Get detailed information about a specific memory schema including all type definitions, UI configs, and extraction prompts.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"schema_id": {
						Type:        "string",
						Description: "The UUID of the schema to retrieve",
					},
				},
				Required: []string{"schema_id"},
			},
		},
		{
			Name:         "schema-list-available",
			OutputSchema: objectOutputSchema(),
			Description:  "Get the packs this project can still install: its own packs that are not installed and not deprecated. This is the install picker, not the project catalog (schema-list) or the assigned list (schema-list-installed); an already-installed pack stays visible there even after it is deprecated.",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
				Required:   []string{},
			},
		},
		{
			Name:         "schema-list-installed",
			OutputSchema: objectOutputSchema(),
			Description:  "Get all schemas currently installed in the project with their configuration and active status. Includes installed packs whose catalog row has since been deprecated, so an existing project keeps sight of what it uses.",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
				Required:   []string{},
			},
		},
		{
			Name:         "schema-pack-claims",
			OutputSchema: objectOutputSchema(),
			Description:  "List which applied blueprints claim which of the project's schema packs — the pack → blueprint provenance map. Answers \"which blueprint owns this pack\" and is the counterpart of the schema-list catalog. Only packs claimed by an applied blueprint are returned; an unclaimed pack is absent rather than listed with an empty blueprint set.",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
				Required:   []string{},
			},
		},
	}
}

// staticSchemaWriteToolDefinitions is the write half of the schema catalog:
// pack assignment, install/uninstall, create/delete, history, compiled types.
func staticSchemaWriteToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "schema-assign",
			Description: "Install a memory schema to the project. This registers the schema's object types in the project's type registry, making them available for entity creation and extraction.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"schema_id": {
						Type:        "string",
						Description: "The UUID of the schema to install",
					},
					"force": {
						Type: "boolean",
						Description: "Proceed with a migration whose preview risk is rated dangerous. " +
							"Without it the assignment still succeeds and the schema's types are registered, " +
							"but the migration is skipped and the result reports status \"blocked\".",
					},
				},
				Required: []string{"schema_id"},
			},
		},
		{
			Name:        "schema-assignment-update",
			Description: "Update a schema assignment. Toggle active status.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"schema_id": {
						Type:        "string",
						Description: "The UUID of the schema whose assignment to update",
					},
					"active": {
						Type:        "boolean",
						Description: "Set the active status of the schema",
					},
				},
				Required: []string{"schema_id"},
			},
		},
		{
			Name:        "schema-uninstall",
			Description: "Remove a memory schema from the project. This will fail if any objects still exist using types from this schema.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"schema_id": {
						Type:        "string",
						Description: "The UUID of the schema to remove",
					},
				},
				Required: []string{"schema_id"},
			},
		},
		{
			Name:        "schema-create",
			Description: "Create a new memory schema owned by the current project. Packs are project-scoped, not global: the new pack is written to this project's schema catalog and its object types are registered in this project's type registry. Requires object type schemas at minimum. A type the project already holds only as a structural projection (an ancestor materialised so another type's declared parent resolves) is adopted: the projection row is replaced with this definition, keeps its stored parent, and is reported as written. Global built-in packs are readable but immutable.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"name": {
						Type:        "string",
						Description: "Name of the schema",
					},
					"version": {
						Type:        "string",
						Description: "Version string (e.g., \"1.0.0\")",
					},
					"description": {
						Type:        "string",
						Description: "Description of the schema",
					},
					"author": {
						Type:        "string",
						Description: "Author name or organization",
					},
					"object_type_schemas": {
						Type:        "object",
						Description: "Object type schemas as a JSON object mapping type names to JSON Schema definitions",
					},
					"relationship_type_schemas": {
						Type:        "object",
						Description: "Optional relationship type schemas",
					},
					"ui_configs": {
						Type:        "object",
						Description: "Optional UI configuration per type — map of type name to UI config. Each entry may set: \"icon\" (a Lucide icon name from the closed catalog; kebab-case like \"file-text\", \"user\", \"git-branch\" — PascalCase \"FileText\" and \"lucide--file-text\" also accepted), \"color\" (a hex color like \"#3B82F6\"), plus free-form keys like \"category\". Icons outside the catalog render as a generic box. Call schema-icon-list to see every valid icon name.",
					},
					"extraction_prompts": {
						Type:        "object",
						Description: "Optional extraction prompts per type",
					},
				},
				Required: []string{"name", "version", "object_type_schemas"},
			},
		},
		{
			Name:         "schema-delete",
			OutputSchema: objectOutputSchema(),
			Description:  "Delete a memory schema owned by the current project. Cannot delete built-in schemas or schemas that are currently installed in any project.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"schema_id": {
						Type:        "string",
						Description: "The UUID of the memory schema to delete",
					},
				},
				Required: []string{"schema_id"},
			},
		},
		{
			Name:         "schema-history",
			OutputSchema: objectOutputSchema(),
			Description:  "List the full installation history for schemas in this project, including schemas that have been uninstalled. Useful for auditing which schemas were used over time.",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
			},
		},
		{
			Name:         "schema-compiled-types",
			OutputSchema: objectOutputSchema(),
			Description:  "Return the compiled (merged) set of object and relationship types currently active in this project, across all installed schemas. The reserved root type is not listed as an installed object type; its implicit catalogue descriptor is returned under `root` (validated core properties: required `name`, optional description/url/same_as/identifier; extra free properties are allowed). Optionally includes shadow detection metadata.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"verbose": {
						Type:        "boolean",
						Description: "When true, includes schemaId, schemaName, schemaVersion, and shadowed flag for each type",
					},
				},
			},
		},
		{
			Name:         "schema-icon-list",
			OutputSchema: objectOutputSchema(),
			Description:  "List the valid Lucide icon names for schema object types (the value of ui_configs.<type>.icon). Icons are a CLOSED catalog — a name outside it silently renders as a generic box. Returns the canonical kebab-case names plus the accepted alternate spellings. Colors (ui_configs.<type>.color) accept any hex value, e.g. \"#3B82F6\".",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
			},
		},
	}
}

// staticEntityWriteToolDefinitions is the graph-write catalog: entity and
// relationship create/update/delete/bulk/restore plus session message access.
func staticEntityWriteToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:         "entity-create",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Create one or more entities (graph objects) in the project. Always pass an 'entities' array — use a single-element array for one entity. Each entity type should match a type defined in an installed schema, or explicitly be `Thing` — the reserved root general object (validated core properties required `name`, optional description/url/same_as/identifier; arbitrary extra top-level properties are allowed). A missing type is rejected and never defaults to Thing; legacy untyped objects stay distinct. Returns slim {id, type, key, name} per entity. Every entity spec MUST carry a display `name`; a spec without one is rejected. `key` is an internal dedup identity: batch specs may pass it to make an import re-run upsert in place, but the flat single-entity form (type at the top level) is a human create and rejects a caller-supplied key. Each entity spec may include an optional 'relationships' array to create relationships in the same call, avoiding a separate create_relationship call. Each inline relationship reports its own result in 'relationship_results' ({ok, relationship|reason, error, index}); the batch returns ok=false if any entity or inline relationship failed, even though entities that were created remain created. meta.relationships_total counts the inline specs actually attempted: specs belonging to an entity skipped as a near-duplicate are reported on that item as relationships_skipped and are not attempted.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"entities": {
						Type:        "array",
						Items:       &PropertySchema{Type: "object"},
						Description: "Array of entity specifications to create. Each item: {type (required), name (required), properties, key, status, labels, relationships?: [{type, exactly one of source_id or target_id, properties}]}. `name` is the entity's display name — the title the app and entity-query show, and the ONLY source of the title: properties.name and properties.title are ordinary properties and never name the object. A spec without `name` is rejected rather than created nameless. `key` is an internal dedup identity and may be passed on a batch item for idempotent upserts; the flat single-entity form rejects it. Use source_id when the pre-existing entity should be the relationship source (source_id→new_entity). Use target_id when the new entity should be the source (new_entity→target_id). A spec with both is reported as invalid_spec; a spec with neither is reported as missing_endpoint.",
					},
					"branch": {
						Type:        "string",
						Description: "Optional branch name or UUID. If set, entities are created in this branch instead of the main graph.",
					},
					"check_similar": {
						Type:        "boolean",
						Description: "When true, before creating each entity run a vector similarity check scoped to the same entity type. If a near-duplicate (score >= similarity_threshold) already exists, that entity is NOT created and is returned in the 'similar' array instead.",
					},
					"similarity_threshold": {
						Type:        "number",
						Description: "Cosine similarity cutoff (0.0-1.0) for near-duplicate detection. Defaults to the project setting (category 'entity_create', key 'similarity_threshold'), then 0.85. Only used when check_similar is true.",
					},
				},
				Required: []string{"entities"},
			},
		},
		{
			Name:         "relationship-create",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Create one or more relationships between entities. Always pass a 'relationships' array — use a single-element array for one relationship. Each relationship type should match a type defined in an installed schema. Returns slim {id, type, source_id, target_id} per relationship. TIP: for creating an entity and linking it in one call, use the 'relationships' field on the entity spec in create_entity instead. IMPORTANT: source_id and target_id must be different entities — self-referential relationships (same entity as source and target) are not allowed.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"relationships": {
						Type:        "array",
						Items:       &PropertySchema{Type: "object"},
						Description: "Array of relationship specifications to create. Each item: {type (required), source_id (required), target_id (required), properties, weight}. source_id and target_id accept an entity key string (e.g. 'caroline-person') or UUID — entity keys are preferred and more reliable. source_id and target_id must refer to different entities.",
					},
					"branch": {
						Type:        "string",
						Description: "Optional branch name or UUID. If set, relationships are created in this branch instead of the main graph.",
					},
				},
				Required: []string{"relationships"},
			},
		},
		{
			Name:         "entity-update",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Update one or more existing entities by creating new versions. Properties are merged with existing values (null removes a property). `name` sets the entity's display name — the title the app and entity-query show, distinct from properties.name; pass both when the property mirrors the title. Two forms: single (entity_id) or batch ('updates' array, up to 100 items, each {entity_id, name, properties, labels, status, branch_id?}) with per-item results — one bad item never fails the batch; retry exactly the failed indexes. Returns a slim object (id/type/key/name/labels) per entity; pass verbose=true for full metadata and field_strategy/full for properties.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"entity_id": {
						Type:        "string",
						Description: "Single form: UUID or key of the entity to update. Omit when using 'updates'.",
					},
					"updates": {
						Type: "array",
						Items: &PropertySchema{
							Type: "object",
							Properties: map[string]PropertySchema{
								"entity_id": {
									Type:        "string",
									Description: "UUID or key of the entity to update (required per item).",
								},
								"name": {
									Type:        "string",
									Description: "Optional new display name for this item (max 512 chars). Empty clears it.",
								},
								"properties": {
									Type:        "object",
									Description: "Properties to merge into the entity (null removes a property).",
								},
								"labels": {
									Type:        "array",
									Items:       &PropertySchema{Type: "string"},
									Description: "Labels to add for this item.",
								},
								"replace_labels": {
									Type:        "boolean",
									Description: "If true, replace all labels instead of merging (default: false).",
								},
								"status": {
									Type:        "string",
									Description: "Optional new status for this item.",
								},
								"branch_id": {
									Type:        "string",
									Description: "Optional branch UUID for this item.",
								},
							},
							Required: []string{"entity_id"},
						},
						Description: "Batch form (max 100 items): each item {entity_id (required), name, properties, labels, replace_labels, status, branch_id?}. Returns one result per item with index/entity_id/ok/error so a retry can target only the failed indexes. No item is atomic with any other; a failure does not roll back the successes.",
					},
					"name": {
						Type:        "string",
						Description: "Optional new display name (max 512 chars); an empty string clears it. Single form only — use updates[].name in the batch form.",
					},
					"properties": {
						Type:        "object",
						Description: "Properties to update (merged with existing, null removes)",
					},
					"status": {
						Type:        "string",
						Description: "Optional new status",
					},
					"labels": {
						Type:        "array",
						Items:       &PropertySchema{Type: "string"},
						Description: "Optional labels to add",
					},
					"replace_labels": {
						Type:        "boolean",
						Description: "If true, replace all labels instead of merging (default: false)",
					},
					"branch": {
						Type:        "string",
						Description: "Optional branch name or UUID. If set, the update is applied in this branch.",
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, include non-typical metadata: score breakdown, timestamps, versioning, branch, external-sync fields. Default false.",
					},
				},
				AnyOf: []SchemaBranch{
					{Required: []string{"entity_id"}},
					{Required: []string{"updates"}},
				},
			},
		},
		{
			Name:         "entity-delete",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Soft-delete one or more entities. Two forms: single (entity_id) or batch ('entity_ids' array of UUIDs or keys, up to 100, sharing one reason) with per-item results — one bad item never fails the batch; retry exactly the failed indexes. Soft delete only: the entities can be restored later. For a filter-based bulk delete use entity-bulk-update (its default action is soft_delete; hard_delete must be named explicitly).",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"entity_id": {
						Type:        "string",
						Description: "Single form: UUID or key of the entity to delete. Omit when using 'entity_ids'.",
					},
					"entity_ids": {
						Type:        "array",
						Items:       &PropertySchema{Type: "string"},
						Description: "Batch form (max 100 items): entity UUIDs or keys to soft-delete. One shared 'reason' applies to all. Returns one result per item with index/entity_id/ok/error so a retry can target only the failed indexes.",
					},
					"reason": {
						Type:        "string",
						Description: "Optional human-readable reason for deletion. Stored on the tombstone version. In batch form it applies to every item.",
					},
					"branch": {
						Type:        "string",
						Description: "Optional branch name or UUID. If set, the delete is applied in this branch instead of the main graph.",
					},
				},
				AnyOf: []SchemaBranch{
					{Required: []string{"entity_id"}},
					{Required: []string{"entity_ids"}},
				},
			},
		},
		{
			Name:         "entity-bulk-update",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Bulk-update every entity matching a filter in one call, returning {matched, affected} (up to the 'limit' cap, server maximum 100000 rows per call). DEFAULT action is soft_delete (recoverable); hard_delete PERMANENTLY removes rows and requires an explicit 'action' plus a non-empty filter.types and confirm=true — this tool never infers it. dry_run=true reports how many rows match (matched) and changes nothing; affected is 0 on a dry run. When matched > affected, re-run to continue. NOT atomic: the action is applied as one project-scoped statement, not per item. Use entity-update/entity-delete for per-id batches (max 100 items) where you need per-item results and retry.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"filter": {
						Type:        "object",
						Description: "Selects the entities to change. Must constrain at least one of: types ([]string), property_filters (array of {path, op, value} where op is one of eq, neq, gt, gte, lt, lte, contains, exists, in), labels ([]string), created_after (RFC3339), namespace (string). Unknown keys, an empty path, an unknown op, or op=in without an array value are rejected. An empty filter is rejected because it would match every entity in the project. A namespaced caller is always scoped to its own namespace: a conflicting explicit namespace is refused. An agent run's branch scope bounds the rows it can change.",
					},
					"action": {
						Type:        "string",
						Enum:        []string{"soft_delete", "update_status", "merge_properties", "replace_properties", "add_labels", "remove_labels", "set_labels", "hard_delete"},
						Description: "What to do with matched entities. Defaults to soft_delete. soft_delete sets deleted_at (restorable); hard_delete permanently deletes and requires filter.types and confirm=true; update_status requires 'value'; merge_properties/replace_properties require 'properties'; add_labels/remove_labels/set_labels require 'labels'.",
					},
					"value": {
						Type:        "string",
						Description: "New status value, for action=update_status.",
					},
					"properties": {
						Type:        "object",
						Description: "Properties payload for action=merge_properties (deep merge) or action=replace_properties (replace).",
					},
					"labels": {
						Type:        "array",
						Items:       &PropertySchema{Type: "string"},
						Description: "Labels payload for action=add_labels, remove_labels or set_labels.",
					},
					"limit": {
						Type:        "integer",
						Description: "Maximum rows to affect in this call (default 1000, server maximum 100000). A capped run leaves the remainder matched but unaffected; re-run to continue.",
					},
					"dry_run": {
						Type:        "boolean",
						Description: "When true, report how many rows match (matched) but change nothing; affected is 0.",
					},
					"confirm": {
						Type:        "boolean",
						Description: "Explicit confirmation guard for action=hard_delete. hard_delete is refused unless confirm=true.",
					},
				},
				Required: []string{"filter"},
			},
		},
		{
			Name:         "entity-restore",
			OutputSchema: objectOutputSchema(),
			Description:  "Restore a soft-deleted entity. Returns a slim object (id/type/key/name/labels); pass verbose=true for full metadata and field_strategy/full for properties.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"entity_id": {
						Type:        "string",
						Description: "UUID or key of the entity to restore",
					},
					"branch": {
						Type:        "string",
						Description: "Optional branch name or UUID. If set, the entity is restored in this branch instead of the main graph.",
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, include non-typical metadata: score breakdown, timestamps, versioning, branch, external-sync fields. Default false.",
					},
				},
				Required: []string{"entity_id"},
			},
		},
		{
			Name:         "entity-specialise",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Move a Thing general object to an installed concrete object type. Unlike entity-reclassify, no `_unclassified` marker is required: pass the target `type` explicitly. All top-level content carries over (including arbitrary free properties), any legacy `_unclassified` proposed properties are merged, internal `_unclassified`/`_schema_violations` metadata is dropped, and the result is validated strictly against the target type's effective schema. Only objects currently of type `Thing` can be specialised. Returns slim {id, type, key, name, properties}.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"entity_id": {
						Type:        "string",
						Description: "UUID or key of the Thing object to specialise",
					},
					"type": {
						Type:        "string",
						Description: "Target concrete object type; must be installed in this project's effective schema",
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, include non-typical metadata: timestamps, versioning, branch, external-sync fields. Default false.",
					},
					"field_strategy": {
						Type:        "string",
						Enum:        []string{"compact", "full"},
						Description: "Property response strategy: compact (default, truncates long values) or full.",
					},
				},
				Required: []string{"entity_id", "type"},
			},
		},
		{
			Name:         "entity-reclassify",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Move a Thing object to the type recorded in its legacy `_unclassified` marker (written by the unknown-type extraction fallback). The marker's proposed properties are merged, internal metadata is dropped, and the result validates against the target type's schema. Prefer entity-specialise with an explicit target type when you know it; reclassify is the marker-driven shortcut. Returns slim {id, type, key, name, properties}.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"entity_id": {
						Type:        "string",
						Description: "UUID or key of the Thing object carrying the _unclassified marker",
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, include non-typical metadata: timestamps, versioning, branch, external-sync fields. Default false.",
					},
					"field_strategy": {
						Type:        "string",
						Enum:        []string{"compact", "full"},
						Description: "Property response strategy: compact (default, truncates long values) or full.",
					},
				},
				Required: []string{"entity_id"},
			},
		},
		{
			Name:         "entity-merge",
			OutputSchema: envelopeOutputSchema(),
			Description: "Consolidate duplicate objects that survived extraction. action=discover materialises duplicate pairs into the queue (deterministic, no model: exact same-name objects across types, plus same-type duplicates; pass similar=true to also emit band-3 near-duplicates, which costs a vector index probe per anchor); " +
				"action=queue lists proposed pairs oldest first (band=similar_same_type orders by descending similarity instead), each with both objects' type/name/description/version/relationship degree, plus a next_cursor; " +
				"action=preview returns the exact plan a merge would apply (survivor type, properties filled, property conflicts, labels added, relationships repointed/collapsed/dropped) and writes nothing; " +
				"action=merge absorbs one object into the other in a single transaction — the loser is tombstoned with merged_to_canonical_id set, its relationships are repointed to the survivor (duplicates collapsed, self-loops dropped), provenance is unioned, and the pair is recorded merged; requires confirm=true; pass max_relationships_dropped to require a lossless merge (0 = refuse the merge and write nothing when any edge would be dropped); " +
				"action=distinct records that a pair is NOT a duplicate so it stops being re-asked, and reopens only if one of the two objects gains a new version; " +
				"action=defer parks a pair that needs evidence you do not have yet, reopening on the same rule; " +
				"Pass pair_id with keep=\"a\"|\"b\" (default a), or target + source (canonical id, entity id or key) for a pair discovery did not propose.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"action": {
						Type:        "string",
						Enum:        []string{"discover", "queue", "preview", "merge", "distinct", "defer"},
						Description: "discover | queue | preview | merge | distinct | defer",
					},
					"pair_id": {
						Type:        "string",
						Description: "Queue pair UUID from action=queue. With preview/merge, `keep` picks the survivor; with distinct/defer it is the pair to close.",
					},
					"keep": {
						Type:        "string",
						Enum:        []string{"a", "b"},
						Description: "Which side of the pair survives a preview/merge. Default a. The other side is absorbed.",
					},
					"target": {
						Type:        "string",
						Description: "Survivor object: canonical id, entity id or key. Used instead of pair_id (with source).",
					},
					"source": {
						Type:        "string",
						Description: "Object to absorb: canonical id, entity id or key. Used instead of pair_id (with target).",
					},
					"keep_type": {
						Type:        "string",
						Description: "Optional type override for the survivor when the two objects were typed differently. Must be one of the two objects' types; an object is never retyped to a third type.",
					},
					"strategy": {
						Type:        "string",
						Enum:        []string{"enrich", "overwrite", "keep_richer"},
						Description: "Property policy for conflicts: enrich (default) keeps the survivor and fills its empties; overwrite lets the absorbed object win; keep_richer keeps the value with more content. Provenance is unioned under every strategy.",
					},
					"reason": {
						Type:        "string",
						Description: "Why these are the same object. Stored on the version's change summary and on the pair row so the decision stays attributable.",
					},
					"decided_by": {
						Type:        "string",
						Description: "Optional label for the deciding agent or person, recorded on the pair.",
					},
					"max_relationships_dropped": {
						Type:        "integer",
						Description: "Optional budget for action=merge: the most relationships the merge may drop. A drop is an edge internal to the absorbed object (a self-loop once its endpoint moves) or a repointed edge duplicating one that was already deleted. Omitted means no budget; pass 0 to require a lossless merge — it is refused with merge_would_drop_relationships and nothing is written. Must be >= 0. Enforced by merge; preview accepts the same argument for replay but only reports the count, it does not refuse.",
						Minimum:     intPtr(0),
					},
					"confirm": {
						Type:        "boolean",
						Description: "Required true for action=merge. The absorbed object is soft-deleted and its relationships are repointed; nothing about that is a property update.",
					},
					"band": {
						Type:        "string",
						Enum:        []string{"exact_same_type", "exact_cross_type", "similar_same_type"},
						Description: "Filter action=queue by discovery band. band=similar_same_type orders the page by descending similarity so the strongest near-duplicate evidence comes first.",
					},
					"similar": {
						Type:        "boolean",
						Description: "For action=discover: also emit band 3 (similar_same_type) near-duplicate pairs for same-type objects with embedding_v2 vectors. Costs one vector index probe per anchor, so it is opt-in; exact bands always spend the max_pairs budget first.",
					},
					"limit": {
						Type:        "integer",
						Description: "Queue page size (default 25, max 100).",
					},
					"cursor": {
						Type:        "string",
						Description: "next_cursor from the previous queue page.",
					},
					"max_pairs": {
						Type:        "integer",
						Description: "action=discover cap on pairs this run may write (default 5000).",
					},
				},
				Required: []string{"action"},
			},
		},
		{
			Name:         "session-get-messages",
			OutputSchema: objectOutputSchema(),
			Description:  "Get messages from a graph session. Returns paginated messages with role, content, speaker, and sequence_number. Use this to read conversation history stored as graph Session/Message objects.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"session_id": {
						Type:        "string",
						Description: "UUID of the graph session to fetch messages from",
					},
					"limit": {
						Type:        "integer",
						Description: "Maximum number of messages to return (default 50)",
					},
					"cursor": {
						Type:        "string",
						Description: "Pagination cursor from a previous response",
					},
				},
				Required: []string{"session_id"},
			},
		},
	}
}

// staticGraphBranchToolDefinitions is the graph-branch catalog: list, get,
// create, update, merge, merge readiness, fork and delete.
func staticGraphBranchToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:         "graph-branch-list",
			OutputSchema: objectOutputSchema(),
			Description:  "List all branches in the project.",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
			},
		},
		{
			Name:         "graph-branch-get",
			OutputSchema: objectOutputSchema(),
			Description:  "Get a single branch by name or UUID.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"branch": {
						Type:        "string",
						Description: "Branch name (e.g. \"plan/my-feature\") or UUID",
					},
				},
				Required: []string{"branch"},
			},
		},
		{
			Name:         "graph-branch-create",
			OutputSchema: objectOutputSchema(),
			Description:  "Create a new branch in the project.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"name": {
						Type:        "string",
						Description: "Branch name (e.g. \"plan/my-feature\")",
					},
					"description": {
						Type:        "string",
						Description: "Optional human-readable description",
					},
					"parent_branch_id": {
						Type:        "string",
						Description: "Optional parent branch UUID. If omitted, branch has no parent.",
					},
				},
				Required: []string{"name"},
			},
		},
		{
			Name:         "graph-branch-update",
			OutputSchema: objectOutputSchema(),
			Description:  "Rename a branch and/or change its description. At least one of name or description is required.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"branch": {
						Type:        "string",
						Description: "Branch name or UUID to update",
					},
					"name": {
						Type:        "string",
						Description: "New branch name. Must be unique within the project.",
					},
					"description": {
						Type:        "string",
						Description: "New human-readable description",
					},
				},
				Required: []string{"branch"},
			},
		},
		{
			Name:         "graph-branch-merge",
			OutputSchema: objectOutputSchema(),
			Description:  "Merge a source branch into the main graph (or a target branch). By default performs a dry-run; set execute=true to apply.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"source_branch": {
						Type:        "string",
						Description: "Source branch name or UUID to merge from",
					},
					"target_branch": {
						Type:        "string",
						Description: "Optional target branch name or UUID. If omitted, merges into main graph.",
					},
					"execute": {
						Type:        "boolean",
						Description: "If true, apply the merge. Default false (dry-run).",
					},
					"conflict_strategy": {
						Type:        "string",
						Description: "How to handle conflicting objects (same key, different value). Options: \"enrich\" (default — target wins same keys, source adds new keys), \"overwrite\" (source wins all conflicting keys), \"preserve_target\" (skip conflict objects, keep target), \"block\" (abort if any conflicts exist, legacy behavior), \"newest\" (the newer side wins; a tie is left for review). Ignored when policy is set.",
						// Derived from graph's table, like the policy enum above.
						Enum: graph.MergeConflictStrategyNames(),
					},
					"policy": {
						Type:        "string",
						Description: "Named merge preset: \"manual\" (pure diff, no automatic conflict or similarity resolution — use with execute=false to compare a branch against its target), \"enrich\" (default), \"enrich_no_sim\", \"theirs\", \"mine\", \"mine_no_sim\", \"suggest\", \"partial\", \"newest\", \"partial_newest\". Takes precedence over conflict_strategy. An unrecognised value is rejected rather than silently defaulted.",
						// Derived from graph's preset table: the enum a client sees is
						// the set the service actually accepts (#2231).
						Enum: graph.MergePolicyNames(),
					},
				},
				Required: []string{"source_branch"},
			},
		},
		{
			Name:         "graph-branch-merge-readiness",
			OutputSchema: objectOutputSchema(),
			Description:  "Check whether a branch is ready to merge: counts its objects and how many still await embeddings. Merging while embeddings are pending can miss near-duplicate detection.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"branch": {
						Type:        "string",
						Description: "Branch name or UUID to check",
					},
				},
				Required: []string{"branch"},
			},
		},
		{
			Name:         "graph-branch-fork",
			OutputSchema: objectOutputSchema(),
			Description:  "Fork a branch: create a new branch and bulk-copy the source branch's current objects and relationships into it. Use to snapshot the main graph or a branch before making changes.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"name": {
						Type:        "string",
						Description: "Name for the new branch (e.g. \"plan/my-feature\")",
					},
					"source_branch": {
						Type:        "string",
						Description: "Optional source branch name or UUID to fork from. Omit (or pass \"main\") to fork the main graph.",
					},
					"description": {
						Type:        "string",
						Description: "Optional human-readable description for the new branch",
					},
					"filter_types": {
						Type:        "array",
						Items:       &PropertySchema{Type: "string"},
						Description: "Optional list of entity type names to copy. If omitted, every object is copied.",
					},
				},
				Required: []string{"name"},
			},
		},
		{
			Name:         "graph-branch-delete",
			OutputSchema: objectOutputSchema(),
			Description:  "Delete a branch by name or UUID.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"branch": {
						Type:        "string",
						Description: "Branch name or UUID to delete",
					},
				},
				Required: []string{"branch"},
			},
		},
	}
}

// staticSearchToolDefinitions is the search catalog: hybrid, semantic and
// similar search. entityQueryFullMaxLimit is folded into the hybrid search
// description so the advertised cap matches the enforced one.
func staticSearchToolDefinitions(entityQueryFullMaxLimit int) []ToolDefinition {
	return []ToolDefinition{
		{
			Name:         "search-hybrid",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Advanced search combining full-text, semantic similarity, and graph context. Most powerful search option for AI agents. Supports optional recency and access-frequency ranking boosts. By default only searches types with no namespace; pass namespace to target a specific namespace or \"all\" for everything. Returns graph objects only by default; pass include_chunks=true to also return document text chunks. Returns a slim object (id/type/key/name/labels); pass verbose=true for full metadata and field_strategy/full for properties.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"query": {
						Type:        "string",
						Description: "Search query text",
					},
					"types": {
						Type:        "array",
						Items:       &PropertySchema{Type: "string"},
						Description: "Optional entity type filters (e.g., [\"Decision\", \"Project\"])",
					},
					"labels": {
						Type:        "array",
						Items:       &PropertySchema{Type: "string"},
						Description: "Optional label filters",
					},
					"namespace": {
						Type:        "string",
						Description: "Namespace filter. Omit for types with no namespace. Pass specific namespace (e.g. \"system\") or \"all\" to include all namespaces.",
					},
					"limit": {
						Type:        "number",
						Description: fmt.Sprintf("Maximum number of results (default: 20, max: 100). When field_strategy=\"full\" the effective limit is capped to %d to bound the returned properties payload.", entityQueryFullMaxLimit),
						Minimum:     intPtr(1),
						Maximum:     intPtr(100),
						Default:     20,
					},
					"recency_boost": {
						Type:        "number",
						Description: "Boost score by recency of creation. 0 = disabled (default). Typical range: 0.5–2.0. Higher values favour newer objects.",
					},
					"recency_half_life": {
						Type:        "number",
						Description: "Half-life in hours for the recency decay sigmoid (default: 168 = 7 days). Only used when recency_boost > 0.",
					},
					"access_boost": {
						Type:        "number",
						Description: "Boost score by how recently the object was accessed. 0 = disabled (default). Typical range: 0.5–2.0.",
					},
					"min_score": {
						Type:        "number",
						Description: "Optional minimum score for returned results (0.0–1.0). Items whose reported score falls below this threshold are dropped. Default: 0 (no cutoff) — weak matches are still returned, ranked by score, so callers can judge relevance themselves. Note: reported scores are fused and weight-scaled (graph-object scores are multiplied by the graph fusion weight, default 0.25), so pick a value relative to the scores you observe in results.",
					},
					"include_chunks": {
						Type:        "boolean",
						Description: "When true, also return document text chunks (snippet matches carrying source and document_id) alongside graph objects. Default false — return graph objects only. Document chunks are not returned to callers restricted by an agent object-type scope.",
						Default:     false,
					},
					"fields": {
						Type:        "array",
						Description: "Optional list of property field names to return from the properties blob (e.g. [\"method\",\"path\"]). id, type, key, name are always returned. Omit to return all properties (only when field_strategy=\"full\").",
						Items:       &PropertySchema{Type: "string"},
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, include non-typical metadata: score breakdown, timestamps, versioning, branch, external-sync fields. Default false.",
					},
					"field_strategy": {
						Type:        "string",
						Description: "Controls property depth. minimal=no properties/name, compact=name only (default), full=all properties.",
						Enum:        []string{"minimal", "compact", "full"},
					},
				},
				Required: []string{"query"},
			},
		},
		{
			Name:         "search-semantic",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Search entities by semantic meaning using vector embeddings. Finds conceptually similar entities even with different wording. By default only searches types with no namespace; pass namespace to target a specific namespace or \"all\" for everything. Returns graph objects only by default; pass include_chunks=true to also return document text chunks. Returns a slim object (id/type/key/name/labels); pass verbose=true for full metadata and field_strategy/full for properties.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"query": {
						Type:        "string",
						Description: "Natural language query describing what you're looking for",
					},
					"types": {
						Type:        "array",
						Items:       &PropertySchema{Type: "string"},
						Description: "Optional entity type filters",
					},
					"namespace": {
						Type:        "string",
						Description: "Namespace filter. Omit for types with no namespace. Pass specific namespace (e.g. \"system\") or \"all\" to include all namespaces.",
					},
					"limit": {
						Type:        "number",
						Description: "Maximum number of results (default: 20, max: 50)",
						Minimum:     intPtr(1),
						Maximum:     intPtr(50),
						Default:     20,
					},
					"min_score": {
						Type:        "number",
						Description: "Optional minimum score for returned results (0.0–1.0). Items whose reported score falls below this threshold are dropped. Default: 0 (no cutoff). Note: reported scores are fused and weight-scaled (graph-object scores are multiplied by the graph fusion weight, default 0.25), so pick a value relative to the scores you observe in results.",
					},
					"include_chunks": {
						Type:        "boolean",
						Description: "When true, also return document text chunks (snippet matches carrying source and document_id) alongside graph objects. Default false — return graph objects only. Document chunks are not returned to callers restricted by an agent object-type scope.",
						Default:     false,
					},
					"fields": {
						Type:        "array",
						Description: "Optional list of property field names to return from the properties blob (e.g. [\"method\",\"path\"]). id, type, key, name are always returned. Omit to return all properties (only when field_strategy=\"full\").",
						Items:       &PropertySchema{Type: "string"},
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, include non-typical metadata: score breakdown, timestamps, versioning, branch, external-sync fields. Default false.",
					},
					"field_strategy": {
						Type:        "string",
						Description: "Controls property depth. minimal=no properties/name, compact=name only (default), full=all properties.",
						Enum:        []string{"minimal", "compact", "full"},
					},
				},
				Required: []string{"query"},
			},
		},
		{
			Name:         "search-similar",
			OutputSchema: objectOutputSchema(),
			Description:  "Find entities similar to a given entity based on semantic similarity. Returns a slim object (id/type/key/name/labels); pass verbose=true for full metadata and field_strategy/full for properties.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"entity_id": {
						Type:        "string",
						Description: "UUID of the entity to find similar entities for",
					},
					"types": {
						Type:        "array",
						Items:       &PropertySchema{Type: "string"},
						Description: "Optional entity type filters for results",
					},
					"limit": {
						Type:        "number",
						Description: "Maximum number of results (default: 10, max: 50)",
						Minimum:     intPtr(1),
						Maximum:     intPtr(50),
						Default:     10,
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, include non-typical metadata: score breakdown, timestamps, versioning, branch, external-sync fields. Default false.",
					},
					"field_strategy": {
						Type:        "string",
						Description: "Controls property depth. minimal=no properties/name, compact=name only (default), full=all properties.",
						Enum:        []string{"minimal", "compact", "full"},
					},
				},
				Required: []string{"entity_id"},
			},
		},
	}
}

// staticGraphRelationshipToolDefinitions is the traversal and relationship
// catalog: graph traversal, relationship list/update/delete and tags.
func staticGraphRelationshipToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:         "graph-traverse",
			OutputSchema: objectOutputSchema(),
			Description:  "Multi-hop graph traversal starting from an entity. Discover non-obvious connections and relationships. Returns a slim object (id/type/key/name/labels); pass verbose=true for full metadata and field_strategy/full for properties.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"start_entity_id": {
						Type:        "string",
						Description: "UUID or key of the starting entity (e.g. 'sc-taskify-create-task' or a full UUID)",
					},
					"max_depth": {
						Type:        "number",
						Description: "Maximum traversal depth (default: 2, max: 5)",
						Minimum:     intPtr(1),
						Maximum:     intPtr(5),
						Default:     2,
					},
					"relationship_types": {
						Type:        "array",
						Items:       &PropertySchema{Type: "string"},
						Description: "Optional filter by specific relationship types",
					},
					"direction": {
						Type:        "string",
						Description: "Traversal direction: outgoing, incoming, or both (default: both)",
						Enum:        []string{"outgoing", "incoming", "both"},
						Default:     "both",
					},
					"query_context": {
						Type:        "string",
						Description: "Optional search query to prioritize edges by relevance during traversal. When provided, edges at each BFS level are sorted by semantic similarity to this query.",
					},
					"field_strategy": {
						Type:        "string",
						Description: "Controls property depth. minimal=no properties/name, compact=name only (default), full=all properties.",
						Enum:        []string{"minimal", "compact", "full"},
					},
					"fields": {
						Type:        "array",
						Description: "Optional list of property field names to return from the properties blob (e.g. [\"method\",\"path\"]). id, type, key, name are always returned. Omit to return all properties (only when field_strategy=\"full\").",
						Items:       &PropertySchema{Type: "string"},
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, include non-typical metadata: score breakdown, timestamps, versioning, branch, external-sync fields. Default false.",
					},
				},
				Required: []string{"start_entity_id"},
			},
		},
		{
			Name:         "relationship-list",
			OutputSchema: objectOutputSchema(),
			Description:  "Query relationships with optional filters. Returns a paginated list of relationships in the knowledge graph: the response carries has_more and next_cursor, and passing next_cursor back as cursor fetches the following page. Returns a slim object (id/type/key/name/labels); pass verbose=true for full metadata and field_strategy/full for properties.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"cursor": {
						Type:        "string",
						Description: "Opaque pagination cursor from a previous response's next_cursor. Omit for the first page.",
					},
					"type": {
						Type:        "string",
						Description: "Optional filter by relationship type",
					},
					"source_id": {
						Type:        "string",
						Description: "Optional filter by source entity UUID",
					},
					"target_id": {
						Type:        "string",
						Description: "Optional filter by target entity UUID",
					},
					"limit": {
						Type:        "number",
						Description: "Maximum number of results (default: 50, max: 100)",
						Minimum:     intPtr(1),
						Maximum:     intPtr(100),
						Default:     50,
					},
					"fields": {
						Type:        "array",
						Description: "Optional list of property field names to return from the properties blob (e.g. [\"method\",\"path\"]). id, type, key, name are always returned. Omit to return all properties (only when field_strategy=\"full\").",
						Items:       &PropertySchema{Type: "string"},
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, include non-typical metadata: score breakdown, timestamps, versioning, branch, external-sync fields. Default false.",
					},
				},
				Required: []string{},
			},
		},
		{
			Name:         "relationship-update",
			OutputSchema: objectOutputSchema(),
			Description:  "Update an existing relationship's properties or weight. Returns a slim object (id/type/key/name/labels); pass verbose=true for full metadata and field_strategy/full for properties.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"relationship_id": {
						Type:        "string",
						Description: "UUID of the relationship to update",
					},
					"properties": {
						Type:        "object",
						Description: "Properties to update (merged with existing)",
					},
					"weight": {
						Type:        "number",
						Description: "Optional new weight for the relationship",
					},
					"branch": {
						Type:        "string",
						Description: "Optional branch name or UUID. If set, the update is applied to the relationship's version chain on this branch.",
					},
					"verbose": {
						Type:        "boolean",
						Description: "When true, include non-typical metadata: score breakdown, timestamps, versioning, branch, external-sync fields. Default false.",
					},
				},
				Required: []string{"relationship_id"},
			},
		},
		{
			Name:         "relationship-delete",
			OutputSchema: envelopeOutputSchema(),
			Description:  "Soft-delete one or more relationships between entities. Two forms: single (relationship_id) or batch ('relationship_ids' array of up to 100 UUIDs, sharing one reason) with per-item results — one bad item never fails the batch; retry exactly the failed indexes.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"relationship_id": {
						Type:        "string",
						Description: "Single form: UUID of the relationship to delete. Omit when using 'relationship_ids'.",
					},
					"relationship_ids": {
						Type:        "array",
						Items:       &PropertySchema{Type: "string"},
						Description: "Batch form (max 100 items): relationship UUIDs to soft-delete. One shared 'reason' applies to all. Returns one result per item with index/relationship_id/ok/error so a retry can target only the failed indexes.",
					},
					"reason": {
						Type:        "string",
						Description: "Optional human-readable reason for deletion. Stored on the tombstone version. In batch form it applies to every item.",
					},
					"branch": {
						Type:        "string",
						Description: "Optional branch name or UUID. If set, the delete is applied in this branch instead of the main graph.",
					},
				},
				AnyOf: []SchemaBranch{
					{Required: []string{"relationship_id"}},
					{Required: []string{"relationship_ids"}},
				},
			},
		},
		{
			Name:         "tag-list",
			OutputSchema: objectOutputSchema(),
			Description:  "Get all unique tags/labels used in the project with counts.",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
				Required:   []string{},
			},
		},
	}
}

// staticSchemaMigrationToolDefinitions is the schema-migration catalog:
// migration preview, archive inspection, migrate execute/rollback/commit and
// job status.
func staticSchemaMigrationToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "schema-migration-preview",
			Description: "SAFE READ-ONLY: Preview what would happen if objects are migrated from one schema version to another. Shows risk assessment (safe/cautious/risky/dangerous), fields that would be dropped, type coercions, and validation errors. NO CHANGES ARE MADE. Use this before actual migration to understand impact. If dangerous, recommend user to use CLI: ./bin/migrate-schema -project <uuid> -from <old> -to <new>",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"from_version": {
						Type:        "string",
						Description: "Current schema version (e.g., '1.0.0')",
					},
					"to_version": {
						Type:        "string",
						Description: "Target schema version (e.g., '2.0.0')",
					},
					"sample_size": {
						Type:        "number",
						Description: "Number of objects to analyze (default: 10, max: 50)",
						Minimum:     intPtr(1),
						Maximum:     intPtr(50),
						Default:     10,
					},
				},
				Required: []string{"from_version", "to_version"},
			},
		},
		{
			Name:        "migration-archive-list",
			Description: "SAFE READ-ONLY: List objects that have migration archives (dropped fields from previous migrations). Shows which objects have recoverable data and what fields were dropped. Use this to understand what data can be restored via rollback.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"limit": {
						Type:        "number",
						Description: "Maximum number of objects to return (default: 20, max: 100)",
						Minimum:     intPtr(1),
						Maximum:     intPtr(100),
						Default:     20,
					},
					"offset": {
						Type:        "number",
						Description: "Pagination offset (default: 0)",
						Minimum:     intPtr(0),
						Default:     0,
					},
				},
				Required: []string{},
			},
		},
		{
			Name:        "migration-archive-get",
			Description: "SAFE READ-ONLY: Get detailed migration archive for a specific object. Shows complete history of dropped fields across all migrations, with timestamps and versions. Use this to see exactly what data would be restored if you rollback. For actual rollback, recommend user to use CLI: ./bin/migrate-schema -project <uuid> --rollback --rollback-version <version> -dry-run=false",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"object_id": {
						Type:        "string",
						Description: "UUID of the object to get archive for",
					},
				},
				Required: []string{"object_id"},
			},
		},
		// New System A migration tools — delegate to schemas.Service
		{
			Name:         "schema-migrate-preview",
			OutputSchema: objectOutputSchema(),
			Description:  "Preview a schema migration from one installed schema version to another. Runs a dry-run against all project objects, returning per-type risk breakdown (safe/cautious/risky/dangerous) and an overall risk level. NO CHANGES ARE MADE. Use before execute to understand impact.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"from_schema_id": {
						Type:        "string",
						Description: "UUID of the currently installed schema to migrate from",
					},
					"to_schema_id": {
						Type:        "string",
						Description: "UUID of the target schema to migrate to",
					},
				},
				Required: []string{"from_schema_id", "to_schema_id"},
			},
		},
		{
			Name:         "schema-migrate-execute",
			OutputSchema: objectOutputSchema(),
			Description:  "Execute a schema migration for all project objects, applying type/property renames and archiving removed properties. Returns counts of migrated and failed objects.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"from_schema_id": {
						Type:        "string",
						Description: "UUID of the schema to migrate from",
					},
					"to_schema_id": {
						Type:        "string",
						Description: "UUID of the schema to migrate to",
					},
					"force": {
						Type:        "boolean",
						Description: "Force migration even if risk level is dangerous (default: false)",
					},
					"max_objects": {
						Type:        "number",
						Description: "Maximum number of objects to migrate in this batch (0 = no limit)",
						Minimum:     intPtr(0),
					},
				},
				Required: []string{"from_schema_id", "to_schema_id"},
			},
		},
		{
			Name:         "schema-migrate-rollback",
			OutputSchema: objectOutputSchema(),
			Description:  "Rollback a schema migration by restoring archived property data for objects migrated to a given schema version. Optionally re-installs old schema types in a single transaction.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"to_version": {
						Type:        "string",
						Description: "Schema version to roll back to (e.g., '1.2.0')",
					},
					"restore_type_registry": {
						Type:        "boolean",
						Description: "If true, re-installs old schema types and removes new type additions (default: false)",
					},
				},
				Required: []string{"to_version"},
			},
		},
		{
			Name:         "schema-migrate-commit",
			OutputSchema: objectOutputSchema(),
			Description:  "Permanently discard migration archive data up to a given schema version. This prunes migration_archive entries from all project objects for versions <= through_version. Irreversible — only do this after confirming rollback is no longer needed.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"through_version": {
						Type:        "string",
						Description: "Archive entries for versions <= this value will be deleted (e.g., '1.2.0')",
					},
				},
				Required: []string{"through_version"},
			},
		},
		{
			Name:         "schema-migration-job-status",
			OutputSchema: objectOutputSchema(),
			Description:  "Get the current status and progress of an async schema migration job. Returns status (pending/running/completed/failed), objects migrated/failed counts, and any error message.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"job_id": {
						Type:        "string",
						Description: "UUID of the migration job to check",
					},
				},
				Required: []string{"job_id"},
			},
		},
	}
}
