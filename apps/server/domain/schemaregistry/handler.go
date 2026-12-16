package schemaregistry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// Handler handles HTTP requests for the schema registry
type Handler struct {
	repo *Repository
}

// NewHandler creates a new schema registry handler
func NewHandler(repo *Repository) *Handler {
	return &Handler{repo: repo}
}

// validateTypeScopeKey validates the optional scopeKey declaration in a type's
// json_schema (issue #1148). It resolves reference targets against the project's
// registered types and fails closed with an actionable message.
func (h *Handler) validateTypeScopeKey(ctx context.Context, projectID, typeName string, schema json.RawMessage) error {
	if len(schema) == 0 {
		return nil
	}
	known, err := h.repo.TypePropertyNames(ctx, projectID)
	if err != nil {
		return apperror.NewInternal("failed to resolve scopeKey reference targets", err)
	}
	if known == nil {
		known = map[string]map[string]struct{}{}
	}
	// The incoming definition is authoritative for the type's own properties.
	known[typeName] = schemas.TypeSchemaPropertyNames(schema)
	if errs := schemas.ValidateTypeScopeKey(typeName, schema, known); len(errs) > 0 {
		return apperror.NewBadRequest("invalid scopeKey: " + strings.Join(errs, "; "))
	}
	return nil
}

// GetProjectTypes handles GET /api/schema-registry/projects/:projectId
// @Summary      List project types
// @Description  Returns all object types registered for a project with optional filtering
// @Description  Each entry names its immediate "parentType" in the object-type tree (absent for a root) and whether the row is "projected" — one that exists only to make a descendant's ancestor chain resolvable, so it has no pack declaration and is not offered to extraction.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        enabled_only query boolean false "Filter enabled types only (default true)" default(true)
// @Param        source query string false "Filter by source" Enums(template,custom,discovered,catalog,all)
// @Param        search query string false "Search in type names"
// @Param        namespace query string false "Namespace filter: omit for default (null-namespace only), specific value for that namespace, 'all' for all namespaces"
// @Success      200 {array} SchemaRegistryEntryDTO "List of types"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId} [get]
// @Security     bearerAuth
func (h *Handler) GetProjectTypes(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	// Parse query parameters
	query := ListTypesQuery{
		EnabledOnly: c.QueryParam("enabled_only") == "true",
		Source:      c.QueryParam("source"),
		Search:      c.QueryParam("search"),
		Namespace:   c.QueryParam("namespace"),
	}

	// Default enabled_only to true if not specified
	if c.QueryParam("enabled_only") == "" {
		query.EnabledOnly = true
	}

	types, err := h.repo.GetProjectTypes(c.Request().Context(), projectID, query)
	if err != nil {
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		return apperror.NewInternal("failed to get project types", err)
	}

	return c.JSON(http.StatusOK, types)
}

// GetObjectType handles GET /api/schema-registry/projects/:projectId/types/:typeName
// @Summary      Get object type
// @Description  Returns a specific object type definition including incoming/outgoing relationships
// @Description  "parentType" is the type's immediate supertype (absent for a root); "projected" marks a row the registry materialised only so a descendant's ancestor chain resolves.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        typeName path string true "Object type name"
// @Success      200 {object} SchemaRegistryEntryDTO "Type definition"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Type not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/types/{typeName} [get]
// @Security     bearerAuth
func (h *Handler) GetObjectType(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	typeName := c.Param("typeName")
	if typeName == "" {
		return apperror.NewBadRequest("typeName is required")
	}

	typeEntry, err := h.repo.GetTypeByName(c.Request().Context(), projectID, typeName)
	if err != nil {
		if strings.Contains(err.Error(), "type not found") {
			return apperror.NewNotFound("Type", typeName)
		}
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		return apperror.NewInternal("failed to get type", err)
	}

	return c.JSON(http.StatusOK, typeEntry)
}

