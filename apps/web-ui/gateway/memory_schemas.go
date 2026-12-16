package main

import (
	"context"
	"encoding/json"
	"net/http"
)

// --- blueprints / schemas ---

// AvailableSchemaItem is one installable blueprint in scope (global +
// project-private), mapped from a published blueprint record. Source is
// "builtin" for built-in blueprints and "registry" for everything else; Origin
// carries the raw blueprint origin (builtin|user|import).
type AvailableSchemaItem struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	Author      string `json:"author"`
	Source      string `json:"source"`
	Origin      string `json:"origin,omitempty"`
	Upgrade     bool   `json:"upgrade,omitempty"` // true when this is a newer version of an installed pack
}

// CompiledType is one object or relationship type in the merged compiled view
// (GET /api/schemas/projects/:pid/compiled-types).
type CompiledType struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Description string `json:"description"`
	// Properties is the type's own declaration, exactly as its pack wrote it.
	Properties json.RawMessage `json:"properties,omitempty"`
	// ResolvedProperties is the effective property set: the declaration merged
	// over every ancestor, ending at the reserved root the pack no longer
	// declares. The object write validates against this set (design D9), so a
	// form that must be able to satisfy a required entry reads it. Empty when
	// the server sends none (an older server, or a fixture that declares no
	// tree), in which case Properties is the whole answer.
	ResolvedProperties json.RawMessage `json:"resolvedProperties,omitempty"`
	UI                 json.RawMessage `json:"ui,omitempty"` // optional type-level ui block ({"icon":...,"color":...})
	SourceType         string          `json:"sourceType,omitempty"`
	TargetType         string          `json:"targetType,omitempty"`
	SchemaID           string          `json:"schemaId,omitempty"`
	SchemaName         string          `json:"schemaName,omitempty"`
	SchemaVersion      string          `json:"schemaVersion,omitempty"`
	Shadowed           bool            `json:"shadowed,omitempty"`
	BoardEnabled       bool            `json:"boardEnabled,omitempty"`
	AllowedStatuses    []string        `json:"allowedStatuses,omitempty"`
	// Parent is the type's single declared supertype (schema.org subClassOf).
	// Empty means "child of the reserved root". It is the pack's declaration,
	// not a resolved edge.
	Parent string `json:"parent,omitempty"`
	// Projected marks an ancestor the server materialised only to make a
	// descendant's chain resolvable. Such a type is not installed and has no
	// pack of its own.
	Projected bool `json:"projected,omitempty"`
	// Ancestors is the resolved ancestor chain, nearest-first and ending at the
	// reserved root (or at a parent the project does not define). The terminal
	// element is how the tree header names the root without spelling it.
	Ancestors []string `json:"ancestors,omitempty"`
	// Required lists the type's own required property names, and
	// ResolvedRequired the union over its ancestor chain. The root descriptor
	// carries Required for the core Thing properties.
	Required         []string `json:"required,omitempty"`
	ResolvedRequired []string `json:"resolvedRequired,omitempty"`
}

// CompiledSchemaTypes is the merged object + relationship types across active
// installs.
type CompiledSchemaTypes struct {
	// Root is the implicit reserved root's catalogue definition (name,
	// description, core properties and required list). Thing is never one of
	// ObjectTypes: it is rendered as the Schema page's non-clickable tree root
	// and is the extra "Thing — general object" choice in the object type
	// picker.
	Root              *CompiledType  `json:"root,omitempty"`
	ObjectTypes       []CompiledType `json:"objectTypes"`
	RelationshipTypes []CompiledType `json:"relationshipTypes"`
}

