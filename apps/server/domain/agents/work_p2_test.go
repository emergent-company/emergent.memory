package agents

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
	"github.com/emergent-company/emergent.memory/internal/config"
)

// --- unit: failure classification ---

func TestClassifyRunFailure(t *testing.T) {
	cases := []struct {
		name     string
		execErr  error
		result   *ExecuteResult
		expected FailureClass
	}{
		{"quota typed", NewQuotaError("quota exceeded"), nil, FailureClassQuota},
		{"quota string", errString("AI provider quota exhausted (RESOURCE_EXHAUSTED)"), nil, FailureClassQuota},
		{"capability typed", NewCapabilityError("wrong specialist"), nil, FailureClassCapability},
		{"retryable 503", errString("503 UNAVAILABLE"), nil, FailureClassRetryable},
		{"deterministic", errString("invalid tool args"), nil, FailureClassDeterministic},
		// The gateway's spending-cap 429 (#1532): neither the typed gate error
		// nor the quota spellings match it, and treating it as deterministic
		// poisons the item with a block that outlives the cap.
		{"provider budget 429", errString(`openai-compatible: endpoint returned 429 (url=https://llm.cloud.b4ng.link/v1 model=deepseek-v4-flash) {"error":{"message":"Budget has been exceeded! Current cost: 20.00317061, Max budget: 20.0","type":"budget_exceeded","code":"429"}}`), nil, FailureClassBudget},
		{"provider budget code", errString("provider refused: budget_exceeded"), nil, FailureClassBudget},
		{"timeout", nil, &ExecuteResult{Status: RunStatusError, Summary: map[string]any{"reason": "timeout"}}, FailureClassTimeout},
		{"error deterministic", nil, &ExecuteResult{Status: RunStatusError, Summary: map[string]any{"error": "boom"}}, FailureClassDeterministic},
		// A no-progress watchdog stop carries its cancel reason as the error and
		// a generic `cancelled` reason; classifying it as deterministic blocked
		// the item as poison on every watchdog stop (#2013).
		{"step watchdog result", nil, &ExecuteResult{Status: RunStatusError, Summary: map[string]any{
			"reason": "cancelled",
			"error":  "agent stopped: step watchdog timeout — no progress within 10m0s",
		}}, FailureClassStepWatchdog},
		{"step watchdog error", errString("agent stopped: step watchdog timeout — no progress within 10m0s"), nil, FailureClassStepWatchdog},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.expected, classifyRunFailure(c.execErr, c.result))
		})
	}
}

func TestIsQuotaError(t *testing.T) {
	require.True(t, isQuotaError(NewQuotaError("x")))
	require.True(t, isQuotaError(errString("spending cap exceeded")))
	require.False(t, isQuotaError(errString("some other error")))
	require.False(t, isQuotaError(nil))
}

func TestIsCapabilityError(t *testing.T) {
	require.True(t, isCapabilityError(NewCapabilityError("wrong specialist")))
	require.False(t, isCapabilityError(errString("other")))
}

func errString(s string) error { return stringErr(s) }

// --- unit: terminator state ---

func TestWorkTerminatorState(t *testing.T) {
	s := &WorkTerminatorState{}
	require.False(t, s.ShouldFinalize())
	require.Equal(t, "", s.Kind())

	s.Finalize(WorkTerminatorComplete, map[string]any{"work_terminator": WorkTerminatorComplete})
	require.True(t, s.ShouldFinalize())
	require.Equal(t, WorkTerminatorComplete, s.Kind())

	// First call wins: a later block cannot overwrite a complete.
	s.Finalize(WorkTerminatorBlock, map[string]any{"work_terminator": WorkTerminatorBlock})
	require.Equal(t, WorkTerminatorComplete, s.Kind())
}

// --- unit: work config status defaults ---