// GetTypeVersionHistory handles GET /api/schema-registry/projects/:projectId/types/:typeName/versions
// @Summary      Get object type version history
// @Description  Returns the persisted version history for a registered object type, newest first. A retired type's history is readable under the archived spelling RetireType returned; its definition read remains a 404.
// @Description  Each snapshot carries "parentType", the parent edge in force when that version was written — not the live edge — so a re-parent is visible at the version where it happened. A direct child of the reserved root reports the root when its stored edge names it; the field is absent when the snapshot recorded no edge (a row written before the hierarchy column existed).
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        typeName path string true "Object type name"
// @Success      200 {object} ObjectTypeHistoryResponse "Type version history"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Type not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/types/{typeName}/versions [get]
// @Security     bearerAuth
func (h *Handler) GetTypeVersionHistory(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	typeName := c.Param("typeName")
	if typeName == "" {
		return apperror.NewBadRequest("typeName is required")
	}

	history, err := h.repo.GetTypeVersionHistory(c.Request().Context(), projectID, typeName)
	if err != nil {
		if strings.Contains(err.Error(), "type not found") {
			return apperror.NewNotFound("Type", typeName)
		}
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		return apperror.NewInternal("failed to get type version history", err)
	}

	return c.JSON(http.StatusOK, history)
}

// GetTypeStats handles GET /api/schema-registry/projects/:projectId/stats
// @Summary      Get type statistics
// @Description  Returns statistics about a project's schema registry including counts and object distribution
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Success      200 {object} SchemaRegistryStats "Type statistics"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/stats [get]
// @Security     bearerAuth
func (h *Handler) GetTypeStats(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	stats, err := h.repo.GetTypeStats(c.Request().Context(), projectID)
	if err != nil {
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		return apperror.NewInternal("failed to get type stats", err)
	}

	return c.JSON(http.StatusOK, stats)
}

// CreateType handles POST /api/schema-registry/projects/:projectId/types
// @Summary      Register custom type
// @Description  Registers a new custom object type for a project with JSON schema, UI config, and extraction config
// @Description  "parent" names the single supertype the type specialises; omitted (or blank) makes it a child of the reserved root Thing, and a name that is a case variant of the root is normalised to it. A parent the project does not hold is resolved against the shipped catalogue and its ancestor chain is materialised as projected rows, which the response reports in "projectedAncestors"; the created type itself carries "parentType" and "projected": false. An invalid edge (a cycle, or a parent the catalogue cannot resolve) is a 400, and so is a type_name that is the reserved root Thing — it is implicit and cannot be created.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        request body CreateTypeRequest true "Type definition"
// @Success      201 {object} ProjectObjectSchemaRegistry "Created type"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      409 {object} apperror.Error "Type already exists"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/types [post]
// @Security     bearerAuth
func (h *Handler) CreateType(c *echo.Context) error {
	user := auth.MustGetUser(c)

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	var req CreateTypeRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	if req.TypeName == "" {
		return apperror.NewBadRequest("type_name is required")
	}
	// The create-time rule refuses a create that names the reserved root (#1555):
	// the root is implicit and cannot be created, so creating it would write the
	// root row #1510/#1515 removed from the catalogue path. It stays a bad request
	// (design D3) and is answered before anything reaches the repository.
	if err := schemas.ValidateCreateTypeName(req.TypeName); err != nil {
		return apperror.NewBadRequest(err.Error())
	}
	if len(req.JSONSchema) == 0 {
		return apperror.NewBadRequest("json_schema is required")
	}
	if err := h.validateTypeScopeKey(c.Request().Context(), projectID, req.TypeName, req.JSONSchema); err != nil {
		return err
	}

	entry, err := h.repo.CreateType(c.Request().Context(), projectID, user.ID, &req)
	if err != nil {
		// The repository's tree validation returns an apperror already — a 422
		// naming the types involved. The schema-registry endpoints document 400
		// for an invalid request (and no 422), so it is surfaced as a bad request
		// with the validator's message intact (design D7).
		if appErr, ok := errors.AsType[*apperror.Error](err); ok {
			if appErr.HTTPStatus == http.StatusUnprocessableEntity {
				return apperror.NewBadRequest(appErr.Message)
			}
			return appErr
		}
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		if strings.Contains(err.Error(), "type already exists") {
			return apperror.ErrConflict.WithMessage("type already exists: " + req.TypeName)
		}
		return apperror.NewInternal("failed to create type", err)
	}

	return c.JSON(http.StatusCreated, entry)
}

