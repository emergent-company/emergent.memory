package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// ConsolidationDiscoveryTask materialises duplicate-object pairs into
// kb.consolidation_pairs for projects that opted in.
//
// It is deliberately model-free and writes nothing to the graph: discovery is
// deterministic SQL (exact duplicate names across types, one anchor per name
// group, plus an optional embedding-based near-duplicate band), and the only
// thing it produces is a queue an agent drains. That split keeps the 30k-object
// scan out of a token budget and makes the queue resumable and observable —
// `proposed` trending to zero is the convergence signal.
type ConsolidationDiscoveryTask struct {
	db           *bun.DB
	log          *slog.Logger
	graph        *graph.Service
	projectBatch int
}

const (
	// defaultConsolidationProjectBatch bounds how many opted-in projects one run
	// touches, so a fleet with many projects cannot turn one hourly tick into an
	// unbounded scan.
	defaultConsolidationProjectBatch = 20
)

// consolidationDiscoveryLockKey is a stable, arbitrary Postgres session-level
// advisory-lock key so concurrent replicas cannot run discovery at the same time.
// Discovery is idempotent, but two runs would duplicate work and both hold write
// locks on the same pair rows.
const consolidationDiscoveryLockKey int64 = 0x6d656d636f6e736f // "memconso"

// NewConsolidationDiscoveryTask creates the discovery task. A non-positive
// projectBatch falls back to the default.
func NewConsolidationDiscoveryTask(db *bun.DB, log *slog.Logger, graphSvc *graph.Service, projectBatch int) *ConsolidationDiscoveryTask {
	if projectBatch <= 0 {
		projectBatch = defaultConsolidationProjectBatch
	}
	return &ConsolidationDiscoveryTask{
		db:           db,
		log:          log.With(logger.Scope("scheduler.consolidation_discovery")),
		graph:        graphSvc,
		projectBatch: projectBatch,
	}
}

// consolidationProject is one opted-in project and its per-run discovery knobs.
type consolidationProject struct {
	ID       uuid.UUID `bun:"id"`
	MaxPairs int       `bun:"max_pairs"`
	// SimilarEnabled opts the project into band 3 (near-duplicate names within a
	// type). Off by default: the embedding pass costs a vector index probe per
	// anchor, so a deployment measures it before turning it on.
	SimilarEnabled bool `bun:"similar_enabled"`
	// SimilarThreshold is the cosine-similarity floor for band 3 (0 = default).
	SimilarThreshold float64 `bun:"similar_threshold"`
	// SimilarNeighbors is the k of the per-anchor vector kNN (0 = default).
	SimilarNeighbors int `bun:"similar_neighbors"`
	// SimilarMaxAnchors bounds embedded heads probed per run (0 = default).
	SimilarMaxAnchors int `bun:"similar_max_anchors"`
}

// consolidationProjectsQuery selects the projects discovery runs for. It is
// enabled by default and opt-out: a queue nobody drains is inert, but one an
// agent drains nightly is the whole point of the feature, so requiring a flag
// would leave it dead on every existing project. A project sets
// pipeline_policy.consolidation.enabled=false to opt out, and
// max_pairs_per_run bounds its own run. The per-run cap defaults to 0, which
// DiscoverConsolidationPairs maps to its default.
//
// Band 3 is the opposite: opt-in via
// pipeline_policy.consolidation.similar_enabled=true, with optional
// similar_threshold / similar_neighbors / similar_max_anchors overrides, because
// it is the only part of discovery that touches the embedding index and its cost
// gate is a measurement on the production corpus, not a guess.
//
// The optional-fraction regex spells its quantifier `{0,1}` rather than `?` on
// purpose: this goes through bun's NewRaw, which replaces every `?` in the
// statement with a placeholder without parsing string literals, so a `?` inside
// a regex silently consumes an argument and leaves the SQL malformed ("syntax
// error at end of input"). Keep this query free of `?` inside literals.
const consolidationProjectsQuery = `
	SELECT p.id,
	       CASE WHEN p.pipeline_policy->'consolidation'->>'max_pairs_per_run' ~ '^[0-9]+$'
	            THEN (p.pipeline_policy->'consolidation'->>'max_pairs_per_run')::int
	            ELSE 0 END AS max_pairs,
	       COALESCE(p.pipeline_policy->'consolidation'->>'similar_enabled', 'false') = 'true'
	            AS similar_enabled,
	       CASE WHEN p.pipeline_policy->'consolidation'->>'similar_threshold' ~ '^[0-9]+(\.[0-9]+){0,1}$'
	            THEN (p.pipeline_policy->'consolidation'->>'similar_threshold')::double precision
	            ELSE 0 END AS similar_threshold,
	       CASE WHEN p.pipeline_policy->'consolidation'->>'similar_neighbors' ~ '^[0-9]+$'
	            THEN (p.pipeline_policy->'consolidation'->>'similar_neighbors')::int
	            ELSE 0 END AS similar_neighbors,
	       CASE WHEN p.pipeline_policy->'consolidation'->>'similar_max_anchors' ~ '^[0-9]+$'
	            THEN (p.pipeline_policy->'consolidation'->>'similar_max_anchors')::int
	            ELSE 0 END AS similar_max_anchors
	FROM kb.projects p
	WHERE p.deleted_at IS NULL
	  AND COALESCE(p.pipeline_policy->'consolidation'->>'enabled', 'true') <> 'false'
	ORDER BY p.created_at ASC, p.id ASC
	LIMIT ?`

