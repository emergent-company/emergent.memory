package agents

import (
	"net/http"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// GetWorkItemStats handles GET /api/projects/:projectId/work-items/stats.
//
// @Summary      Work item insights
// @Description  Returns six metric families derived from board-enabled work object version history — cycle time/throughput, dwell per phase, steps per item, daily activity, rework/first-pass yield, and backlog age — over a `window` of 7d, 30d (default) or 90d. No aggregate is stored; metrics are recomputed from version history on each read. Cycle time, dwell and rework are scoped to an item's first transition to the project's done status: completion latches for those families, so a later completion never rewrites them, and dwell accrues only up to the first completion. Openness follows the item's current status instead: a transition out of done re-opens it, so it is counted among open items and in the backlog again (aged from the re-open) even when its first completion predates the window. Transitions after the first completion count toward steps, activity, rework and first-pass yield, but contribute no dwell.
// @Tags         agents
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        window query string false "Stats window: 7d, 30d (default) or 90d"
// @Success      200 {object} APIResponse[WorkItemStatsResponse] "Work item insights"
// @Router       /api/projects/{projectId}/work-items/stats [get]
// @Security     bearerAuth
func (h *Handler) GetWorkItemStats(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}
	window, err := parseWorkItemWindow(c.QueryParam("window"))
	if err != nil {
		return apperror.NewBadRequest(err.Error())
	}
	if h.workActions == nil {
		return apperror.NewInternal("work action service not wired", nil)
	}

	now := time.Now().UTC()
	stats, err := h.workActions.ComputeWorkItemStats(c.Request().Context(), projectID, now, window)
	if err != nil {
		return apperror.NewInternal("failed to compute work item stats", err)
	}
	return c.JSON(http.StatusOK, SuccessResponse(WorkItemStatsResponse{
		ProjectID:     projectID,
		Window:        formatWorkItemWindow(window),
		WorkItemStats: stats,
	}))
}
