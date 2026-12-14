package entitlements

import (
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/httputil"
)

// Handler exposes entitlement status to project members and operator grants to
// platform superadmins.
type Handler struct {
	svc *Service
}

// NewHandler creates an entitlements handler.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// GetProjectStatus returns the resolved plan/sandbox entitlement for the
// project's owning organization.
//
// @Summary      Get project entitlement status
// @Description  Returns the organization's plan, whether agent sandboxes are enabled, and the upgrade path when they are not.
// @Tags         entitlements
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Success      200 {object} httputil.APIResponse[entitlements.Status] "Entitlement status"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Project not found"
// @Failure      503 {object} apperror.Error "Entitlement service unavailable"
// @Router       /api/projects/{projectId}/entitlements [get]
// @Security     bearerAuth
func (h *Handler) GetProjectStatus(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("project id is required")
	}
	status, err := h.svc.StatusForProject(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, httputil.NewSuccessResponse(status))
}

// GetOrgEntitlement returns the resolved entitlement status of one
// organization for a superadmin operator.
//
// @Summary      Get organization entitlement
// @Description  Returns an organization's plan, feature overrides, and resolved agent sandbox status.
// @Tags         superadmin
// @Produce      json
// @Param        orgId path string true "Organization ID (UUID)"
// @Success      200 {object} httputil.APIResponse[entitlements.Status] "Organization entitlement"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      403 {object} apperror.Error "Superadmin required"
// @Router       /api/superadmin/organizations/{orgId}/entitlement [get]
// @Security     bearerAuth
func (h *Handler) GetOrgEntitlement(c *echo.Context) error {
	orgID := c.Param("orgId")
	if orgID == "" {
		return apperror.NewBadRequest("organization id is required")
	}
	status, err := h.svc.StatusForOrg(c.Request().Context(), orgID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, httputil.NewSuccessResponse(status))
}

// UpdateOrgEntitlement writes an operator grant/override for an organization:
// set a plan (e.g. "paid"), grant/revoke agent sandboxes explicitly, or leave a
// note explaining the override.
//
// @Summary      Update organization entitlement
// @Description  Operator grant/override: set plan and/or explicit agentSandboxes access.
// @Tags         superadmin
// @Accept       json
// @Produce      json
// @Param        orgId path string true "Organization ID (UUID)"
// @Param        request body entitlements.UpdateRequest true "Entitlement update"
// @Success      200 {object} httputil.APIResponse[entitlements.Status] "Updated entitlement"
// @Failure      400 {object} apperror.Error "Invalid request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      403 {object} apperror.Error "Superadmin full required"
// @Failure      404 {object} apperror.Error "Organization not found"
// @Router       /api/superadmin/organizations/{orgId}/entitlement [put]
// @Security     bearerAuth
func (h *Handler) UpdateOrgEntitlement(c *echo.Context) error {
	orgID := c.Param("orgId")
	if orgID == "" {
		return apperror.NewBadRequest("organization id is required")
	}
	var req UpdateRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}
	status, err := h.svc.GrantForOrg(c.Request().Context(), orgID, req)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, httputil.NewSuccessResponse(status))
}
