package schemas

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// Handler handles HTTP requests for memory schemas
type Handler struct {
	svc *Service
}

// NewHandler creates a new schemas handler
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// GetCompiledTypes handles GET /api/schemas/projects/:projectId/compiled-types
// @Summary      Get compiled types
// @Description  Returns compiled object and relationship type definitions for a project: what its installed schemas declare, its own authored (custom, no-schema) registry types, and the projected ancestor rows that make a declared parent resolvable. A pack declaration wins over a registry row of the same name, matched case-insensitively.
// @Description  Each object type reports its hierarchy: "parent" is the single supertype it declares (empty means a child of the reserved root Thing), "projected" is true for an ancestor row that exists only to make a descendant's chain resolvable, "ancestors" is the resolved nearest-first chain ending at the root, and "resolvedProperties"/"resolvedRequired" are the effective set merged over that chain. "properties"/"required" stay the type's own declarations.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Success      200 {object} CompiledTypesResponse "Compiled type definitions"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/compiled-types [get]
// @Security     bearerAuth
func (h *Handler) GetCompiledTypes(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	compiledTypes, err := h.svc.GetCompiledTypes(c.Request().Context(), projectID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, compiledTypes)
}

// GetAvailablePacks handles GET /api/schemas/projects/:projectId/available
// @Summary      List available schemas
// @Description  Returns schemas available for a project to install (not yet installed)
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Success      200 {array} MemorySchemaListItem "Available schemas"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/available [get]
// @Security     bearerAuth
func (h *Handler) GetAvailablePacks(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	packs, err := h.svc.GetAvailablePacks(c.Request().Context(), projectID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, packs)
}

// ListPacks handles GET /api/schemas/projects/:projectId — the project-owned
// schema catalog (strictly project-scoped; NULL-project builtin rows are
// excluded), mirroring the MCP schema-list tool so REST callers (e.g. the web
// gateway's blueprints page) can bypass the MCP handshake.
// @Summary      List schema packs
// @Description  Returns schema packs owned by a project (strictly project-scoped), with optional search and pagination
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        search   query string false "Filter by name/description (case-insensitive substring)"
// @Param        limit    query int    false "Page size (default 20, max 100)"
// @Param        offset   query int    false "Pagination offset"
// @Param        include_deprecated query boolean false "Include deprecated schemas (default false)"
// @Success      200 {object} SchemaListResponse "Schema catalog"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId} [get]
// @Security     bearerAuth
func (h *Handler) ListPacks(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	search := c.QueryParam("search")

	// Same clamp as the MCP schema-list tool: absent/invalid keeps the default
	// of 20; values below 1 are clamped to 1 and above 100 to 100.
	limit := 20
	if l, err := strconv.Atoi(c.QueryParam("limit")); err == nil {
		limit = l
	}
	if limit < 1 {
		limit = 1
	}
	if limit > 100 {
		limit = 100
	}

	offset := 0
	if o, err := strconv.Atoi(c.QueryParam("offset")); err == nil && o > 0 {
		offset = o
	}

	// Deprecated schemas are retired but not deleted: hidden by default so a
	// caller listing what it can use is not offered them, and reachable when a
	// caller is auditing retirement. Same default and spelling as the MCP
	// schema-list tool, so the two surfaces cannot drift again (#2383).
	includeDeprecated := false
	if v := c.QueryParam("include_deprecated"); v != "" {
		parsed, perr := strconv.ParseBool(v)
		if perr != nil {
			return apperror.NewBadRequest("include_deprecated must be a boolean")
		}
		includeDeprecated = parsed
	}

	packs, total, err := h.svc.ListSchemaPacks(c.Request().Context(), projectID, search, limit, offset, includeDeprecated)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, SchemaListResponse{
		ProjectID: projectID,
		Schemas:   packs,
		Total:     total,
		Limit:     limit,
		Offset:    offset,
	})
}

// GetInstalledPacks handles GET /api/schemas/projects/:projectId/installed
// @Summary      List installed schemas
// @Description  Returns schemas currently installed and assigned to a project
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Success      200 {array} InstalledSchemaItem "Installed schemas"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/installed [get]
// @Security     bearerAuth
func (h *Handler) GetInstalledPacks(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	packs, err := h.svc.GetInstalledPacks(c.Request().Context(), projectID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, packs)
}

