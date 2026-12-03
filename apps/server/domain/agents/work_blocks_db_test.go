package agents

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// seedWorkRun inserts an agent run with the step-budget fields these tests need
// and returns its id. subject is empty for a run with no work object.
func seedWorkRun(t *testing.T, ctx context.Context, tdb *bun.DB, agentID, subject string, status AgentRunStatus, stepCount, maxSteps int, suspendReason string) string {
	t.Helper()
	id := uuid.NewString()
	var subjectArg any
	if subject != "" {
		subjectArg = subject
	}
	var suspend any
	if suspendReason != "" {
		suspend = fmt.Sprintf(`{"reason":%q}`, suspendReason)
	}
	_, err := tdb.ExecContext(ctx, `
		INSERT INTO kb.agent_runs
			(id, agent_id, status, started_at, subject_object_id, step_count, max_steps, suspend_context)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?::jsonb)`,
		id, agentID, string(status), time.Now(), subjectArg, stepCount, maxSteps, suspend)
	require.NoError(t, err)
	return id
}

// insertWorkBlock records a durable block, with a nil class when class is
// empty (the shape a binary that predates the class writes).
func insertWorkBlock(t *testing.T, ctx context.Context, tdb *bun.DB, projectID, canonicalID, blockReason, class, runID string) {
	t.Helper()
	var classArg any
	if class != "" {
		classArg = class
	}
	var runArg any
	if runID != "" {
		runArg = runID
	}
	_, err := tdb.ExecContext(ctx, `
		INSERT INTO kb.work_blocks (canonical_id, project_id, reason, failure_class, run_id)
		VALUES (?, ?, ?, ?, ?)`,
		canonicalID, projectID, blockReason, classArg, runArg)
	require.NoError(t, err)
}

// insertRunJob records a dispatch job in the given state.
func insertRunJob(t *testing.T, ctx context.Context, tdb *bun.DB, runID, status string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := tdb.ExecContext(ctx,
		`INSERT INTO kb.agent_run_jobs (id, run_id, status) VALUES (?, ?, ?)`,
		id, runID, status)
	require.NoError(t, err)
	return id
}

// TestReapOrphanedRunJobs_RetiresJobsOfTerminalRuns pins the ledger invariant
// from the other side: a terminal run must never leave a non-terminal job row,
// whoever finalized the run. A leaked row is unclaimable but still counted by
// the queue-depth guard and the reconciler's liveness check, which is how prod
// #1208 sat idle for two days after a cancelled run left its job "processing".
func TestReapOrphanedRunJobs_RetiresJobsOfTerminalRuns(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_job_reap")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	repo := NewRepository(tdb.DB)
	_, agentID := seedReaperAgent(t, ctx, tdb, "job-reap")

	failedRun := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusError, 3, 120, "")
	cancelledRunPending := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusCancelled, 3, 120, "")
	runningRun := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusRunning, 3, 120, "")
	pausedRun := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusPaused, 3, 120, "")

	processingForFailed := insertRunJob(t, ctx, tdb.DB, failedRun, string(JobStatusProcessing))
	pendingForCancelled := insertRunJob(t, ctx, tdb.DB, cancelledRunPending, string(JobStatusPending))
	processingForRunning := insertRunJob(t, ctx, tdb.DB, runningRun, string(JobStatusProcessing))
	processingForPaused := insertRunJob(t, ctx, tdb.DB, pausedRun, string(JobStatusProcessing))

	n, err := repo.ReapOrphanedRunJobs(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, n, "only the two jobs of the terminal run should be retired")

	statusOf := func(jobID string) (string, *time.Time) {
		var status string
		var completedAt *time.Time
		require.NoError(t, tdb.DB.NewRaw(
			`SELECT status, completed_at FROM kb.agent_run_jobs WHERE id = ?`, jobID,
		).Scan(ctx, &status, &completedAt))
		return status, completedAt
	}

	status, completedAt := statusOf(processingForFailed)
	require.Equal(t, string(JobStatusCompleted), status)
	require.NotNil(t, completedAt, "a retired job must be stamped, not merely moved")

	status, _ = statusOf(pendingForCancelled)
	require.Equal(t, string(JobStatusCompleted), status)

	status, completedAt = statusOf(processingForRunning)
	require.Equal(t, string(JobStatusProcessing), status, "a live run's job must survive")
	require.Nil(t, completedAt)

	status, _ = statusOf(processingForPaused)
	require.Equal(t, string(JobStatusProcessing), status,
		"input-required is live: a human answering a question must keep its job")
}

