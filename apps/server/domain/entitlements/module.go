package entitlements

import "go.uber.org/fx"

// Module provides the plan-entitlement seam and its HTTP surfaces.
var Module = fx.Module("entitlements",
	fx.Provide(
		NewRepository,
		NewService,
		NewHandler,
	),
	fx.Invoke(RegisterRoutes),
)
