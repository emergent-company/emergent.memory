package scheduler

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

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

// TestConsolidationDiscoveryTaskRotatesAcrossProjects is the #1911 regression:
// the hourly pass used to order by a fixed `created_at ASC` with no cursor, so
// the same oldest projects were re-discovered every tick and project 21 onward
// never got a queue. With a batch of one and three projects, successive ticks
// must visit the least recently discovered project — including a project whose
// turn proposed nothing — and come back around to the first after all have run.
func TestConsolidationDiscoveryTaskRotatesAcrossProjects(t *testing.T) {
	db, _, svc, first := mergeSweepFixture(t, "sched_consolidation_rotation")
	ctx := context.Background()

	var orgID uuid.UUID
	require.NoError(t, db.NewRaw(
		`SELECT organization_id FROM kb.projects WHERE id = ?`, first).Scan(ctx, &orgID))
	second := seedDiscoveryProject(t, ctx, db, orgID, "Second Project", 1)
	third := seedDiscoveryProject(t, ctx, db, orgID, "Third Project", 2)

	// The newest project holds a real cross-type duplicate pair, so the rotation
	// must not merely stamp it — it must reach it and materialise its queue.
	name := "Ignis"
	brandKey, burnerKey := "ignis-brand", "ignis-burner"
	_, err := svc.Create(ctx, third, &graph.CreateGraphObjectRequest{
		Type: "ProductBrand", Key: &brandKey, Name: &name,
	}, nil)
	require.NoError(t, err)
	_, err = svc.Create(ctx, third, &graph.CreateGraphObjectRequest{
		Type: "Burner", Key: &burnerKey, Name: &name,
	}, nil)
	require.NoError(t, err)

	task := NewConsolidationDiscoveryTask(
		db, slog.New(slog.NewTextHandler(io.Discard, nil)), svc, 1)

	// Tick 1: the oldest project, the same one the pre-fix query always picked.
	require.NoError(t, task.Run(ctx))
	runs := discoveryLastRuns(t, ctx, db)
	require.Contains(t, runs, first)
	require.NotContains(t, runs, second, "the second project must wait its turn")
	require.NotContains(t, runs, third, "the third project must wait its turn")

	// Tick 2: the next least recently run project, not the first again.
	require.NoError(t, task.Run(ctx))
	runs = discoveryLastRuns(t, ctx, db)
	require.Len(t, runs, 2)
	require.Contains(t, runs, second)

	// Tick 3: the newest project finally gets a turn and its pairs appear.
	require.NoError(t, task.Run(ctx))
	runs = discoveryLastRuns(t, ctx, db)
	require.Len(t, runs, 3)
	require.Contains(t, runs, third)

	var proposed int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.consolidation_pairs
		WHERE project_id = ? AND status = 'proposed'`, third).Scan(ctx, &proposed))
	require.Equal(t, 1, proposed, "the newest project must receive its queue once its turn comes")

	// Tick 4: once every project has run, the rotation wraps to the one whose
	// watermark is oldest rather than stalling.
	_, err = db.NewRaw(`
		UPDATE kb.consolidation_discovery_state
		SET last_run_at = now() - interval '1 day'
		WHERE project_id = ?`, first).Exec(ctx)
	require.NoError(t, err)
	oldStamp := discoveryLastRuns(t, ctx, db)[first]

	require.NoError(t, task.Run(ctx))
	runs = discoveryLastRuns(t, ctx, db)
	require.True(t, runs[first].After(oldStamp),
		"the rotation must return to the least recently discovered project")
}

// seedDiscoveryProject inserts an extra project whose created_at is offset past
// the fixture project, so the created_at tie-break between never-discovered
// projects is deterministic.
func seedDiscoveryProject(t *testing.T, ctx context.Context, db *bun.DB, orgID uuid.UUID, name string, secondsAfterFixture int) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := db.NewRaw(`
		INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?, ?, ?, now() + make_interval(secs => ?), now())`,
		id, name, orgID, secondsAfterFixture).Exec(ctx)
	require.NoError(t, err)
	return id
}

// discoveryLastRuns returns the rotation watermark of every project the discovery
// pass has finished, keyed by project ID. A missing key means the project has not
// had a turn yet.
func discoveryLastRuns(t *testing.T, ctx context.Context, db *bun.DB) map[uuid.UUID]time.Time {
	t.Helper()
	var rows []struct {
		ProjectID uuid.UUID `bun:"project_id"`
		LastRunAt time.Time `bun:"last_run_at"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT project_id, last_run_at
		FROM kb.consolidation_discovery_state
		WHERE last_run_at IS NOT NULL`).Scan(ctx, &rows))
	out := make(map[uuid.UUID]time.Time, len(rows))
	for _, r := range rows {
		out[r.ProjectID] = r.LastRunAt
	}
	return out
}
