package scheduler

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// TestConsolidationDiscoveryTaskRunsForDefaultProjectAndRespectsOptOut pins the
// scheduler side: discovery is on by default (a flag-gated queue would be dead on
// every existing project), it materialises the queue through the task, and a
// project that sets consolidation.enabled=false is skipped.
func TestConsolidationDiscoveryTaskRunsForDefaultProjectAndRespectsOptOut(t *testing.T) {
	db, _, svc, pid := mergeSweepFixture(t, "sched_consolidation")
	ctx := context.Background()

	name := "Ignis"
	brandKey, burnerKey := "ignis-brand", "ignis-burner"
	_, err := svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{
		Type: "ProductBrand", Key: &brandKey, Name: &name,
	}, nil)
	require.NoError(t, err)
	_, err = svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{
		Type: "Burner", Key: &burnerKey, Name: &name,
	}, nil)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	task := NewConsolidationDiscoveryTask(db, log, svc, 10)
	require.NoError(t, task.Run(ctx))

	var proposed int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.consolidation_pairs
		WHERE project_id = ? AND status = 'proposed'`, pid).Scan(ctx, &proposed))
	require.Equal(t, 1, proposed, "the task must materialise the cross-type pair")

	// Opting out leaves the existing queue alone but proposes nothing new.
	_, err = db.NewRaw(`
		UPDATE kb.consolidation_pairs SET status = 'stale' WHERE project_id = ?`, pid).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		UPDATE kb.projects SET pipeline_policy = '{"consolidation":{"enabled":false}}'::jsonb
		WHERE id = ?`, pid).Exec(ctx)
	require.NoError(t, err)

	require.NoError(t, task.Run(ctx))
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.consolidation_pairs
		WHERE project_id = ? AND status = 'proposed'`, pid).Scan(ctx, &proposed))
	require.Zero(t, proposed, "an opted-out project must not be discovered")
}
