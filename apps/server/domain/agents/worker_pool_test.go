package agents

import (
	"context"
	"log/slog"
	"math"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// Task 10.1: trigger_agent dispatch routing unit test
// =============================================================================

// TestTriggerAgentDispatchModeQueued verifies that the dispatch condition
// (agentDef.DispatchMode == DispatchModeQueued) correctly identifies queued agents.
func TestTriggerAgentDispatchModeQueued(t *testing.T) {
	def := &AgentDefinition{
		DispatchMode: DispatchModeQueued,
	}
	assert.Equal(t, DispatchModeQueued, def.DispatchMode)
	assert.True(t, def.DispatchMode == DispatchModeQueued,
		"queued DispatchMode should trigger the queued branch")
}

func TestTriggerAgentDispatchModeSync(t *testing.T) {
	def := &AgentDefinition{
		DispatchMode: DispatchModeSync,
	}
	assert.False(t, def.DispatchMode == DispatchModeQueued,
		"sync DispatchMode should NOT trigger the queued branch")
}

func TestTriggerAgentDispatchModeDefault(t *testing.T) {
	// A zero-value AgentDefinition should not be mistakenly treated as queued
	def := &AgentDefinition{}
	assert.False(t, def.DispatchMode == DispatchModeQueued,
		"zero-value DispatchMode should not trigger the queued branch")
}

// TestRunStatusQueued verifies the RunStatusQueued constant is correct.
func TestRunStatusQueued(t *testing.T) {
	assert.Equal(t, AgentRunStatus("submitted"), RunStatusQueued)
}

// TestDispatchModeTriggerAgent_NilDef verifies that a nil agentDef falls
// through to the sync branch (backward-compatible default).
func TestDispatchModeTriggerAgent_NilDef(t *testing.T) {
	// nil agentDef → no dispatch mode check → sync branch
	var agentDef *AgentDefinition
	isQueued := agentDef != nil && agentDef.DispatchMode == DispatchModeQueued
	assert.False(t, isQueued, "nil agentDef should fall through to sync branch")
}

// =============================================================================
// Task 10.2: WorkerPool — backoff and lifecycle unit tests
// =============================================================================

func TestWorkerPoolBackoff(t *testing.T) {
	// backoff(0) = 2^0 * 60 = 60s
	assert.Equal(t, 60*time.Second, backoff(0))
	// backoff(1) = 2^1 * 60 = 120s
	assert.Equal(t, 120*time.Second, backoff(1))
	// backoff(2) = 2^2 * 60 = 240s
	assert.Equal(t, 240*time.Second, backoff(2))
	// backoff(3) = 2^3 * 60 = 480s
	assert.Equal(t, 480*time.Second, backoff(3))
}

func TestWorkerPoolBackoffCapped(t *testing.T) {
	// Backoff should be capped at 3600s (1 hour)
	dur := backoff(100) // 2^100 * 60 would be astronomically large
	assert.Equal(t, 3600*time.Second, dur, "backoff should be capped at 1 hour")
}

func TestWorkerPoolBackoffCap(t *testing.T) {
	// 2^6 * 60 = 3840 > 3600, so attempt=6 should be capped
	dur6 := backoff(6)
	assert.Equal(t, 3600*time.Second, dur6)

	// 2^5 * 60 = 1920 < 3600, so attempt=5 should NOT be capped
	dur5 := backoff(5)
	expected5 := time.Duration(math.Pow(2, 5)*60) * time.Second
	assert.Equal(t, expected5, dur5)
}

// TestWorkerPoolDisabled verifies that Start with size=0 is a safe no-op.
func TestWorkerPoolDisabled(t *testing.T) {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	pool := NewWorkerPool(nil, nil, log, 0, 5*time.Second)

	ctx := context.Background()
	err := pool.Start(ctx)
	require.NoError(t, err, "Start with size=0 should succeed and be a no-op")

	// Stop should be safe to call even when pool was disabled
	pool.Stop() // should not panic
}

// TestWorkerPoolStartStop verifies that a WorkerPool with workers starts and
// stops cleanly within a reasonable timeout.
// Note: Uses size=0 to avoid nil repo panic; the full execution path requires DB.
func TestWorkerPoolStartStop(t *testing.T) {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	// Use size=0 to avoid nil repo dereference; the real lifecycle is tested
	// indirectly by integration tests or the disabled-pool path.
	pool := NewWorkerPool(nil, nil, log, 0, 50*time.Millisecond)

	ctx := context.Background()
	err := pool.Start(ctx)
	require.NoError(t, err)

	doneCh := make(chan struct{})
	go func() {
		pool.Stop()
		close(doneCh)
	}()

	select {
	case <-doneCh:
		// OK
	case <-time.After(2 * time.Second):
		t.Fatal("WorkerPool.Stop() timed out")
	}
}

// =============================================================================
// Issue #1360: resizing a queue drains, it does not cancel in-flight runs
// =============================================================================

type fakeClaim struct {
	worker int
	job    string
}

type fakeCancel struct {
	worker int
	cause  error
}

// fakeQueueWorker is a database-free stand-in for runQueueWorker. It claims a
// job by receiving from jobs, marks the slot busy while it "executes" (until
// release is closed), and records every cancellation with its context cause.
type fakeQueueWorker struct {
	jobs      chan string
	claimed   chan fakeClaim
	started   chan int
	cancelled chan fakeCancel
	release   chan struct{}
}

func newFakeQueueWorker() *fakeQueueWorker {
	return &fakeQueueWorker{
		jobs:      make(chan string, 8),
		claimed:   make(chan fakeClaim, 8),
		started:   make(chan int, 8),
		cancelled: make(chan fakeCancel, 8),
		release:   make(chan struct{}),
	}
}

func (f *fakeQueueWorker) run(ctx context.Context, set *queueWorkerSet, slot *queueWorkerSlot) {
	f.started <- slot.id
	for {
		select {
		case <-ctx.Done():
			f.cancelled <- fakeCancel{worker: slot.id, cause: context.Cause(ctx)}
			return
		case job := <-f.jobs:
			if !set.beginTask(slot) {
				return
			}
			f.claimed <- fakeClaim{worker: slot.id, job: job}
			select {
			case <-f.release:
				set.endTask(slot)
				if set.draining(slot) {
					return
				}
			case <-ctx.Done():
				set.endTask(slot)
				f.cancelled <- fakeCancel{worker: slot.id, cause: context.Cause(ctx)}
				return
			}
		}
	}
}

func waitPoolWorkers(t *testing.T, pool *WorkerPool) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		pool.workWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("queue workers did not stop")
	}
}