func TestAgentWorkConfigStatusDefaultsExtended(t *testing.T) {
	require.Equal(t, "review", (AgentWorkConfig{}).ReviewStatus())
	require.Equal(t, "revision", (AgentWorkConfig{}).RevisionStatus())
	require.Equal(t, "blocked", (AgentWorkConfig{}).BlockedStatus())
	require.Equal(t, "cancelled", (AgentWorkConfig{}).CancelledStatus())
	require.Equal(t, "done", (AgentWorkConfig{}).DoneStatus())
	require.Equal(t, "discarded", (AgentWorkConfig{Status: AgentWorkStatusConfig{Cancelled: "discarded"}}).CancelledStatus())
	require.Equal(t, defaultWorkFailureLimit, (AgentWorkConfig{}).FailureLimitValue())
	require.Equal(t, 7, (AgentWorkConfig{FailureLimit: 7}).FailureLimitValue())
}

// --- unit: tool construction ---

func TestBuildWorkCompleteTool(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	deps := WorkToolDeps{
		Store:       &fakeWorkObjectStore{},
		Repo:        nil,
		Logger:      log,
		ProjectID:   "p-1",
		CanonicalID: uuid.NewString(),
		Terminator:  &WorkTerminatorState{},
	}
	tool, err := BuildWorkCompleteTool(deps)
	require.NoError(t, err)
	require.NotNil(t, tool)
	require.Equal(t, ToolNameWorkComplete, tool.Name())
}

func TestBuildWorkBlockTool(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	deps := WorkToolDeps{
		Store:       &fakeWorkObjectStore{},
		Repo:        nil,
		Logger:      log,
		ProjectID:   "p-1",
		CanonicalID: uuid.NewString(),
		Terminator:  &WorkTerminatorState{},
	}
	tool, err := BuildWorkBlockTool(deps)
	require.NoError(t, err)
	require.NotNil(t, tool)
	require.Equal(t, ToolNameWorkBlock, tool.Name())
}

// --- DB: per-item budget sidecar ---

func TestWorkItemStateIncrementAndClear(t *testing.T) {
	ctx, _, repo, projectID := setupWorkObjectDispatch(t)
	canonicalID := uuid.NewString()

	require.Nil(t, mustState(t, ctx, repo, projectID, canonicalID))

	count, err := repo.IncrementWorkItemFailure(ctx, projectID, canonicalID, string(FailureClassRetryable), nil)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	count, err = repo.IncrementWorkItemFailure(ctx, projectID, canonicalID, string(FailureClassDeterministic), nil)
	require.NoError(t, err)
	require.Equal(t, 2, count)

	st := mustState(t, ctx, repo, projectID, canonicalID)
	require.Equal(t, 2, st.FailureCount)
	require.Equal(t, string(FailureClassDeterministic), st.LastFailureClass)

	require.NoError(t, repo.ClearWorkItemState(ctx, projectID, canonicalID))
	require.Nil(t, mustState(t, ctx, repo, projectID, canonicalID))
}

func mustState(t *testing.T, ctx context.Context, repo *Repository, projectID, canonicalID string) *WorkItemState {
	t.Helper()
	s, err := repo.GetWorkItemState(ctx, projectID, canonicalID)
	require.NoError(t, err)
	return s
}

// --- DB: run-end → item-transition mapping ---

func newFinishWorkPool(repo *Repository) *WorkerPool {
	executor := &AgentExecutor{safeguards: config.AgentSafeguardsConfig{ConsecutiveFailureThreshold: 1000}}
	pool := NewWorkerPool(repo, executor, testAgentLogger(), 0, time.Second)
	pool.SetWorkObjectStore(&fakeWorkObjectStore{})
	return pool
}

