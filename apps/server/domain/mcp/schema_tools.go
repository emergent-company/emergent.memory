package mcp

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/database"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

type SchemaInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	Author      string `json:"author,omitempty"`
	Visibility  string `json:"visibility"`
	ProjectID   string `json:"project_id,omitempty"`
	OrgID       string `json:"org_id,omitempty"`
	Source      string `json:"source"`
	// UIConfigs and ExtractionPrompts are what schema-get's description has
	// always promised ("all type definitions, UI configs, and extraction
	// prompts") and never returned (#2377): a caller could not read back what it
	// had just written. Kept as raw JSON so the shape stays the caller's.
	UIConfigs         json.RawMessage `json:"ui_configs,omitempty" bun:"ui_configs,type:jsonb"`
	ExtractionPrompts json.RawMessage `json:"extraction_prompts,omitempty" bun:"extraction_prompts,type:jsonb"`
	CreatedAt         string          `json:"created_at"`
	UpdatedAt         string          `json:"updated_at"`
}

type TemplateInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	Visibility  string `json:"visibility"`
	ProjectID   string `json:"project_id,omitempty"`
	OrgID       string `json:"org_id,omitempty"`
	Source      string `json:"source"`
}

// SchemaIconListResult is the response of the schema-icon-list MCP tool.
type SchemaIconListResult struct {
	Icons     []string `json:"icons"`
	Count     int      `json:"count"`
	Format    string   `json:"format"`
	ColorNote string   `json:"color_note"`
}

func (s *Service) getSchemaVersion(ctx context.Context, projectID string) (string, error) {
	type packInfo struct {
		ID        string    `bun:"id"`
		UpdatedAt time.Time `bun:"updated_at"`
	}

	var packs []packInfo
	err := s.db.NewSelect().
		TableExpr("kb.graph_schemas").
		Column("id", "updated_at").
		Where("project_id = ?", projectID).
		OrderExpr("id ASC").
		Scan(ctx, &packs)

	if err != nil {
		return "", fmt.Errorf("query schemas: %w", err)
	}

	composite := ""
	for _, p := range packs {
		composite += fmt.Sprintf("%s:%d|", p.ID, p.UpdatedAt.Unix())
	}

	hash := md5.Sum([]byte(composite))
	version := hex.EncodeToString(hash[:])[:16]

	return version, nil
}

func (s *Service) executeSchemaVersion(ctx context.Context, projectID string) (*ToolResult, error) {
	if projectID == "" {
		return nil, toolArgErrorf("project context required")
	}
	if _, err := uuid.Parse(projectID); err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}

	version, err := s.getSchemaVersion(ctx, projectID)
	if err != nil {
		return nil, err
	}

	var packCount int
	err = s.db.NewSelect().
		TableExpr("kb.graph_schemas").
		ColumnExpr("COUNT(*)").
		Where("project_id = ?", projectID).
		Scan(ctx, &packCount)
	if err != nil {
		s.log.Warn("failed to count schemas")
		packCount = 0
	}

	result := SchemaVersionResult{
		Version:      version,
		Timestamp:    time.Now().UTC().Format(time.RFC3339),
		PackCount:    packCount,
		CacheHintTTL: 300,
	}

	return s.wrapResult(result)
}

// executeSchemaIconList returns the closed catalogs of Lucide and Tabler icon
// names valid for schema object-type UI configs. Static — requires no project
// context. Lucide names are bare; Tabler names are returned with their explicit
// "tabler--" family prefix so a caller cannot mistake one family for the other.
func (s *Service) executeSchemaIconList(_ context.Context, _ string) (*ToolResult, error) {
	lucide := schemaicon.Names()
	tabler := schemaicon.TablerNames()
	icons := make([]string, 0, len(lucide)+len(tabler))
	icons = append(icons, lucide...)
	for _, name := range tabler {
		icons = append(icons, "tabler--"+name)
	}
	return s.wrapResult(SchemaIconListResult{
		Icons: icons,
		Count: len(icons),
		Format: "Lucide icons use the bare kebab-case name as ui_configs.<type>.icon " +
			"(e.g. \"file-text\"; \"lucide--file-text\" also accepted). Tabler icons use the " +
			"explicit \"tabler--\" prefix (e.g. \"tabler--movie\").",
		ColorNote: "ui_configs.<type>.color accepts any hex color, e.g. \"#3B82F6\".",
	})
}

func (s *Service) executeListSchemas(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if projectID == "" {
		return nil, toolArgErrorf("project context required")
	}

	search, _ := args["search"].(string)

	limit := 20
	if l, ok := args["limit"].(float64); ok {
		limit = int(l)
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}

	offset := 0
	if o, ok := args["offset"].(float64); ok {
		offset = int(o)
	}

	// The catalogue has always offered `include_deprecated` with a default of
	// false; nothing read it, so deprecated schemas were listed regardless
	// (#2377). Apply it to the count as well, so `total` describes the same set
	// the page does — a count that disagrees with the rows is its own lie.
	// A mistyped value is refused, matching REST and the resource (#24).
	includeDeprecated, err := boolToolArg(args, "include_deprecated")
	if err != nil {
		return nil, err
	}

	var rows []struct {
		ID          string `bun:"id"`
		Name        string `bun:"name"`
		Version     string `bun:"version"`
		Description string `bun:"description"`
		ProjectID   string `bun:"project_id"`
		Source      string `bun:"source"`
		CreatedAt   string `bun:"created_at"`
		UpdatedAt   string `bun:"updated_at"`
	}

	query := s.db.NewSelect().
		TableExpr("kb.graph_schemas").
		Column("id", "name", "version", "description", "project_id", "source", "created_at", "updated_at").
		Where("project_id = ?", projectID)

	if search != "" {
		query = query.Where("name ILIKE ? OR description ILIKE ?", "%"+search+"%", "%"+search+"%")
	}
	if !includeDeprecated {
		query = query.Where("deprecated_at IS NULL")
	}

	query = query.Order("updated_at DESC").Limit(limit).Offset(offset)

	err = query.Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("list schemas: %w", err)
	}

	schemas := make([]SchemaInfo, len(rows))
	for i, r := range rows {
		schemas[i] = SchemaInfo{
			ID:          r.ID,
			Name:        r.Name,
			Version:     r.Version,
			Description: r.Description,
			Visibility:  "project",
			ProjectID:   r.ProjectID,
			Source:      r.Source,
			CreatedAt:   r.CreatedAt,
			UpdatedAt:   r.UpdatedAt,
		}
	}

	// Get total count
	var total int
	countQuery := s.db.NewSelect().
		TableExpr("kb.graph_schemas").
		Where("project_id = ?", projectID)
	if search != "" {
		countQuery = countQuery.Where("name ILIKE ? OR description ILIKE ?", "%"+search+"%", "%"+search+"%")
	}
	if !includeDeprecated {
		countQuery = countQuery.Where("deprecated_at IS NULL")
	}
	err = countQuery.ColumnExpr("COUNT(*)").Scan(ctx, &total)
	if err != nil {
		s.log.Warn("failed to count schemas", logger.Error(err))
		total = len(schemas)
	}

	result := map[string]any{
		"project_id": projectID,
		"schemas":    schemas,
		"total":      total,
		"limit":      limit,
		"offset":     offset,
	}
	return s.wrapResult(result)
}