// UpdateType handles PUT /api/schema-registry/projects/:projectId/types/:typeName
// @Summary      Update registered type
// @Description  Updates an existing type in the project schema registry. Bumps schema_version when json_schema changes.
// @Description  "parent" re-parents the type; an omitted or blank field preserves the stored edge, so an older client cannot empty a tree it does not know about. A re-parent is a version, so it bumps schema_version, and the version history reports the edge each snapshot was written under ("parentType"). A parent the project does not hold is materialised from the catalogue and reported in "projectedAncestors"; an invalid edge (a cycle) is a 400.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        typeName path string true "Object type name"
// @Param        request body UpdateTypeRequest true "Update request"
// @Success      200 {object} ProjectObjectSchemaRegistry "Updated type"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Type not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/types/{typeName} [put]
// @Security     bearerAuth
func (h *Handler) UpdateType(c *echo.Context) error {

	projectID := c.Param("projectId")
	typeName := c.Param("typeName")
	if projectID == "" || typeName == "" {
		return apperror.NewBadRequest("projectId and typeName are required")
	}

	var req UpdateTypeRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}
	if err := h.validateTypeScopeKey(c.Request().Context(), projectID, typeName, req.JSONSchema); err != nil {
		return err
	}

	entry, err := h.repo.UpdateType(c.Request().Context(), projectID, typeName, &req)
	if err != nil {
		// Tree validation is an apperror validation error naming the types; the
		// endpoint documents 400 for an invalid request, so pass the message
		// through as a bad request rather than a 422 the contract does not list
		// (design D7).
		if appErr, ok := errors.AsType[*apperror.Error](err); ok {
			if appErr.HTTPStatus == http.StatusUnprocessableEntity {
				return apperror.NewBadRequest(appErr.Message)
			}
			return appErr
		}
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		if strings.Contains(err.Error(), "type not found") {
			return apperror.NewNotFound("Type", typeName)
		}
		if strings.Contains(err.Error(), "no update fields") {
			return apperror.NewBadRequest("no update fields provided")
		}
		return apperror.NewInternal("failed to update type", err)
	}

	return c.JSON(http.StatusOK, entry)
}

// DeleteType handles DELETE /api/schema-registry/projects/:projectId/types/:typeName
// @Summary      Delete registered type
// @Description  Removes a leaf type from the project schema registry. A type that still has live child types is refused with 409 naming them, and its version history is deleted with it.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        typeName path string true "Object type name"
// @Success      204 "No content"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Type not found"
// @Failure      409 {object} apperror.Error "Type still has live children"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/types/{typeName} [delete]
// @Security     bearerAuth
func (h *Handler) DeleteType(c *echo.Context) error {

	projectID := c.Param("projectId")
	typeName := c.Param("typeName")
	if projectID == "" || typeName == "" {
		return apperror.NewBadRequest("projectId and typeName are required")
	}

	err := h.repo.DeleteType(c.Request().Context(), projectID, typeName)
	if err != nil {
		// A type that still has live children is a state conflict (409), the same
		// status a duplicate name gets on create: the request is well formed, the
		// registry's state is what refuses it. The repository returns the conflict
		// already, naming the children so the caller knows what to re-parent.
		if appErr, ok := errors.AsType[*apperror.Error](err); ok {
			return appErr
		}
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		if strings.Contains(err.Error(), "type not found") {
			return apperror.NewNotFound("Type", typeName)
		}
		return apperror.NewInternal("failed to delete type", err)
	}

	return c.NoContent(http.StatusNoContent)
}

// RetireType handles POST /api/schema-registry/projects/:projectId/types/:typeName/retire
// @Summary      Retire registered type
// @Description  Retires a leaf type in place: it stops being offered, its definition history is kept, and its original spelling is freed for a new declaration. A pack-contributed type is retired the same way; because the pack keeps declaring it, the compiled-types view, extraction/validation and the classifier prompt filter that declaration against the retirement record, and a pack re-install does not resurrect the type. A type that still has live child types is refused with 409 naming them, and an already-retired type is reported as a conflict rather than silently retired twice.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        typeName path string true "Object type name"
// @Success      200 {object} RetiredType "The archived spelling the type now holds"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Type not found"
// @Failure      409 {object} apperror.Error "Type still has live children, or is already retired"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/types/{typeName}/retire [post]
// @Security     bearerAuth
func (h *Handler) RetireType(c *echo.Context) error {

	projectID := c.Param("projectId")
	typeName := c.Param("typeName")
	if projectID == "" || typeName == "" {
		return apperror.NewBadRequest("projectId and typeName are required")
	}

	retired, err := h.repo.RetireType(c.Request().Context(), projectID, typeName)
	if err != nil {
		// A type with live children and an already-retired type are both state
		// conflicts (409), the same status a duplicate name gets on create: the
		// request is well formed and names a type the registry knows about, and
		// the registry's state is what refuses it.
		if appErr, ok := errors.AsType[*apperror.Error](err); ok {
			return appErr
		}
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		if strings.Contains(err.Error(), "type not found") {
			return apperror.NewNotFound("Type", typeName)
		}
		return apperror.NewInternal("failed to retire type", err)
	}

	return c.JSON(http.StatusOK, retired)
}

