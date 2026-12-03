package skills

import (
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// RegisterRoutes registers skill routes on the Echo instance.
func RegisterRoutes(e *echo.Echo, h *Handler, authMiddleware *auth.Middleware) {
	// Public agent-skills discovery. `npx skills add <host>` fetches these
	// before any authentication and installs a built-in memory-* skill, so
	// they must stay outside the authenticated groups. They serve only the
	// generated snapshot of the built-in catalog (see discovery.go).
	e.GET("/.well-known/agent-skills/index.json", h.AgentSkillsIndex)
	e.GET("/.well-known/agent-skills/:name/:file", h.AgentSkillsArtifact)

	// Global skill endpoints (read: all authenticated users; write: gated on
	// superadmin_full inside the handler — create/update/delete fail closed when
	// the superadmin module is absent).
	global := e.Group("/api/skills")
	global.Use(authMiddleware.RequireAuth())
	global.GET("", h.ListGlobalSkills)
	global.POST("", h.CreateGlobalSkill)
	// Plan or confirm an install from a source. The target scope travels in the
	// body, so the authorization each scope mirrors is applied inside the handler
	// (before any fetch) rather than by a route group.
	global.POST("/import", h.ImportSkill)
	global.GET("/:id", h.GetSkill)
	global.PATCH("/:id", h.UpdateGlobalSkill)
	global.DELETE("/:id", h.DeleteGlobalSkill)

	// Bundle files. Read is the same authority as the skill itself; a global
	// bundle write is a global skill mutation, so it is superadmin_full-gated.
	global.GET("/:id/files", h.ListGlobalSkillFiles)
	global.GET("/:id/files/*", h.DownloadGlobalSkillFile)
	global.PUT("/:id/files", h.PutGlobalSkillFiles)

	// Org-scoped skill endpoints
	orgs := e.Group("/api/orgs/:orgId/skills")
	orgs.Use(authMiddleware.RequireAuth())
	orgs.GET("", h.ListOrgSkills)
	orgs.POST("", h.CreateOrgSkill)
	orgs.PATCH("/:id", h.UpdateOrgSkill)
	orgs.DELETE("/:id", h.DeleteOrgSkill)

	// Bundle files, gated by the same org + skill ownership as the skill routes.
	orgs.GET("/:id/files", h.ListOrgSkillFiles)
	orgs.GET("/:id/files/*", h.DownloadOrgSkillFile)
	orgs.PUT("/:id/files", h.PutOrgSkillFiles)

	// Project-scoped skill endpoints
	projects := e.Group("/api/projects/:projectId/skills")
	projects.Use(authMiddleware.RequireAuth())
	projects.Use(authMiddleware.RequireProjectTokenScope())
	projects.GET("", h.ListProjectSkills)
	projects.POST("", h.CreateProjectSkill)
	projects.PATCH("/:id", h.UpdateProjectSkill)
	projects.DELETE("/:id", h.DeleteProjectSkill)
	projects.POST("/:id/restore", h.RestoreProjectSkill)

	// Usage insights: how often each skill was actually served, by agent and by
	// counting site. Read-only, same project-membership authority as the list.
	projects.GET("/insights", h.GetProjectSkillInsights)

	// Bundle files, gated by the same project + skill ownership as the skill
	// routes.
	projects.GET("/:id/files", h.ListProjectSkillFiles)
	projects.GET("/:id/files/*", h.DownloadProjectSkillFile)
	projects.PUT("/:id/files", h.PutProjectSkillFiles)

	// Skill catalog browse. Read-only and independent of the current project:
	// every authenticated user sees the same embedded built-in + curated set.
	// Detail includes the entry's SKILL.md; install is the normal skill import
	// (POST /api/skills, /api/orgs/:orgId/skills, .../skills), not a second
	// ingest path.
	skillCatalog := e.Group("/api/skill-catalog")
	skillCatalog.Use(authMiddleware.RequireAuth())
	skillCatalog.GET("", h.ListCatalogSkills)
	skillCatalog.GET("/:name", h.GetCatalogSkill)

	// Skill-capture proposal inbox. Kept under the skills group so project
	// membership + token scope are enforced by the same middleware.
	projects.GET("/proposals", h.ListSkillProposals)
	projects.GET("/proposals/:proposalId", h.GetSkillProposal)
	projects.POST("/proposals/:proposalId/approve", h.ApproveSkillProposal)
	projects.POST("/proposals/:proposalId/reject", h.RejectSkillProposal)
}