func (s *Service) executeGetSchema(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	schemaID, _ := args["schema_id"].(string)
	if schemaID == "" {
		return nil, toolArgErrorf("schema_id is required")
	}

	scope := TypeScopeFromContext(ctx)

	var schema SchemaInfo
	err := s.db.NewRaw(`
		SELECT id, name, version, description, COALESCE(author, '') AS author, project_id, source,
		       ui_configs, extraction_prompts, created_at, updated_at
		FROM kb.graph_schemas
		WHERE id = ? AND (project_id = ? OR source = 'builtin')
	`, schemaID, projectID).Scan(ctx, &schema)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, apperror.NewInternal("An internal error occurred",
				fmt.Errorf("load schema %q: %w", schemaID, err))
		}
		return nil, notFoundf("schema_not_found", "schema not found: %s", schemaID)
	}

	// Get object types
	type objectTypeRow struct {
		TypeName      string         `bun:"type_name"`
		TypeSchema    map[string]any `bun:"json_schema,type:jsonb"`
		SchemaID      string         `bun:"schema_id"`
		SchemaName    string         `bun:"schema_name"`
		SchemaVersion string         `bun:"schema_version"`
	}

	var objRows []objectTypeRow
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := database.SetRLSContext(ctx, tx, projectID); err != nil {
			return err
		}

		return tx.NewRaw(`
			SELECT por.type_name, por.json_schema, por.schema_id, gs.name AS schema_name, gs.version AS schema_version
			FROM kb.project_object_schema_registry por
			JOIN kb.project_schemas ps ON por.schema_id = ps.schema_id AND ps.project_id = por.project_id
			JOIN kb.graph_schemas gs ON por.schema_id = gs.id
			WHERE por.schema_id = ? AND ps.removed_at IS NULL AND por.superseded_at IS NULL
			ORDER BY por.type_name
		`, schemaID).Scan(ctx, &objRows)
	})
	if err != nil {
		s.log.Warn("failed to query object types", logger.Error(err))
	}

	objectTypes := make([]map[string]any, 0, len(objRows))
	for _, r := range objRows {
		if !scope.AllowsObject(r.TypeName) {
			continue
		}
		objType := map[string]any{
			"type_name":      r.TypeName,
			"type_schema":    r.TypeSchema,
			"schema_id":      r.SchemaID,
			"schema_name":    r.SchemaName,
			"schema_version": r.SchemaVersion,
		}
		objectTypes = append(objectTypes, objType)
	}

	// Get relationship types
	type relTypeRow struct {
		TypeName      string `bun:"type_name"`
		SchemaID      string `bun:"schema_id"`
		SchemaName    string `bun:"schema_name"`
		SchemaVersion string `bun:"schema_version"`
	}

	var relRows []relTypeRow
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := database.SetRLSContext(ctx, tx, projectID); err != nil {
			return err
		}

		return tx.NewRaw(`
			SELECT per.type_name, per.schema_id, gs.name AS schema_name, gs.version AS schema_version
			FROM kb.project_edge_schema_registry per
			JOIN kb.project_schemas ps ON per.schema_id = ps.schema_id AND ps.project_id = per.project_id
			JOIN kb.graph_schemas gs ON per.schema_id = gs.id
			WHERE per.schema_id = ? AND ps.removed_at IS NULL
			  AND per.superseded_at IS NULL
			ORDER BY per.type_name
		`, schemaID).Scan(ctx, &relRows)
	})
	if err != nil {
		s.log.Warn("failed to query relationship types", logger.Error(err))
	}

	relTypes := make([]map[string]any, 0, len(relRows))
	for _, r := range relRows {
		if !scope.AllowsRelationship(r.TypeName) {
			continue
		}
		relType := map[string]any{
			"type_name":      r.TypeName,
			"schema_id":      r.SchemaID,
			"schema_name":    r.SchemaName,
			"schema_version": r.SchemaVersion,
		}
		relTypes = append(relTypes, relType)
	}

	result := map[string]any{
		"project_id":         projectID,
		"schema":             schema,
		"object_types":       objectTypes,
		"relationship_types": relTypes,
	}
	return s.wrapResult(result)
}

func (s *Service) executeGetAvailableTemplates(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	packs, err := s.schemasSvc.GetAvailablePacks(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("get available templates: %w", err)
	}
	result := map[string]any{
		"project_id": projectID,
		"templates":  packs,
		"total":      len(packs),
	}
	return s.wrapResult(result)
}

func (s *Service) executeGetInstalledTemplates(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}

	type installedRow struct {
		ID            string     `bun:"id"`
		SchemaID      string     `bun:"schema_id"`
		Active        bool       `bun:"active"`
		InstalledAt   time.Time  `bun:"installed_at"`
		RemovedAt     *time.Time `bun:"removed_at"`
		SchemaName    string     `bun:"schema_name"`
		SchemaVersion string     `bun:"schema_version"`
	}

	var rows []installedRow
	err = s.db.NewRaw(`
		SELECT
			ps.id,
			ps.schema_id,
			ps.active,
			ps.installed_at,
			ps.removed_at,
			gs.name AS schema_name,
			gs.version AS schema_version
		FROM kb.project_schemas ps
		JOIN kb.graph_schemas gs ON ps.schema_id = gs.id
		WHERE ps.project_id = ? AND ps.removed_at IS NULL AND ps.active = true
		ORDER BY ps.installed_at DESC
	`, projectUUID).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("get installed templates: %w", err)
	}

	type templatesRow struct {
		ID      string `bun:"id"`
		Name    string `bun:"name"`
		Version string `bun:"version"`
		Source  string `bun:"source"`
	}

	var templates []templatesRow
	err = s.db.NewRaw(`
		SELECT id, name, version, source
		FROM kb.graph_schemas
		WHERE id IN (SELECT schema_id FROM kb.project_schemas WHERE project_id = ? AND removed_at IS NULL)
		ORDER BY name
	`, projectUUID).Scan(ctx, &templates)
	if err != nil {
		s.log.Warn("failed to query template info", logger.Error(err))
	}
	if templates == nil {
		templates = []templatesRow{}
	}

	type installedInfo struct {
		ID            string  `bun:"id"`
		SchemaID      string  `bun:"schema_id"`
		Active        bool    `bun:"active"`
		InstalledAt   string  `bun:"installed_at"`
		RemovedAt     *string `bun:"removed_at"`
		SchemaName    string  `bun:"schema_name"`
		SchemaVersion string  `bun:"schema_version"`
	}

	installed := make([]installedInfo, len(rows))
	for i, r := range rows {
		info := installedInfo{
			ID:            r.ID,
			SchemaID:      r.SchemaID,
			Active:        r.Active,
			InstalledAt:   r.InstalledAt.Format(time.RFC3339),
			SchemaName:    r.SchemaName,
			SchemaVersion: r.SchemaVersion,
		}
		if r.RemovedAt != nil {
			s := r.RemovedAt.Format(time.RFC3339)
			info.RemovedAt = &s
		}
		installed[i] = info
	}

	result := map[string]any{
		"project_id": projectID,
		"installed":  installed,
		"total":      len(installed),
		"templates":  templates,
	}
	return s.wrapResult(result)
}

