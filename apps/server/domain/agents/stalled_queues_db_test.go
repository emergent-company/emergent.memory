package agents

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// mustQueue creates the queue row a job must sit on to be claimable in the first
// place. The stall queries join kb.agent_queues because a queue row that is
// missing (already the undispatchable sweep's business) or disabled (operator
// intent) is not a dead consumer, so a fixture that only inserts jobs now tests
// nothing.
func mustQueue(t *testing.T, repo *Repository, ctx context.Context, projectID, name string, enabled bool) {
	t.Helper()
	require.NoError(t, repo.UpsertQueue(ctx, &AgentQueue{
		ProjectID:   projectID,
		Name:        name,
		DisplayName: name,
		Concurrency: 1,
		Enabled:     true,
	}))
	if enabled {
		return
	}
	// A disabled queue is set with an UPDATE, because bun omits a zero-valued
	// bool on insert and `enabled` defaults to true — so UpsertQueue(q{Enabled:
	// false}) silently creates an enabled row. UPDATE is also the only path the
	// API has: a created queue always starts enabled, and disabling is a PATCH.
	_, err := repo.db.ExecContext(ctx,
		`UPDATE kb.agent_queues SET enabled = false WHERE project_id = ? AND name = ?`,
		projectID, name)
	require.NoError(t, err)
}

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

	mustQueue(t, repo, ctx, projectID, "coding", true)
	mustQueue(t, repo, ctx, projectID, "quiet", true)

	// Two jobs: the older one must set the reported age, the newer must not
	// pull it down.
	older, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "coding"})
	require.NoError(t, err)
	newer, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "coding"})
	require.NoError(t, err)

	_, err = tdb.DB.NewRaw(
		`UPDATE kb.agent_run_jobs SET created_at = now() - interval '50 minutes', next_run_at = now() - interval '50 minutes' WHERE run_id = ?`,
		older.ID).Exec(ctx)
	require.NoError(t, err)
	_, err = tdb.DB.NewRaw(
		`UPDATE kb.agent_run_jobs SET created_at = now() - interval '2 minutes' WHERE run_id = ?`,
		newer.ID).Exec(ctx)
	require.NoError(t, err)

	queues, err := repo.ListQueues(ctx, projectID)
	require.NoError(t, err)
	byName := map[string]AgentQueue{}
	for _, q := range queues {
		byName[q.Name] = q
	}
	coding, ok := byName["coding"]
	require.True(t, ok)
	require.Equal(t, 2, coding.Pending)
	require.Equal(t, 0, coding.Processing)
	// Generous bounds: the point is that it reports the oldest job's age, not
	// that it computes to the second.
	require.GreaterOrEqual(t, coding.OldestPendingSeconds, 49*60)
	require.Less(t, coding.OldestPendingSeconds, 51*60)
	// Due since 50 minutes with nothing processing: the board renders the
	// server's verdict, so it must arrive here, not be re-derived from counters.
	require.True(t, coding.Stalled, "an aged unclaimed job on an enabled queue is stalled")

	// A queue with nothing pending reports no wait rather than a stale one, and
	// is not stalled.
	quiet, ok := byName["quiet"]
	require.True(t, ok)
	require.Equal(t, 0, quiet.OldestPendingSeconds)
	require.False(t, quiet.Stalled)
}