func (m *MemoryClient) GetCompiledTypes(ctx context.Context) (*CompiledSchemaTypes, error) {
	type wireType struct {
		Name               string          `json:"name"`
		Label              string          `json:"label"`
		Description        string          `json:"description"`
		Properties         json.RawMessage `json:"properties"`
		ResolvedProperties json.RawMessage `json:"resolvedProperties"`
		UI                 json.RawMessage `json:"ui"`
		SchemaID           string          `json:"schemaId"`
		SchemaName         string          `json:"schemaName"`
		SchemaVersion      string          `json:"schemaVersion"`
		Shadowed           bool            `json:"shadowed"`
		BoardEnabled       bool            `json:"boardEnabled"`
		AllowedStatuses    []string        `json:"allowedStatuses"`
		Parent             string          `json:"parent"`
		Projected          bool            `json:"projected"`
		Ancestors          []string        `json:"ancestors"`
		Required           []string        `json:"required"`
		ResolvedRequired   []string        `json:"resolvedRequired"`
	}
	toCompiled := func(w wireType) CompiledType {
		return CompiledType{
			Name:               w.Name,
			Label:              w.Label,
			Description:        w.Description,
			Properties:         w.Properties,
			ResolvedProperties: w.ResolvedProperties,
			UI:                 w.UI,
			SchemaID:           w.SchemaID,
			SchemaName:         w.SchemaName,
			SchemaVersion:      w.SchemaVersion,
			Shadowed:           w.Shadowed,
			BoardEnabled:       w.BoardEnabled,
			AllowedStatuses:    w.AllowedStatuses,
			Parent:             w.Parent,
			Projected:          w.Projected,
			Ancestors:          w.Ancestors,
			Required:           w.Required,
			ResolvedRequired:   w.ResolvedRequired,
		}
	}
	var wire struct {
		Root              *wireType  `json:"root"`
		ObjectTypes       []wireType `json:"objectTypes"`
		RelationshipTypes []struct {
			Name          string `json:"name"`
			Label         string `json:"label"`
			Description   string `json:"description"`
			SourceType    string `json:"sourceType"`
			TargetType    string `json:"targetType"`
			SchemaID      string `json:"schemaId"`
			SchemaName    string `json:"schemaName"`
			SchemaVersion string `json:"schemaVersion"`
			Shadowed      bool   `json:"shadowed"`
		} `json:"relationshipTypes"`
	}
	if err := m.do(ctx, http.MethodGet, "/api/schemas/projects/"+m.projectIDFor(ctx)+"/compiled-types", nil, &wire); err != nil {
		return nil, err
	}
	out := &CompiledSchemaTypes{
		ObjectTypes:       make([]CompiledType, 0, len(wire.ObjectTypes)),
		RelationshipTypes: make([]CompiledType, 0, len(wire.RelationshipTypes)),
	}
	if wire.Root != nil {
		root := toCompiled(*wire.Root)
		out.Root = &root
	}
	for _, w := range wire.ObjectTypes {
		out.ObjectTypes = append(out.ObjectTypes, toCompiled(w))
	}
	for _, w := range wire.RelationshipTypes {
		out.RelationshipTypes = append(out.RelationshipTypes, CompiledType{
			Name:          w.Name,
			Label:         w.Label,
			Description:   w.Description,
			SourceType:    w.SourceType,
			TargetType:    w.TargetType,
			SchemaID:      w.SchemaID,
			SchemaName:    w.SchemaName,
			SchemaVersion: w.SchemaVersion,
			Shadowed:      w.Shadowed,
		})
	}
	return out, nil
}

// SchemaInfo is one project-owned schema in the catalog, from the
// project-scoped schema-list endpoint. project_id is always the caller's
// project; builtin/shared packs (NULL project_id) are never returned.
type SchemaInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	ProjectID   string `json:"project_id"`
	Source      string `json:"source"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
}

// BlueprintSchema is the full schema definition returned by GET /api/schemas/:packId.
// ObjectTypeSchemas/RelationshipTypeSchemas are kept raw (array-or-map form).
type BlueprintSchema struct {
	ID                      string          `json:"id"`
	Name                    string          `json:"name"`
	Version                 string          `json:"version"`
	Description             string          `json:"description"`
	Author                  string          `json:"author"`
	Source                  string          `json:"source"`
	License                 string          `json:"license"`
	RepositoryURL           string          `json:"repositoryUrl"`
	DocumentationURL        string          `json:"documentationUrl"`
	ObjectTypeSchemas       json.RawMessage `json:"objectTypeSchemas"`
	RelationshipTypeSchemas json.RawMessage `json:"relationshipTypeSchemas"`
	// PendingReview is true for a pack a discovery run proposed and nobody has
	// installed yet.
	PendingReview bool                  `json:"pendingReview"`
	Migrations    *SchemaMigrationHints `json:"migrations,omitempty"`
}

// ListAllSchemas lists the project-owned schema catalog via the REST
// schema-list endpoint — the mirror of the MCP schema-list tool (memory PR
// #389), retiring the MCP handshake + tools/call round-trip. Strictly
// project-scoped: builtin/shared packs (NULL project_id) are never returned.
// Source for the registry portion of the available-schemas list.
//
// This is a metadata join, not a picker: callers join the result against
// compiled/assigned packs to render project, source and description. It must
// therefore ask for deprecated rows too — a deprecated-but-assigned pack whose
// metadata is missing from the join falls back to "Global" and routes edits
// through the override pack instead of the pack itself (#24).
func (m *MemoryClient) ListAllSchemas(ctx context.Context) ([]SchemaInfo, error) {
	project := m.projectIDFor(ctx)
	if project == "" {
		return nil, nil
	}
	var out struct {
		Schemas []SchemaInfo `json:"schemas"`
	}
	if err := m.do(ctx, http.MethodGet, "/api/schemas/projects/"+project+"?limit=100&include_deprecated=true", nil, &out); err != nil {
		return nil, err
	}
	return out.Schemas, nil
}

// GetSchema fetches one full schema definition by pack id.
func (m *MemoryClient) GetSchema(ctx context.Context, packID string) (*BlueprintSchema, error) {
	var out BlueprintSchema
	if err := m.do(ctx, http.MethodGet, "/api/schemas/"+packID, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// --- schema migrations ---

// SchemaHistoryItem is one install/uninstall record (GET .../history).
type SchemaHistoryItem struct {
	ID          string `json:"id"` // assignment id
	SchemaID    string `json:"schemaId"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Active      bool   `json:"active"`
	InstalledAt string `json:"installedAt"`
	RemovedAt   string `json:"removedAt"`
}