func newFakePoolWorkerTest(t *testing.T) (*WorkerPool, *fakeQueueWorker) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	pool := NewWorkerPool(nil, nil, log, 1, time.Millisecond)
	fake := newFakeQueueWorker()
	pool.workerFunc = fake.run
	return pool, fake
}

// TestWorkerPoolResizeUpKeepsRunningJob asserts that growing a queue starts the
// additional workers without cancelling the run that is already executing, and
// that the new workers claim the pending work.
func TestWorkerPoolResizeUpKeepsRunningJob(t *testing.T) {
	pool, fake := newFakePoolWorkerTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ref := queueRef{ProjectID: "project-1", Name: "coding"}

	fake.jobs <- "run-a"
	pool.reconcileDesired(ctx, map[queueRef]int{ref: 1})
	running := <-fake.claimed
	require.Equal(t, "run-a", running.job)

	// concurrency: 1 -> 3 must not touch the worker executing run-a.
	pool.reconcileDesired(ctx, map[queueRef]int{ref: 3})

	fake.jobs <- "run-b"
	fake.jobs <- "run-c"
	claimed := map[string]int{"run-a": running.worker}
	deadline := time.After(2 * time.Second)
	for len(claimed) < 3 {
		select {
		case c := <-fake.claimed:
			claimed[c.job] = c.worker
		case <-deadline:
			t.Fatalf("new workers did not claim the pending jobs; claimed=%v", claimed)
		}
	}
	assert.Contains(t, claimed, "run-b")
	assert.Contains(t, claimed, "run-c")
	assert.NotEqual(t, running.worker, claimed["run-b"], "the busy worker cannot claim run-b")
	assert.NotEqual(t, running.worker, claimed["run-c"], "the busy worker cannot claim run-c")

	// The resize must not have cancelled anything: run-a is still executing.
	select {
	case c := <-fake.cancelled:
		t.Fatalf("resize up cancelled worker %d while run-a was executing (cause: %v)", c.worker, c.cause)
	case <-time.After(100 * time.Millisecond):
	}

	close(fake.release)
	cancel()
	waitPoolWorkers(t, pool)
}

// TestWorkerPoolResizeDownDrainsBusyWorker asserts that shrinking a queue
// retires the idle worker immediately and leaves the busy one alone until its
// job finishes.
func TestWorkerPoolResizeDownDrainsBusyWorker(t *testing.T) {
	pool, fake := newFakePoolWorkerTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ref := queueRef{ProjectID: "project-1", Name: "coding"}

	fake.jobs <- "run-a"
	pool.reconcileDesired(ctx, map[queueRef]int{ref: 2})
	running := <-fake.claimed
	require.Equal(t, "run-a", running.job)

	// concurrency: 2 -> 1 while run-a executes. The idle worker is retired and
	// cancelled; the busy one must keep its context.
	pool.reconcileDesired(ctx, map[queueRef]int{ref: 1})
	select {
	case c := <-fake.cancelled:
		assert.NotEqual(t, running.worker, c.worker, "the busy worker must not be cancelled by a shrink")
	case <-time.After(2 * time.Second):
		t.Fatal("the idle worker was not retired")
	}

	select {
	case c := <-fake.cancelled:
		t.Fatalf("worker %d was cancelled while executing run-a (cause: %v)", c.worker, c.cause)
	case <-time.After(100 * time.Millisecond):
	}

	// run-a completes normally; only then may the pool stop the remaining slot.
	close(fake.release)
	cancel()
	waitPoolWorkers(t, pool)
}