// TestStalledQueues_ReportsWaitingWorkWithNoWorker pins the starvation shape the
// reaper reports: work that is due, nothing processing, and an oldest wait past
// the grace. The negative cases are what make the signal trustworthy — work in
// flight is a busy queue, a wait inside the grace is a worker about to claim, a
// retry in backoff is work no worker should claim yet, a disabled queue is
// operator intent, and another project's queue must never appear here.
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

	for _, q := range []struct {
		name    string
		enabled bool
	}{
		{"stalled", true},
		{"busy", true},
		{"fresh", true},
		{"backoff", true},
		{"paused", false},
	} {
		mustQueue(t, repo, ctx, projectID, q.name, q.enabled)
	}

	ageJob := func(runID string, createdAgo, dueIn string) {
		t.Helper()
		_, err := tdb.DB.NewRaw(
			`UPDATE kb.agent_run_jobs SET created_at = now() - ?::interval, next_run_at = now() + ?::interval WHERE run_id = ?`,
			createdAgo, dueIn, runID).Exec(ctx)
		require.NoError(t, err)
	}

	// Stalled: one pending job, created and due well past the grace, nothing
	// processing.
	stalled, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "stalled"})
	require.NoError(t, err)
	ageJob(stalled.ID, "10 minutes", "-10 minutes")

	// Busy: one pending job, one claimed (processing) — a queue doing its job.
	busyPending, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "busy"})
	require.NoError(t, err)
	_, err = repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "busy"})
	require.NoError(t, err)
	ageJob(busyPending.ID, "10 minutes", "-10 minutes")
	claimed, err := repo.ClaimNextJobInQueue(ctx, projectID, "busy")
	require.NoError(t, err)
	require.NotNil(t, claimed)

	// Fresh: a pending job inside the grace window.
	_, err = repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "fresh"})
	require.NoError(t, err)

	// Backoff: created long ago, but requeued with a future next_run_at, so no
	// worker should have claimed it yet. `created_at` alone would call this a
	// stall for the whole backoff window (up to an hour).
	backoff, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "backoff"})
	require.NoError(t, err)
	ageJob(backoff.ID, "40 minutes", "30 minutes")

	// Paused: an aged, due job on a queue an operator disabled. Disabling is
	// reversible intent and the worker only polls enabled rows, so the backlog
	// waiting is expected — and must not read as a dead consumer.
	paused, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "paused"})
	require.NoError(t, err)
	ageJob(paused.ID, "10 minutes", "-10 minutes")

	stalls, err := repo.StalledQueues(ctx, StalledQueueGrace)
	require.NoError(t, err)

	names := map[string]AgentQueueStall{}
	for _, s := range stalls {
		require.Equal(t, projectID, s.ProjectID)
		names[s.Queue] = s
	}
	_, ok := names["stalled"]
	require.True(t, ok, "a queue due past the grace with nothing processing must be reported: %+v", stalls)
	require.Equal(t, 1, names["stalled"].Pending)
	require.GreaterOrEqual(t, names["stalled"].OldestPendingSeconds, 9*60)
	for _, notStalled := range []string{"busy", "fresh", "backoff", "paused"} {
		_, ok := names[notStalled]
		require.False(t, ok, "queue %q must not be reported as stalled: %+v", notStalled, stalls)
	}

	// A generous grace clears the same queue: the sweep reports only what has
	// outlived the window it was given.
	stalls, err = repo.StalledQueues(ctx, time.Hour)
	require.NoError(t, err)
	require.Empty(t, stalls)
}