// MigrationPlan is the structured migration steps returned in the preview
// response. It drives the dropdown options and the plan summary in the UI.
type MigrationPlan struct {
	TypeRenames       []TypeRename      `json:"type_renames,omitempty"`
	PropertyRenames   []PropertyRename  `json:"property_renames,omitempty"`
	RemovedProperties []RemovedProperty `json:"removed_properties,omitempty"`
	AddedTypes        []string          `json:"added_types,omitempty"`
	AddedProperties   []AddedProperty   `json:"added_properties,omitempty"`
}

// AddedProperty is one property that the migration adds to a type.
type AddedProperty struct {
	TypeName string `json:"type_name"`
	Name     string `json:"name"`
}

// MigrationPreviewResult is the POST .../migrate/preview response.
type MigrationPreviewResult struct {
	ProjectID        string         `json:"project_id"`
	FromSchemaID     string         `json:"from_schema_id"`
	ToSchemaID       string         `json:"to_schema_id"`
	OverallRiskLevel string         `json:"overall_risk_level"`
	CanProceed       bool           `json:"can_proceed"`
	BlockReason      string         `json:"block_reason"`
	TotalObjects     int            `json:"total_objects"`
	Plan             *MigrationPlan `json:"plan,omitempty"`
	PerTypeResults   []struct {
		TypeName      string   `json:"type_name"`
		ObjectCount   int      `json:"object_count"`
		RiskLevel     string   `json:"risk_level"`
		CanProceed    bool     `json:"can_proceed"`
		BlockReason   string   `json:"block_reason"`
		MigratedProps []string `json:"migrated_props,omitempty"`
		DroppedProps  []string `json:"dropped_props,omitempty"`
		AddedProps    []string `json:"added_props,omitempty"`
		CoercedProps  []string `json:"coerced_props,omitempty"`
	} `json:"per_type_results"`
}

// MigrationExecuteResult is the POST .../migrate/execute response.
type MigrationExecuteResult struct {
	ProjectID       string `json:"project_id"`
	FromSchemaID    string `json:"from_schema_id"`
	ToSchemaID      string `json:"to_schema_id"`
	ObjectsMigrated int    `json:"objects_migrated"`
	ObjectsFailed   int    `json:"objects_failed"`
	RiskLevel       string `json:"risk_level"`
}

// MigrationRollbackResult is the POST .../migrate/rollback response.
type MigrationRollbackResult struct {
	ProjectID       string `json:"project_id"`
	ToVersion       string `json:"to_version"`
	ObjectsRestored int    `json:"objects_restored"`
	ObjectsFailed   int    `json:"objects_failed"`
}

// MigrationCommitResult is the POST .../migrate/commit response.
type MigrationCommitResult struct {
	ProjectID      string `json:"project_id"`
	ThroughVersion string `json:"through_version"`
	ObjectsUpdated int    `json:"objects_updated"`
	EntriesPruned  int    `json:"entries_pruned"`
}

// MigrationJob is the GET .../migration-jobs/:jobId response.
type MigrationJob struct {
	ID              string `json:"id"`
	ProjectID       string `json:"project_id"`
	FromSchemaID    string `json:"from_schema_id"`
	ToSchemaID      string `json:"to_schema_id"`
	Status          string `json:"status"`
	RiskLevel       string `json:"risk_level"`
	ObjectsMigrated int    `json:"objects_migrated"`
	ObjectsFailed   int    `json:"objects_failed"`
	Error           string `json:"error"`
	CreatedAt       string `json:"created_at"`
	StartedAt       string `json:"started_at"`
	CompletedAt     string `json:"completed_at"`
}

