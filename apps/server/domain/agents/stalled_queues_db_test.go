package agents

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestListQueues_OldestPendingSeconds pins the wait age that turns a queue depth
// into an observation. Depth alone reads the same for a queue draining a backlog
// and a queue nothing is claiming; the age of the oldest pending job is what
// separates them, so it must be reported even while a worker is mid-run.
func TestListQueues_OldestPendingSeconds(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_queue_oldest")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "oldest-agent")

	require.NoError(t, repo.UpsertQueue(ctx, &AgentQueue{
		ProjectID: projectID, Name: "coding", DisplayName: "Coding", Concurrency: 1, Enabled: true,
	}))

	// Two jobs: the older one must set the reported age, the newer must not
	// pull it down.
	older, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "coding"})
	require.NoError(t, err)
	newer, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "coding"})
	require.NoError(t, err)

	_, err = tdb.DB.NewRaw(
		`UPDATE kb.agent_run_jobs SET created_at = now() - interval '50 minutes' WHERE run_id = ?`,
		older.ID).Exec(ctx)
	require.NoError(t, err)
	_, err = tdb.DB.NewRaw(
		`UPDATE kb.agent_run_jobs SET created_at = now() - interval '2 minutes' WHERE run_id = ?`,
		newer.ID).Exec(ctx)
	require.NoError(t, err)

	queues, err := repo.ListQueues(ctx, projectID)
	require.NoError(t, err)
	var coding *AgentQueue
	for i := range queues {
		if queues[i].Name == "coding" {
			coding = &queues[i]
		}
	}
	require.NotNil(t, coding)
	require.Equal(t, 2, coding.Pending)
	require.Equal(t, 0, coding.Processing)
	// Generous bounds: the point is that it reports the oldest job's age, not
	// that it computes to the second.
	require.GreaterOrEqual(t, coding.OldestPendingSeconds, 49*60)
	require.Less(t, coding.OldestPendingSeconds, 51*60)

	// A queue with nothing pending reports no wait rather than a stale one.
	empty, err := repo.ListQueues(ctx, projectID)
	require.NoError(t, err)
	for i := range empty {
		if empty[i].Name == DefaultQueueName {
			require.Equal(t, 0, empty[i].OldestPendingSeconds)
		}
	}
}

// TestStalledQueues_ReportsWaitingWorkWithNoWorker pins the starvation shape the
// reaper reports: pending work, nothing processing, and an oldest wait past the
// grace. The three negative cases are the ones that make the signal trustworthy
// — work in flight is a busy queue, a wait inside the grace is a worker about to
// claim, and another project's queue must never appear here.
func TestStalledQueues_ReportsWaitingWorkWithNoWorker(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_queue_stalled")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "stalled-agent")

	// Stalled: one pending job, aged past the grace, nothing processing.
	stalled, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "stalled"})
	require.NoError(t, err)
	_, err = tdb.DB.NewRaw(
		`UPDATE kb.agent_run_jobs SET created_at = now() - interval '10 minutes' WHERE run_id = ?`,
		stalled.ID).Exec(ctx)
	require.NoError(t, err)

	// Busy: one pending job, one claimed (processing) — a queue doing its job.
	busyPending, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "busy"})
	require.NoError(t, err)
	_, err = repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "busy"})
	require.NoError(t, err)
	_, err = tdb.DB.NewRaw(
		`UPDATE kb.agent_run_jobs SET created_at = now() - interval '10 minutes' WHERE run_id = ?`,
		busyPending.ID).Exec(ctx)
	require.NoError(t, err)
	claimed, err := repo.ClaimNextJobInQueue(ctx, projectID, "busy")
	require.NoError(t, err)
	require.NotNil(t, claimed)

	// Fresh: a pending job inside the grace window.
	_, err = repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "fresh"})
	require.NoError(t, err)

	stalls, err := repo.StalledQueues(ctx, 3*time.Minute)
	require.NoError(t, err)

	names := map[string]AgentQueueStall{}
	for _, s := range stalls {
		require.Equal(t, projectID, s.ProjectID)
		names[s.Queue] = s
	}
	_, ok := names["stalled"]
	require.True(t, ok, "a queue waiting past the grace with nothing processing must be reported: %+v", stalls)
	require.Equal(t, 1, names["stalled"].Pending)
	require.GreaterOrEqual(t, names["stalled"].OldestPendingSeconds, 9*60)
	_, ok = names["busy"]
	require.False(t, ok, "a queue with a job in processing is not stalled")
	_, ok = names["fresh"]
	require.False(t, ok, "a wait inside the grace is not a stall")

	// A generous grace clears the same queue: the sweep reports only what has
	// outlived the window it was given.
	stalls, err = repo.StalledQueues(ctx, time.Hour)
	require.NoError(t, err)
	require.Empty(t, stalls)
}

// TestStalledQueues_ProjectIsolated guards the cross-project query: queues are
// per project, so one project's stalled queue must carry its own project id and
// must not absorb another project's name.
func TestStalledQueues_ProjectIsolated(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_queue_stalled_projects")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectA := insertOrgAndProject(t, tdb.DB, ctx)
	_, projectB := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)

	agentA := insertRuntimeAgent(t, tdb.DB, ctx, projectA, "stalled-a")
	agentB := insertRuntimeAgent(t, tdb.DB, ctx, projectB, "stalled-b")

	// The same queue name in both projects, each with one aged pending job.
	for _, agentID := range []string{agentA, agentB} {
		run, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "coding"})
		require.NoError(t, err)
		_, err = tdb.DB.NewRaw(
			`UPDATE kb.agent_run_jobs SET created_at = now() - interval '10 minutes' WHERE run_id = ?`,
			run.ID).Exec(ctx)
		require.NoError(t, err)
	}

	stalls, err := repo.StalledQueues(ctx, 3*time.Minute)
	require.NoError(t, err)
	require.Len(t, stalls, 2)
	require.ElementsMatch(t, []string{projectA, projectB}, []string{stalls[0].ProjectID, stalls[1].ProjectID})
	for _, s := range stalls {
		require.Equal(t, "coding", s.Queue)
	}
}
