package discoveryjobs

import (
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// RegisterRoutes registers the discovery jobs routes
func RegisterRoutes(e *echo.Echo, h *Handler, authMiddleware *auth.Middleware) {
	g := e.Group("/api/discovery-jobs")
	g.Use(authMiddleware.RequireAuth())
	g.Use(authMiddleware.RequireProjectTokenScope())
	g.Use(authMiddleware.RequireProjectMember())

	// Read operations - require discovery:read scope
	readGroup := g.Group("")
	readGroup.Use(authMiddleware.RequireAPITokenScopes("discovery:read"))
	readGroup.GET("/:jobId", h.GetJobStatus)
	readGroup.GET("/projects/:projectId", h.ListJobs)
	// The review page's read: a pending pack's install preview, proved against
	// the project's live tree and answered without writing anything.
	readGroup.GET("/packs/:packId/review", h.ReviewPack)

	// Write operations - require discovery:write scope
	writeGroup := g.Group("")
	writeGroup.Use(authMiddleware.RequireAPITokenScopes("discovery:write"))
	writeGroup.POST("/projects/:projectId/start", h.StartDiscovery)
	writeGroup.POST("/:jobId/retry", h.RetryDiscovery)
	writeGroup.DELETE("/:jobId", h.CancelJob)
	writeGroup.POST("/:jobId/finalize", h.FinalizeDiscovery)
}