func TestRunExhaustedStepBudget_ReadsTheRunNotTheMarker(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_step_budget")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	repo := NewRepository(tdb.DB)
	_, agentID := seedReaperAgent(t, ctx, tdb, "step-budget")

	marked := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusCancelled, 120, 120, string(SuspendReasonStepLimit))
	// A run from a binary that never wrote the suspend marker still shows the
	// exhaustion in its counters.
	unmarked := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusCancelled, 120, 120, "")
	normal := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusError, 40, 120, "")
	noBudget := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusError, 40, 0, "")
	// Finishing successfully on the last allowed step is not an exhaustion:
	// counting it would burn the automatic-resume budget on a healthy item.
	usedLastStepAndFinished := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusSuccess, 120, 120, "")

	for name, runID := range map[string]string{"marked": marked, "unmarked": unmarked} {
		got, err := repo.RunExhaustedStepBudget(ctx, runID)
		require.NoError(t, err)
		require.True(t, got, "%s: a run that used its whole budget is a step-limit stop", name)
	}
	for name, runID := range map[string]string{
		"normal": normal, "no budget": noBudget, "success": usedLastStepAndFinished,
	} {
		got, err := repo.RunExhaustedStepBudget(ctx, runID)
		require.NoError(t, err)
		require.False(t, got, "%s: a run that stopped with budget left is not", name)
	}

	// The resumption bound counts derived stops too, so a legacy park (no
	// marker) is still resumed rather than parked silently at exhaustion zero.
	subject := uuid.NewString()
	seedWorkRun(t, ctx, tdb.DB, agentID, subject, RunStatusCancelled, 120, 120, string(SuspendReasonStepLimit))

	n, err := repo.CountStepLimitExhaustions(ctx, subject)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	seedWorkRun(t, ctx, tdb.DB, agentID, subject, RunStatusCancelled, 120, 120, "")
	n, err = repo.CountStepLimitExhaustions(ctx, subject)
	require.NoError(t, err)
	require.Equal(t, 2, n)

	got, err := repo.RunExhaustedStepBudget(ctx, uuid.NewString())
	require.NoError(t, err)
	require.False(t, got, "a missing run must not be classified as an exhaustion")
	got, err = repo.RunExhaustedStepBudget(ctx, "")
	require.NoError(t, err)
	require.False(t, got)
}

func TestClassifyWorkBlockStepLimit_NeverOverwritesAnotherClass(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_block_class")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	repo := NewRepository(tdb.DB)
	projectID, _ := seedReaperAgent(t, ctx, tdb, "block-class")

	classless := uuid.NewString()
	insertWorkBlock(t, ctx, tdb.DB, projectID, classless, "run ended without a work terminator", "", "")

	protocol := uuid.NewString()
	insertWorkBlock(t, ctx, tdb.DB, projectID, protocol, "run ended without a work terminator", string(FailureClassProtocol), "")

	recorded, err := repo.ClassifyWorkBlockStepLimit(ctx, classless)
	require.NoError(t, err)
	require.True(t, recorded, "the first classification is the one that records the class")
	recorded, err = repo.ClassifyWorkBlockStepLimit(ctx, protocol)
	require.NoError(t, err)
	require.False(t, recorded, "an already-classed block is never reclassified")

	block, err := repo.GetWorkBlock(ctx, classless)
	require.NoError(t, err)
	require.NotNil(t, block.FailureClass)
	require.Equal(t, string(FailureClassStepLimit), *block.FailureClass)

	block, err = repo.GetWorkBlock(ctx, protocol)
	require.NoError(t, err)
	require.NotNil(t, block.FailureClass)
	require.Equal(t, string(FailureClassProtocol), *block.FailureClass,
		"a protocol block must keep its own meaning: auto-resuming it would loop")
}

