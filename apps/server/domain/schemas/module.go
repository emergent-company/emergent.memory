package schemas

import (
	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// Module provides the schemas domain
var Module = fx.Module("schemas",
	fx.Provide(NewRepository),
	fx.Provide(NewService),
	fx.Provide(NewHandler),
	fx.Provide(NewSchemaMigrationJobWorker),
	fx.Invoke(RegisterRoutes),
	fx.Invoke(RegisterSchemaMigrationWorkerLifecycle),
	// The type tree's one walk, inverted into the graph module's schema
	// provider: graph cannot import this package, so it declares the interface
	// and the object write path resolves through ResolveTypeSet here (design
	// D9, D10).
	fx.Provide(func() graph.EffectiveTypeResolver { return NewEffectiveTypeResolver() }),
)