// AssignPack handles POST /api/schemas/projects/:projectId/assign
// @Summary      Assign schema
// @Description  Assigns a schema to a project, making its types available for use.
// @Description  When dry_run=true, returns a full conflict/merge preview (HTTP 200) without making changes.
// @Description  When merge=true, additively merges incoming type schemas into existing registered types.
// @Description  A declared parent whose ancestors the project does not hold is materialised from the catalogue: those ancestors are reported in "projected_types" and are never one of the pack's declarations. Every type the pack declares is accounted for in exactly one outcome list: "installed_types" (no live row, or only a projected one, so this install wrote the definition), "replaced_types" (already supplied by this same pack and registry scope, so the upgrade replaces its definition), "merged_types" (the name already exists under another owner and this request asked to merge it, so the schema was additively extended), "skipped_types" (the name already exists under another owner and no merge was asked, so the stored definition stands and a same-scope owner is re-pointed at this pack — the divergence is detailed in "shadowed_types"/"conflicts"), or "retired_types" (the project retired the name, so the pack's declaration is filtered and no row is written).
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        request body AssignPackRequest true "Assignment request"
// @Success      200 {object} AssignPackResult "Dry-run preview (when dry_run=true)"
// @Success      201 {object} AssignPackResult "Created assignment"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Schema not visible to this project"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/assign [post]
// @Security     bearerAuth
func (h *Handler) AssignPack(c *echo.Context) error {
	user := auth.MustGetUser(c)

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	var req AssignPackRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	if req.SchemaID == "" {
		return apperror.NewBadRequest("schema_id is required")
	}

	result, err := h.svc.AssignVisiblePack(c.Request().Context(), projectID, user.ID, &req)
	if err != nil {
		return err
	}

	if req.DryRun {
		return c.JSON(http.StatusOK, result)
	}
	return c.JSON(http.StatusCreated, result)
}

// mergePreviewPackKeysHint lists the pack keys merge-preview accepts. It is
// appended to an unknown-field 400 so a client that sent a typo or a
// non-pack field can correct the request without reading the server source.
const mergePreviewPackKeysHint = `a pack accepts name, objectTypes (aliases object_type_schemas, object_types, objectTypeSchemas), version, description, author, migrations, relationshipTypes (aliases relationshipTypeSchemas, relationship_type_schemas)`

// mergePreviewBindErrorMessage turns a merge-preview JSON bind failure into a
// client-facing 400 message. The unknown-field decoder error names the exact
// client key, which is the one actionable thing about a typo, so it is
// preserved. Decoder internals (Go value types, struct layouts, "cannot
// unmarshal") are deliberately not surfaced: they name server implementation,
// not the client's field.
func mergePreviewBindErrorMessage(err error) string {
	// Echo wraps decoder failures in *echo.HTTPError. Unwrap to the decoder
	// error so the client-facing message is built from the field name, not from
	// Echo's "code=400, message=..." rendering.
	if echoErr, ok := errors.AsType[*echo.HTTPError](err); ok {
		// v5 moved the wrapped cause behind Unwrap() and made Message a plain
		// string, so both cases are reachable here.
		if inner := echoErr.Unwrap(); inner != nil {
			err = inner
		} else if echoErr.Message != "" {
			err = errors.New(echoErr.Message)
		}
	}

	const unknownFieldPrefix = "json: unknown field "
	if msg := err.Error(); strings.HasPrefix(msg, unknownFieldPrefix) {
		return fmt.Sprintf("invalid request body: %s; %s", strings.TrimPrefix(msg, "json: "), mergePreviewPackKeysHint)
	}

	typeErr, ok := errors.AsType[*json.UnmarshalTypeError](err)
	if ok && typeErr.Field != "" {
		return fmt.Sprintf("invalid request body: field %q has the wrong JSON type", typeErr.Field)
	}

	return "invalid request body"
}