func (s *Service) executeSchemaPackClaims(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if projectID == "" {
		return nil, toolArgErrorf("project context required")
	}
	if s.schemasSvc == nil {
		return nil, fmt.Errorf("schemas service not available")
	}

	claims, err := s.schemasSvc.ListPackClaims(ctx, projectID)
	if err != nil {
		return nil, fmt.Errorf("list schema pack claims: %w", err)
	}

	result := map[string]any{
		"project_id": projectID,
		"claims":     claims,
		"total":      len(claims),
	}
	return s.wrapResult(result)
}

func (s *Service) executeAssignSchema(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if projectID == "" {
		return nil, toolArgErrorf("project context required")
	}
	if _, err := uuid.Parse(projectID); err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}

	schemaID, _ := args["schema_id"].(string)
	if schemaID == "" {
		return nil, toolArgErrorf("schema_id is required")
	}

	force, err := boolToolArg(args, "force")
	if err != nil {
		return nil, err
	}

	if s.schemasSvc == nil {
		return nil, fmt.Errorf("schemas service not available")
	}

	var userID string
	if u := auth.UserFromContext(ctx); u != nil {
		userID = u.ID
	}

	// Delegate to the schemas service (issue #1041): the REST AssignPack handler
	// and this MCP tool share the same service boundary, so project scoping and
	// type registration cannot drift from the domain. AssignVisiblePack is the
	// fail-closed visibility seam: it refuses a schema the caller's project
	// cannot see (foreign or NULL-project non-builtin) with 404 (issue #1114).
	result, err := s.schemasSvc.AssignVisiblePack(ctx, projectID, userID, &schemas.AssignPackRequest{
		SchemaID: schemaID,
		Force:    force,
	})
	if err != nil {
		return nil, err
	}

	msg := fmt.Sprintf("Schema \"%s\" assigned successfully.", result.SchemaName)
	if result.MigrationStatus != "" {
		msg += fmt.Sprintf(" Migration status: %s", result.MigrationStatus)
	}
	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: msg}},
	}, nil
}

func (s *Service) executeUpdateTemplateAssignment(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if projectID == "" {
		return nil, toolArgErrorf("project context required")
	}
	if _, err := uuid.Parse(projectID); err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}

	schemaID, _ := args["schema_id"].(string)
	if schemaID == "" {
		return nil, toolArgErrorf("schema_id is required")
	}

	active, err := boolToolArg(args, "active")
	if err != nil {
		return nil, err
	}

	if s.schemasSvc == nil {
		return nil, fmt.Errorf("schemas service not available")
	}

	// Delegate to the schemas service (issue #1041): the REST UpdateAssignment
	// handler and this MCP tool share the same service boundary.
	if err := s.schemasSvc.UpdateAssignmentBySchemaID(ctx, projectID, schemaID, active); err != nil {
		return nil, err
	}

	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("Template assignment updated. Active: %v", active)}},
	}, nil
}

func (s *Service) executeUninstallSchema(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if projectID == "" {
		return nil, toolArgErrorf("project context required")
	}
	if _, err := uuid.Parse(projectID); err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}

	schemaID, _ := args["schema_id"].(string)
	if schemaID == "" {
		return nil, toolArgErrorf("schema_id is required")
	}

	if s.schemasSvc == nil {
		return nil, fmt.Errorf("schemas service not available")
	}

	// Delegate to the schemas service (issue #1041): the REST DeleteAssignment
	// handler and this MCP tool share the same service boundary.
	if err := s.schemasSvc.DeleteAssignmentBySchemaID(ctx, projectID, schemaID); err != nil {
		return nil, err
	}

	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: "Schema uninstalled successfully."}},
	}, nil
}

// optionalJSONObject reads an object-typed tool argument as JSON for a jsonb
// column. An absent or null argument becomes "{}" rather than NULL: the three
// columns it feeds are NOT NULL with an empty-object default, and a caller who
// omits the knob should get the same row as a caller who passes {}.
func optionalJSONObject(args map[string]any, key string) (json.RawMessage, error) {
	if len(args) == 0 || args[key] == nil {
		return json.RawMessage("{}"), nil
	}
	m, ok := args[key].(map[string]any)
	if !ok {
		return nil, toolArgErrorf("%s must be an object, got %T", key, args[key])
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, toolArgErrorf("invalid %s: %w", key, err)
	}
	return raw, nil
}

