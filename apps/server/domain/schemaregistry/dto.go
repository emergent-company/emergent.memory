package schemaregistry

import (
	"encoding/json"
	"time"
)

// SchemaRegistryEntryDTO is the API response for a schema registry entry
type SchemaRegistryEntryDTO struct {
	ID            string  `json:"id"`
	Type          string  `json:"type"`
	Source        string  `json:"source"` // 'template', 'custom', 'discovered', 'catalog' (a projected ancestor)
	SchemaID      *string `json:"schema_id,omitempty"`
	SchemaName    *string `json:"schema_name,omitempty"`
	SchemaVersion int     `json:"schema_version"`
	// JSONSchema is the registered type's JSON Schema object, populated from
	// kb.project_object_schema_registry.json_schema. Every in-tree writer of
	// that column stores an object: the HTTP CreateType/UpdateType handlers
	// store the request verbatim, template pack install/merge/restore copy each
	// pack object-type schema (an object), and the MCP create-schema tool
	// marshals the type map. The pack-listing fallback also builds
	// {"type":"object","properties":...}. No in-tree writer stores an array.
	JSONSchema          json.RawMessage        `json:"json_schema" swaggertype:"object"`
	UIConfig            map[string]interface{} `json:"ui_config"`
	ExtractionConfig    map[string]interface{} `json:"extraction_config"`
	Enabled             bool                   `json:"enabled"`
	DiscoveryConfidence *float64               `json:"discovery_confidence,omitempty"`
	Description         *string                `json:"description,omitempty"`
	Namespace           *string                `json:"namespace,omitempty"`
	ObjectCount         int                    `json:"object_count,omitempty"`
	CreatedAt           time.Time              `json:"created_at"`
	UpdatedAt           time.Time              `json:"updated_at"`
	// ParentType is the type's immediate parent in the object-type tree. The key
	// is the registry entity's (`parentType`, not `parent_type`) on purpose: one
	// field then reads the parent out of a list, a get and the create/update
	// response, which returns the entity.
	ParentType *string `json:"parentType,omitempty"`
	// Projected marks a row that exists only to make a descendant's ancestor
	// chain resolvable (an ancestor projected from the catalogue rather than
	// requested or installed). A projected row has no pack declaration, so
	// extraction is not offered it.
	Projected             bool                   `json:"projected"`
	OutgoingRelationships []RelationshipTypeInfo `json:"outgoing_relationships,omitempty"`
	IncomingRelationships []RelationshipTypeInfo `json:"incoming_relationships,omitempty"`
}

// RelationshipTypeInfo describes a relationship type for a specific object type
type RelationshipTypeInfo struct {
	Type         string   `json:"type"`
	Label        *string  `json:"label,omitempty"`
	InverseLabel *string  `json:"inverse_label,omitempty"`
	InverseType  *string  `json:"inverse_type,omitempty"` // When set, creating this relationship auto-creates the inverse
	Description  *string  `json:"description,omitempty"`
	TargetTypes  []string `json:"target_types,omitempty"` // For outgoing: types this relationship can connect to
	SourceTypes  []string `json:"source_types,omitempty"` // For incoming: types this relationship can come from
}

// SchemaRegistryStats contains statistics for a project's schema registry
type SchemaRegistryStats struct {
	TotalTypes       int `json:"total_types"`
	EnabledTypes     int `json:"enabled_types"`
	TemplateTypes    int `json:"template_types"`
	CustomTypes      int `json:"custom_types"`
	DiscoveredTypes  int `json:"discovered_types"`
	TotalObjects     int `json:"total_objects"`
	TypesWithObjects int `json:"types_with_objects"`
}