// PreviewMerge handles POST /api/schemas/projects/:projectId/merge-preview
// @Summary      Preview pack merge
// @Description  Read-only preview of the type-name collisions and property-level conflicts that would occur if the supplied packs were assigned or created. Makes no database changes. Each pack may carry name, objectTypes (and the object_type_schemas, object_types, objectTypeSchemas aliases) plus blueprint-manifest metadata: version, description, author, migrations, relationshipTypes, relationshipTypeSchemas, relationship_type_schemas. The preview consumes object types only; manifest metadata is accepted for shape compatibility but not read. Unknown keys are rejected with a 400 that names the offending field.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        request body MergePreviewRequest true "Packs to preview"
// @Success      200 {object} MergePreviewResult "Merge preview"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/merge-preview [post]
// @Security     bearerAuth
func (h *Handler) PreviewMerge(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	var req MergePreviewRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest(mergePreviewBindErrorMessage(err))
	}
	if len(req.Packs) == 0 {
		return apperror.NewBadRequest("at least one pack is required")
	}

	result, err := h.svc.PreviewMerge(c.Request().Context(), projectID, req.Packs)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, result)
}

// UpdateAssignment handles PATCH /api/schemas/projects/:projectId/assignments/:assignmentId
// @Summary      Update pack assignment
// @Description  Updates a schema assignment (e.g., toggle active status)
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        assignmentId path string true "Assignment ID (UUID)"
// @Param        request body UpdateAssignmentRequest true "Update request"
// @Success      200 {object} map[string]string "Update confirmation"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Assignment not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/assignments/{assignmentId} [patch]
// @Security     bearerAuth
func (h *Handler) UpdateAssignment(c *echo.Context) error {

	projectID := c.Param("projectId")
	assignmentID := c.Param("assignmentId")
	if projectID == "" || assignmentID == "" {
		return apperror.NewBadRequest("projectId and assignmentId are required")
	}

	var req UpdateAssignmentRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	if err := h.svc.UpdateAssignment(c.Request().Context(), projectID, assignmentID, &req); err != nil {
		return err
	}

	return c.JSON(http.StatusOK, map[string]string{"status": "updated"})
}

// DeleteAssignment handles DELETE /api/schemas/projects/:projectId/assignments/:assignmentId
// @Summary      Delete pack assignment
// @Description  Removes a schema assignment from a project
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        assignmentId path string true "Assignment ID (UUID)"
// @Success      204 "No content"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Assignment not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/assignments/{assignmentId} [delete]
// @Security     bearerAuth
func (h *Handler) DeleteAssignment(c *echo.Context) error {

	projectID := c.Param("projectId")
	assignmentID := c.Param("assignmentId")
	if projectID == "" || assignmentID == "" {
		return apperror.NewBadRequest("projectId and assignmentId are required")
	}

	if err := h.svc.DeleteAssignment(c.Request().Context(), projectID, assignmentID); err != nil {
		return err
	}

	return c.NoContent(http.StatusNoContent)
}

// CreatePack handles POST /api/schemas
// @Summary      Create schema
// @Description  Creates a new schema in the global registry with object type schemas, relationship schemas, and optional UI/extraction configs
// @Description  An object type definition may declare a single "parent" supertype; a type that declares none is resolved as a child of the reserved root Thing. A parent the project does not hold is materialised as a projected ancestor when the schema is installed.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        request body CreatePackRequest true "Template pack definition"
// @Success      201 {object} GraphMemorySchema "Created schema"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas [post]
// @Security     bearerAuth
func (h *Handler) CreatePack(c *echo.Context) error {
	user := auth.MustGetUser(c)

	// Determine project ID from auth context
	projectID := user.APITokenProjectID
	if projectID == "" {
		projectID = user.ProjectID
	}
	if projectID == "" {
		return apperror.NewBadRequest("project context required (X-Project-ID header or API token)")
	}

	var req CreatePackRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	if req.Name == "" {
		return apperror.NewBadRequest("name is required")
	}
	if req.Version == "" {
		return apperror.NewBadRequest("version is required")
	}
	if len(req.GetObjectTypeSchemas()) == 0 {
		return apperror.NewBadRequest("object_type_schemas is required")
	}

	pack, err := h.svc.CreatePack(c.Request().Context(), projectID, &req)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusCreated, pack)
}

// GetPack handles GET /api/schemas/:packId
// @Summary      Get schema
// @Description  Returns a schema by ID including all schemas and configs
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        packId path string true "Template Pack ID (UUID)"
// @Success      200 {object} GraphMemorySchema "Template pack"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Template pack not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/{packId} [get]
// @Security     bearerAuth
func (h *Handler) GetPack(c *echo.Context) error {
	user := auth.MustGetUser(c)

	packID := c.Param("packId")
	if packID == "" {
		return apperror.NewBadRequest("packId is required")
	}

	projectID := user.APITokenProjectID
	if projectID == "" {
		projectID = user.ProjectID
	}

	pack, err := h.svc.GetPack(c.Request().Context(), packID, projectID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, pack)
}

