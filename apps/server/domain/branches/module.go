package branches

import (
	"github.com/labstack/echo/v5"
	"github.com/uptrace/bun"
	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// Module provides branches dependencies
var Module = fx.Options(
	fx.Provide(newStoreFromDB),
	fx.Provide(newService),
	fx.Provide(NewHandler),
	fx.Invoke(RegisterBranchesRoutes),
)

// serviceParams bundles the branches service's dependencies. The notification
// resolver is optional: a process built without the notifications domain (CLI,
// dev MCP, tests) still deletes branches, it just has no inbox row to clear.
type serviceParams struct {
	fx.In

	Store         *Store
	Notifications NotificationResolver `optional:"true"`
}

// newService is the fx constructor for Service. NewService stays the plain
// constructor for callers that hold a store and no resolver (tests, helpers).
func newService(p serviceParams) *Service {
	return &Service{store: p.Store, notifications: p.Notifications}
}

// RegisterBranchesRoutes registers branch routes
func RegisterBranchesRoutes(e *echo.Echo, h *Handler, authMiddleware *auth.Middleware) {
	RegisterRoutes(e, h, authMiddleware)
}

// newStoreFromDB creates a branches store with the bun DB (fx constructor)
func newStoreFromDB(db *bun.DB) *Store {
	return NewStore(db)
}
