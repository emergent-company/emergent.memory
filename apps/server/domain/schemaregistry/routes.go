package schemaregistry

import (
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// RegisterRoutes registers schema registry routes
func RegisterRoutes(e *echo.Echo, h *Handler, authMiddleware *auth.Middleware) {
	// All schema-registry endpoints require authentication
	g := e.Group("/api/schema-registry")
	g.Use(authMiddleware.RequireAuth())
	g.Use(authMiddleware.RequireProjectTokenScope())
	g.Use(authMiddleware.RequireProjectMember())

	// Get all object types for a project
	g.GET("/projects/:projectId", h.GetProjectTypes)

	// Get the project's retired rows (the discovery read; live list reads never
	// include one). It is a sibling of the types routes rather than
	// `/types/retired` because a declared type may legitimately be named
	// "retired", and a static route would shadow — and so make unreachable — the
	// definition read of that live type.
	g.GET("/projects/:projectId/retired-types", h.ListRetiredTypes)

	// Get a specific object type definition
	g.GET("/projects/:projectId/types/:typeName", h.GetObjectType)

	// Get a specific object type's version history
	g.GET("/projects/:projectId/types/:typeName/versions", h.GetTypeVersionHistory)

	// Get stats for project's schema registry
	g.GET("/projects/:projectId/stats", h.GetTypeStats)

	// Register a custom type for a project (requires schema:write scope for API tokens)
	g.POST("/projects/:projectId/types", h.CreateType, authMiddleware.RequireAPITokenScopes("schema:write"))

	// Update a registered type (requires schema:write scope for API tokens)
	g.PUT("/projects/:projectId/types/:typeName", h.UpdateType, authMiddleware.RequireAPITokenScopes("schema:write"))

	// Delete a registered type (requires schema:write scope for API tokens)
	g.DELETE("/projects/:projectId/types/:typeName", h.DeleteType, authMiddleware.RequireAPITokenScopes("schema:write"))

	// Retire a registered type in place, keeping its definition history (requires
	// schema:write scope for API tokens)
	g.POST("/projects/:projectId/types/:typeName/retire", h.RetireType, authMiddleware.RequireAPITokenScopes("schema:write"))

	// Merge a registered type into another, retyping its objects through an
	// explicit property map and retiring it (requires schema:write scope for API
	// tokens)
	g.POST("/projects/:projectId/types/:typeName/merge", h.MergeType, authMiddleware.RequireAPITokenScopes("schema:write"))

	// Merge a registered relationship type into another, retyping its edges
	// through an explicit property map and retiring it (requires schema:write
	// scope for API tokens)
	g.POST("/projects/:projectId/edge-types/:typeName/merge", h.MergeEdgeType, authMiddleware.RequireAPITokenScopes("schema:write"))

	// Undo an applied merge from its ledger, restoring the objects and the
	// retired row (requires schema:write scope for API tokens)
	g.POST("/projects/:projectId/merges/:mergeId/unmerge", h.UnmergeType, authMiddleware.RequireAPITokenScopes("schema:write"))

	// The shipped catalogue as it applies to this project, so an operator can see
	// what a legacy or hand-authored type could converge onto.
	g.GET("/projects/:projectId/catalog/types", h.GetCatalogueTypes)

	// Ranked merge targets for a source type, with the property overlap a mapping
	// would have to cover.
	g.GET("/projects/:projectId/types/:typeName/merge/candidates", h.GetMergeCandidates)

	// Relationship type CRUD (requires schema:write scope for API tokens)
	g.GET("/projects/:projectId/relationship-types", h.ListRelationshipTypes)
	g.POST("/projects/:projectId/relationship-types", h.CreateRelationshipType, authMiddleware.RequireAPITokenScopes("schema:write"))
	g.PUT("/projects/:projectId/relationship-types/:name", h.UpdateRelationshipType, authMiddleware.RequireAPITokenScopes("schema:write"))
	g.DELETE("/projects/:projectId/relationship-types/:name", h.DeleteRelationshipType, authMiddleware.RequireAPITokenScopes("schema:write"))
}
