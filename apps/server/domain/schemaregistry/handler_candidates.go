package schemaregistry

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// GetCatalogueTypes handles GET /api/schema-registry/projects/:projectId/catalog/types
// @Summary      List the shipped catalogue as it applies to a project
// @Description  Returns the shipped object-type catalogue with each type's label, category, parent and effective properties, marking whether the project already holds the type ("installed") or holds it only as a projected ancestor ("projected"). It is the browse surface an operator uses to choose what a legacy or hand-authored type should converge onto; the reserved root is implicit and is not listed.
// @Description  Filter with "query" (case-insensitive substring over name, label, description, category and parent), "category", or "installed=true". An omitted "limit" returns the whole matching catalogue; an explicit one pages it.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        query query string false "Case-insensitive substring filter"
// @Param        category query string false "Catalogue category filter"
// @Param        installed query boolean false "Only types the project holds live"
// @Param        limit query int false "Maximum number of types to return (default: all)"
// @Success      200 {object} CatalogueTypesResult "The catalogue as it applies to the project"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/catalog/types [get]
// @Security     bearerAuth
func (h *Handler) GetCatalogueTypes(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	limit := 0
	if raw := c.QueryParam("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			return apperror.NewBadRequest("limit must be a non-negative integer")
		}
		limit = parsed
	}

	result, err := h.repo.CatalogueTypes(c.Request().Context(), projectID, CatalogueTypesQuery{
		Query:         c.QueryParam("query"),
		Category:      c.QueryParam("category"),
		InstalledOnly: c.QueryParam("installed") == "true",
		Limit:         limit,
	})
	if err != nil {
		if appErr, ok := errors.AsType[*apperror.Error](err); ok {
			return appErr
		}
		return apperror.NewInternal("failed to list the catalogue", err)
	}
	return c.JSON(http.StatusOK, result)
}

// GetMergeCandidates handles GET /api/schema-registry/projects/:projectId/types/:typeName/merge/candidates
// @Summary      List plausible merge targets for an object type
// @Description  Ranks the shipped catalogue types and the project's own live types as candidate targets for merging the named source type. A candidate reports the properties it shares with the source (which keep their names), the source properties a mapping would still have to cover ("unmapped_source_properties", the same key the merge dry run reports), the candidate's extra properties, and the resulting property overlap. Catalogue types the project has not installed are included but marked installed=false: a merge target must be live, so such a candidate has to be installed first.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        typeName path string true "Source object type name"
// @Param        limit query int false "Maximum number of candidates to return (default 10, maximum 100)"
// @Success      200 {object} MergeCandidatesResult "Ranked candidates for the source type"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Source type not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/types/{typeName}/merge/candidates [get]
// @Security     bearerAuth
func (h *Handler) GetMergeCandidates(c *echo.Context) error {
	projectID := c.Param("projectId")
	typeName := c.Param("typeName")
	if projectID == "" || typeName == "" {
		return apperror.NewBadRequest("projectId and typeName are required")
	}

	limit := 0
	if raw := c.QueryParam("limit"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 0 {
			return apperror.NewBadRequest("limit must be a non-negative integer")
		}
		limit = parsed
	}

	result, err := h.repo.MergeCandidates(c.Request().Context(), projectID, typeName, limit)
	if err != nil {
		if appErr, ok := errors.AsType[*apperror.Error](err); ok {
			return appErr
		}
		return apperror.NewInternal("failed to list merge candidates", err)
	}
	return c.JSON(http.StatusOK, result)
}