// TestStepLimitPark_DerivesTheClassFromTheRun is the production regression: the
// parks created before the class existed (#1003, #1032, #1073, #1078) carry
// failure_class NULL, so isStepLimitBlock is false, the reconciler returns at
// the default branch and the item waits for a human for ever. The run itself
// still proves the exhaustion, so the verdict is derived there and recorded.
func TestStepLimitPark_DerivesTheClassFromTheRun(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_step_park")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	repo := NewRepository(tdb.DB)
	projectID, agentID := seedReaperAgent(t, ctx, tdb, "step-park")
	rc := NewWorkReconciler(repo, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Minute)

	exhaustedRun := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusCancelled, 120, 120, string(SuspendReasonStepLimit))

	// The legacy park: no class, the run named on the row ran out of budget.
	legacy := uuid.NewString()
	insertWorkBlock(t, ctx, tdb.DB, projectID, legacy, "Agent run exhausted its step limit", "", exhaustedRun)
	block, err := repo.GetWorkBlock(ctx, legacy)
	require.NoError(t, err)
	require.True(t, rc.stepLimitPark(ctx, block))

	healed, err := repo.GetWorkBlock(ctx, legacy)
	require.NoError(t, err)
	require.NotNil(t, healed.FailureClass, "the derived verdict must be recorded once")
	require.Equal(t, string(FailureClassStepLimit), *healed.FailureClass)

	// An explicit class always wins, even when the run happens to have used its
	// whole budget: budget, protocol and human blocks are not auto-resumed.
	for _, class := range []FailureClass{FailureClassProtocol, FailureClassBudget, FailureClassDeterministic, FailureClassRetryable} {
		cid := uuid.NewString()
		insertWorkBlock(t, ctx, tdb.DB, projectID, cid, "explicit", string(class), exhaustedRun)
		b, err := repo.GetWorkBlock(ctx, cid)
		require.NoError(t, err)
		require.False(t, rc.stepLimitPark(ctx, b), "class %s must not be auto-resumed", class)
	}

	// A classless park whose run stopped with budget left is a deliberate stop.
	normalRun := seedWorkRun(t, ctx, tdb.DB, agentID, "", RunStatusError, 12, 120, "")
	idle := uuid.NewString()
	insertWorkBlock(t, ctx, tdb.DB, projectID, idle, "agent stopped", "", normalRun)
	b, err := repo.GetWorkBlock(ctx, idle)
	require.NoError(t, err)
	require.False(t, rc.stepLimitPark(ctx, b))

	// A block with no run to consult cannot be derived.
	orphan := uuid.NewString()
	insertWorkBlock(t, ctx, tdb.DB, projectID, orphan, "no run", "", "")
	b, err = repo.GetWorkBlock(ctx, orphan)
	require.NoError(t, err)
	require.False(t, rc.stepLimitPark(ctx, b))

	// The check-then-act window: this pass read the block while it was
	// classless, another writer classified it (to protocol) before the
	// reconciler recorded its verdict, and the UPDATE then finds nothing to
	// write. The derived verdict must not survive that: honour the class that
	// won, or the block would be auto-resumed once despite being a protocol park.
	contendedID := uuid.NewString()
	insertWorkBlock(t, ctx, tdb.DB, projectID, contendedID, "run ended without a work terminator", "", exhaustedRun)
	stale, err := repo.GetWorkBlock(ctx, contendedID)
	require.NoError(t, err)
	require.Nil(t, stale.FailureClass)
	_, err = tdb.DB.ExecContext(ctx,
		`UPDATE kb.work_blocks SET failure_class = ? WHERE canonical_id = ?::uuid`,
		string(FailureClassProtocol), contendedID)
	require.NoError(t, err)
	require.False(t, rc.stepLimitPark(ctx, stale),
		"a block classified by another writer must not be resumed on a stale read")
	held, err := repo.GetWorkBlock(ctx, contendedID)
	require.NoError(t, err)
	require.NotNil(t, held.FailureClass)
	require.Equal(t, string(FailureClassProtocol), *held.FailureClass)
}