// UpdatePack handles PUT /api/schemas/:packId
// @Summary      Update schema
// @Description  Partially updates an existing schema in the global registry
// @Description  An object type definition may declare a single "parent" supertype, the same as on create; a parent the project does not hold is materialised as a projected ancestor when the schema is re-installed.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        packId path string true "Template Pack ID (UUID)"
// @Param        request body UpdatePackRequest true "Fields to update (all optional)"
// @Success      200 {object} GraphMemorySchema "Updated schema"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Template pack not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/{packId} [put]
// @Security     bearerAuth
func (h *Handler) UpdatePack(c *echo.Context) error {
	user := auth.MustGetUser(c)

	packID := c.Param("packId")
	if packID == "" {
		return apperror.NewBadRequest("packId is required")
	}

	projectID := user.APITokenProjectID
	if projectID == "" {
		projectID = user.ProjectID
	}

	var req UpdatePackRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	pack, err := h.svc.UpdatePack(c.Request().Context(), packID, projectID, &req)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, pack)
}

// DeletePack handles DELETE /api/schemas/:packId
// @Summary      Delete schema
// @Description  Deletes a schema from the global registry. Fails if the schema is assigned to any projects.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        packId path string true "Template Pack ID (UUID)"
// @Success      204 "No content"
// @Failure      400 {object} apperror.Error "Bad request (e.g., pack is assigned to projects)"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Template pack not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/{packId} [delete]
// @Security     bearerAuth
func (h *Handler) DeletePack(c *echo.Context) error {
	user := auth.MustGetUser(c)

	packID := c.Param("packId")
	if packID == "" {
		return apperror.NewBadRequest("packId is required")
	}

	projectID := user.APITokenProjectID
	if projectID == "" {
		projectID = user.ProjectID
	}

	if err := h.svc.DeletePack(c.Request().Context(), packID, projectID); err != nil {
		return err
	}

	return c.NoContent(http.StatusNoContent)
}

// GetSchemaHistory handles GET /api/schemas/projects/:projectId/history
// @Summary      Schema installation history
// @Description  Returns all schema assignments for a project including removed (soft-deleted) ones
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Success      200 {array} SchemaHistoryItem "Schema history"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/history [get]
// @Security     bearerAuth
func (h *Handler) GetSchemaHistory(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	history, err := h.svc.GetSchemaHistory(c.Request().Context(), projectID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, history)
}

// GetPackClaims handles GET /api/schemas/projects/:projectId/pack-claims
// @Summary      List pack-blueprint claims
// @Description  Returns, for a project, the mapping between compiled schema packs and the applied blueprints that claim them
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Success      200 {array} PackBlueprintClaim "Pack claims"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/pack-claims [get]
// @Security     bearerAuth
func (h *Handler) GetPackClaims(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	claims, err := h.svc.ListPackClaims(c.Request().Context(), projectID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, claims)
}

// ValidateObjects handles GET /api/schemas/projects/:projectId/validate
// @Summary      Validate graph objects
// @Description  Scans all graph objects in a project against the current compiled schema and reports which objects have drifted (stale schema_version).
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Success      200 {object} ValidateObjectsResponse "Validation result"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/validate [get]
// @Security     bearerAuth
func (h *Handler) ValidateObjects(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	resp, err := h.svc.ValidateObjects(c.Request().Context(), projectID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, resp)
}

// MigrateTypes handles POST /api/schemas/projects/:projectId/migrate
// @Summary      Migrate live graph data
// @Description  Renames object/edge types and/or property keys across live graph objects and edges in a single transaction. Supports dry_run.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        request body MigrateRequest true "Migration request"
// @Success      200 {object} MigrateResponse "Migration result (or dry-run preview)"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/migrate [post]
// @Security     bearerAuth
func (h *Handler) MigrateTypes(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	var req MigrateRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	if len(req.TypeRenames) == 0 && len(req.PropertyRenames) == 0 {
		return apperror.NewBadRequest("at least one type_rename or property_rename is required")
	}

	result, err := h.svc.MigrateTypes(c.Request().Context(), projectID, &req)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, result)
}