func (s *Service) executeCreateSchema(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}

	name, _ := args["name"].(string)
	if name == "" {
		return nil, toolArgErrorf("name is required")
	}

	version, _ := args["version"].(string)
	if version == "" {
		version = "1.0.0"
	}

	description, _ := args["description"].(string)

	// author, ui_configs and extraction_prompts are all columns on
	// kb.graph_schemas and all were documented on this tool while nothing wrote
	// them (#2377): a caller set icons and extraction prompts, the call
	// succeeded, and schema-get came back without them.
	author, _ := args["author"].(string)

	uiConfigsJSON, err := optionalJSONObject(args, "ui_configs")
	if err != nil {
		return nil, err
	}
	extractionPromptsJSON, err := optionalJSONObject(args, "extraction_prompts")
	if err != nil {
		return nil, err
	}

	// Parse object types — support both legacy string form and map form from LLM
	var objectTypes []map[string]any
	if objTypesJSON, ok := args["object_types"].(string); ok && objTypesJSON != "" {
		if err := json.Unmarshal([]byte(objTypesJSON), &objectTypes); err != nil {
			return nil, toolArgErrorf("invalid object_types JSON: %w", err)
		}
	} else if objTypesMap, ok := args["object_type_schemas"].(map[string]any); ok {
		// LLM passes {"type_name": {schema...}, ...}
		for typeName, schema := range objTypesMap {
			entry, _ := schema.(map[string]any)
			if entry == nil {
				entry = map[string]any{}
			}
			entry["type_name"] = typeName
			objectTypes = append(objectTypes, entry)
		}
	}

	// Parse relationship types — support both legacy string form and map form from LLM
	var relTypes []map[string]any
	if relTypesJSON, ok := args["relationship_types"].(string); ok && relTypesJSON != "" {
		if err := json.Unmarshal([]byte(relTypesJSON), &relTypes); err != nil {
			return nil, toolArgErrorf("invalid relationship_types JSON: %w", err)
		}
	} else if relTypesMap, ok := args["relationship_type_schemas"].(map[string]any); ok {
		for typeName, schema := range relTypesMap {
			entry, _ := schema.(map[string]any)
			if entry == nil {
				entry = map[string]any{}
			}
			entry["type_name"] = typeName
			relTypes = append(relTypes, entry)
		}
	}

	// Build jsonb representations for graph_schemas columns (required NOT NULL)
	objTypeSchemasMap := map[string]any{}
	for _, ot := range objectTypes {
		typeName, _ := ot["type_name"].(string)
		if typeName != "" {
			objTypeSchemasMap[typeName] = ot
		}
	}
	relTypeSchemasMap := map[string]any{}
	for _, rt := range relTypes {
		typeName, _ := rt["type_name"].(string)
		if typeName != "" {
			relTypeSchemasMap[typeName] = rt
		}
	}
	// The REST handler in front of CreatePack rejects an empty definition set,
	// and this tool advertises object_type_schemas as required, but nothing
	// enforced it on the MCP path: a call with no usable object types installed
	// an empty pack that could never validate anything (#811).
	if len(objTypeSchemasMap) == 0 {
		return nil, apperror.ErrBadRequest.WithMessage("object_type_schemas is required")
	}

	// The object types as the tree writer sees them. Read before the definitions
	// are serialised: a definition that spells its parent `parent_type` is
	// normalised to the canonical `parent`, so the stored pack carries the same
	// edge the registry row is about to carry.
	typeWrites := make([]schemas.TypeNode, 0, len(objectTypes))
	for _, ot := range objectTypes {
		node, nodeErr := createSchemaTypeNode(ot)
		if nodeErr != nil {
			return nil, nodeErr
		}
		if node.Name != "" {
			typeWrites = append(typeWrites, node)
		}
	}

	objTypeSchemasJSON, _ := json.Marshal(objTypeSchemasMap)
	relTypeSchemasJSON, _ := json.Marshal(relTypeSchemasMap)

	// Validate the definitions fail-closed before writing anything. This tool
	// inserts kb.graph_schemas and the registry rows directly, bypassing
	// CreatePack/UpdatePack where the pack-definition guard otherwise lives, so
	// it must run that same shared guard rather than a partial copy: a bare
	// scalar `items` (#726) and a malformed scopeKey declaration (#1177) both
	// installed silently through this path otherwise (#811).
	objSchemaRaws := make(map[string]json.RawMessage, len(objTypeSchemasMap))
	for typeName, ot := range objTypeSchemasMap {
		raw, mErr := json.Marshal(ot)
		if mErr != nil {
			return nil, fmt.Errorf("marshal object type %s: %w", typeName, mErr)
		}
		objSchemaRaws[typeName] = raw
	}
	relSchemaRaws := make(map[string]json.RawMessage, len(relTypeSchemasMap))
	for typeName, rt := range relTypeSchemasMap {
		raw, mErr := json.Marshal(rt)
		if mErr != nil {
			return nil, fmt.Errorf("marshal relationship type %s: %w", typeName, mErr)
		}
		relSchemaRaws[typeName] = raw
	}
	if err := schemas.ValidatePackDefinitionMap(objSchemaRaws, relSchemaRaws); err != nil {
		return nil, err
	}

	// Create schema. adoptedTypes collects the requested spellings whose live
	// row was a structural projection the transaction adopted, so the result can
	// say which types the pack now defines rather than merely derives.
	var schemaID string
	var adoptedTypes []string
	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := database.SetRLSContext(ctx, tx, projectID); err != nil {
			return err
		}

		// Validate the declared hierarchy and project the catalogue chain above
		// every parent, in this transaction and under the same tree lock the
		// HTTP type endpoints take (#1301). Before this, the registry rows below
		// were inserted with no parent_type, so every type this tool created was
		// unparented until the next startup reconciliation repaired it.
		registry, err := s.schemaRegistry()
		if err != nil {
			return err
		}
		batch, err := registry.PrepareTypeBatch(ctx, tx, projectID, typeWrites)
		if err != nil {
			return err
		}

		// Insert schema
		var createdSchema struct {
			ID string `bun:"id"`
		}
		err = tx.NewRaw(`
			INSERT INTO kb.graph_schemas (id, project_id, name, version, description, author, ui_configs, extraction_prompts, source, object_type_schemas, relationship_type_schemas)
			VALUES (gen_random_uuid(), ?, ?, ?, ?, NULLIF(?, ''), ?::jsonb, ?::jsonb, 'custom', ?::jsonb, ?::jsonb)
			RETURNING id
		`, projectUUID, name, version, description, author, string(uiConfigsJSON), string(extractionPromptsJSON), string(objTypeSchemasJSON), string(relTypeSchemasJSON)).Scan(ctx, &createdSchema)
		if err != nil {
			return fmt.Errorf("create schema: %w", err)
		}
		schemaID = createdSchema.ID

		// Insert object types, with the parent the validator resolved. A type
		// with no declared parent was defaulted to the reserved root, which is
		// where the read path would have shown it anyway; a declared parent is
		// stored, and a catalogue ancestor was projected above it.
		//
		// A name the project holds only as a structural projection is adopted:
		// the projection row is rewritten with this pack's definition, the
		// projected marker is cleared and the stored parent edge is kept (D14).
		// The registry holds one live row per folded name, so inserting a second
		// row is impossible; before this rule the tool refused the pack instead.
		adoptedWrites := make(map[string]bool, len(batch.Adopted))
		for _, adoptedName := range batch.Adopted {
			adoptedWrites[strings.ToLower(adoptedName)] = true
		}
		for _, prepared := range batch.Writes {
			ot, _ := objTypeSchemasMap[prepared.Name].(map[string]any)
			typeSchemaJSON, mErr := json.Marshal(ot)
			if mErr != nil {
				return fmt.Errorf("marshal object type %s: %w", prepared.Name, mErr)
			}
			if adoptedWrites[strings.ToLower(prepared.Name)] {
				res, err := tx.NewRaw(`
					UPDATE kb.project_object_schema_registry
					SET schema_id = ?, source = 'custom', json_schema = ?::jsonb,
					    projected = false, enabled = true, updated_at = now()
					WHERE project_id = ? AND lower(type_name) = lower(?)
					  AND projected AND superseded_at IS NULL
				`, schemaID, string(typeSchemaJSON), projectUUID, prepared.Name).Exec(ctx)
				if err != nil {
					return fmt.Errorf("adopt projected object type %s: %w", prepared.Name, err)
				}
				n, rowsErr := res.RowsAffected()
				if rowsErr != nil {
					return fmt.Errorf("adopt projected object type %s: %w", prepared.Name, rowsErr)
				}
				if n != 1 {
					return fmt.Errorf("adopt projected object type %s: expected to rewrite one projected row, rewrote %d", prepared.Name, n)
				}
				adoptedTypes = append(adoptedTypes, prepared.Name)
				continue
			}
			var parent any
			if prepared.Parent != "" {
				parent = prepared.Parent
			}
			_, err := tx.NewRaw(`
				INSERT INTO kb.project_object_schema_registry (project_id, schema_id, type_name, source, parent_type, json_schema)
				VALUES (?, ?, ?, 'custom', ?, ?::jsonb)
			`, projectUUID, schemaID, prepared.Name, parent, string(typeSchemaJSON)).Exec(ctx)
			if err != nil {
				return fmt.Errorf("insert object type %s: %w", prepared.Name, err)
			}
		}

		// Insert relationship types
		for _, rt := range relTypes {
			typeName, _ := rt["type_name"].(string)
			if typeName != "" {
				relSchemaJSON, _ := json.Marshal(rt)
				_, err := tx.NewRaw(`
					INSERT INTO kb.project_edge_schema_registry (project_id, schema_id, type_name, json_schema)
					VALUES (?, ?, ?, ?::jsonb)
				`, projectUUID, schemaID, typeName, string(relSchemaJSON)).Exec(ctx)
				if err != nil {
					return fmt.Errorf("insert relationship type %s: %w", typeName, err)
				}
			}
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	text := fmt.Sprintf("Schema \"%s\" created successfully with ID: %s", name, schemaID)
	if len(adoptedTypes) > 0 {
		text += fmt.Sprintf(" Adopted the projected object type(s): %s.", strings.Join(adoptedTypes, ", "))
	}
	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: text}},
	}, nil
}

