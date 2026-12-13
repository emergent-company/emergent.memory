package schemaregistry

import (
	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// mergeSinks is the side-effect half of a merge: the journal sink that records
// the conversion, and the embedding enqueuer that re-queues the retyped objects
// (an object's type is part of its embedding text, so their stored vectors are
// stale until it runs).
//
// Both are optional on purpose. They are side effects, not responsibilities: an
// app that runs no journal or no embedding workers still supports merging, it
// just records and re-embeds nothing. Declaring them optional also keeps a
// focused binary — a CLI, an ops command — from refusing to boot because the
// server's full graph is not assembled around it.
type mergeSinks struct {
	fx.In

	Sink     graph.EventSink         `optional:"true"`
	Enqueuer graph.EmbeddingEnqueuer `optional:"true"`
}

// Module provides the schema registry domain
var Module = fx.Module("schemaregistry",
	// The embedded catalogue is a dependency of the write path now: a create or
	// update validates the tree against it and projects a catalogue parent's
	// ancestors (design D5, D7). It is provided once here rather than loaded per
	// request, and the same value feeds the ancestry reconciliation, so the two
	// cannot disagree about a spelling or a definition.
	fx.Provide(NewShippedCatalogue),
	fx.Provide(NewRepository),
	// A merge is the one registry write that changes graph objects, so it needs
	// the two side effects a repository does not otherwise have. They are
	// attached here rather than made required constructor arguments, so a CLI or
	// a test can build a Repository without them.
	fx.Decorate(func(repo *Repository, sinks mergeSinks) *Repository {
		return repo.withOptions(
			WithEventSink(sinks.Sink),
			WithEmbeddingEnqueuer(sinks.Enqueuer),
		)
	}),
	fx.Provide(NewHandler),
	fx.Invoke(RegisterRoutes),
	fx.Invoke(RegisterTreeReconcile),
)