func setupFinishWork(t *testing.T) (context.Context, *Repository, *WorkerPool, string, string, *AgentRunJob, *AgentRun) {
	t.Helper()
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher",
		`{"status":{"ready":"ready","inProgress":"in_progress"},"failureLimit":3}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := uuid.NewString()
	objType := "ResearchRequest"
	run, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{
		SubjectObjectID:   &canonicalID,
		SubjectObjectType: &objType,
	})
	require.NoError(t, err)

	job, err := repo.ClaimNextJobInQueue(ctx, projectID, DefaultQueueName)
	require.NoError(t, err)
	require.NotNil(t, job)

	pool := newFinishWorkPool(repo)
	return ctx, repo, pool, projectID, canonicalID, job, run
}

func TestFinishWorkRun_TerminatorSuccess(t *testing.T) {
	ctx, repo, pool, projectID, canonicalID, job, run := setupFinishWork(t)

	agent, err := repo.FindByID(ctx, run.AgentID, nil)
	require.NoError(t, err)
	def, err := repo.ResolveDefinitionForAgent(ctx, agent)
	require.NoError(t, err)

	pool.finishWorkRun(ctx, testAgentLogger(), job, run, agent, def, &ExecuteResult{
		Status:  RunStatusSuccess,
		Summary: map[string]any{"work_terminator": WorkTerminatorComplete},
	}, nil)

	require.Nil(t, mustState(t, ctx, repo, projectID, canonicalID))
	var status string
	require.NoError(t, repo.db.NewRaw(`SELECT status FROM kb.agent_run_jobs WHERE id = ?`, job.ID).Scan(ctx, &status))
	require.Equal(t, string(JobStatusCompleted), status)
}

func TestFinishWorkRun_ProtocolViolation(t *testing.T) {
	ctx, repo, pool, projectID, canonicalID, job, run := setupFinishWork(t)

	agent, err := repo.FindByID(ctx, run.AgentID, nil)
	require.NoError(t, err)
	def, err := repo.ResolveDefinitionForAgent(ctx, agent)
	require.NoError(t, err)

	pool.finishWorkRun(ctx, testAgentLogger(), job, run, agent, def, &ExecuteResult{
		Status:  RunStatusSuccess,
		Summary: map[string]any{},
	}, nil)

	st := mustState(t, ctx, repo, projectID, canonicalID)
	require.Equal(t, 1, st.FailureCount)
	require.Equal(t, string(FailureClassProtocol), st.LastFailureClass)
}

func TestFinishWorkRun_Poison(t *testing.T) {
	ctx, repo, pool, projectID, canonicalID, job, run := setupFinishWork(t)

	agent, err := repo.FindByID(ctx, run.AgentID, nil)
	require.NoError(t, err)
	def, err := repo.ResolveDefinitionForAgent(ctx, agent)
	require.NoError(t, err)

	pool.finishWorkRun(ctx, testAgentLogger(), job, run, agent, def, nil, errString("invalid tool args"))

	st := mustState(t, ctx, repo, projectID, canonicalID)
	require.Equal(t, 1, st.FailureCount)
	require.Equal(t, string(FailureClassDeterministic), st.LastFailureClass)

	var taskCount int
	require.NoError(t, repo.db.NewRaw(
		`SELECT COUNT(*) FROM kb.tasks WHERE source_id = ? AND type = 'work-escalation'`,
		canonicalID,
	).Scan(ctx, &taskCount))
	require.Equal(t, 1, taskCount)
}

// TestFinishWorkRun_StepWatchdogRetriesInsteadOfBlocking is the issue #2013
// regression: a run stopped by the no-progress watchdog used to classify as
// deterministic, so the item got a poison block and stayed blocked until an
// operator cleared it. The watchdog stop must be retried on the item budget
// (like a timeout) and must not write a block before that budget is spent.
func TestFinishWorkRun_StepWatchdogRetriesInsteadOfBlocking(t *testing.T) {
	ctx, repo, pool, projectID, canonicalID, job, run := setupFinishWork(t)

	agent, err := repo.FindByID(ctx, run.AgentID, nil)
	require.NoError(t, err)
	def, err := repo.ResolveDefinitionForAgent(ctx, agent)
	require.NoError(t, err)

	pool.finishWorkRun(ctx, testAgentLogger(), job, run, agent, def, &ExecuteResult{
		Status: RunStatusError,
		Summary: map[string]any{
			"reason": "cancelled",
			"error":  "agent stopped: step watchdog timeout — no progress within 10m0s",
		},
	}, nil)

	st := mustState(t, ctx, repo, projectID, canonicalID)
	require.NotNil(t, st)
	require.Equal(t, 1, st.FailureCount, "the watchdog stop spends one item retry")
	require.Equal(t, string(FailureClassStepWatchdog), st.LastFailureClass,
		"the item ledger must name the watchdog stop, not deterministic poison")

	block, err := repo.GetWorkBlock(ctx, canonicalID)
	require.NoError(t, err)
	require.Nil(t, block, "a retryable watchdog stop must not write a durable block")

	var taskCount int
	require.NoError(t, repo.db.NewRaw(
		`SELECT COUNT(*) FROM kb.tasks WHERE source_id = ? AND type = 'work-escalation'`,
		canonicalID,
	).Scan(ctx, &taskCount))
	require.Zero(t, taskCount, "no human escalation before the retry budget is spent")

	var requeued int
	require.NoError(t, repo.db.NewRaw(
		`SELECT COUNT(*) FROM kb.agent_runs WHERE agent_id = ? AND subject_object_id = ?::uuid AND status = ?`,
		run.AgentID, canonicalID, string(RunStatusQueued),
	).Scan(ctx, &requeued))
	require.Equal(t, 1, requeued,
		"the item is re-dispatched after backoff instead of parked for a manual clear")
}

func TestFinishWorkRun_QuotaDoesNotConsumeBudget(t *testing.T) {
	ctx, repo, pool, projectID, canonicalID, job, run := setupFinishWork(t)

	agent, err := repo.FindByID(ctx, run.AgentID, nil)
	require.NoError(t, err)
	def, err := repo.ResolveDefinitionForAgent(ctx, agent)
	require.NoError(t, err)

	pool.finishWorkRun(ctx, testAgentLogger(), job, run, agent, def, nil, NewQuotaError("quota exceeded"))

	require.Nil(t, mustState(t, ctx, repo, projectID, canonicalID))
}

// TestClassifyRunFailure_Budget pins the budget block out of the deterministic
// poison path that would otherwise spend the item failure budget and block it.
func TestClassifyRunFailure_Budget(t *testing.T) {
	cls := classifyRunFailure(&BudgetExceededError{ProjectID: "p-1"}, nil)
	require.Equal(t, FailureClassBudget, cls)
	require.NotEqual(t, FailureClassDeterministic, cls)
}

// TestFinishWorkRun_BudgetBlockDoesNotConsumeItemBudget is the regression for
// the budget-enforcement gap: a project spending-cap block must not be treated
// as a deterministic item failure, must not spend the item failure budget, must
// not block the item, and must not increment the agent failure counter.
func TestFinishWorkRun_BudgetBlockDoesNotConsumeItemBudget(t *testing.T) {
	ctx, repo, pool, projectID, canonicalID, job, run := setupFinishWork(t)

	agent, err := repo.FindByID(ctx, run.AgentID, nil)
	require.NoError(t, err)
	def, err := repo.ResolveDefinitionForAgent(ctx, agent)
	require.NoError(t, err)

	pool.finishWorkRun(ctx, testAgentLogger(), job, run, agent, def, nil,
		&BudgetExceededError{ProjectID: projectID, Message: "project is over budget"})

	require.Nil(t, mustState(t, ctx, repo, projectID, canonicalID), "budget block must not spend the item failure budget")

	var taskCount int
	require.NoError(t, repo.db.NewRaw(
		`SELECT COUNT(*) FROM kb.tasks WHERE source_id = ? AND type = 'work-escalation'`,
		canonicalID,
	).Scan(ctx, &taskCount))
	require.Zero(t, taskCount, "budget block must not block the item")

	updated, err := repo.FindByID(ctx, run.AgentID, nil)
	require.NoError(t, err)
	require.Zero(t, updated.ConsecutiveFailures, "budget block must not increment the agent failure counter")

	var jobStatus string
	require.NoError(t, repo.db.NewRaw(`SELECT status FROM kb.agent_run_jobs WHERE id = ?`, job.ID).Scan(ctx, &jobStatus))
	require.Equal(t, string(JobStatusFailed), jobStatus, "the job is retired without requeue; the item transition owns recovery")

	// The budget case returns the item to ready and fails the run/job without
	// spending the item failure budget; it does not mark the run skipped.
	finalRun, err := repo.FindRunByID(ctx, run.ID)
	require.NoError(t, err)
	require.Equal(t, RunStatusError, finalRun.Status)
	require.Nil(t, finalRun.SkipReason)
}

// stringErr is a minimal error wrapper for classification tests.
type stringErr string

func (e stringErr) Error() string { return string(e) }

// fakeListStore is a fake WorkObjectStore that returns a fixed head list from
// ListWorkObjectsByStatus (for reaper/reconciler tests) while embedding the
// no-op transition behaviour of fakeWorkObjectStore.
type fakeListStore struct {
	fakeWorkObjectStore
	heads []*graph.WorkObjectHead
}

func (f *fakeListStore) ListWorkObjectsByStatus(ctx context.Context, projectID, status string, olderThan time.Time, limit int) ([]*graph.WorkObjectHead, error) {
	return f.heads, nil
}

// --- DB: work-status reaper (2.4) ---

func TestWorkStatusReaper_ReleasesStrandedObject(t *testing.T) {
	ctx, _, repo, projectID := setupWorkObjectDispatch(t)
	canonicalID := uuid.NewString()

	store := &fakeListStore{heads: []*graph.WorkObjectHead{
		{ProjectID: projectID, CanonicalID: canonicalID, Status: "in_progress", Type: "ResearchRequest"},
	}}
	reaper := NewWorkStatusReaper(repo, testAgentLogger(), time.Minute, time.Minute)
	reaper.SetWorkObjectStore(store)

	reaper.reap(ctx)

	st := mustState(t, ctx, repo, projectID, canonicalID)
	require.Equal(t, 1, st.FailureCount)
}

func TestWorkStatusReaper_SkipsLiveRun(t *testing.T) {
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher",
		`{"status":{"ready":"ready","inProgress":"in_progress"}}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)

	canonicalID := uuid.NewString()
	objType := "ResearchRequest"
	// A live (queued) run owns the object: the reaper must not release it.
	_, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{
		SubjectObjectID:   &canonicalID,
		SubjectObjectType: &objType,
	})
	require.NoError(t, err)

	store := &fakeListStore{heads: []*graph.WorkObjectHead{
		{ProjectID: projectID, CanonicalID: canonicalID, Status: "in_progress", Type: "ResearchRequest"},
	}}
	reaper := NewWorkStatusReaper(repo, testAgentLogger(), time.Minute, time.Minute)
	reaper.SetWorkObjectStore(store)

	reaper.reap(ctx)

	require.Nil(t, mustState(t, ctx, repo, projectID, canonicalID))
}