// Run materialises pairs for a bounded batch of opted-in projects.
func (t *ConsolidationDiscoveryTask) Run(ctx context.Context) error {
	if t.graph == nil {
		t.log.Warn("consolidation discovery skipped: graph service not wired")
		return nil
	}

	release, err := t.acquireLock(ctx)
	if err != nil {
		t.log.Warn("consolidation discovery skipped: could not determine lock", logger.Error(err))
		return nil
	}
	if release == nil {
		t.log.Debug("consolidation discovery skipped: another run is in progress")
		return nil
	}
	defer release()

	start := time.Now()

	var projects []consolidationProject
	if err := t.db.NewRaw(consolidationProjectsQuery, t.projectBatch).Scan(ctx, &projects); err != nil {
		return fmt.Errorf("select consolidation projects: %w", err)
	}
	if len(projects) == 0 {
		t.log.Debug("consolidation discovery: no opted-in projects")
		return nil
	}

	proposed, similar, staled, failed := 0, 0, 0, 0
	for _, p := range projects {
		if ctx.Err() != nil {
			break
		}
		res, derr := t.graph.DiscoverConsolidationPairs(ctx, p.ID,
			graph.ConsolidationDiscoveryOptions{
				MaxPairs: p.MaxPairs,
				Similarity: graph.ConsolidationSimilarityOptions{
					Enabled:    p.SimilarEnabled,
					Threshold:  float32(p.SimilarThreshold),
					Neighbors:  p.SimilarNeighbors,
					MaxAnchors: p.SimilarMaxAnchors,
				},
			})
		if derr != nil {
			failed++
			t.log.Warn("consolidation discovery failed for project, continuing",
				slog.String("project_id", p.ID.String()), logger.Error(derr))
			continue
		}
		proposed += res.PairsProposed
		similar += res.PairsProposedSimilar
		staled += res.PairsStaled
	}

	if proposed > 0 || staled > 0 || failed > 0 {
		t.log.Info("consolidation discovery completed",
			slog.Int("projects", len(projects)),
			slog.Int("pairs_proposed", proposed),
			slog.Int("pairs_proposed_similar", similar),
			slog.Int("pairs_staled", staled),
			slog.Int("failed_projects", failed),
			slog.Duration("duration", time.Since(start)))
	} else {
		t.log.Debug("consolidation discovery completed",
			slog.Int("projects", len(projects)),
			slog.Duration("duration", time.Since(start)))
	}
	return nil
}

// acquireLock takes a cross-process session-level advisory lock. It returns a
// release func on success, or (nil, nil) when another process holds the lock.
func (t *ConsolidationDiscoveryTask) acquireLock(ctx context.Context) (func(), error) {
	conn, err := t.db.DB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire consolidation discovery lock connection: %w", err)
	}
	var locked bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", consolidationDiscoveryLockKey).Scan(&locked); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("acquire consolidation discovery advisory lock: %w", err)
	}
	if !locked {
		_ = conn.Close()
		return nil, nil
	}
	return func() {
		defer conn.Close()
		releaseCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(releaseCtx, "SELECT pg_advisory_unlock($1)", consolidationDiscoveryLockKey); err != nil {
			t.log.Warn("failed to release consolidation discovery advisory lock", logger.Error(err))
		}
	}, nil
}