// TestUpsertWorkBlockForHead_StampsOnlyRunScopedBlocks pins the head-scoped
// half of #1822: a protocol park (one run against one head) records the head it
// describes, while a deliberate deterministic stop keeps its item-wide meaning.
func TestUpsertWorkBlockForHead_StampsOnlyRunScopedBlocks(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_block_head_scope")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	repo := NewRepository(tdb.DB)
	projectID, _ := seedReaperAgent(t, ctx, tdb, "block-head-scope")
	head := &graph.WorkObjectHead{Type: "GitHubReviewLane", Properties: map[string]any{"head_sha": "head-a"}}

	protocolID := uuid.NewString()
	protocolClass := string(FailureClassProtocol)
	require.NoError(t, repo.UpsertWorkBlockForHead(ctx, &WorkBlock{
		CanonicalID: protocolID, ProjectID: projectID, Reason: "no artifact", FailureClass: &protocolClass,
	}, head))
	block, err := repo.GetWorkBlock(ctx, protocolID)
	require.NoError(t, err)
	require.NotNil(t, block.HeadSHA)
	require.Equal(t, "head-a", *block.HeadSHA)

	// A deliberate item-level stop is not stamped: a new head must not silently
	// clear a decision a human or the agent made about the item itself.
	deterministicID := uuid.NewString()
	deterministicClass := string(FailureClassDeterministic)
	require.NoError(t, repo.UpsertWorkBlockForHead(ctx, &WorkBlock{
		CanonicalID: deterministicID, ProjectID: projectID, Reason: "poison", FailureClass: &deterministicClass,
	}, head))
	block, err = repo.GetWorkBlock(ctx, deterministicID)
	require.NoError(t, err)
	require.Nil(t, block.HeadSHA)
}

// TestUpsertWorkBlockForHead_ClearsTheStampOnAnItemLevelRewrite pins the other
// direction of the same rule: when a later run records an item-wide stop over a
// row that carried a head-scoped stamp, the stamp must be dropped. Keeping it
// would make the reconciler treat a deliberate deterministic stop as stale for
// the head and clear it, re-dispatching an item an agent or a human declared
// finished (#1822). It is the conflict path of the upsert, not a fresh insert.
func TestUpsertWorkBlockForHead_ClearsTheStampOnAnItemLevelRewrite(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_block_head_clear")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	repo := NewRepository(tdb.DB)
	projectID, _ := seedReaperAgent(t, ctx, tdb, "block-head-clear")
	canonicalID := uuid.NewString()
	head := &graph.WorkObjectHead{Type: "GitHubReviewLane", Properties: map[string]any{"head_sha": "head-a"}}

	protocolClass := string(FailureClassProtocol)
	require.NoError(t, repo.UpsertWorkBlockForHead(ctx, &WorkBlock{
		CanonicalID: canonicalID, ProjectID: projectID, Reason: "no artifact", FailureClass: &protocolClass,
	}, head))
	block, err := repo.GetWorkBlock(ctx, canonicalID)
	require.NoError(t, err)
	require.NotNil(t, block.HeadSHA)
	require.Equal(t, "head-a", *block.HeadSHA)

	deterministicClass := string(FailureClassDeterministic)
	require.NoError(t, repo.UpsertWorkBlockForHead(ctx, &WorkBlock{
		CanonicalID: canonicalID, ProjectID: projectID, Reason: "poison", FailureClass: &deterministicClass,
	}, head))
	block, err = repo.GetWorkBlock(ctx, canonicalID)
	require.NoError(t, err)
	require.NotNil(t, block)
	require.Nil(t, block.HeadSHA, "an item-level rewrite must not keep a head that would clear it")
}