// --- DB: reconciler (2.5) ---

func TestWorkReconciler_EnqueuesReadyObject(t *testing.T) {
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "researcher",
		`{"status":{"ready":"ready","inProgress":"in_progress"}}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "researcher", defID)
	// Make it a reaction agent listening on ResearchRequest.
	_, err := db.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type = 'reaction', reaction_config = '{"objectTypes":["ResearchRequest"],"events":["created"]}'::jsonb WHERE id = ?`,
		agentID)
	require.NoError(t, err)

	canonicalID := uuid.NewString()
	store := &fakeListStore{heads: []*graph.WorkObjectHead{
		{ProjectID: projectID, CanonicalID: canonicalID, Status: "ready", Type: "ResearchRequest"},
	}}
	rc := NewWorkReconciler(repo, testAgentLogger(), time.Minute)
	rc.SetWorkObjectStore(store)

	rc.reconcile(ctx)

	require.Equal(t, 1, countQueuedRuns(t, db, ctx, agentID, canonicalID))
}

// TestWorkReconciler_SkipsObjectThatFailsRuleConditions pins the reconciler
// side of the rule's general conditions: an item in a pickup status whose
// properties fail the rule is not enqueued, and one that satisfies them is.
// Without the filter the "low" item would start a run, so this test fails when
// the reconciler stops applying the condition.
func TestWorkReconciler_SkipsObjectThatFailsRuleConditions(t *testing.T) {
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "triager",
		`{"objectRules":[{"objectType":"ResearchRequest","triggers":[{"status":"ready"}],"match":[{"path":"severity","operator":"equals","value":"high"}]}]}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "triager", defID)
	_, err := db.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type = 'reaction', reaction_config = '{"objectTypes":["ResearchRequest"],"events":["created"]}'::jsonb WHERE id = ?`,
		agentID)
	require.NoError(t, err)

	matchingID := uuid.NewString()
	rejectedID := uuid.NewString()
	store := &fakeListStore{heads: []*graph.WorkObjectHead{
		{ProjectID: projectID, CanonicalID: matchingID, Status: "ready", Type: "ResearchRequest",
			Properties: map[string]any{"severity": "high"}},
		{ProjectID: projectID, CanonicalID: rejectedID, Status: "ready", Type: "ResearchRequest",
			Properties: map[string]any{"severity": "low"}},
	}}
	rc := NewWorkReconciler(repo, testAgentLogger(), time.Minute)
	rc.SetWorkObjectStore(store)

	rc.reconcile(ctx)

	require.Equal(t, 1, countQueuedRuns(t, db, ctx, agentID, matchingID),
		"an item that satisfies the rule conditions must be dispatched")
	require.Equal(t, 0, countQueuedRuns(t, db, ctx, agentID, rejectedID),
		"an item that fails the rule conditions must not be dispatched")
}