// ObjectTypeVersionDTO is one historical snapshot of a registered object type.
type ObjectTypeVersionDTO struct {
	RegistryID    string `bun:"registry_id" json:"registry_id"`
	SchemaVersion int    `bun:"schema_version" json:"schema_version"`
	// TypeName is the spelling of the type name stored with this snapshot —
	// the one in force when the version was written. It can differ from the
	// live registry row's type_name when a repair carries history across a
	// rename, so clients can show when the spelling changed (#1236).
	TypeName string `bun:"type_name" json:"type_name"`
	// JSONSchema is the snapshot of the registry's json_schema at this version.
	// The version trigger copies it from kb.project_object_schema_registry, so
	// it has the same writers as SchemaRegistryEntryDTO.JSONSchema and is an
	// object.
	JSONSchema json.RawMessage `bun:"json_schema" json:"json_schema" swaggertype:"object"`
	// UIConfig is the snapshot of the registry's ui_config: one type's
	// presentation config object copied from the pack's ui_configs[typeName]
	// ({"icon":"...","color":"..."}) or supplied verbatim by the HTTP
	// CreateType/UpdateType handlers. It is not a map keyed by control name or
	// by type name.
	UIConfig json.RawMessage `bun:"ui_config" json:"ui_config" swaggertype:"object"`
	// ExtractionConfig is the snapshot of the registry's extraction_config:
	// one type's extraction config object copied from the pack's
	// extraction_prompts[typeName] ({"system_prompt":"...","field_hints":{...}})
	// or supplied verbatim by the HTTP CreateType/UpdateType handlers.
	ExtractionConfig json.RawMessage `bun:"extraction_config" json:"extraction_config" swaggertype:"object"`
	Enabled          bool            `bun:"enabled" json:"enabled"`
	Description      *string         `bun:"description" json:"description"`
	Namespace        *string         `bun:"namespace" json:"namespace"`
	CreatedBy        *string         `bun:"created_by" json:"created_by"`
	CreatedAt        time.Time       `bun:"created_at" json:"created_at"`
	// ParentType is the parent edge in force when this version was written, not
	// the live edge: the version trigger copies parent_type whenever it changes,
	// so a re-parent is explainable through the history. It is null only for
	// snapshots written before the hierarchy column existed; a direct child of
	// the reserved root reports the stored root name (catalog.RootTypeName),
	// never null.
	ParentType *string `bun:"parent_type" json:"parentType,omitempty"`
	Active     bool    `bun:"-" json:"active"`
}

// ObjectTypeHistoryResponse is the API response for a type's version history.
type ObjectTypeHistoryResponse struct {
	ProjectID      string                 `json:"project_id"`
	TypeName       string                 `json:"type_name"`
	CurrentVersion int                    `json:"current_version"`
	Versions       []ObjectTypeVersionDTO `json:"versions"`
}

// ListTypesQuery contains query parameters for listing types
type ListTypesQuery struct {
	EnabledOnly bool   `query:"enabled_only"`
	Source      string `query:"source"` // 'template', 'custom', 'discovered', 'catalog', 'all'
	Search      string `query:"search"`
	Namespace   string `query:"namespace"` // filter by namespace; "all" returns everything; default returns only namespace=NULL
}

// SchemaRegistryRowDTO represents a row from the complex SQL query with joins
type SchemaRegistryRowDTO struct {
	ID                  string          `bun:"id"`
	Type                string          `bun:"type"`
	Source              string          `bun:"source"`
	SchemaID            *string         `bun:"schema_id"`
	SchemaVersion       int             `bun:"schema_version"`
	JSONSchema          json.RawMessage `bun:"json_schema"`
	UIConfig            json.RawMessage `bun:"ui_config"`
	ExtractionConfig    json.RawMessage `bun:"extraction_config"`
	Enabled             bool            `bun:"enabled"`
	DiscoveryConfidence *float64        `bun:"discovery_confidence"`
	Description         *string         `bun:"description"`
	Namespace           *string         `bun:"namespace"`
	CreatedBy           *string         `bun:"created_by"`
	CreatedAt           time.Time       `bun:"created_at"`
	UpdatedAt           time.Time       `bun:"updated_at"`
	SchemaName          *string         `bun:"schema_name"`
	ObjectCount         int             `bun:"object_count"`
	// ParentType and Projected are the hierarchy columns the list and get reads
	// select; they are what SchemaRegistryEntryDTO.ParentType/Projected report.
	ParentType *string `bun:"parent_type"`
	Projected  bool    `bun:"projected"`
}

