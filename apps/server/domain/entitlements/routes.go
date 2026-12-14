package entitlements

import (
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// RegisterRoutes registers entitlement read and operator-grant routes.
func RegisterRoutes(e *echo.Echo, h *Handler, authMiddleware *auth.Middleware) {
	// Project-scoped status read: any member of the project may read the plan
	// state that governs the controls the UI shows them.
	project := e.Group("/api/projects/:projectId/entitlements")
	project.Use(authMiddleware.RequireAuth())
	project.Use(authMiddleware.RequireProjectTokenScope())
	project.Use(authMiddleware.RequireProjectMember())
	project.GET("", h.GetProjectStatus)

	// Operator grant path: superadmin reads (any active grant) and full
	// superadmin writes, matching the rest of /api/superadmin.
	admin := e.Group("/api/superadmin/organizations")
	admin.Use(authMiddleware.RequireAuth())
	admin.Use(authMiddleware.RequireSuperadmin())
	admin.GET("/:orgId/entitlement", h.GetOrgEntitlement)
	admin.PUT("/:orgId/entitlement", h.UpdateOrgEntitlement, authMiddleware.RequireSuperadminFull())
}
