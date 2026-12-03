package scheduler

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// schedSimVec768 builds a pgvector literal of 768 dimensions with 1.0 at the
// given positions, so the cosine similarity of two vectors is
// len(shared)/sqrt(len(a)*len(b)).
func schedSimVec768(dims ...int) string {
	vals := make([]string, 768)
	for i := range vals {
		vals[i] = "0"
	}
	for _, d := range dims {
		vals[d] = "1"
	}
	return "[" + strings.Join(vals, ",") + "]"
}

// TestConsolidationDiscoveryTaskSimilarBandIsOptIn pins the scheduler side of
// band 3: the hourly task never runs the embedding pass for a project that has
// not measured and enabled it, and does materialise the pairs once the project
// sets pipeline_policy.consolidation.similar_enabled=true.
func TestConsolidationDiscoveryTaskSimilarBandIsOptIn(t *testing.T) {
	db, _, svc, pid := mergeSweepFixture(t, "sched_consolidation_similar")
	ctx := context.Background()

	widgetName, widgetProName := "Widget", "Widget Pro"
	widgetKey, widgetProKey := "widget", "widget-pro"
	widget, err := svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{
		Type: "Part", Key: &widgetKey, Name: &widgetName,
	}, nil)
	require.NoError(t, err)
	widgetPro, err := svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{
		Type: "Part", Key: &widgetProKey, Name: &widgetProName,
	}, nil)
	require.NoError(t, err)

	shared := []int{0, 1, 2, 3, 4, 5, 6, 7, 8}
	setSchedEmbedding(t, ctx, db, pid, widget.CanonicalID, schedSimVec768(append(shared, 9)...))
	setSchedEmbedding(t, ctx, db, pid, widgetPro.CanonicalID, schedSimVec768(append(shared, 10)...))

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	task := NewConsolidationDiscoveryTask(db, log, svc, 10)

	bandThree := func() int {
		var n int
		require.NoError(t, db.NewRaw(`
			SELECT count(*) FROM kb.consolidation_pairs
			WHERE project_id = ? AND band = 'similar_same_type'`, pid).Scan(ctx, &n))
		return n
	}

	require.NoError(t, task.Run(ctx))
	require.Zero(t, bandThree(), "band 3 must stay off until the project opts in")

	_, err = db.NewRaw(`
		UPDATE kb.projects
		SET pipeline_policy = '{"consolidation":{"similar_enabled":true}}'::jsonb
		WHERE id = ?`, pid).Exec(ctx)
	require.NoError(t, err)

	require.NoError(t, task.Run(ctx))
	require.Equal(t, 1, bandThree(), "an opted-in project must materialise the band-3 pair")
}

// setSchedEmbedding writes embedding_v2 on one object's live main-graph head.
func setSchedEmbedding(t *testing.T, ctx context.Context, db *bun.DB, pid, canonical uuid.UUID, vec string) {
	t.Helper()
	res, err := db.NewRaw(`
		UPDATE kb.graph_objects
		SET embedding_v2 = ?::vector, embedding_updated_at = now()
		WHERE project_id = ? AND canonical_id = ?
		  AND branch_id IS NULL AND supersedes_id IS NULL AND deleted_at IS NULL`,
		vec, pid, canonical).Exec(ctx)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), n, "exactly one live head must receive the embedding")
}
