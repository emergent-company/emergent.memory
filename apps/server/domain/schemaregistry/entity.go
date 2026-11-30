package schemaregistry

import (
	"encoding/json"
	"time"

	"github.com/uptrace/bun"
)

// ProjectObjectSchemaRegistry represents the kb.project_object_schema_registry table
type ProjectObjectSchemaRegistry struct {
	bun.BaseModel `bun:"table:kb.project_object_schema_registry,alias:ptr"`

	ID            string  `bun:"id,pk,type:uuid" json:"id"`
	ProjectID     string  `bun:"project_id,notnull,type:uuid" json:"projectId"`
	TypeName      string  `bun:"type_name,notnull" json:"typeName"`
	Source        string  `bun:"source,notnull" json:"source"` // 'template', 'custom', 'discovered', 'catalog' (a projected ancestor)
	SchemaID      *string `bun:"schema_id,type:uuid" json:"schemaId,omitempty"`
	SchemaVersion int     `bun:"schema_version,notnull,default:1" json:"schemaVersion"`
	// JSONSchema is the registered type's JSON Schema object. Writers: the
	// HTTP CreateType/UpdateType handlers (verbatim), template pack
	// install/merge/restore (each pack object-type schema is an object), the
	// MCP create-schema tool (json.Marshal of the type map) and the
	// Session/Message migration backfill (pack array elements). No in-tree
	// writer stores an array.
	JSONSchema json.RawMessage `bun:"json_schema,type:jsonb,notnull" json:"jsonSchema" swaggertype:"object"`
	// UIConfig is one type's presentation config object, e.g.
	// {"icon":"building","color":"#4f46e5"}. HTTP CreateType/UpdateType store
	// it verbatim; pack install/restore copy the type's ui_configs[typeName]
	// entry. It is not a map keyed by control name or by type name.
	UIConfig json.RawMessage `bun:"ui_config,type:jsonb" json:"uiConfig,omitempty" swaggertype:"object"`
	// ExtractionConfig is one type's extraction config object, e.g.
	// {"system_prompt":"...","field_hints":{...}}. HTTP CreateType/UpdateType
	// store it verbatim; pack install/restore copy the type's
	// extraction_prompts[typeName] entry.
	ExtractionConfig    json.RawMessage `bun:"extraction_config,type:jsonb" json:"extractionConfig,omitempty" swaggertype:"object"`
	Enabled             bool            `bun:"enabled,notnull,default:true" json:"enabled"`
	DiscoveryConfidence *float64        `bun:"discovery_confidence" json:"discoveryConfidence,omitempty"`
	Description         *string         `bun:"description" json:"description,omitempty"`
	Namespace           *string         `bun:"namespace" json:"namespace,omitempty"`
	CreatedBy           *string         `bun:"created_by,type:uuid" json:"createdBy,omitempty"`
	CreatedAt           time.Time       `bun:"created_at,notnull,default:now()" json:"createdAt"`
	UpdatedAt           time.Time       `bun:"updated_at,notnull,default:now()" json:"updatedAt"`

	// ParentType is the immediate parent in the object-type tree, resolving
	// within the project's live types and terminating at the reserved root
	// Thing. NULL until the hierarchy reconciliation backfills it; a legacy
	// unparented non-root row reads as a child of Thing.
	ParentType *string `bun:"parent_type" json:"parentType,omitempty"`
	// Projected marks a row that exists only so a descendant's ancestor chain is
	// resolvable (an ancestor projected from the catalogue rather than requested
	// or installed). A projected row has no pack declaration, so extraction is
	// not offered it.
	Projected bool `bun:"projected,notnull,default:false" json:"projected"`
	// SupersededBy is the live row that replaced this one when a duplicate
	// spelling or name collision was resolved in its favour. A type retired
	// without a replacement points at itself: the definition is preserved under
	// this row's archived spelling, and no other live row claims it.
	SupersededBy *string `bun:"superseded_by,type:uuid" json:"supersededBy,omitempty"`
	// SupersededAt marks a retired row. `superseded_at IS NULL` is the
	// definition of a live row: a retired row is never listed, counted or
	// resolved as a live type, but is kept so its definition history survives.
	SupersededAt *time.Time `bun:"superseded_at" json:"supersededAt,omitempty"`

	// ProjectedAncestors names the catalogue ancestors a write projected to make
	// this type's parent chain resolvable (design D5). It is a response-only
	// field, not a column: it is populated by the write that did the projection
	// so the caller learns which rows were added on its behalf.
	ProjectedAncestors []string `bun:"-" json:"projectedAncestors,omitempty"`

	// Relations - for joining
	MemorySchema *GraphMemorySchema `bun:"rel:belongs-to,join:schema_id=id" json:"memorySchema,omitempty"`
}