// createSchemaTypeNode reads the tree-relevant half of one object-type
// definition and normalises how the definition spells its parent.
//
// `parent` is the canonical field: it is what pack installation parses and what
// the compiled-types DTO exposes. `parent_type` is accepted as an alias — the
// registry column and the report that filed #1301 name the edge that way — and
// is rewritten to `parent` in the definition, so a later read of the stored pack
// (compiled types, a reinstall) sees the same hierarchy the registry row does.
func createSchemaTypeNode(definition map[string]any) (schemas.TypeNode, error) {
	name, _ := definition["type_name"].(string)
	raw, err := json.Marshal(definition)
	if err != nil {
		return schemas.TypeNode{}, toolArgErrorf("invalid object type %q definition: %w", name, err)
	}
	var def struct {
		TypeName   string                     `json:"type_name"`
		Parent     string                     `json:"parent"`
		ParentType string                     `json:"parent_type"`
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if err := json.Unmarshal(raw, &def); err != nil {
		return schemas.TypeNode{}, toolArgErrorf("invalid object type %q definition: %w", name, err)
	}
	parent := strings.TrimSpace(def.Parent)
	if parent == "" {
		if parent = strings.TrimSpace(def.ParentType); parent != "" {
			definition["parent"] = parent
		}
	}
	return schemas.TypeNode{
		Name:       def.TypeName,
		Parent:     parent,
		Properties: def.Properties,
		Required:   def.Required,
	}, nil
}

// schemaRegistry returns the registry write path schema-create shares with the
// HTTP type endpoints. A Service built without the injected dependency resolves
// it lazily from its DB and the shipped catalogue, so the tool cannot fall back
// to the unvalidated insert this issue fixed.
func (s *Service) schemaRegistry() (*schemaregistry.Repository, error) {
	s.schemaRegistryOnce.Do(func() {
		if s.schemaRegistryRepo != nil {
			return
		}
		if s.db == nil {
			s.schemaRegistryErr = fmt.Errorf("schema registry unavailable: no database")
			return
		}
		catalogue, err := schemaregistry.NewShippedCatalogue()
		if err != nil {
			s.schemaRegistryErr = fmt.Errorf("load the shipped catalogue: %w", err)
			return
		}
		s.schemaRegistryRepo = schemaregistry.NewRepository(s.db, catalogue)
	})
	if s.schemaRegistryErr != nil {
		return nil, s.schemaRegistryErr
	}
	return s.schemaRegistryRepo, nil
}

func (s *Service) executeDeleteSchema(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if projectID == "" {
		return nil, toolArgErrorf("project context required")
	}
	if _, err := uuid.Parse(projectID); err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}

	packID, _ := args["schema_id"].(string)
	if packID == "" {
		return nil, toolArgErrorf("schema_id is required")
	}

	if s.schemasSvc == nil {
		return nil, fmt.Errorf("schemas service not available")
	}

	// Delegate to the schemas service (issue #1041): the REST DeletePack handler
	// and this MCP tool share the same service boundary. DeletePack scopes the
	// delete to the caller's project and refuses a schema installed anywhere.
	if err := s.schemasSvc.DeletePack(ctx, packID, projectID); err != nil {
		return nil, err
	}

	result := DeleteSchemaResult{
		Success:  true,
		SchemaID: packID,
		Message:  "Schema deleted successfully",
	}
	return s.wrapResult(result)
}