// TestWorkReconciler_IgnoresJobOfTerminalRun pins prod #1208 and the class it
// belongs to. A dispatch job is created in the same transaction as its run and
// retired with it, so a live run is the only liveness there is to check. When a
// run is finalized by any path that does not close its job (a cancel whose
// worker then died, a reaped pause), the leftover "processing" row is
// unclaimable but used to suppress the item for ever: the reconciler skipped it
// every tick with no log line. Liveness must be the run; the reaper retires the
// leaked row.
func TestWorkReconciler_IgnoresJobOfTerminalRun(t *testing.T) {
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "coder",
		`{"status":{"ready":"ready"},"objectRules":[{"objectType":"GitHubIssue","triggers":[{"status":"ready"}]}]}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "coder", defID)
	_, err := db.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type = 'reaction', reaction_config = '{"objectTypes":["GitHubIssue"],"events":["created","status_changed"]}'::jsonb WHERE id = ?`,
		agentID)
	require.NoError(t, err)

	canonicalID := uuid.NewString()
	insertGitHubIssueObject(t, db, ctx, projectID, canonicalID, "issue-leaked-job", "coder")

	// The run that owned the item failed and left its dispatch job "processing".
	deadRun := seedWorkRun(t, ctx, db, agentID, canonicalID, RunStatusError, 5, 120, "")
	insertRunJob(t, ctx, db, deadRun, string(JobStatusProcessing))

	store := &fakeListStore{heads: []*graph.WorkObjectHead{
		{ProjectID: projectID, CanonicalID: canonicalID, Status: "ready", Type: "GitHubIssue", Assignee: "coder"},
	}}
	rc := NewWorkReconciler(repo, testAgentLogger(), time.Minute)
	rc.SetWorkObjectStore(store)

	rc.reconcile(ctx)

	require.Equal(t, 1, countQueuedRuns(t, db, ctx, agentID, canonicalID),
		"a job left behind by a terminal run must not suppress the item")
}