// ToDTO converts a row to the API response DTO
func (r *SchemaRegistryRowDTO) ToDTO() SchemaRegistryEntryDTO {
	var uiConfig map[string]interface{}
	var extractionConfig map[string]interface{}

	if r.UIConfig != nil {
		_ = json.Unmarshal(r.UIConfig, &uiConfig)
	}
	if uiConfig == nil {
		uiConfig = make(map[string]interface{})
	}

	if r.ExtractionConfig != nil {
		_ = json.Unmarshal(r.ExtractionConfig, &extractionConfig)
	}
	if extractionConfig == nil {
		extractionConfig = make(map[string]interface{})
	}

	return SchemaRegistryEntryDTO{
		ID:                  r.ID,
		Type:                r.Type,
		Source:              r.Source,
		SchemaID:            r.SchemaID,
		SchemaName:          r.SchemaName,
		SchemaVersion:       r.SchemaVersion,
		JSONSchema:          r.JSONSchema,
		UIConfig:            uiConfig,
		ExtractionConfig:    extractionConfig,
		Enabled:             r.Enabled,
		DiscoveryConfidence: r.DiscoveryConfidence,
		Description:         r.Description,
		Namespace:           r.Namespace,
		ObjectCount:         r.ObjectCount,
		CreatedAt:           r.CreatedAt,
		UpdatedAt:           r.UpdatedAt,
		ParentType:          r.ParentType,
		Projected:           r.Projected,
	}
}

// RelationshipSchema represents a relationship type schema from memory schema JSON.
// Supports multiple field naming conventions for source/target types:
//   - sourceTypes / targetTypes (camelCase arrays)
//   - fromTypes / toTypes (alternative camelCase arrays)
//   - source_types / target_types (snake_case arrays)
//   - source / target (singular strings)
type RelationshipSchema struct {
	Label            string                    `json:"label,omitempty"`
	InverseLabel     string                    `json:"inverseLabel,omitempty"`
	InverseType      string                    `json:"inverseType,omitempty"` // When set, auto-creates inverse relationship (e.g. PARENT_OF -> CHILD_OF)
	Description      string                    `json:"description,omitempty"`
	FromTypes        []string                  `json:"fromTypes,omitempty"`
	SourceTypes      []string                  `json:"sourceTypes,omitempty"`
	ToTypes          []string                  `json:"toTypes,omitempty"`
	TargetTypes      []string                  `json:"targetTypes,omitempty"`
	SnakeSourceTypes []string                  `json:"source_types,omitempty"`
	SnakeTargetTypes []string                  `json:"target_types,omitempty"`
	Source           string                    `json:"source,omitempty"`
	Target           string                    `json:"target,omitempty"`
	Properties       map[string]map[string]any `json:"properties,omitempty"`
	Required         []string                  `json:"required,omitempty"`
}

// GetSourceTypes returns source types from any supported field name.
func (rs *RelationshipSchema) GetSourceTypes() []string {
	if len(rs.SourceTypes) > 0 {
		return rs.SourceTypes
	}
	if len(rs.FromTypes) > 0 {
		return rs.FromTypes
	}
	if len(rs.SnakeSourceTypes) > 0 {
		return rs.SnakeSourceTypes
	}
	if rs.Source != "" {
		return []string{rs.Source}
	}
	return nil
}

// GetTargetTypes returns target types from any supported field name.
func (rs *RelationshipSchema) GetTargetTypes() []string {
	if len(rs.TargetTypes) > 0 {
		return rs.TargetTypes
	}
	if len(rs.ToTypes) > 0 {
		return rs.ToTypes
	}
	if len(rs.SnakeTargetTypes) > 0 {
		return rs.SnakeTargetTypes
	}
	if rs.Target != "" {
		return []string{rs.Target}
	}
	return nil
}