func (s *Service) executePreviewSchemaMigration(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	fromVersion, _ := args["from_version"].(string)
	toVersion, _ := args["to_version"].(string)
	sampleSize := 10
	if size, ok := args["sample_size"].(float64); ok {
		sampleSize = int(size)
	}

	if fromVersion == "" || toVersion == "" {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: "Error: from_version and to_version are required"}},
		}, toolArgErrorf("from_version and to_version are required")
	}

	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("Invalid project ID: %v", err)}},
		}, err
	}

	var objects []graph.GraphObject
	err = s.db.NewSelect().
		Model(&objects).
		Where("project_id = ?", projectUUID).
		Where("schema_version = ?", fromVersion).
		Limit(sampleSize).
		Scan(ctx)

	if err != nil {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: "Database error: " + apperror.PublicMessage(err)}},
		}, err
	}

	if len(objects) == 0 {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("No objects found with schema version %s", fromVersion)}},
		}, nil
	}

	output := fmt.Sprintf("Migration Preview: %s → %s (analyzing %d objects)\n\n", fromVersion, toVersion, len(objects))
	output += "⚠️  NOTE: This is a simplified preview. For full risk assessment, use the CLI:\n"
	output += fmt.Sprintf("  ./bin/migrate-schema -project %s -from %s -to %s\n\n", projectID, fromVersion, toVersion)
	output += fmt.Sprintf("Sample: Found %d objects with version %s\n", len(objects), fromVersion)
	output += "\n=== Next Steps ===\n"
	output += "1. Run CLI with -dry-run=true for detailed risk analysis\n"
	output += "2. Review dropped fields, type coercions, and validation errors\n"
	output += "3. If safe/cautious: Execute migration\n"
	output += "4. If risky/dangerous: Use --force or --confirm-data-loss flags\n\n"
	output += "CLI Commands:\n"
	output += fmt.Sprintf("  # Dry-run (safe, shows detailed analysis)\n")
	output += fmt.Sprintf("  ./bin/migrate-schema -project %s -from %s -to %s\n\n", projectID, fromVersion, toVersion)
	output += fmt.Sprintf("  # Execute (if safe)\n")
	output += fmt.Sprintf("  ./bin/migrate-schema -project %s -from %s -to %s -dry-run=false\n", projectID, fromVersion, toVersion)

	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: output}},
	}, nil
}

func (s *Service) executeListMigrationArchives(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	limit := 20
	if l, ok := args["limit"].(float64); ok {
		limit = int(l)
	}
	offset := 0
	if o, ok := args["offset"].(float64); ok {
		offset = int(o)
	}

	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("Invalid project ID: %v", err)}},
		}, err
	}

	var objects []graph.GraphObject
	scope := TypeScopeFromContext(ctx)
	q := s.db.NewSelect().
		Model(&objects).
		Where("project_id = ?", projectUUID).
		Where("migration_archive IS NOT NULL").
		Where("jsonb_array_length(migration_archive) > 0")
	if scope.HasObjectRestriction() {
		q = q.Where("type IN (?)", bun.In(scope.ObjectTypes()))
	}
	err = q.Limit(limit).
		Offset(offset).
		Scan(ctx)

	if err != nil {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: "Database error: " + apperror.PublicMessage(err)}},
		}, err
	}

	if len(objects) == 0 {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: "No objects found with migration archives"}},
		}, nil
	}

	output := fmt.Sprintf("Found %d objects with migration archives:\n\n", len(objects))
	for _, obj := range objects {
		archiveCount := len(obj.MigrationArchive)
		output += fmt.Sprintf("Object: %s\n", obj.ID)
		output += fmt.Sprintf("  Name: %s\n", graphObjectName(obj.Name))
		output += fmt.Sprintf("  Type: %s\n", obj.Type)
		if obj.SchemaVersion != nil {
			output += fmt.Sprintf("  Current Version: %s\n", *obj.SchemaVersion)
		}
		output += fmt.Sprintf("  Archive Entries: %d\n", archiveCount)

		if archiveCount > 0 && len(obj.MigrationArchive) > 0 {
			latestArchive := obj.MigrationArchive[len(obj.MigrationArchive)-1]
			if fromVer, ok := latestArchive["from_version"].(string); ok {
				if toVer, ok := latestArchive["to_version"].(string); ok {
					output += fmt.Sprintf("  Latest Migration: %s → %s\n", fromVer, toVer)
				}
			}
		}
		output += "\n"
	}

	output += fmt.Sprintf("\nShowing %d-%d of available results\n", offset+1, offset+len(objects))
	output += "\nTo see detailed archive for a specific object, use: get_migration_archive\n"

	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: output}},
	}, nil
}

func (s *Service) executeGetMigrationArchive(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	objectIDStr, _ := args["object_id"].(string)
	if objectIDStr == "" {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: "Error: object_id is required"}},
		}, toolArgErrorf("object_id is required")
	}

	objectID, err := uuid.Parse(objectIDStr)
	if err != nil {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("Invalid object_id: %v", err)}},
		}, err
	}

	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("Invalid project ID: %v", err)}},
		}, err
	}

	var obj graph.GraphObject
	err = s.db.NewSelect().
		Model(&obj).
		Where("id = ?", objectID).
		Where("project_id = ?", projectUUID).
		Scan(ctx)

	if err != nil {
		// A miss is the client's mistake, not a server fault: bun reports it as
		// sql.ErrNoRows, and collapsing it with PublicMessage would read "Object
		// not found: An internal error occurred", which tells the caller to
		// retry rather than to correct the id.
		if errors.Is(err, sql.ErrNoRows) {
			return &ToolResult{
				Content: []ContentBlock{{Type: "text", Text: fmt.Sprintf("Object not found: %s", objectID)}},
			}, err
		}
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: "Failed to load object: " + apperror.PublicMessage(err)}},
		}, err
	}

	scope := TypeScopeFromContext(ctx)
	if !scope.AllowsObject(obj.Type) {
		// Deliberately generic: naming the excluded type would leak it back to a
		// scoped agent that guessed the object id (#1695).
		msg := fmt.Sprintf("object %s is outside this agent's permitted object types", obj.ID)
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: msg}},
		}, fmt.Errorf("%s", msg)
	}

	if len(obj.MigrationArchive) == 0 {
		return &ToolResult{
			Content: []ContentBlock{{Type: "text", Text: "No migration archive found for this object"}},
		}, nil
	}

	output := fmt.Sprintf("Migration Archive for Object: %s\n", obj.ID)
	output += fmt.Sprintf("Name: %s\n", graphObjectName(obj.Name))
	output += fmt.Sprintf("Type: %s\n", obj.Type)
	if obj.SchemaVersion != nil {
		output += fmt.Sprintf("Current Version: %s\n\n", *obj.SchemaVersion)
	}

	output += fmt.Sprintf("Total Archive Entries: %d\n\n", len(obj.MigrationArchive))

	for i, entry := range obj.MigrationArchive {
		output += fmt.Sprintf("=== Archive Entry %d ===\n", i+1)
		if fromVer, ok := entry["from_version"].(string); ok {
			output += fmt.Sprintf("From Version: %s\n", fromVer)
		}
		if toVer, ok := entry["to_version"].(string); ok {
			output += fmt.Sprintf("To Version: %s\n", toVer)
		}
		if timestamp, ok := entry["timestamp"].(string); ok {
			output += fmt.Sprintf("Timestamp: %s\n", timestamp)
		}

		if droppedData, ok := entry["dropped_data"].(map[string]interface{}); ok {
			output += fmt.Sprintf("Dropped Fields (%d):\n", len(droppedData))
			for field, value := range droppedData {
				valueJSON, _ := json.Marshal(value)
				output += fmt.Sprintf("  - %s: %s\n", field, string(valueJSON))
			}
		}
		output += "\n"
	}

	output += "=== Rollback Instructions ===\n"
	output += "To restore dropped fields from a specific migration, use the CLI:\n\n"
	if len(obj.MigrationArchive) > 0 {
		latestArchive := obj.MigrationArchive[len(obj.MigrationArchive)-1]
		if toVer, ok := latestArchive["to_version"].(string); ok {
			output += fmt.Sprintf("  # Dry-run rollback (preview)\n")
			output += fmt.Sprintf("  ./bin/migrate-schema -project %s --rollback --rollback-version %s\n\n", projectID, toVer)
			output += fmt.Sprintf("  # Execute rollback\n")
			output += fmt.Sprintf("  ./bin/migrate-schema -project %s --rollback --rollback-version %s -dry-run=false\n", projectID, toVer)
		}
	}

	return &ToolResult{
		Content: []ContentBlock{{Type: "text", Text: output}},
	}, nil
}