// TestWorkReconciler_SkipsUnassignedGitHubIssue is the incident regression:
// a backfilled issue is ready and unassigned, and must not start a coding run.
// The same item assigned to the listening agent must still dispatch.
func TestWorkReconciler_SkipsUnassignedGitHubIssue(t *testing.T) {
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "coder",
		`{"status":{"ready":"ready"},"objectRules":[{"objectType":"GitHubIssue","triggers":[{"status":"ready"}]}]}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "coder", defID)
	_, err := db.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type='reaction', reaction_config='{"objectTypes":["GitHubIssue"],"events":["created","status_changed"]}'::jsonb WHERE id=?`,
		agentID)
	require.NoError(t, err)

	unassignedID := uuid.NewString()
	assignedID := uuid.NewString()
	// A source-trigger item whose mirrored assignee was lost is still ours: the
	// row the server-written trigger id points at is bound to this lane, so the
	// reconciler routes it there (issue #1438).
	sourceDispatchedID := uuid.NewString()
	// A source-dispatched item whose mirrored assignee was lost and whose
	// trigger row is bound to no lane cannot be routed: dispatching it would
	// wake every GitHubIssue listener (issue #1438). The trigger id is a real
	// UUID because it is snapshotted onto kb.agent_runs.source_trigger_id.
	triggerID := uuid.NewString()
	unboundTriggerID := uuid.NewString()
	unrouteableID := uuid.NewString()
	insertGitHubIssueObject(t, db, ctx, projectID, unassignedID, "issue-1", "")
	insertGitHubIssueObject(t, db, ctx, projectID, assignedID, "issue-2", "coder")
	insertGitHubIssueObject(t, db, ctx, projectID, sourceDispatchedID, "issue-3", "")
	insertGitHubIssueObject(t, db, ctx, projectID, unrouteableID, "issue-4", "")

	resolver := triggerRowResolver("coder", triggerID)
	resolver.rows[unboundTriggerID] = &SourceTriggerRow{TriggerID: unboundTriggerID, SourceID: "source-1"}
	store := &fakeListStore{heads: []*graph.WorkObjectHead{
		{ProjectID: projectID, CanonicalID: unassignedID, Status: "ready", Type: "GitHubIssue"},
		{ProjectID: projectID, CanonicalID: assignedID, Status: "ready", Type: "GitHubIssue", Assignee: "coder"},
		{ProjectID: projectID, CanonicalID: sourceDispatchedID, Status: "ready", Type: "GitHubIssue",
			Properties: map[string]any{"source_trigger_id": triggerID, "source_id": "source-1"}},
		{ProjectID: projectID, CanonicalID: unrouteableID, Status: "ready", Type: "GitHubIssue",
			Properties: map[string]any{"source_trigger_id": unboundTriggerID, "source_id": "source-1"}},
	}}
	rc := NewWorkReconciler(repo, testAgentLogger(), time.Minute)
	rc.SetWorkObjectStore(store)
	rc.SetWorkInvocationResolver(resolver)

	rc.reconcile(ctx)

	require.Equal(t, 0, countQueuedRuns(t, db, ctx, agentID, unassignedID))
	require.Equal(t, 1, countQueuedRuns(t, db, ctx, agentID, assignedID))
	require.Equal(t, 1, countQueuedRuns(t, db, ctx, agentID, sourceDispatchedID),
		"an item a source trigger dispatched must not be skipped as an unassigned backfill")
	require.Equal(t, 0, countQueuedRuns(t, db, ctx, agentID, unrouteableID),
		"a source-dispatched item whose trigger row is bound to no lane must not fan out to every listener")
}