// MergeType handles POST /api/schema-registry/projects/:projectId/types/:typeName/merge
// @Summary      Merge an object type into another
// @Description  Folds the source type into a target type the project declares: every object of the source type is retyped and its properties are rewritten through the request's explicit mapping, then the source row is retired (archived spelling, superseded_by the target row) so it stops being offered while its definition history survives.
// @Description  Every property the source type declares must be mapped to a target property or marked drop; an unmapped one is a 422 naming it unless force is set. A destination the target type does not declare is a 422 unless force is set. Properties an object carries that the source type never declared are left untouched.
// @Description  A live object key held by both types is a 409 unless on_key_conflict=suffix, which renames the source object's key to <key>~<source type>. A destination property that already holds a different value is resolved by on_value_conflict (keep_target, overwrite, or fail); the object's type is part of its embedding text, so the retyped objects are re-queued for embedding. dry_run computes and reports the conversion, including unmapped properties and conflicts, without writing anything.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        typeName path string true "Source object type name"
// @Param        request body MergeTypeRequest true "Merge request"
// @Success      200 {object} MergeTypeResult "The conversion (applied, or planned when dry_run)"
// @Failure      400 {object} apperror.Error "Bad request, or a mapping that is not a set of independent moves (a duplicate source, two sources onto one destination, to and drop together, or a destination that is itself a source)"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Source or target type not found"
// @Failure      409 {object} apperror.Error "The source is already retired (or was retired by another request during the merge), still has live children, the target is a projected ancestor, object keys collide, or objects of the source type were created while the merge ran"
// @Failure      422 {object} apperror.Error "Unmapped or undeclared properties, or an unresolved property-value conflict"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/types/{typeName}/merge [post]
// @Security     bearerAuth
func (h *Handler) MergeType(c *echo.Context) error {
	user := auth.MustGetUser(c)

	projectID := c.Param("projectId")
	typeName := c.Param("typeName")
	if projectID == "" || typeName == "" {
		return apperror.NewBadRequest("projectId and typeName are required")
	}

	var req MergeTypeRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	result, err := h.repo.MergeType(c.Request().Context(), projectID, user.ID, typeName, &req)
	if err != nil {
		// Every refusal the merge makes is raised with apperror — 404 for an
		// unknown type, 409 for a tree or key conflict, 422 for the mapping — so
		// passing it through keeps the message naming the properties, keys or
		// children that caused it.
		if appErr, ok := errors.AsType[*apperror.Error](err); ok {
			return appErr
		}
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		return apperror.NewInternal("failed to merge type", err)
	}

	return c.JSON(http.StatusOK, result)
}