func (s *Service) executeSchemaHistory(ctx context.Context, projectID string) (*ToolResult, error) {
	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}

	type historyRow struct {
		ID          string     `bun:"id"`
		SchemaID    string     `bun:"schema_id"`
		Name        string     `bun:"name"`
		Version     string     `bun:"version"`
		Active      bool       `bun:"active"`
		InstalledAt time.Time  `bun:"installed_at"`
		RemovedAt   *time.Time `bun:"removed_at"`
	}

	var rows []historyRow
	err = s.db.NewRaw(`
		SELECT
			ptp.id,
			ptp.schema_id,
			gs.name,
			gs.version,
			ptp.active,
			ptp.installed_at,
			ptp.removed_at
		FROM kb.project_schemas ptp
		JOIN kb.graph_schemas gs ON ptp.schema_id = gs.id
		WHERE ptp.project_id = ?
		ORDER BY ptp.installed_at DESC
	`, projectUUID).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("schema history: %w", err)
	}

	type historyItem struct {
		ID          string  `json:"id"`
		SchemaID    string  `json:"schema_id"`
		Name        string  `json:"name"`
		Version     string  `json:"version"`
		Active      bool    `json:"active"`
		InstalledAt string  `json:"installed_at"`
		RemovedAt   *string `json:"removed_at,omitempty"`
		Status      string  `json:"status"`
	}

	items := make([]historyItem, len(rows))
	for i, r := range rows {
		item := historyItem{
			ID:          r.ID,
			SchemaID:    r.SchemaID,
			Name:        r.Name,
			Version:     r.Version,
			Active:      r.Active,
			InstalledAt: r.InstalledAt.Format(time.RFC3339),
			Status:      "installed",
		}
		if r.RemovedAt != nil {
			s := r.RemovedAt.Format(time.RFC3339)
			item.RemovedAt = &s
			item.Status = "uninstalled"
		}
		items[i] = item
	}

	result := map[string]any{
		"project_id": projectID,
		"history":    items,
		"total":      len(items),
	}
	return s.wrapResult(result)
}

func (s *Service) executeSchemaCompiledTypes(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	projectUUID, err := uuid.Parse(projectID)
	if err != nil {
		return nil, toolArgErrorf("invalid project_id: %w", err)
	}

	scope := TypeScopeFromContext(ctx)

	verbose, err := boolToolArg(args, "verbose")
	if err != nil {
		return nil, err
	}

	type objectTypeRow struct {
		TypeName      string         `bun:"type_name"`
		TypeSchema    map[string]any `bun:"json_schema,type:jsonb"`
		SchemaID      string         `bun:"schema_id"`
		SchemaName    string         `bun:"schema_name"`
		SchemaVersion string         `bun:"schema_version"`
	}

	type relTypeRow struct {
		TypeName      string `bun:"type_name"`
		SchemaID      string `bun:"schema_id"`
		SchemaName    string `bun:"schema_name"`
		SchemaVersion string `bun:"schema_version"`
	}

	var objRows []objectTypeRow
	var relRows []relTypeRow

	err = s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := database.SetRLSContext(ctx, tx, projectID); err != nil {
			return err
		}

		if err := tx.NewRaw(`
			SELECT
				por.type_name,
				por.json_schema,
				por.schema_id,
				gs.name  AS schema_name,
				gs.version AS schema_version
			FROM kb.project_object_schema_registry por
			JOIN kb.project_schemas ps ON por.schema_id = ps.schema_id AND ps.project_id = por.project_id
			JOIN kb.graph_schemas gs ON por.schema_id = gs.id
			WHERE por.project_id = ? AND ps.removed_at IS NULL AND por.superseded_at IS NULL
			ORDER BY por.type_name
		`, projectUUID).Scan(ctx, &objRows); err != nil {
			return err
		}

		return tx.NewRaw(`
			SELECT
				per.type_name,
				per.schema_id,
				gs.name    AS schema_name,
				gs.version AS schema_version
			FROM kb.project_edge_schema_registry per
			JOIN kb.project_schemas ps ON per.schema_id = ps.schema_id AND ps.project_id = per.project_id
			JOIN kb.graph_schemas gs ON per.schema_id = gs.id
			WHERE per.project_id = ? AND ps.removed_at IS NULL
			  AND per.superseded_at IS NULL
			ORDER BY per.type_name
		`, projectUUID).Scan(ctx, &relRows)
	})
	if err != nil {
		return nil, fmt.Errorf("compiled types: %w", err)
	}

	typeSchemaCount := make(map[string]int)
	for _, r := range objRows {
		typeSchemaCount[r.TypeName]++
	}

	type objectTypeOut struct {
		Name          string         `json:"name"`
		Description   string         `json:"description,omitempty"`
		Properties    map[string]any `json:"properties,omitempty"`
		SchemaID      string         `json:"schema_id,omitempty"`
		SchemaName    string         `json:"schema_name,omitempty"`
		SchemaVersion string         `json:"schema_version,omitempty"`
		Shadowed      bool           `json:"shadowed,omitempty"`
	}

	type relTypeOut struct {
		Name          string `json:"name"`
		SchemaID      string `json:"schema_id,omitempty"`
		SchemaName    string `json:"schema_name,omitempty"`
		SchemaVersion string `json:"schema_version,omitempty"`
	}

	objectTypes := make([]objectTypeOut, 0, len(objRows))
	seenObj := make(map[string]bool)
	for _, r := range objRows {
		if !scope.AllowsObject(r.TypeName) {
			continue
		}
		shadowed := typeSchemaCount[r.TypeName] > 1 && seenObj[r.TypeName]
		seenObj[r.TypeName] = true

		out := objectTypeOut{Name: r.TypeName}
		if desc, ok := r.TypeSchema["description"].(string); ok {
			out.Description = desc
		}
		if props, ok := r.TypeSchema["properties"].(map[string]any); ok {
			out.Properties = props
		}
		if verbose {
			out.SchemaID = r.SchemaID
			out.SchemaName = r.SchemaName
			out.SchemaVersion = r.SchemaVersion
			out.Shadowed = shadowed
		}
		objectTypes = append(objectTypes, out)
	}

	relTypes := make([]relTypeOut, 0, len(relRows))
	for _, r := range relRows {
		if !scope.AllowsRelationship(r.TypeName) {
			continue
		}
		out := relTypeOut{Name: r.TypeName}
		if verbose {
			out.SchemaID = r.SchemaID
			out.SchemaName = r.SchemaName
			out.SchemaVersion = r.SchemaVersion
		}
		relTypes = append(relTypes, out)
	}

	result := map[string]any{
		"project_id":         projectID,
		"object_types":       objectTypes,
		"relationship_types": relTypes,
		"total_object_types": len(objectTypes),
		"total_rel_types":    len(relTypes),
	}
	// The reserved root is implicit and never an installed object type, so it
	// stays out of object_types while its catalogue core (required "name",
	// optional description/url/same_as/identifier, plus open free properties) is
	// exposed separately for explicit Thing creation and specialisation.
	if root := schemas.CompiledRootTypeSchema(); root != nil {
		result["root"] = root
	}
	return s.wrapResult(result)
}