// SchemaValidationResult is the GET .../validate response (schema drift scan).
type SchemaValidationResult struct {
	ProjectID    string                   `json:"project_id"`
	TotalObjects int                      `json:"total_objects"`
	StaleObjects int                      `json:"stale_objects"`
	Results      []ObjectValidationResult `json:"results"`
}

// ObjectValidationResult describes one stale object in the drift scan: its
// entity id, compiled type, human key, stored schema_version, and the specific
// issues memory found. Key and SchemaVersion are nullable on the wire, so they
// decode to "" when memory sends null. The owning pack is NOT part of this
// response — callers map Type → pack via compiled-types' schemaName.
type ObjectValidationResult struct {
	EntityID      string   `json:"entity_id"`
	Type          string   `json:"type"`
	Key           string   `json:"key"`
	SchemaVersion string   `json:"schema_version"`
	Issues        []string `json:"issues"`
}

// TypeRename is one object/relationship type rename in a migration hint.
type TypeRename struct {
	From string `json:"from" yaml:"from"`
	To   string `json:"to" yaml:"to"`
}

// PropertyRename is one property rename in a migration hint.
type PropertyRename struct {
	TypeName string `json:"type_name" yaml:"type_name"`
	From     string `json:"from" yaml:"from"`
	To       string `json:"to" yaml:"to"`
}

// RemovedProperty is one intentionally-dropped property in a migration hint.
type RemovedProperty struct {
	TypeName string `json:"type_name" yaml:"type_name"`
	Name     string `json:"name" yaml:"name"`
}

// SchemaMigrationHints describes how to upgrade from a previous schema version
// (the `migrations:` block in a pack YAML). Array-form type_renames, matching
// memory's domain entity and the SDK's SchemaMigrationHints.
type SchemaMigrationHints struct {
	FromVersion       string            `json:"from_version" yaml:"from_version"`
	TypeRenames       []TypeRename      `json:"type_renames,omitempty" yaml:"type_renames,omitempty"`
	PropertyRenames   []PropertyRename  `json:"property_renames,omitempty" yaml:"property_renames,omitempty"`
	RemovedProperties []RemovedProperty `json:"removed_properties,omitempty" yaml:"removed_properties,omitempty"`
}

func (m *MemoryClient) GetSchemaHistory(ctx context.Context) ([]SchemaHistoryItem, error) {
	var out []SchemaHistoryItem
	if err := m.do(ctx, http.MethodGet, "/api/schemas/projects/"+m.projectIDFor(ctx)+"/history", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (m *MemoryClient) PreviewMigration(ctx context.Context, fromSchemaID, toSchemaID string) (*MigrationPreviewResult, error) {
	var out MigrationPreviewResult
	body := map[string]any{"from_schema_id": fromSchemaID, "to_schema_id": toSchemaID}
	if err := m.do(ctx, http.MethodPost, "/api/schemas/projects/"+m.projectIDFor(ctx)+"/migrate/preview", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) ExecuteMigration(ctx context.Context, fromSchemaID, toSchemaID string, force bool) (*MigrationExecuteResult, error) {
	var out MigrationExecuteResult
	body := map[string]any{"from_schema_id": fromSchemaID, "to_schema_id": toSchemaID, "force": force}
	if err := m.do(ctx, http.MethodPost, "/api/schemas/projects/"+m.projectIDFor(ctx)+"/migrate/execute", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) RollbackMigration(ctx context.Context, toVersion string) (*MigrationRollbackResult, error) {
	var out MigrationRollbackResult
	body := map[string]any{"to_version": toVersion}
	if err := m.do(ctx, http.MethodPost, "/api/schemas/projects/"+m.projectIDFor(ctx)+"/migrate/rollback", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) CommitMigrationArchive(ctx context.Context, throughVersion string) (*MigrationCommitResult, error) {
	var out MigrationCommitResult
	body := map[string]any{"through_version": throughVersion}
	if err := m.do(ctx, http.MethodPost, "/api/schemas/projects/"+m.projectIDFor(ctx)+"/migrate/commit", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) GetMigrationJobStatus(ctx context.Context, jobID string) (*MigrationJob, error) {
	var out MigrationJob
	if err := m.do(ctx, http.MethodGet, "/api/schemas/projects/"+m.projectIDFor(ctx)+"/migration-jobs/"+jobID, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (m *MemoryClient) ValidateSchemas(ctx context.Context) (*SchemaValidationResult, error) {
	var out SchemaValidationResult
	if err := m.do(ctx, http.MethodGet, "/api/schemas/projects/"+m.projectIDFor(ctx)+"/validate", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