func insertGitHubIssueObject(t *testing.T, db *bun.DB, ctx context.Context, projectID, canonicalID, key, assignee string) {
	t.Helper()
	_, err := db.ExecContext(ctx,
		`INSERT INTO kb.graph_objects (id, project_id, type, canonical_id, version, key, status, assignee)
		 VALUES (?, ?, 'GitHubIssue', ?, 1, ?, 'ready', NULLIF(?, ''))`,
		canonicalID, projectID, canonicalID, key, assignee)
	require.NoError(t, err)
}

// TestWorkReconciler_SkipsIssueClaimedByAnotherLane is the #990 regression: a
// board item assigned to the coding agent but claimed on GitHub by a peer lane
// (`status: in-progress` plus that lane's `manager:` label) must not dispatch,
// while the platform's own claim still may re-dispatch (rework).
func TestWorkReconciler_SkipsIssueClaimedByAnotherLane(t *testing.T) {
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "coder",
		`{"status":{"ready":"ready"},"objectRules":[{"objectType":"GitHubIssue","triggers":[{"status":"ready"}]}]}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "coder", defID)
	_, err := db.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type='reaction', reaction_config='{"objectTypes":["GitHubIssue"],"events":["created","status_changed"]}'::jsonb WHERE id=?`,
		agentID)
	require.NoError(t, err)

	claimedID := uuid.NewString()
	oursID := uuid.NewString()
	insertGitHubIssueObject(t, db, ctx, projectID, claimedID, "issue-claimed", "coder")
	insertGitHubIssueObject(t, db, ctx, projectID, oursID, "issue-ours", "coder")

	store := &fakeListStore{heads: []*graph.WorkObjectHead{
		{
			ProjectID: projectID, CanonicalID: claimedID, Status: "ready",
			Type: "GitHubIssue", Assignee: "coder",
			Properties: map[string]any{"labels": []any{
				"status: in-progress", "manager: memory-coding", "manager: lane-5d320db5",
			}},
		},
		{
			ProjectID: projectID, CanonicalID: oursID, Status: "ready",
			Type: "GitHubIssue", Assignee: "coder",
			Properties: map[string]any{"labels": []any{
				"status: in-progress", "manager: memory-coding",
			}},
		},
	}}
	rc := NewWorkReconciler(repo, testAgentLogger(), time.Minute)
	rc.SetWorkObjectStore(store)

	rc.reconcile(ctx)

	require.Equal(t, 0, countQueuedRuns(t, db, ctx, agentID, claimedID),
		"a peer-claimed issue must not start a coding run")
	require.Equal(t, 1, countQueuedRuns(t, db, ctx, agentID, oursID),
		"the platform's own claim must still dispatch")
}