func (s *Service) executeSchemaMigratePreview(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	// Fail closed under any graph type scope: the migration plan embeds object
	// and relationship type names (added types, type/property renames,
	// per-type results) that cannot be faithfully scrubbed without producing an
	// incoherent plan, so a scoped agent must not receive it (#1695).
	if scope := TypeScopeFromContext(ctx); scope.HasObjectRestriction() || scope.HasRelationshipRestriction() {
		return nil, fmt.Errorf("schema-migrate-preview is unavailable when the agent has a graph type scope")
	}
	if s.schemasSvc == nil {
		return &ToolResult{Content: []ContentBlock{{Type: "text", Text: "schemas service not available"}}}, nil
	}

	fromSchemaID, _ := args["from_schema_id"].(string)
	toSchemaID, _ := args["to_schema_id"].(string)
	if fromSchemaID == "" || toSchemaID == "" {
		return nil, toolArgErrorf("from_schema_id and to_schema_id are required")
	}

	result, err := s.schemasSvc.PreviewSchemaMigration(ctx, projectID, &schemas.SchemaMigrationPreviewRequest{
		FromSchemaID: fromSchemaID,
		ToSchemaID:   toSchemaID,
	})
	if err != nil {
		return &ToolResult{Content: []ContentBlock{{Type: "text", Text: "preview failed: " + apperror.PublicMessage(err)}}}, err
	}

	return s.wrapResultCompact(result)
}

func (s *Service) executeSchemaMigrateExecute(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if s.schemasSvc == nil {
		return &ToolResult{Content: []ContentBlock{{Type: "text", Text: "schemas service not available"}}}, nil
	}

	fromSchemaID, _ := args["from_schema_id"].(string)
	toSchemaID, _ := args["to_schema_id"].(string)
	if fromSchemaID == "" || toSchemaID == "" {
		return nil, toolArgErrorf("from_schema_id and to_schema_id are required")
	}

	force, err := boolToolArg(args, "force")
	if err != nil {
		return nil, err
	}
	maxObjects := 0
	if mo, ok := args["max_objects"].(float64); ok {
		maxObjects = int(mo)
	}

	result, err := s.schemasSvc.ExecuteSchemaMigration(ctx, projectID, &schemas.SchemaMigrationExecuteRequest{
		FromSchemaID: fromSchemaID,
		ToSchemaID:   toSchemaID,
		Force:        force,
		MaxObjects:   maxObjects,
	})
	if err != nil {
		return &ToolResult{Content: []ContentBlock{{Type: "text", Text: "execute failed: " + apperror.PublicMessage(err)}}}, err
	}

	return s.wrapResultCompact(result)
}

func (s *Service) executeSchemaMigrateRollback(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if s.schemasSvc == nil {
		return &ToolResult{Content: []ContentBlock{{Type: "text", Text: "schemas service not available"}}}, nil
	}

	toVersion, _ := args["to_version"].(string)
	if toVersion == "" {
		return nil, toolArgErrorf("to_version is required")
	}
	restoreTypeRegistry, err := boolToolArg(args, "restore_type_registry")
	if err != nil {
		return nil, err
	}

	result, err := s.schemasSvc.RollbackSchemaMigration(ctx, projectID, &schemas.SchemaMigrationRollbackRequest{
		ToVersion:           toVersion,
		RestoreTypeRegistry: restoreTypeRegistry,
	})
	if err != nil {
		return &ToolResult{Content: []ContentBlock{{Type: "text", Text: "rollback failed: " + apperror.PublicMessage(err)}}}, err
	}

	return s.wrapResultCompact(result)
}

func (s *Service) executeSchemaMigrateCommit(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if s.schemasSvc == nil {
		return &ToolResult{Content: []ContentBlock{{Type: "text", Text: "schemas service not available"}}}, nil
	}

	throughVersion, _ := args["through_version"].(string)
	if throughVersion == "" {
		return nil, toolArgErrorf("through_version is required")
	}

	result, err := s.schemasSvc.CommitMigrationArchive(ctx, projectID, &schemas.CommitMigrationArchiveRequest{
		ThroughVersion: throughVersion,
	})
	if err != nil {
		return &ToolResult{Content: []ContentBlock{{Type: "text", Text: "commit failed: " + apperror.PublicMessage(err)}}}, err
	}

	return s.wrapResultCompact(result)
}

func (s *Service) executeSchemaMigrationJobStatus(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	if s.schemasSvc == nil {
		return &ToolResult{Content: []ContentBlock{{Type: "text", Text: "schemas service not available"}}}, nil
	}

	jobID, _ := args["job_id"].(string)
	if jobID == "" {
		return nil, toolArgErrorf("job_id is required")
	}

	job, err := s.schemasSvc.GetMigrationJobStatus(ctx, projectID, jobID)
	if err != nil {
		return &ToolResult{Content: []ContentBlock{{Type: "text", Text: "job status failed: " + apperror.PublicMessage(err)}}}, err
	}

	return s.wrapResultCompact(job)
}
