package skills

import (
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// Insights window bounds, in calendar days INCLUDING the end day (so the default
// series has exactly insightsDefaultDays entries). The cap keeps one request from
// filling a series of hundreds of days — the repository fills zero-load days, so
// the response size is linear in the window.
const (
	insightsDefaultDays = 30
	insightsMaxDays     = 366
)

// parseInsightsWindow reads optional ?since= and ?until= (RFC3339) and applies
// the default window.
//
// This is stricter than the usage endpoints, which ignore a malformed
// timestamp: for a page whose whole point is a time range, silently answering
// for a different range than the caller asked for is worse than a 400.
func parseInsightsWindow(c *echo.Context) (time.Time, time.Time, error) {
	until := time.Now().UTC()
	if raw := c.QueryParam("until"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return time.Time{}, time.Time{}, apperror.NewBadRequest("until must be an RFC3339 timestamp")
		}
		until = t.UTC()
	}

	since := until.AddDate(0, 0, -(insightsDefaultDays - 1))
	if raw := c.QueryParam("since"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return time.Time{}, time.Time{}, apperror.NewBadRequest("since must be an RFC3339 timestamp")
		}
		since = t.UTC()
	}

	if since.After(until) {
		return time.Time{}, time.Time{}, apperror.NewBadRequest("since must not be after until")
	}
	if until.Sub(since) > time.Duration(insightsMaxDays-1)*24*time.Hour {
		return time.Time{}, time.Time{}, apperror.NewBadRequest("the window may not exceed 366 days")
	}
	return since, until, nil
}

// GetProjectSkillInsights handles GET /api/projects/:projectId/skills/insights.
// @Summary      Skill load insights for a project
// @Description  How many times each skill was actually served in a window, broken down by skill, agent definition, counting site and UTC day, plus the skills visible to the project that have never been loaded. Counts come from the load events recorded when a skill body is served (the native `skill` tool and MCP get_skill), not from scanning agent traces. Defaults to the last 30 days; the window may not exceed 366 days.
// @Tags         skills
// @Produce      json
// @Param        projectId path  string true  "Project ID (UUID)"
// @Param        since     query string false "Start of the window (RFC3339, default: 30 days before until)"
// @Param        until     query string false "End of the window (RFC3339, default: now)"
// @Param        skillId   query string false "Scope every breakdown to one skill (UUID)"
// @Success      200 {object} SkillInsights
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      403 {object} apperror.Error
// @Router       /api/projects/{projectId}/skills/insights [get]
func (h *Handler) GetProjectSkillInsights(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}

	// Org membership is the read authority, exactly as for the skills list: the
	// report exposes skill names and their use inside this project only.
	orgID, err := h.requireProjectMember(c, projectID)
	if err != nil {
		return err
	}

	since, until, err := parseInsightsWindow(c)
	if err != nil {
		return err
	}

	ctx := c.Request().Context()

	// ?skillId= scopes the report to one skill — the skill detail page's read.
	var skillID *uuid.UUID
	if raw := c.QueryParam("skillId"); raw != "" {
		id, err := uuid.Parse(raw)
		if err != nil {
			return apperror.NewBadRequest("skillId must be a UUID")
		}
		skillID = &id
	}

	// The never-loaded list is "visible to this project", which is the same
	// selection rule the skills page uses (project > org > global, deduped by
	// name, archived excluded) — not a second SQL version of it. A scoped read
	// does not need it, and the report leaves it empty.
	var visible []*Skill
	if skillID == nil {
		var err error
		visible, err = h.repo.FindForProjectListing(ctx, projectID, orgID, false)
		if err != nil {
			return err
		}
	}

	report, err := h.repo.SkillLoadInsights(ctx, SkillInsightsQuery{
		ProjectID: projectID,
		Since:     since,
		Until:     until,
		SkillID:   skillID,
		Visible:   visible,
	})
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, report)
}