// TestListQueues_StalledExcludesBackoffAndDisabled pins the board's own view of
// the same rule. The queue readout is the source of the warning an operator sees,
// so it must not warn where the reaper's log stays silent: a retry waiting out
// its backoff, and a queue deliberately disabled, both hold pending work with
// nothing processing and neither is a stalled queue.
func TestListQueues_StalledExcludesBackoffAndDisabled(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_queue_stalled_board")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "board-agent")

	mustQueue(t, repo, ctx, projectID, "backoff", true)
	mustQueue(t, repo, ctx, projectID, "paused", false)

	backoff, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "backoff"})
	require.NoError(t, err)
	_, err = tdb.DB.NewRaw(
		`UPDATE kb.agent_run_jobs SET created_at = now() - interval '40 minutes', next_run_at = now() + interval '30 minutes' WHERE run_id = ?`,
		backoff.ID).Exec(ctx)
	require.NoError(t, err)

	paused, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "paused"})
	require.NoError(t, err)
	// Both ages must be moved: `next_run_at` is what the stall test reads, so a
	// fixture that ages only `created_at` leaves the job due now, stalled false for
	// the wrong reason, and the `enabled` term untested — deleting it from the
	// depth query would not fail this test.
	_, err = tdb.DB.NewRaw(
		`UPDATE kb.agent_run_jobs SET created_at = now() - interval '10 minutes', next_run_at = now() - interval '10 minutes' WHERE run_id = ?`,
		paused.ID).Exec(ctx)
	require.NoError(t, err)

	queues, err := repo.ListQueues(ctx, projectID)
	require.NoError(t, err)
	for _, q := range queues {
		switch q.Name {
		case "backoff":
			// The wait is still reported — the work has waited 40 minutes — but
			// it is not a stall.
			require.Equal(t, 1, q.Pending)
			require.GreaterOrEqual(t, q.OldestPendingSeconds, 39*60)
			require.False(t, q.Stalled, "a retry waiting out its backoff is not a stall")
		case "paused":
			require.Equal(t, 1, q.Pending)
			require.False(t, q.Stalled, "a disabled queue's backlog is operator intent")
		}
	}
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

	// The same queue name in both projects, each with one aged, due pending job.
	for _, p := range []struct {
		projectID string
		agentID   string
	}{{projectA, agentA}, {projectB, agentB}} {
		mustQueue(t, repo, ctx, p.projectID, "coding", true)
		run, err := repo.CreateRunQueued(ctx, p.agentID, 1, CreateRunQueuedOptions{Queue: "coding"})
		require.NoError(t, err)
		_, err = tdb.DB.NewRaw(
			`UPDATE kb.agent_run_jobs SET created_at = now() - interval '10 minutes', next_run_at = now() - interval '10 minutes' WHERE run_id = ?`,
			run.ID).Exec(ctx)
		require.NoError(t, err)
	}

	stalls, err := repo.StalledQueues(ctx, StalledQueueGrace)
	require.NoError(t, err)
	require.Len(t, stalls, 2)
	require.ElementsMatch(t, []string{projectA, projectB}, []string{stalls[0].ProjectID, stalls[1].ProjectID})
	for _, s := range stalls {
		require.Equal(t, "coding", s.Queue)
	}
}

// TestReportStalledQueues_LogsTransitions pins the reaper's log discipline: the
// sweep runs every five minutes and a stopped worker stays stopped, so a warning
// per sweep is 288 identical lines a day per queue that bury the one moment an
// operator needs — when the stall began. One warning on entry, one recovery line
// on exit, nothing in between.
func TestReportStalledQueues_LogsTransitions(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_queue_stall_log")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "log-agent")
	mustQueue(t, repo, ctx, projectID, "coding", true)

	run, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{Queue: "coding"})
	require.NoError(t, err)
	_, err = tdb.DB.NewRaw(
		`UPDATE kb.agent_run_jobs SET created_at = now() - interval '10 minutes', next_run_at = now() - interval '10 minutes' WHERE run_id = ?`,
		run.ID).Exec(ctx)
	require.NoError(t, err)

	var buf bytes.Buffer
	reaper := NewStaleRunReaper(repo, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	reaper.reportStalledQueues(ctx)
	require.Equal(t, 1, strings.Count(buf.String(), "agent queue is stalled"), "entry must warn once: %s", buf.String())

	reaper.reportStalledQueues(ctx)
	require.Equal(t, 1, strings.Count(buf.String(), "agent queue is stalled"), "a second sweep over the same stall must not warn again: %s", buf.String())

	// A worker claims the job: the queue leaves the stalled set, once.
	claimed, err := repo.ClaimNextJobInQueue(ctx, projectID, "coding")
	require.NoError(t, err)
	require.NotNil(t, claimed)

	reaper.reportStalledQueues(ctx)
	require.Equal(t, 1, strings.Count(buf.String(), "no longer stalled"), "recovery must be reported once: %s", buf.String())

	reaper.reportStalledQueues(ctx)
	require.Equal(t, 1, strings.Count(buf.String(), "no longer stalled"), "a healthy sweep must stay quiet: %s", buf.String())
}