// ProjectObjectSchemaRegistryVersion represents a historical snapshot of a
// registered object type from kb.project_object_schema_registry_versions.
type ProjectObjectSchemaRegistryVersion struct {
	bun.BaseModel `bun:"table:kb.project_object_schema_registry_versions,alias:pov"`

	ID                  string          `bun:"id,pk,type:uuid" json:"id"`
	RegistryID          string          `bun:"registry_id,notnull,type:uuid" json:"registryId"`
	ProjectID           string          `bun:"project_id,notnull,type:uuid" json:"projectId"`
	TypeName            string          `bun:"type_name,notnull" json:"typeName"`
	SchemaVersion       int             `bun:"schema_version,notnull" json:"schemaVersion"`
	Source              string          `bun:"source,notnull" json:"source"`
	SchemaID            *string         `bun:"schema_id,type:uuid" json:"schemaId,omitempty"`
	JSONSchema          json.RawMessage `bun:"json_schema,type:jsonb,notnull" json:"jsonSchema"`
	UIConfig            json.RawMessage `bun:"ui_config,type:jsonb" json:"uiConfig,omitempty"`
	ExtractionConfig    json.RawMessage `bun:"extraction_config,type:jsonb" json:"extractionConfig,omitempty"`
	Enabled             bool            `bun:"enabled,notnull,default:true" json:"enabled"`
	DiscoveryConfidence *float64        `bun:"discovery_confidence" json:"discoveryConfidence,omitempty"`
	Description         *string         `bun:"description" json:"description,omitempty"`
	Namespace           *string         `bun:"namespace" json:"namespace,omitempty"`
	CreatedBy           *string         `bun:"created_by,type:uuid" json:"createdBy,omitempty"`
	CreatedAt           time.Time       `bun:"created_at,notnull,default:now()" json:"createdAt"`
	// ParentType is the parent the type declared when this snapshot was written.
	// It is part of the snapshot condition (a re-parent is a new version), so a
	// version row explains the effective property set in force at that version.
	ParentType *string `bun:"parent_type" json:"parentType,omitempty"`
}

// GraphMemorySchema represents the kb.graph_schemas table (for joins)
type GraphMemorySchema struct {
	bun.BaseModel `bun:"table:kb.graph_schemas,alias:tp"`

	ID          string  `bun:"id,pk,type:uuid" json:"id"`
	Name        string  `bun:"name,notnull" json:"name"`
	Version     string  `bun:"version,notnull" json:"version"`
	Description *string `bun:"description" json:"description,omitempty"`
	// RelationshipTypeSchemas is the stored relationship-type definitions. Two
	// live writer shapes exist: a JSON array of {"name","sourceType",
	// "targetType"} objects (HTTP CreatePack/UpdatePack, blueprint apply/seeder
	// and the builtin seeder) and a map of relationship type name → schema (the
	// MCP create-schema tool and the discovery job; older stored rows are also
	// maps). Readers normalise both, so no single Swagger 2.0 item type is
	// declared for it.
	RelationshipTypeSchemas json.RawMessage `bun:"relationship_type_schemas,type:jsonb" json:"relationshipTypeSchemas,omitempty" swaggertype:"object"`
	CreatedAt               time.Time       `bun:"created_at" json:"createdAt"`
	UpdatedAt               time.Time       `bun:"updated_at" json:"updatedAt"`
}

// ProjectMemorySchema represents the kb.project_schemas table (for relationship lookups)
type ProjectMemorySchema struct {
	bun.BaseModel `bun:"table:kb.project_schemas,alias:ptp"`

	ID          string    `bun:"id,pk,type:uuid" json:"id"`
	ProjectID   string    `bun:"project_id,notnull,type:uuid" json:"projectId"`
	SchemaID    string    `bun:"schema_id,notnull,type:uuid" json:"schemaId"`
	Active      bool      `bun:"active,notnull,default:true" json:"active"`
	InstalledAt time.Time `bun:"installed_at" json:"installedAt"`
	CreatedAt   time.Time `bun:"created_at" json:"createdAt"`
	UpdatedAt   time.Time `bun:"updated_at" json:"updatedAt"`

	// Joined memory schema
	MemorySchema *GraphMemorySchema `bun:"rel:belongs-to,join:schema_id=id" json:"memorySchema,omitempty"`
}

// GraphObject for object counting (kb.graph_objects)
type GraphObject struct {
	bun.BaseModel `bun:"table:kb.graph_objects,alias:go"`

	ID        string     `bun:"id,pk,type:uuid" json:"id"`
	ProjectID string     `bun:"project_id,type:uuid" json:"projectId"`
	Type      string     `bun:"type" json:"type"`
	DeletedAt *time.Time `bun:"deleted_at" json:"deletedAt,omitempty"`
}

// Project for validation (kb.projects)
type Project struct {
	bun.BaseModel `bun:"table:kb.projects,alias:p"`

	ID             string `bun:"id,pk,type:uuid" json:"id"`
	OrganizationID string `bun:"organization_id,type:uuid" json:"organizationId"`
}