// PreviewMigration handles POST /api/schemas/projects/:projectId/migrate/preview
// @Summary      Preview schema migration
// @Description  Runs a dry-run migration against all project objects to assess risk before executing. Returns per-type risk breakdown and an overall risk level.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        request body SchemaMigrationPreviewRequest true "Preview request"
// @Success      200 {object} SchemaMigrationPreviewResponse "Migration preview"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/migrate/preview [post]
// @Security     bearerAuth
func (h *Handler) PreviewMigration(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	var req SchemaMigrationPreviewRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	if req.FromSchemaID == "" || req.ToSchemaID == "" {
		return apperror.NewBadRequest("from_schema_id and to_schema_id are required")
	}

	result, err := h.svc.PreviewSchemaMigration(c.Request().Context(), projectID, &req)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, result)
}

// ExecuteMigration handles POST /api/schemas/projects/:projectId/migrate/execute
// @Summary      Execute schema migration
// @Description  Executes a schema migration for all project objects, applying type/property renames and archiving removed properties.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        request body SchemaMigrationExecuteRequest true "Execute request"
// @Success      200 {object} SchemaMigrationExecuteResponse "Migration result"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/migrate/execute [post]
// @Security     bearerAuth
func (h *Handler) ExecuteMigration(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	var req SchemaMigrationExecuteRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	if req.FromSchemaID == "" || req.ToSchemaID == "" {
		return apperror.NewBadRequest("from_schema_id and to_schema_id are required")
	}

	result, err := h.svc.ExecuteSchemaMigration(c.Request().Context(), projectID, &req)
	if err != nil {
		return err
	}

	// Best-effort cleanup: a successful same-pack migration supersedes the
	// from-version assignment so the compiled view does not keep its types.
	if result.ObjectsFailed == 0 {
		h.svc.SupersedeFromVersion(c.Request().Context(), projectID, req.FromSchemaID, req.ToSchemaID)
	}

	return c.JSON(http.StatusOK, result)
}

// RollbackMigration handles POST /api/schemas/projects/:projectId/migrate/rollback
// @Summary      Rollback schema migration
// @Description  Restores archived property data for objects that were migrated to a given schema version. Optionally re-installs old schema types.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        request body SchemaMigrationRollbackRequest true "Rollback request"
// @Success      200 {object} SchemaMigrationRollbackResponse "Rollback result"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/migrate/rollback [post]
// @Security     bearerAuth
func (h *Handler) RollbackMigration(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	var req SchemaMigrationRollbackRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	if req.ToVersion == "" {
		return apperror.NewBadRequest("to_version is required")
	}

	result, err := h.svc.RollbackSchemaMigration(c.Request().Context(), projectID, &req)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, result)
}

// CommitMigrationArchive handles POST /api/schemas/projects/:projectId/migrate/commit
// @Summary      Commit migration archive
// @Description  Prunes migration_archive entries up to a given schema version, permanently discarding archived data that is no longer needed for rollback.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        request body CommitMigrationArchiveRequest true "Commit request"
// @Success      200 {object} CommitMigrationArchiveResponse "Commit result"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/migrate/commit [post]
// @Security     bearerAuth
func (h *Handler) CommitMigrationArchive(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	var req CommitMigrationArchiveRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	if req.ThroughVersion == "" {
		return apperror.NewBadRequest("through_version is required")
	}

	result, err := h.svc.CommitMigrationArchive(c.Request().Context(), projectID, &req)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, result)
}

// GetMigrationJobStatus handles GET /api/schemas/projects/:projectId/migration-jobs/:jobId
// @Summary      Get migration job status
// @Description  Returns the current status and progress of an async schema migration job.
// @Tags         schemas
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        jobId path string true "Migration Job ID (UUID)"
// @Success      200 {object} SchemaMigrationJob "Migration job"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schemas/projects/{projectId}/migration-jobs/{jobId} [get]
// @Security     bearerAuth
func (h *Handler) GetMigrationJobStatus(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	jobID := c.Param("jobId")
	if jobID == "" {
		return apperror.NewBadRequest("jobId is required")
	}

	job, err := h.svc.GetMigrationJobStatus(c.Request().Context(), projectID, jobID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, job)
}