type issueReviewFinalStore struct{ fakeWorkObjectStore }

func (s *issueReviewFinalStore) GetHeadObject(_ context.Context, _, canonicalID string) (*graph.WorkObjectHead, error) {
	return &graph.WorkObjectHead{CanonicalID: canonicalID, Type: "GitHubIssue", Status: "review"}, nil
}

func TestFinishWorkRun_FinalizesIssueInReview(t *testing.T) {
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "coder",
		`{"status":{"ready":"ready"},"objectRules":[{"objectType":"GitHubIssue","triggers":[{"status":"ready"}]}]}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "coder", defID)
	canonicalID := uuid.NewString()
	insertGitHubIssueObject(t, db, ctx, projectID, canonicalID, "issue-review", "coder")
	run, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{
		SubjectObjectID: &canonicalID, SubjectObjectType: strPtr("GitHubIssue"), TrustedInternal: false,
	})
	require.NoError(t, err)
	var job AgentRunJob
	require.NoError(t, db.NewSelect().Model(&job).Where("run_id = ?", run.ID).Scan(ctx))
	agent, err := repo.FindByID(ctx, agentID, &projectID)
	require.NoError(t, err)
	def, err := repo.ResolveDefinitionForAgent(ctx, agent)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE kb.agents SET consecutive_failures = 3 WHERE id = ?`, agentID)
	require.NoError(t, err)

	pool := &WorkerPool{repo: repo, workObjects: &issueReviewFinalStore{}, log: testAgentLogger()}
	pool.finishWorkRun(ctx, testAgentLogger(), &job, run, agent, def, &ExecuteResult{Status: RunStatusSuccess}, nil)

	var status string
	require.NoError(t, db.NewSelect().Table("kb.agent_run_jobs").Column("status").Where("id = ?", job.ID).Scan(ctx, &status))
	require.Equal(t, string(JobStatusCompleted), status)
	var failures int
	require.NoError(t, db.NewSelect().Table("kb.agents").Column("consecutive_failures").Where("id = ?", agentID).Scan(ctx, &failures))
	require.Zero(t, failures)
}