// CreateTypeRequest is the request to register a custom object type for a project
type CreateTypeRequest struct {
	TypeName    string  `json:"type_name"`
	Description *string `json:"description,omitempty"`
	Namespace   *string `json:"namespace,omitempty"`
	// Parent is the type this one specializes, e.g. "CreativeWork". It is a
	// pointer so "omitted" is distinguishable from "": an omitted parent (or one
	// that is only whitespace, which reads as omitted) is the reserved root, and
	// a parent that is a case variant of the root is normalised to the root. The
	// repository resolves it against the project's live types and the shipped
	// catalogue before storing, so the row carries the spelling the tree walks
	// (design D7).
	Parent *string `json:"parent,omitempty"`
	// JSONSchema is the JSON Schema object for the new type. The handler
	// requires it and the repository stores it verbatim in the registry row;
	// readers unmarshal that column as an object, so an array is not a valid
	// shape.
	JSONSchema json.RawMessage `json:"json_schema" swaggertype:"object"`
	// UIConfig is one type's presentation config object, e.g.
	// {"icon":"building","color":"#4f46e5"} (not a map keyed by control name
	// or by type name). The repository stores it verbatim as the registry
	// row's ui_config.
	UIConfig json.RawMessage `json:"ui_config,omitempty" swaggertype:"object"`
	// ExtractionConfig is one type's extraction config object, e.g.
	// {"extractRelationships":true,"confidenceThreshold":0.7}. The repository
	// stores it verbatim as the registry row's extraction_config.
	ExtractionConfig json.RawMessage `json:"extraction_config,omitempty" swaggertype:"object"`
	Enabled          *bool           `json:"enabled,omitempty"` // defaults to true
}

// UpdateTypeRequest is the request to update a registered type
type UpdateTypeRequest struct {
	Description *string `json:"description,omitempty"`
	Namespace   *string `json:"namespace,omitempty"`
	// JSONSchema is the partial update's JSON Schema object, applied verbatim
	// to the registry row (and bumping schema_version) when non-empty. Readers
	// unmarshal that column as an object, so an array is not a valid shape.
	JSONSchema json.RawMessage `json:"json_schema,omitempty" swaggertype:"object"`
	// UIConfig is one type's presentation config object, e.g.
	// {"icon":"building","color":"#4f46e5"} (not a map keyed by control name
	// or by type name), applied verbatim to the registry row's ui_config when
	// non-empty.
	UIConfig json.RawMessage `json:"ui_config,omitempty" swaggertype:"object"`
	// ExtractionConfig is one type's extraction config object, e.g.
	// {"extractRelationships":true,"confidenceThreshold":0.7}, applied
	// verbatim to the registry row's extraction_config when non-empty.
	ExtractionConfig json.RawMessage `json:"extraction_config,omitempty" swaggertype:"object"`
	Enabled          *bool           `json:"enabled,omitempty"`
	// Parent is the type's new parent. It is a pointer so an omitted field (or
	// one that is only whitespace, which reads as omitted) preserves the stored
	// edge instead of clearing it — an older client that has never heard of
	// "parent" must not be able to empty a tree it did not know about (design
	// D7). A re-parent bumps schema_version (design D14).
	Parent *string `json:"parent,omitempty"`
}

// CreateRelationshipTypeRequest is the request body for creating or updating a relationship type.
type CreateRelationshipTypeRequest struct {
	Name         string `json:"name"`
	Label        string `json:"label,omitempty"`
	InverseLabel string `json:"inverse_label,omitempty"`
	Description  string `json:"description,omitempty"`
	SourceType   string `json:"source_type,omitempty"`
	TargetType   string `json:"target_type,omitempty"`
}