// TestClearWorkBlockForHead_OnlyDeletesTheStaleHead pins the compare-and-delete
// half of #1822 review: the reconciler reads a block, decides it is stale for
// the live head, and clears it. If a run for the new head writes a fresh block
// in between, the stale clear must not delete that fresh park.
func TestClearWorkBlockForHead_OnlyDeletesTheStaleHead(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_block_clear_for_head")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	repo := NewRepository(tdb.DB)
	projectID, _ := seedReaperAgent(t, ctx, tdb, "block-clear-for-head")
	canonicalID := uuid.NewString()
	class := string(FailureClassProtocol)

	require.NoError(t, repo.UpsertWorkBlockForHead(ctx, &WorkBlock{
		CanonicalID: canonicalID, ProjectID: projectID, Reason: "no artifact", FailureClass: &class,
	}, &graph.WorkObjectHead{Type: "GitHubReviewLane", Properties: map[string]any{"head_sha": "old-head"}}))

	// A block re-stamped with the new head must survive a delete keyed on the
	// old one.
	require.NoError(t, repo.UpsertWorkBlockForHead(ctx, &WorkBlock{
		CanonicalID: canonicalID, ProjectID: projectID, Reason: "no artifact", FailureClass: &class,
	}, &graph.WorkObjectHead{Type: "GitHubReviewLane", Properties: map[string]any{"head_sha": "new-head"}}))
	cleared, err := repo.ClearWorkBlockForHead(ctx, canonicalID, "old-head")
	require.NoError(t, err)
	require.False(t, cleared, "a fresh block for the live head must not be deleted")
	block, err := repo.GetWorkBlock(ctx, canonicalID)
	require.NoError(t, err)
	require.NotNil(t, block)
	require.Equal(t, "new-head", *block.HeadSHA)

	// The matching head is deleted.
	cleared, err = repo.ClearWorkBlockForHead(ctx, canonicalID, "new-head")
	require.NoError(t, err)
	require.True(t, cleared)
	block, err = repo.GetWorkBlock(ctx, canonicalID)
	require.NoError(t, err)
	require.Nil(t, block)
}

// TestClearStaleHeadBlock_KeepsAFreshHeadBlockParked exercises the reconciler
// branch around the compare-and-delete: when a fresh block for the live head
// replaced the stale one, the item must stay parked rather than be enqueued
// against the new park.
func TestClearStaleHeadBlock_KeepsAFreshHeadBlockParked(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_block_stale_fresh")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	repo := NewRepository(tdb.DB)
	projectID, _ := seedReaperAgent(t, ctx, tdb, "block-stale-fresh")
	canonicalID := uuid.NewString()
	class := string(FailureClassProtocol)
	require.NoError(t, repo.UpsertWorkBlockForHead(ctx, &WorkBlock{
		CanonicalID: canonicalID, ProjectID: projectID, Reason: "fresh park", FailureClass: &class,
	}, &graph.WorkObjectHead{Type: "GitHubReviewLane", Properties: map[string]any{"head_sha": "new-head"}}))
	fresh, err := repo.GetWorkBlock(ctx, canonicalID)
	require.NoError(t, err)
	require.NotNil(t, fresh)

	rc := NewWorkReconciler(repo, testAgentLogger(), time.Minute)
	h := &graph.WorkObjectHead{
		CanonicalID: canonicalID, ProjectID: projectID, Type: "GitHubReviewLane",
		Properties: map[string]any{"head_sha": "new-head"},
	}
	staleRead := *fresh
	staleHead := "old-head"
	staleRead.HeadSHA = &staleHead
	require.False(t, rc.clearStaleHeadBlock(ctx, h, &staleRead),
		"a fresh block for the live head must keep the item parked")
	block, err := repo.GetWorkBlock(ctx, canonicalID)
	require.NoError(t, err)
	require.NotNil(t, block)
	require.Equal(t, "new-head", *block.HeadSHA)
}