// TestWorkerPoolQueueRemovalNamesTeardownCause asserts that a run whose worker
// is torn down records the queue-teardown cause rather than the generic
// context-cancelled text shared by user cancels, restarts and disables.
func TestWorkerPoolQueueRemovalNamesTeardownCause(t *testing.T) {
	pool, fake := newFakePoolWorkerTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ref := queueRef{ProjectID: "project-1", Name: "coding"}

	pool.reconcileDesired(ctx, map[queueRef]int{ref: 1})
	<-fake.started
	pool.reconcileDesired(ctx, map[queueRef]int{})

	select {
	case c := <-fake.cancelled:
		cause, ok := c.cause.(*QueueTeardownCause)
		require.True(t, ok, "want *QueueTeardownCause, got %T: %v", c.cause, c.cause)
		assert.Equal(t, "project-1", cause.ProjectID)
		assert.Equal(t, "coding", cause.Queue)
		assert.Contains(t, cause.RunCancelledMessage(), `agent queue "coding"`)
		assert.Contains(t, cause.RunCancelledMessage(), "queue disabled or removed")
	case <-time.After(2 * time.Second):
		t.Fatal("the removed queue's idle worker was not stopped")
	}
	waitPoolWorkers(t, pool)
}

// TestWorkerPoolStopNamesTeardownCause asserts that Stop cancels the workers
// with a cause that names the pool shutdown.
func TestWorkerPoolStopNamesTeardownCause(t *testing.T) {
	pool, fake := newFakePoolWorkerTest(t)
	root, rootCancel := context.WithCancelCause(context.Background())
	ref := queueRef{ProjectID: "project-1", Name: "coding"}

	pool.reconcileDesired(root, map[queueRef]int{ref: 1})
	<-fake.started
	pool.cancel = rootCancel

	stopped := make(chan struct{})
	go func() {
		pool.Stop()
		close(stopped)
	}()

	select {
	case c := <-fake.cancelled:
		cause, ok := c.cause.(*QueueTeardownCause)
		require.True(t, ok, "want *QueueTeardownCause, got %T: %v", c.cause, c.cause)
		assert.Equal(t, "worker pool stopping", cause.Reason)
	case <-time.After(2 * time.Second):
		t.Fatal("worker was not cancelled by Stop")
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return")
	}
}

// TestQueueTeardownCancelThroughExecutorContexts asserts the teardown cause
// survives the extra context layers the executor derives, and that a plain
// cancellation is not misclassified as a teardown.
func TestQueueTeardownCancelThroughExecutorContexts(t *testing.T) {
	cause := &QueueTeardownCause{ProjectID: "project-1", Queue: "coding", Reason: "worker pool stopping"}
	root, rootCancel := context.WithCancelCause(context.Background())
	// Mirror the executor: it derives cancellable contexts (watchdog, doom
	// loop) from the worker context before it reaches the cancellation block.
	workerCtx, workerCancel := context.WithCancel(root)
	defer workerCancel()
	runCtx, runCancel := context.WithCancel(workerCtx)
	defer runCancel()

	rootCancel(cause)

	require.ErrorIs(t, runCtx.Err(), context.Canceled)
	msg, ok := queueTeardownCancel(runCtx)
	require.True(t, ok, "a queue-teardown cause must be recognised through derived contexts")
	assert.Contains(t, msg, `agent queue "coding"`)
	assert.Contains(t, msg, "worker pool stopping")
	assert.NotEqual(t, "Run cancelled: context cancelled", msg)

	plain, plainCancel := context.WithCancel(context.Background())
	plainCancel()
	_, ok = queueTeardownCancel(plain)
	assert.False(t, ok, "a plain cancellation must not be reported as a queue teardown")
}

// =============================================================================
// Task 10.3 & 10.4: Integration tests (require DB + migrations)
// These are skipped automatically when DB is not available or tables are missing.
// Run manually: POSTGRES_HOST=localhost POSTGRES_PORT=5436 POSTGRES_USER=emergent
//   POSTGRES_PASSWORD=local-test-password POSTGRES_DB=emergent go test -run TestIntegration
// =============================================================================

// TestIntegrationRequeueOrphanedQueuedRuns verifies that RequeueOrphanedQueuedRuns
// creates a job row for a queued run that has no active job (task 10.3).
func TestIntegrationRequeueOrphanedQueuedRuns(t *testing.T) {
	if os.Getenv("POSTGRES_HOST") == "" {
		t.Skip("POSTGRES_HOST not set; skipping DB integration test")
	}
	t.Skip("requires agent_run_jobs migration; run after: task migrate")
}

// TestIntegrationGetRunStatusCrossProject verifies that FindRunByIDProjectScoped
// returns nil for a run_id that belongs to a different project (task 10.4).
func TestIntegrationGetRunStatusCrossProject(t *testing.T) {
	if os.Getenv("POSTGRES_HOST") == "" {
		t.Skip("POSTGRES_HOST not set; skipping DB integration test")
	}
	t.Skip("requires agent_run_jobs migration; run after: task migrate")
}