// MergeEdgeType handles POST /api/schema-registry/projects/:projectId/edge-types/:typeName/merge
// @Summary      Merge a relationship type into another
// @Description  Folds the source relationship type into a target type the project declares: every relationship of the source type is retyped and its properties are rewritten through the request's explicit mapping, then every live registry row of the source name is retired (archived spelling, superseded_by the target row) so it stops being offered while its definition survives.
// @Description  The request body is the object-type merge's (target, properties, force, on_value_conflict, dry_run). Every property the source type declares must be mapped to a target property or marked drop; an unmapped one is a 422 naming it unless force is set. A destination the target type does not declare is a 422 unless force is set.
// @Description  An edge has no key, so on_key_conflict is refused. A live relationship connecting the same (source, target) endpoints under both types is a 409, because a live edge head is unique per (branch, source, target, type) and the database would reject the retype. A destination property that already holds a different value is resolved by on_value_conflict (keep_target, overwrite, or fail); a relationship's type is part of its embedding text, so the retyped relationships are re-queued for embedding. dry_run computes and reports the conversion without writing anything.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        typeName path string true "Source relationship type name"
// @Param        request body MergeTypeRequest true "Merge request"
// @Success      200 {object} MergeEdgeTypeResult "The conversion (applied, or planned when dry_run)"
// @Failure      400 {object} apperror.Error "Bad request, a mapping that is not a set of independent moves, or on_key_conflict set (edges have no key)"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Source or target relationship type not found"
// @Failure      409 {object} apperror.Error "The source is already retired (or was retired by another request during the merge), a live endpoint pair is held by both types, or relationships of the source type were created while the merge ran"
// @Failure      422 {object} apperror.Error "Unmapped or undeclared properties, or an unresolved property-value conflict"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/edge-types/{typeName}/merge [post]
// @Security     bearerAuth
func (h *Handler) MergeEdgeType(c *echo.Context) error {
	user := auth.MustGetUser(c)

	projectID := c.Param("projectId")
	typeName := c.Param("typeName")
	if projectID == "" || typeName == "" {
		return apperror.NewBadRequest("projectId and typeName are required")
	}

	var req MergeTypeRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	result, err := h.repo.MergeEdgeType(c.Request().Context(), projectID, user.ID, typeName, &req)
	if err != nil {
		// Every refusal the merge makes is raised with apperror — 404 for an
		// unknown type, 409 for an endpoint-pair or retirement conflict, 422 for
		// the mapping — so passing it through keeps the message naming the rows
		// that caused it.
		if appErr, ok := errors.AsType[*apperror.Error](err); ok {
			return appErr
		}
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		return apperror.NewInternal("failed to merge relationship type", err)
	}

	return c.JSON(http.StatusOK, result)
}

// ListRelationshipTypes handles GET /api/schema-registry/projects/:projectId/relationship-types
func (h *Handler) ListRelationshipTypes(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}
	types, err := h.repo.ListRelationshipTypes(c.Request().Context(), projectID)
	if err != nil {
		return apperror.NewInternal("failed to list relationship types", err)
	}
	return c.JSON(http.StatusOK, types)
}

// CreateRelationshipType handles POST /api/schema-registry/projects/:projectId/relationship-types
func (h *Handler) CreateRelationshipType(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}
	var req CreateRelationshipTypeRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}
	if req.Name == "" {
		return apperror.NewBadRequest("name is required")
	}
	entry, err := h.repo.UpsertRelationshipType(c.Request().Context(), projectID, &req)
	if err != nil {
		if strings.Contains(err.Error(), "no active schema") {
			return apperror.NewBadRequest("no active schema found for project")
		}
		return apperror.NewInternal("failed to create relationship type", err)
	}
	return c.JSON(http.StatusCreated, entry)
}

// UpdateRelationshipType handles PUT /api/schema-registry/projects/:projectId/relationship-types/:name
func (h *Handler) UpdateRelationshipType(c *echo.Context) error {
	projectID := c.Param("projectId")
	name := c.Param("name")
	if projectID == "" || name == "" {
		return apperror.NewBadRequest("projectId and name are required")
	}
	var req CreateRelationshipTypeRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}
	req.Name = name // ensure name from path takes precedence
	entry, err := h.repo.UpsertRelationshipType(c.Request().Context(), projectID, &req)
	if err != nil {
		if strings.Contains(err.Error(), "no active schema") {
			return apperror.NewBadRequest("no active schema found for project")
		}
		return apperror.NewInternal("failed to update relationship type", err)
	}
	return c.JSON(http.StatusOK, entry)
}

// DeleteRelationshipType handles DELETE /api/schema-registry/projects/:projectId/relationship-types/:name
func (h *Handler) DeleteRelationshipType(c *echo.Context) error {
	projectID := c.Param("projectId")
	name := c.Param("name")
	if projectID == "" || name == "" {
		return apperror.NewBadRequest("projectId and name are required")
	}
	if err := h.repo.DeleteRelationshipType(c.Request().Context(), projectID, name); err != nil {
		if strings.Contains(err.Error(), "relationship type not found") {
			return apperror.NewNotFound("RelationshipType", name)
		}
		if strings.Contains(err.Error(), "no active schema") {
			return apperror.NewBadRequest("no active schema found for project")
		}
		return apperror.NewInternal("failed to delete relationship type", err)
	}
	return c.NoContent(http.StatusNoContent)
}
