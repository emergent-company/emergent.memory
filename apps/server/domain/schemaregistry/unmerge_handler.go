package schemaregistry

import (
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// UnmergeType handles POST /api/schema-registry/projects/:projectId/merges/:mergeId/unmerge
// @Summary      Undo an object-type merge from its ledger
// @Description  Reverses the conversion a merge recorded: every object the merge retyped gets its source type back and its properties are restored through the inverse of the recorded mapping, a key the merge renamed is put back from previous_key, and the archived registry row becomes live again under its original spelling. The merge id is the one a merge returns.
// @Description  The ledger holds no "as merged" snapshot, so a member object written after the merge refuses the unmerge (409) rather than silently converting that later edit too; a property the merge dropped cannot be restored and is reported. dry_run computes and reports the restoration, including members written since the merge, without writing anything. An unmerge records itself on the ledger row, so a second one is refused.
// @Tags         schema-registry
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        mergeId path string true "Merge ID (UUID), as returned by the merge"
// @Param        request body UnmergeTypeRequest false "Unmerge request"
// @Success      200 {object} UnmergeTypeResult "The restoration (applied, or planned when dry_run)"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Merge not found in this project"
// @Failure      409 {object} apperror.Error "A member was written after the merge, the merge was already unmerged, the target type is no longer live, the archived row has changed, or the original spelling is taken"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /api/schema-registry/projects/{projectId}/merges/{mergeId}/unmerge [post]
// @Security     bearerAuth
func (h *Handler) UnmergeType(c *echo.Context) error {
	user := auth.MustGetUser(c)

	projectID := c.Param("projectId")
	mergeID := c.Param("mergeId")
	if projectID == "" || mergeID == "" {
		return apperror.NewBadRequest("projectId and mergeId are required")
	}

	var req UnmergeTypeRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	result, err := h.repo.UnmergeType(c.Request().Context(), projectID, user.ID, mergeID, &req)
	if err != nil {
		// Every refusal the unmerge makes is raised with apperror — 404 for an
		// unknown merge, 409 for state that moved on — so passing it through keeps
		// the message naming the object, member or spelling that caused it.
		if appErr, ok := errors.AsType[*apperror.Error](err); ok {
			return appErr
		}
		if strings.Contains(err.Error(), "project not found") {
			return apperror.NewBadRequest("Project not found")
		}
		return apperror.NewInternal("failed to unmerge type", err)
	}

	return c.JSON(http.StatusOK, result)
}
