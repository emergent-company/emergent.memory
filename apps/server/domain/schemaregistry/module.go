package schemaregistry

import (
	"go.uber.org/fx"
)

// Module provides the schema registry domain
var Module = fx.Module("schemaregistry",
	// The embedded catalogue is a dependency of the write path now: a create or
	// update validates the tree against it and projects a catalogue parent's
	// ancestors (design D5, D7). It is provided once here rather than loaded per
	// request, and the same value feeds the ancestry reconciliation, so the two
	// cannot disagree about a spelling or a definition.
	fx.Provide(NewShippedCatalogue),
	fx.Provide(NewRepository),
	fx.Provide(NewHandler),
	fx.Invoke(RegisterRoutes),
	fx.Invoke(RegisterTreeReconcile),
)
