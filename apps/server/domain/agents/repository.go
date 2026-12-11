package agents

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/emergent-company/emergent.memory/domain/chat/citations"
	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/sandbox"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/domain/sessiontodos"
	"github.com/emergent-company/emergent.memory/pkg/a2ui"
	"github.com/emergent-company/emergent.memory/pkg/acpslug"
	"github.com/emergent-company/emergent.memory/pkg/adk/session/bunsession"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/pgutils"
	"github.com/emergent-company/emergent.memory/pkg/runstatus"
	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Repository handles database operations for agents
type Repository struct {
	db bun.IDB

	// schemaRepo supplies compiled object/relationship type metadata for the
	// citations it re-derives on read (history, MCP session history). Optional:
	// nil in repository-only tests, in which case citations keep empty labels.
	schemaRepo *schemas.Repository

	// budgetGate blocks run enqueue for a project whose spending window is at
	// its cap, so a blocked project accumulates no run/job rows. Nil (tests,
	// standalone wiring) disables the enqueue gate; the executor still gates
	// every execution entry point as the backstop.
	budgetGate        budgetChecker
	budgetEnforcement bool

	// agentDeletionListeners are invoked, inside the same delete call, with the
	// ids of runtime agents whose rows were just removed. This is how in-memory
	// trigger registrations are torn down as part of the delete rather than as
	// a separate step each caller could forget (or which could race the delete).
	// Registered once at construction by TriggerService; nil-safe.
	agentDeletionMu        sync.RWMutex
	agentDeletionListeners []func(agentIDs []string)

	// agentRestoreListeners are invoked, after an out-of-repository restore has
	// re-created or newly added runtime agent rows, with the affected project
	// and the ids present in the restored snapshot. This is how in-memory
	// trigger registrations are reconciled from the restored rows: a re-created
	// agent's config may have changed, and a newly added agent has no
	// registration yet. Registered once at construction by TriggerService;
	// nil-safe.
	agentRestoreMu        sync.RWMutex
	agentRestoreListeners []func(ctx context.Context, projectID string, agentIDs []string)

	// workBudgetParkListeners are invoked when the enqueue-time spending gate
	// refuses a work dispatch. They surface the refusal to the caller that owns
	// a dependent required check (for example the review lane's `reviewed`
	// check) instead of leaving it in_progress forever (#1032). Registered once
	// at construction by the sources module; nil-safe.
	workBudgetParkMu        sync.RWMutex
	workBudgetParkListeners []WorkBudgetParkListener

	// workBlockListeners are invoked when a durable work block is recorded.
	// They publish the block's cause on the surfaces a human looks at (the
	// head-bound `reviewed` check on a review lane) instead of leaving a stalled
	// item with no visible reason (#1822). Registered once at construction by
	// the sources module; nil-safe.
	workBlockMu        sync.RWMutex
	workBlockListeners []WorkBlockedListener

	// agentDisabledSkipListeners are invoked when a queued run is skipped
	// because its agent was disabled. They release the source-event claim the
	// run held and resolve any head-bound check instead of leaving the claim
	// pending and the check in_progress for ever (issue #1699). Registered once
	// at construction by the sources module; nil-safe.
	agentDisabledSkipMu        sync.RWMutex
	agentDisabledSkipListeners []AgentDisabledSkipListener

	// runTerminalListeners are invoked when a run reaches a terminal status.
	// They release the source-event claim the run bound and settle any head-bound
	// required check a review run left waiting for a verdict (issue #1768).
	// Registered once at construction by the sources module; nil-safe.
	runTerminalMu        sync.RWMutex
	runTerminalListeners []RunTerminalListener

	// agentHealthListeners are invoked after a write that changes an agent's
	// health facts — enabled, consecutive_failures, disabled_reason. They
	// publish the agent.updated event the work board's live stream re-renders
	// its health readout from, so the banner no longer depends on a polling
	// heartbeat or an unrelated work-item event (#2011). Registered once at
	// construction by the agents module; nil-safe.
	agentHealthMu        sync.RWMutex
	agentHealthListeners []AgentHealthListener

	// instanceID identifies the process executing runs (see
	// SetRunRecoveryIdentity); runLeaseTTL is the liveness lease it renews.
	instanceID  string
	runLeaseTTL time.Duration
}

// NewRepository creates a new agents repository
func NewRepository(db bun.IDB) *Repository {
	return &Repository{db: db}
}

// defaultRunLeaseTTL is how long a run heartbeat keeps a run's lease alive. It
// is three heartbeat intervals (defaultRunHeartbeatInterval), so two
// consecutive missed ticks are tolerated before a sweep may declare the
// executor gone — enough slack for a slow database write, far below the
// 30-minute idle window the pre-lease reaper used.
const defaultRunLeaseTTL = 3 * defaultRunHeartbeatInterval

// SetRunRecoveryIdentity tells the repository which process it runs in, so a
// restarted instance can reclaim the runs its predecessor left behind without
// waiting for the lease to expire. An empty instanceID disables that fast path
// (only lease expiry and the idle grace reclaim anything). A non-positive
// leaseTTL keeps the default.
func (r *Repository) SetRunRecoveryIdentity(instanceID string, leaseTTL time.Duration) {
	if r == nil {
		return
	}
	r.instanceID = instanceID
	if leaseTTL > 0 {
		r.runLeaseTTL = leaseTTL
	}
}

// InstanceID is the process identity stamped on runs this process executes.
// Empty when unknown, in which case the reclaim sweep cannot use the
// own-instance fast path.
func (r *Repository) InstanceID() string {
	if r == nil {
		return ""
	}
	return r.instanceID
}

func (r *Repository) leaseTTL() time.Duration {
	if r != nil && r.runLeaseTTL > 0 {
		return r.runLeaseTTL
	}
	return defaultRunLeaseTTL
}

// SetBudgetGate installs the enqueue-time budget gate. enforce mirrors
// BUDGET_ENFORCEMENT_ENABLED: with enforcement off the gate still exists but
// never blocks. A nil gate disables the check (tests, unconfigured wiring).
func (r *Repository) SetBudgetGate(gate budgetChecker, enforce bool) {
	if r == nil {
		return
	}
	r.budgetGate = gate
	r.budgetEnforcement = enforce
}

// checkBudgetGate returns a *BudgetExceededError when the project is at either
// spending cap and enforcement is on. It fails open on a gate error so a broken
// budget query never stops run dispatch; the caller logs nothing because the
// check runs inside enqueue paths that already log their own failures.
func (r *Repository) checkBudgetGate(ctx context.Context, projectID string) error {
	if r == nil || r.budgetGate == nil || !r.budgetEnforcement || projectID == "" {
		return nil
	}
	exceeded, err := r.budgetGate.CheckBudgetExceeded(ctx, projectID)
	if err != nil {
		return nil
	}
	if !exceeded {
		return nil
	}
	return &BudgetExceededError{
		ProjectID: projectID,
		Message:   budgetExceededMessage(projectID),
	}
}

// DB exposes the handle the repository was built on. Authorization helpers that
// need to read a project's owning organization (auth.RequireProjectMembership)
// take it directly, so the A2A surface can guard a header-supplied project
// without routing the lookup through an unrelated query. Nil-safe: a nil
// repository yields a nil handle, and the caller's guard then fails closed.
func (r *Repository) DB() bun.IDB {
	if r == nil {
		return nil
	}
	return r.db
}

// WithSchemaRepo attaches the compiled-type source used to fill citation
// type_label/type_color on read-side derivations. Called from fx Invoke; nil is
// safe and leaves citations with empty (omitted) labels.
func (r *Repository) WithSchemaRepo(repo *schemas.Repository) {
	r.schemaRepo = repo
}

// citationTypeMeta loads the project's compiled citation metadata. Best-effort:
// a nil repository yields nil, so a failed/missing schema read never fails a
// transcript read.
func (r *Repository) citationTypeMeta(ctx context.Context, projectID string) map[string]citations.TypeMeta {
	if r.schemaRepo == nil || projectID == "" {
		return nil
	}
	return r.schemaRepo.CitationTypeMeta(ctx, projectID)
}

// AddAgentDeletionListener registers a callback invoked with the ids of runtime
// agents deleted through this repository. It exists so callers cannot delete an
// agent row without the in-memory trigger registrations being torn down in the
// same logical step. Safe to leave unset (no-op).
func (r *Repository) AddAgentDeletionListener(fn func(agentIDs []string)) {
	if fn == nil {
		return
	}
	r.agentDeletionMu.Lock()
	defer r.agentDeletionMu.Unlock()
	r.agentDeletionListeners = append(r.agentDeletionListeners, fn)
}

// NotifyAgentsDeleted fans the given ids out to every registered deletion
// listener, exactly as an in-repository delete would. It exists for delete
// paths that remove agent rows outside this repository (notably the backup
// restorer's generic table wipe): callers must only pass ids whose rows are
// actually gone, after the surrounding transaction has committed, so a
// rolled-back delete never strands a live agent without its registrations.
func (r *Repository) NotifyAgentsDeleted(agentIDs []string) {
	r.notifyAgentsDeleted(agentIDs)
}

// AddAgentRestoreListener registers a callback invoked, after an
// out-of-repository restore re-creates or adds runtime agent rows, with the
// affected project and the restored agent ids. It lets callers that rewrite rows
// outside this repository (notably the backup restorer's generic wipe+insert)
// drive trigger reconciliation from the restored rows, without the restorer
// depending on the agents domain. Safe to leave unset (no-op).
func (r *Repository) AddAgentRestoreListener(fn func(ctx context.Context, projectID string, agentIDs []string)) {
	if fn == nil {
		return
	}
	r.agentRestoreMu.Lock()
	defer r.agentRestoreMu.Unlock()
	r.agentRestoreListeners = append(r.agentRestoreListeners, fn)
}

// NotifyAgentsRestored fans the restored agent ids out to every registered
// restore listener. Callers must invoke it only after the rows are committed,
// and pass exactly the ids the snapshot re-created or added, so reconciliation
// never runs against a rolled-back state.
func (r *Repository) NotifyAgentsRestored(ctx context.Context, projectID string, agentIDs []string) {
	if len(agentIDs) == 0 {
		return
	}
	r.agentRestoreMu.RLock()
	listeners := r.agentRestoreListeners
	r.agentRestoreMu.RUnlock()
	for _, fn := range listeners {
		fn(ctx, projectID, agentIDs)
	}
}

// AgentHealthListener receives the id of a runtime agent whose health facts
// (enabled, consecutive_failures, disabled_reason) just changed.
type AgentHealthListener func(ctx context.Context, agentID string)

// AddAgentHealthListener registers a callback invoked after a write that
// changes an agent's health facts. It exists so every mutation path — the
// circuit breaker, an operator's enable/disable, a failure counter increment or
// reset — publishes the same event without each caller having to remember to.
// Safe to leave unset (no-op).
func (r *Repository) AddAgentHealthListener(fn AgentHealthListener) {
	if fn == nil {
		return
	}
	r.agentHealthMu.Lock()
	defer r.agentHealthMu.Unlock()
	r.agentHealthListeners = append(r.agentHealthListeners, fn)
}

// NotifyAgentHealthChanged fans an agent id out to every registered health
// listener, exactly as an in-repository write would. It exists for write paths
// that change health facts through Update (the API's enable/disable edit) and
// whose call site is the only place that knows the edit touched `enabled`.
// Callers must invoke it only after the row is committed.
func (r *Repository) NotifyAgentHealthChanged(ctx context.Context, agentID string) {
	r.notifyAgentHealthChanged(ctx, agentID)
}

// notifyAgentHealthChanged fans the id out to every registered listener. Called
// after a successful write so a failed write never publishes a change that did
// not happen.
func (r *Repository) notifyAgentHealthChanged(ctx context.Context, agentID string) {
	if r == nil || agentID == "" {
		return
	}
	r.agentHealthMu.RLock()
	listeners := r.agentHealthListeners
	r.agentHealthMu.RUnlock()
	for _, fn := range listeners {
		fn(ctx, agentID)
	}
}

// notifyAgentsDeleted fans the deleted ids out to every registered listener.
// Called after a successful row delete so a failed delete never drops live
// registrations.
func (r *Repository) notifyAgentsDeleted(agentIDs []string) {
	if len(agentIDs) == 0 {
		return
	}
	r.agentDeletionMu.RLock()
	listeners := r.agentDeletionListeners
	r.agentDeletionMu.RUnlock()
	for _, fn := range listeners {
		fn(agentIDs)
	}
}

// nonTerminalRunStatuses lists the run statuses from which a terminal
// transition is still legitimate. Terminal writes are guarded on this set so
// concurrent terminal writers — notably a successful completion racing an
// explicit cancel (issue #1149) — cannot clobber one another: the first
// transition wins and the loser is a no-op.
func nonTerminalRunStatuses() []string {
	return []string{
		string(RunStatusQueued),
		string(RunStatusRunning),
		string(RunStatusPaused),
		string(RunStatusCancelling),
	}
}

// guardTerminalTransition restricts a terminal-status update to runs that have
// not yet reached a terminal state, so a late terminal write cannot overwrite
// an earlier one. The guard runs as part of the UPDATE, so Postgres row locking
// serializes competing terminal writers and exactly one wins.
//
// The guard includes the intermediate "cancelling" status on purpose: a run
// parked in "cancelling" is carrying a durable cancel committed by some instance
// (issue #1166), and it must still be reachable by the write that finalizes it.
// Non-cancel terminal writers pair this guard with setTerminalStatus, which
// resolves "cancelling" to "cancelled" (never the intended success/failure), so
// a committed cancel can never be turned into success or failure.
func guardTerminalTransition(q *bun.UpdateQuery) *bun.UpdateQuery {
	return q.Where("status IN (?)", bun.In(nonTerminalRunStatuses()))
}

// cancellableRunStatuses lists the statuses from which a *cancel* terminal
// write is still meaningful. It deliberately omits "paused": a paused run is
// parked for a resume, not working, so a cancel must not consume its pause and
// turn a resumable run into a bare `cancelled` (issue #1482).
//
// Cancel writers are reached by paths that only know a run was non-terminal —
// an A2A stream consumer disconnecting (a2a_stream.go), a queue teardown, a
// superseded dispatch — and none of them may destroy a pause. A pause is only
// consumed by a writer that means to consume it: the resume claim, or the
// deliberate CancelRunIfPaused / CancelRunIfPausedWithReason paths.
func cancellableRunStatuses() []string {
	return []string{
		string(RunStatusQueued),
		string(RunStatusRunning),
		string(RunStatusCancelling),
	}
}

// guardCancelTransition restricts a cancel terminal write to runs that are
// still cancellable, excluding "paused" (issue #1482). The guard runs as part
// of the UPDATE, so a cancel racing a pause is serialized by the row lock:
// either the cancel lands first (the pause write then finds a terminal row and
// is a no-op) or the pause lands first and the cancel is a no-op.
func guardCancelTransition(q *bun.UpdateQuery) *bun.UpdateQuery {
	return q.Where("status IN (?)", bun.In(cancellableRunStatuses()))
}

// pausableRunStatuses lists the statuses a pause write may reach. "cancelling"
// is excluded so a pause never drops a durable cancel committed by any instance
// (issue #1166).
func pausableRunStatuses() []string {
	return []string{
		string(RunStatusQueued),
		string(RunStatusRunning),
		string(RunStatusPaused),
	}
}

// setTerminalStatus assigns the run's terminal status while honouring a durable
// cancel. Postgres evaluates the right-hand side of SET against the pre-UPDATE
// row, so the CASE reads the row's current status atomically as part of the same
// UPDATE: when it is "cancelling" the run finalizes as "cancelled", regardless of
// the terminal status the caller intended. This closes the check-then-write
// window between observing a cancel and writing the terminal state, so a cancel
// that lands concurrently is never lost or overwritten.
func setTerminalStatus(q *bun.UpdateQuery, intended AgentRunStatus) *bun.UpdateQuery {
	return q.Set("status = CASE WHEN status = ? THEN ? ELSE ? END",
		RunStatusCancelling, RunStatusCancelled, intended)
}

// durableCancelReasonSet records the user-cancel reason when a durable cancel
// wins the terminal write, otherwise leaves the existing error_message intact.
// Used by the success/skip writers that do not carry their own message.
func durableCancelReasonSet(q *bun.UpdateQuery) *bun.UpdateQuery {
	return q.Set("error_message = CASE WHEN status = ? THEN ? ELSE error_message END",
		RunStatusCancelling, userCancelReason)
}

// FindAll returns all agents for a project
func (r *Repository) FindAll(ctx context.Context, projectID string) ([]*Agent, error) {
	var agents []*Agent
	err := r.db.NewSelect().
		Model(&agents).
		Where("project_id = ?", projectID).
		Order("created_at DESC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return agents, nil
}

// FindByID returns an agent by ID, optionally filtering by project
func (r *Repository) FindByID(ctx context.Context, id string, projectID *string) (*Agent, error) {
	agent := new(Agent)
	q := r.db.NewSelect().
		Model(agent).
		Where("id = ?", id)

	if projectID != nil {
		q = q.Where("project_id = ?", *projectID)
	}

	err := q.Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return agent, nil
}

// FindEnabled returns all enabled agents
func (r *Repository) FindEnabled(ctx context.Context) ([]*Agent, error) {
	var agents []*Agent
	err := r.db.NewSelect().
		Model(&agents).
		Where("enabled = true").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return agents, nil
}

// FindByStrategyType returns an agent by strategy type
func (r *Repository) FindByStrategyType(ctx context.Context, strategyType string) (*Agent, error) {
	agent := new(Agent)
	err := r.db.NewSelect().
		Model(agent).
		Where("strategy_type = ?", strategyType).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return agent, nil
}

// Create creates a new agent
func (r *Repository) Create(ctx context.Context, agent *Agent) error {
	_, err := r.db.NewInsert().
		Model(agent).
		Returning("*").
		Exec(ctx)
	return err
}

// Update updates an agent
func (r *Repository) Update(ctx context.Context, agent *Agent) error {
	agent.UpdatedAt = time.Now()
	_, err := r.db.NewUpdate().
		Model(agent).
		WherePK().
		Returning("*").
		Exec(ctx)
	return err
}

// Delete deletes an agent and all its runs
func (r *Repository) Delete(ctx context.Context, id string) error {
	_, err := r.db.NewDelete().
		Model((*Agent)(nil)).
		Where("id = ?", id).
		Exec(ctx)
	if err != nil {
		return err
	}
	// Unregister in-memory triggers only after the row is actually gone, so a
	// failed delete cannot silently disable a still-existing agent. The window
	// is bounded by the in-flight delete; any dispatch in it re-loads the agent
	// and no-ops.
	r.notifyAgentsDeleted([]string{id})
	return nil
}

// UpdateLastRun updates the last run status of an agent
func (r *Repository) UpdateLastRun(ctx context.Context, id string, status string) error {
	now := time.Now()
	_, err := r.db.NewUpdate().
		Model((*Agent)(nil)).
		Set("last_run_at = ?", now).
		Set("last_run_status = ?", status).
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Exec(ctx)
	return err
}

// --- Agent Runs ---

// CreateRun creates a new agent run record
func (r *Repository) CreateRun(ctx context.Context, agentID string) (*AgentRun, error) {
	run := &AgentRun{
		AgentID:   agentID,
		Status:    RunStatusRunning,
		StartedAt: time.Now(),
		Summary:   make(map[string]any),
		Tools:     []string{},
	}
	_, err := r.db.NewInsert().
		Model(run).
		Returning("*").
		Exec(ctx)
	if err != nil {
		return nil, err
	}
	return run, nil
}

// CompleteRun marks a run as successful. A durable cancel committed while the
// run was in flight wins: the run finalizes as cancelled instead (issue #1166).
// A summary the cancel request already annotated with its reason is left in
// place, so a completion that loses that race cannot erase *why* the run was
// stopped (issue #1266).
func (r *Repository) CompleteRun(ctx context.Context, runID string, summary map[string]any) error {
	now := time.Now()
	res, err := guardTerminalTransition(durableCancelReasonSet(preserveCancelledRunSummary(setTerminalStatus(r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("completed_at = ?", now).
		Set("duration_ms = (EXTRACT(EPOCH FROM (now() - started_at)) * 1000)::int").
		Where("id = ?", runID), RunStatusSuccess), summary))).
		Exec(ctx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		r.finalizeRunSideEffects(ctx, runID)
	}
	return nil
}

// RecordSkippedRun inserts a run row that is already terminal, recording that a
// trigger was suppressed before any model work started. Unlike CreateRun
// followed by SkipRun this never leaves a non-terminal row behind for an
// executor to pick up, which would defeat the suppression it is recording.
func (r *Repository) RecordSkippedRun(ctx context.Context, agentID, triggerSource, reason string) (*AgentRun, error) {
	now := time.Now()
	run := &AgentRun{
		AgentID:       agentID,
		Status:        RunStatusSkipped,
		StartedAt:     now,
		CompletedAt:   &now,
		SkipReason:    &reason,
		Summary:       map[string]any{"skipped": true, "reason": reason},
		TriggerSource: nilIfEmpty(&triggerSource),
		Tools:         []string{},
	}
	if _, err := r.db.NewInsert().Model(run).Returning("*").Exec(ctx); err != nil {
		return nil, fmt.Errorf("record skipped run: %w", err)
	}
	return run, nil
}

// ActiveRunIDsForAgent returns up to limit non-terminal run ids for the agent,
// newest first. Used by the single-flight guard: a scheduled agent may start a
// run only while fewer than maxConcurrentRuns are active, and the id names the
// run that caused a skip. The status set matches ConcurrencyStrategy=skip so the
// two guards cannot disagree about what "active" means.
func (r *Repository) ActiveRunIDsForAgent(ctx context.Context, agentID string, limit int) ([]string, error) {
	if limit < 1 {
		limit = 1
	}
	var ids []string
	if err := r.db.NewSelect().
		TableExpr("kb.agent_runs AS ar").
		Column("ar.id").
		Where("ar.agent_id = ?", agentID).
		Where("ar.status IN (?)", bun.In(nonTerminalRunStatuses())).
		Order("ar.started_at DESC").
		Limit(limit).
		Scan(ctx, &ids); err != nil {
		return nil, fmt.Errorf("list active runs for agent: %w", err)
	}
	return ids, nil
}

// SkipRun marks a run as skipped. A durable cancel committed while the run was
// in flight wins: the run finalizes as cancelled instead (issue #1166).
func (r *Repository) SkipRun(ctx context.Context, runID string, reason string) error {
	now := time.Now()
	res, err := guardTerminalTransition(durableCancelReasonSet(setTerminalStatus(r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("completed_at = ?", now).
		Set("duration_ms = (EXTRACT(EPOCH FROM (now() - started_at)) * 1000)::int").
		Set("skip_reason = ?", reason).
		Where("id = ?", runID), RunStatusSkipped))).
		Exec(ctx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		r.finalizeRunSideEffects(ctx, runID)
	}
	return nil
}

// FailRun marks a run as failed. A durable cancel committed while the run was
// in flight wins: the run finalizes as cancelled instead (issue #1166).
func (r *Repository) FailRun(ctx context.Context, runID string, errorMessage string) error {
	now := time.Now()
	res, err := guardTerminalTransition(setTerminalStatus(r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("completed_at = ?", now).
		Set("duration_ms = (EXTRACT(EPOCH FROM (now() - started_at)) * 1000)::int").
		Set("error_message = CASE WHEN status = ? THEN ? ELSE ? END", RunStatusCancelling, userCancelReason, errorMessage).
		Where("id = ?", runID), RunStatusError)).
		Exec(ctx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		r.finalizeRunSideEffects(ctx, runID)
	}
	return nil
}

// MarkOrphanedRunsAsError finds all runs stuck in "running" status and marks
// them as errored. This is called on server startup to recover from unclean
// shutdowns where the agent goroutine was killed mid-execution.
//
// The dispatch ledger is retired in the same statement (issue #906): a claimed
// job is left in "processing" by the process that died, and nothing else ever
// moves it — ClaimNextJobInQueue only selects "pending" rows — so the row would
// count against AGENT_MAX_PENDING_JOBS for ever while being unclaimable. A
// terminal run must never leave a non-terminal job row behind.
func (r *Repository) MarkOrphanedRunsAsError(ctx context.Context) (int, error) {
	now := time.Now()
	res, err := r.db.NewRaw(`
		WITH orphaned AS (
			SELECT id
			  FROM kb.agent_runs
			 WHERE status = ?
		), released AS (
			DELETE FROM kb.work_leases
			 WHERE holder_run_id IN (SELECT id FROM orphaned)
			RETURNING 1
		), retired AS (
			UPDATE kb.agent_run_jobs
			   SET status = ?,
			       completed_at = ?
			 WHERE status IN (?, ?)
			   AND run_id IN (SELECT id FROM orphaned)
			RETURNING 1
		)
		UPDATE kb.agent_runs
		   SET status = ?,
		       completed_at = ?,
		       duration_ms = (EXTRACT(EPOCH FROM (? - started_at)) * 1000)::int,
		       error_message = ?
		 WHERE status = ?`,
		RunStatusRunning,
		JobStatusCompleted, now, JobStatusPending, JobStatusProcessing,
		RunStatusError, now, now, "server restarted while run was in progress",
		RunStatusRunning,
	).Exec(ctx)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ReclaimPolicy parameterises the interrupted-run sweep.
type ReclaimPolicy struct {
	// InstanceID is this process's identity (see SetRunRecoveryIdentity).
	// Together with ProcessStartedAt it enables the own-instance fast path: a
	// run stamped with this identity that began before this process started
	// belongs to the predecessor process, which is gone, so it can be reclaimed
	// immediately instead of waiting for its lease to expire.
	InstanceID string
	// ProcessStartedAt is when the recovering process started. Zero disables
	// the own-instance fast path (the periodic sweep), leaving only lease
	// expiry and the idle grace.
	ProcessStartedAt time.Time
	// Grace is how idle (no heartbeat, no lease) a run must be before it is
	// treated as abandoned. It covers rows written before leases existed.
	Grace time.Duration
	// MaxAttempts caps how many interruptions one run may survive.
	MaxAttempts int
	// Limit bounds one sweep. Zero means 500.
	Limit int
}

// ReclaimResult reports what one sweep did: runs put back on the queue, runs
// failed for good (not resumable, or out of attempts), and candidates another
// sweep won first.
type ReclaimResult struct {
	Resumed int
	Failed  int
	Skipped int
	// ResumedRunIDs are the runs put back on the queue by this sweep, so the
	// caller can release the workspace they left behind.
	ResumedRunIDs []string
}

// ReclaimInterruptedRuns finds runs left in "running" status by an executor
// that no longer exists and either puts them back on the queue (to be continued
// on their durable ADK session) or fails them for good.
//
// A run is resumable when it was dispatched through the worker pool — the
// presence of an agent_run_jobs row is the durable proof, and also what the
// worker poll needs to pick it up again. The row's own status does not matter:
// a graceful stop retires the job (status completed/failed) while leaving the
// run unfinished, and reclaimRun then mints a fresh claimable row instead of
// resurrecting the retired one. Interactive (HTTP/streaming) runs have no job
// and no client waiting for them, so they keep the historical outcome: failed
// with "server restarted while run was in progress". A run that has already
// survived MaxAttempts interruptions is failed with an explanation rather than
// reclaimed forever.
//
// Every transition is a single guarded UPDATE: the run must still be "working"
// and still under the attempt cap. Two instances sweeping at once therefore
// cannot double-handle a run — the loser's UPDATE affects no rows and the row
// is reported as skipped.
func (r *Repository) ReclaimInterruptedRuns(ctx context.Context, p ReclaimPolicy) (ReclaimResult, error) {
	var out ReclaimResult
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = 3
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 500
	}

	type candidate struct {
		ID             string `bun:"id"`
		ResumeAttempts int    `bun:"resume_attempts"`
		HasJob         bool   `bun:"has_job"`
	}

	conds := make([]string, 0, 3)
	args := make([]any, 0, 5)
	args = append(args, string(RunStatusRunning))
	if p.InstanceID != "" && !p.ProcessStartedAt.IsZero() {
		conds = append(conds, "(ar.executor_instance_id = ? AND ar.started_at < ?)")
		args = append(args, p.InstanceID, p.ProcessStartedAt)
	}
	conds = append(conds, "(ar.lease_expires_at IS NOT NULL AND ar.lease_expires_at < now())")
	if p.Grace > 0 {
		conds = append(conds, "(ar.lease_expires_at IS NULL AND COALESCE(ar.last_step_at, ar.started_at) < ?)")
		args = append(args, time.Now().Add(-p.Grace))
	}
	if len(conds) == 0 {
		return out, nil
	}
	args = append(args, limit)

	var candidates []candidate
	query := `
		SELECT ar.id,
		       ar.resume_attempts,
		       EXISTS (SELECT 1 FROM kb.agent_run_jobs j WHERE j.run_id = ar.id) AS has_job
		  FROM kb.agent_runs ar
		 WHERE ar.status = ?
		   AND (` + strings.Join(conds, " OR ") + `)
		 ORDER BY ar.started_at
		 LIMIT ?`
	if err := r.db.NewRaw(query, args...).Scan(ctx, &candidates); err != nil {
		return out, fmt.Errorf("find interrupted agent runs: %w", err)
	}

	for _, c := range candidates {
		guard := reclaimGuard{
			Attempts:         c.ResumeAttempts,
			InstanceID:       p.InstanceID,
			ProcessStartedAt: p.ProcessStartedAt,
		}
		if c.HasJob && c.ResumeAttempts < p.MaxAttempts {
			resumed, err := r.reclaimRun(ctx, c.ID, p.MaxAttempts, guard)
			if err != nil {
				return out, err
			}
			if resumed {
				out.Resumed++
				out.ResumedRunIDs = append(out.ResumedRunIDs, c.ID)
				continue
			}
			// The row no longer matches the guard: another sweep handled it, or
			// a heartbeat renewed its lease between the candidate query and the
			// transaction. Either way it is not abandoned now — leave it to the
			// next sweep rather than finalizing a run that may be alive.
			out.Skipped++
			continue
		}

		reason := interruptedRunGiveUpReason(c.HasJob, c.ResumeAttempts, p.MaxAttempts)
		// The run is finalized here rather than through the worker, so it does
		// not wake its parent synchronously. That is deliberate and safe:
		// StaleRunReaper.reapAwaitingChildParents finds any parent still paused
		// on this child now that the child is terminal and resumes it with the
		// child's actual status (issue #1355). One code path owns the wake, so
		// the give-up branch cannot race the worker's own reenqueueParent.
		failed, err := r.failInterruptedRun(ctx, c.ID, reason, guard)
		if err != nil {
			return out, err
		}
		if !failed {
			// Another sweep resumed or finalized it first, or it came back to
			// life.
			out.Skipped++
			continue
		}
		out.Failed++
		if err := r.retireRunJobs(ctx, c.ID); err != nil {
			return out, err
		}
	}
	return out, nil
}

// interruptedRunGiveUpReason explains why a reclaimed run was not resumed.
func interruptedRunGiveUpReason(hasJob bool, attempts, maxAttempts int) string {
	if !hasJob {
		return "server restarted while run was in progress (or its executor was lost); the run has no dispatch job so it cannot be resumed"
	}
	return fmt.Sprintf("run was interrupted %d times without finishing (max %d); not resuming again", attempts, maxAttempts)
}

// reclaimGuard is what keeps a reclaim (or a give-up) from acting on a stale
// candidate: it re-asserts the state the sweep observed.
//
// Attempts is resume_attempts as read by the candidate query. Any other sweep
// that gets there first increments it, so this sweep's write misses instead of
// requeueing a run another sweep already put back on the queue — and that a
// worker may already have claimed.
//
// The lease is the other half: a candidate was selected because its lease had
// expired, but the executor's heartbeat can renew it between the query and the
// transaction (a run that was only briefly stalled). A row with a live lease is
// therefore not abandoned, and a write that requires the lease to still be
// expired misses. The own-instance fast path is the one exception: a run stamped
// with this process id that began before this process started belongs to the
// predecessor, whose lease may still be in the future even though it is gone.
type reclaimGuard struct {
	Attempts         int
	InstanceID       string
	ProcessStartedAt time.Time
}

// whereClause is the SQL predicate every reclaim/fail write must satisfy.
// RunStatusRunning/Attempts come first, so callers append their own arguments
// after these. The extra disjunct is a literal, not caller input.
func (g reclaimGuard) whereClause() (string, []any) {
	clause := "ar.status = ? AND ar.resume_attempts = ? AND (ar.lease_expires_at IS NULL OR ar.lease_expires_at < now()"
	args := []any{string(RunStatusRunning), g.Attempts}
	if g.InstanceID != "" && !g.ProcessStartedAt.IsZero() {
		clause += " OR (ar.executor_instance_id = ? AND ar.started_at < ?)"
		args = append(args, g.InstanceID, g.ProcessStartedAt)
	}
	clause += ")"
	return clause, args
}

// reclaimRun atomically puts one interrupted run back on the queue and makes
// its dispatch row claimable again. Splitting them would leave a window where
// the run is "submitted" with a job only the dead executor can move, and no
// other writer would ever repair it.
func (r *Repository) reclaimRun(ctx context.Context, runID string, maxAttempts int, guard reclaimGuard) (bool, error) {
	resumed := false
	resetJob := false
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The run write is the correctness gate, so it runs first and its miss
		// aborts before the job row is touched. Resetting the job first would
		// un-pend the "processing" row of a run a live worker had just claimed.
		ok, err := markRunResumableInTx(ctx, tx, runID, maxAttempts, guard)
		if err != nil || !ok {
			return err
		}
		resumed = true
		reset, err := resetReclaimedJobInTx(ctx, tx, runID)
		resetJob = reset
		return err
	})
	if err != nil {
		return false, err
	}
	if !resumed {
		return false, nil
	}
	if !resetJob {
		// The run's live job row had already been retired; give it a fresh
		// claimable one. If this fails the run stays queued with no job and the
		// orphan-requeue sweep (startup and every five minutes) heals it.
		if _, err := r.CreateRunJob(ctx, runID, 1, "", 0); err != nil {
			return true, fmt.Errorf("re-create reclaimed run job %s: %w", runID, err)
		}
	}
	return true, nil
}

// markRunResumableInTx puts an interrupted run back on the queue. It reports
// false when the run no longer matches the guard (another sweep handled it, or
// it came back to life) or has reached the attempt cap.
func markRunResumableInTx(ctx context.Context, tx bun.Tx, runID string, maxAttempts int, guard reclaimGuard) (bool, error) {
	where, args := guard.whereClause()
	query := `
		UPDATE kb.agent_runs ar
		   SET status = ?,
		       resume_attempts = ar.resume_attempts + 1,
		       interrupted_at = now(),
		       lease_expires_at = NULL,
		       executor_instance_id = NULL,
		       last_step_at = now()
		 WHERE ar.id = ?
		   AND ar.resume_attempts < ?
		   AND ` + where
	full := append([]any{RunStatusQueued, runID, maxAttempts}, args...)
	res, err := tx.NewRaw(query, full...).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("requeue interrupted run %s: %w", runID, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// resetReclaimedJobInTx makes the run's stranded "processing" job claimable
// again. The run was "processing" when its executor died and
// ClaimNextJobInQueue only takes "pending" rows, so the live row is reset in
// place — an INSERT would collide with the one-live-job-per-run unique index.
// It reports false when no live row exists.
func resetReclaimedJobInTx(ctx context.Context, tx bun.Tx, runID string) (bool, error) {
	res, err := tx.NewUpdate().
		Model((*AgentRunJob)(nil)).
		Set("status = ?", JobStatusPending).
		Set("attempt_count = 0").
		Set("next_run_at = ?", time.Now()).
		Set("completed_at = NULL").
		Where("run_id = ?", runID).
		Where("status IN (?)", bun.In([]string{string(JobStatusPending), string(JobStatusProcessing)})).
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("reset reclaimed run job %s: %w", runID, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// failInterruptedRun finalizes a run whose executor is gone and which cannot be
// resumed. It is guarded like the reclaim: a run another sweep already handled,
// or one whose heartbeat resumed after the candidate query, is left alone.
func (r *Repository) failInterruptedRun(ctx context.Context, runID, reason string, guard reclaimGuard) (bool, error) {
	now := time.Now()
	where, args := guard.whereClause()
	query := `
		UPDATE kb.agent_runs ar
		   SET status = ?,
		       completed_at = ?,
		       duration_ms = (EXTRACT(EPOCH FROM (? - ar.started_at)) * 1000)::int,
		       error_message = ?
		 WHERE ar.id = ?
		   AND ` + where
	full := append([]any{RunStatusError, now, now, reason, runID}, args...)
	res, err := r.db.NewRaw(query, full...).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("fail interrupted run %s: %w", runID, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// retireRunJobs closes the live dispatch row(s) of a run that is now terminal,
// keeping the ledger invariant that a terminal run never leaves a claimable job
// behind (issue #906).
func (r *Repository) retireRunJobs(ctx context.Context, runID string) error {
	_, err := r.db.NewUpdate().
		Model((*AgentRunJob)(nil)).
		Set("status = ?", JobStatusCompleted).
		Set("completed_at = ?", time.Now()).
		Where("run_id = ?", runID).
		Where("status IN (?)", bun.In([]string{string(JobStatusPending), string(JobStatusProcessing)})).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("retire dispatch jobs of run %s: %w", runID, err)
	}
	return nil
}

// ReapOrphanedRunJobs retires dispatch jobs whose run is already terminal.
//
// The ledger invariant (see MarkOrphanedRunsAsError) is that a terminal run
// must never leave a non-terminal job row behind, but only two writer paths
// enforce it: the startup recovery and the stale-run reaper. A run finalized by
// any other route — a cancel whose executing worker died, a pause reaped on
// another instance, an executor error after the run row was already written —
// leaves its job "pending"/"processing" for ever. Such a row can never be
// claimed (the claim only takes "pending" work for a queued run and retires a
// job whose run is no longer queued), yet every depth and liveness read still
// counts it: it inflates AGENT_MAX_PENDING_JOBS and used to suppress the work
// reconciler for its subject (prod #1208). Closing them here closes the class,
// not one instance of it.
func (r *Repository) ReapOrphanedRunJobs(ctx context.Context) (int, error) {
	terminal := make([]string, 0, len(runstatus.Terminal()))
	for _, s := range runstatus.Terminal() {
		terminal = append(terminal, string(s))
	}
	res, err := r.db.NewRaw(`
		UPDATE kb.agent_run_jobs arj
		   SET status = ?,
		       completed_at = ?
		  FROM kb.agent_runs ar
		 WHERE ar.id = arj.run_id
		   AND arj.status IN (?, ?)
		   AND ar.status IN (?)`,
		JobStatusCompleted, time.Now(), JobStatusPending, JobStatusProcessing, bun.In(terminal),
	).Exec(ctx)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// TouchRun bumps the run's last_step_at heartbeat to now and renews its
// liveness lease. The executor calls this at each pipeline step so the
// stale-run reaper can distinguish a live run from one that has genuinely
// stalled (or been abandoned). Only rows still in "running" status are touched,
// so a heartbeat that races a terminal transition cannot resurrect liveness on
// a finished run.
func (r *Repository) TouchRun(ctx context.Context, runID string) error {
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("last_step_at = ?", time.Now()).
		Set("lease_expires_at = ?", time.Now().Add(r.leaseTTL())).
		Where("id = ?", runID).
		Where("status = ?", RunStatusRunning).
		Exec(ctx)
	return err
}

// StartRunHeartbeat launches a background goroutine that refreshes runID's
// last_step_at every interval until the returned stop function is called.
//
// It complements the per-step TouchRun calls: those only fire when the pipeline
// reaches a model/tool boundary, so a long blocking phase — workspace
// provisioning and sandbox build before the pipeline starts, or a single slow
// model/tool call in flight — could still exceed the stale threshold with no
// heartbeat. A run-lifetime ticker keeps last_step_at fresh for as long as the
// executor goroutine is alive, while a goroutine that dies (panic, cancellation,
// abandoned execution) stops ticking and the run is reaped as before.
//
// The returned stop function is idempotent and safe to call more than once.
// interval <= 0 falls back to defaultRunHeartbeatInterval.
func (r *Repository) StartRunHeartbeat(runID string, interval time.Duration) (stop func()) {
	if interval <= 0 {
		interval = defaultRunHeartbeatInterval
	}
	stopCh := make(chan struct{})
	var once sync.Once
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				// Best-effort: a transient failure is retried on the next tick.
				_ = r.TouchRun(context.Background(), runID)
			}
		}
	}()
	return func() { once.Do(func() { close(stopCh) }) }
}

// MarkStaleRunsAsError finds runs stuck in "running" status for longer than
// the given threshold and marks them as errored. Unlike MarkOrphanedRunsAsError
// (which runs at startup), this runs periodically to catch runs abandoned
// mid-execution (e.g. CLI connection drop without graceful close).
//
// The idle check keys off COALESCE(last_step_at, started_at) so a run that is
// actively heartbeating (long sandbox build, many MCP round-trips) is not
// failed merely because it started long ago; only runs whose last activity —
// or start, for runs that never heartbeated — predates the threshold are reaped.
//
// The run is failed and its dispatch ledger is retired in one atomic statement
// (issue #906). A worker claims a job by moving it to "processing" and the run
// to "running"; if that worker then dies, the run is reaped here, but nothing
// else ever moves the job row: ClaimNextJobInQueue only selects "pending" rows,
// so a stranded "processing" row is unclaimable *and* counted by
// CountPendingJobsForAgent (the MaxPendingJobs guard CreateRunQueued applies)
// for ever. Retiring it keeps the queue-depth count honest. The cause is
// recorded on the run's error_message — kb.agent_run_jobs is a ledger with no
// reason column of its own.
func (r *Repository) MarkStaleRunsAsError(ctx context.Context, threshold time.Duration) (int, error) {
	cutoff := time.Now().Add(-threshold)
	now := time.Now()
	res, err := r.db.NewRaw(`
		WITH stale AS (
			SELECT id
			  FROM kb.agent_runs
			 WHERE status = ?
			   AND COALESCE(last_step_at, started_at) < ?
		), retired AS (
			UPDATE kb.agent_run_jobs
			   SET status = ?,
			       completed_at = ?
			 WHERE status IN (?, ?)
			   AND run_id IN (SELECT id FROM stale)
			RETURNING 1
		)
		UPDATE kb.agent_runs
		   SET status = ?,
		       completed_at = ?,
		       duration_ms = (EXTRACT(EPOCH FROM (? - started_at)) * 1000)::int,
		       error_message = ?
		 WHERE status = ?
		   AND COALESCE(last_step_at, started_at) < ?`,
		RunStatusRunning, cutoff,
		JobStatusCompleted, now, JobStatusPending, JobStatusProcessing,
		RunStatusError, now, now, "run exceeded idle timeout (likely abandoned by client)",
		RunStatusRunning, cutoff,
	).Exec(ctx)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// GetRecentRuns returns an agent's most recent runs, newest first. The Agent
// relation is loaded so AgentRun.ToDTO can fall back to the runtime agent's
// agent_definition_id for runs whose own column is NULL (issue #873).
func (r *Repository) GetRecentRuns(ctx context.Context, agentID string, limit int) ([]*AgentRun, error) {
	if limit <= 0 {
		limit = 10
	}
	var runs []*AgentRun
	err := r.db.NewSelect().
		Model(&runs).
		Relation("Agent").
		Where("agent_id = ?", agentID).
		Order("started_at DESC").
		Limit(limit).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return runs, nil
}

// HasActiveRunForAgentObject reports whether a non-terminal run already exists
// for the given agent and reaction target object. The "same object" key matches
// either the inline reaction shape (trigger_metadata->>'subjectObjectId' /
// 'subjectObjectType', stamped by TriggerService.executeTriggeredAgent) or the
// object-driven queued shape (subject_object_id / subject_object_type columns).
// Used by ConcurrencyStrategy=skip.
func (r *Repository) HasActiveRunForAgentObject(ctx context.Context, agentID, objectID, objectType string) (bool, error) {
	return r.db.NewSelect().
		TableExpr("kb.agent_runs AS ar").
		Where("ar.agent_id = ?", agentID).
		Where("ar.status IN (?)", bun.In(nonTerminalRunStatuses())).
		WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
			return q.
				WhereGroup(" OR ", func(q *bun.SelectQuery) *bun.SelectQuery {
					// Inline reaction runs record the target object on
					// trigger_metadata; object-driven (queued) work runs record
					// it on the subject_object_id column.
					return q.
						Where("ar.trigger_metadata->>'subjectObjectId' = ?", objectID).
						Where("ar.trigger_metadata->>'subjectObjectType' = ?", objectType)
				}).
				WhereGroup(" OR ", func(q *bun.SelectQuery) *bun.SelectQuery {
					return q.
						Where("ar.subject_object_id::text = ?", objectID).
						Where("ar.subject_object_type = ?", objectType)
				})
		}).
		Exists(ctx)
}

// --- Agent Processing Log ---

// CreateProcessingLog creates a new processing log entry
func (r *Repository) CreateProcessingLog(ctx context.Context, log *AgentProcessingLog) error {
	_, err := r.db.NewInsert().
		Model(log).
		Returning("*").
		Exec(ctx)
	return err
}

// FindPendingOrProcessing finds an existing pending/processing entry
func (r *Repository) FindPendingOrProcessing(ctx context.Context, agentID, objectID string, version int, eventType ReactionEventType) (*AgentProcessingLog, error) {
	log := new(AgentProcessingLog)
	err := r.db.NewSelect().
		Model(log).
		Where("agent_id = ?", agentID).
		Where("graph_object_id = ?", objectID).
		Where("object_version = ?", version).
		Where("event_type = ?", eventType).
		Where("status IN (?)", bun.In([]AgentProcessingStatus{ProcessingStatusPending, ProcessingStatusProcessing})).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return log, nil
}

// FindProcessingLogByKey returns any processing-log entry for the dispatch
// dedup key (agent_id, graph_object_id, object_version, event_type), regardless
// of status. Used by enqueue-on-create to guarantee a repeated delivery of the
// same created event produces a single run even after a prior entry completed.
func (r *Repository) FindProcessingLogByKey(ctx context.Context, agentID, objectID string, version int, eventType ReactionEventType) (*AgentProcessingLog, error) {
	log := new(AgentProcessingLog)
	err := r.db.NewSelect().
		Model(log).
		Where("agent_id = ?", agentID).
		Where("graph_object_id = ?", objectID).
		Where("object_version = ?", version).
		Where("event_type = ?", eventType).
		Order("created_at ASC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return log, nil
}

// MarkProcessingLogStatus updates the status of a processing log entry
func (r *Repository) MarkProcessingLogStatus(ctx context.Context, id string, status AgentProcessingStatus, errorMsg *string, summary map[string]any) error {
	now := time.Now()
	q := r.db.NewUpdate().
		Model((*AgentProcessingLog)(nil)).
		Set("status = ?", status).
		Where("id = ?", id)

	if status == ProcessingStatusProcessing {
		q = q.Set("started_at = ?", now)
	}
	if status == ProcessingStatusCompleted || status == ProcessingStatusFailed || status == ProcessingStatusSkipped || status == ProcessingStatusAbandoned {
		q = q.Set("completed_at = ?", now)
	}
	if errorMsg != nil {
		q = q.Set("error_message = ?", *errorMsg)
	}
	if summary != nil {
		q = q.Set("result_summary = ?", summary)
	}

	_, err := q.Exec(ctx)
	return err
}

// GetPendingEvents returns graph objects that haven't been processed by an agent
// This is used to show unprocessed objects in the admin UI
func (r *Repository) GetPendingEvents(ctx context.Context, agent *Agent, limit int) ([]PendingEventObjectDTO, int, error) {
	if limit <= 0 || limit > 100 {
		limit = 100
	}

	// Build the query to find objects matching the agent's filters
	// that haven't been successfully processed by this agent
	type GraphObject struct {
		ID        string    `bun:"id"`
		Type      string    `bun:"type"`
		Key       string    `bun:"key"`
		Version   int       `bun:"version"`
		CreatedAt time.Time `bun:"created_at"`
		UpdatedAt time.Time `bun:"updated_at"`
	}

	var objects []GraphObject
	q := r.db.NewSelect().
		TableExpr("kb.graph_objects AS go").
		Column("go.id", "go.type", "go.key", "go.version", "go.created_at", "go.updated_at").
		Where("go.project_id = ?", agent.ProjectID).
		Where("go.deleted_at IS NULL")

	// Filter by object types if specified
	if agent.ReactionConfig != nil && len(agent.ReactionConfig.ObjectTypes) > 0 {
		q = q.Where("go.type IN (?)", bun.In(agent.ReactionConfig.ObjectTypes))
	}

	// Exclude objects that have been successfully processed
	q = q.Where(`NOT EXISTS (
		SELECT 1 FROM kb.agent_processing_log apl
		WHERE apl.agent_id = ?
		AND apl.graph_object_id = go.id
		AND apl.object_version = go.version
		AND apl.status = 'completed'
	)`, agent.ID)

	// Get total count
	totalCount, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	// Get limited results
	err = q.Order("go.updated_at DESC").
		Limit(limit).
		Scan(ctx, &objects)
	if err != nil {
		return nil, 0, err
	}

	// Convert to DTOs
	dtos := make([]PendingEventObjectDTO, len(objects))
	for i, obj := range objects {
		dtos[i] = PendingEventObjectDTO{
			ID:        obj.ID,
			Type:      obj.Type,
			Key:       obj.Key,
			Version:   obj.Version,
			CreatedAt: obj.CreatedAt,
			UpdatedAt: obj.UpdatedAt,
		}
	}

	return dtos, totalCount, nil
}

// IsAgentProcessingObject checks if an agent is currently processing an object
func (r *Repository) IsAgentProcessingObject(ctx context.Context, agentID, objectID string) (bool, error) {
	count, err := r.db.NewSelect().
		Model((*AgentProcessingLog)(nil)).
		Where("agent_id = ?", agentID).
		Where("graph_object_id = ?", objectID).
		Where("status = ?", ProcessingStatusProcessing).
		Count(ctx)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// MarkStuckJobsAsAbandoned marks jobs stuck in processing state as abandoned
func (r *Repository) MarkStuckJobsAsAbandoned(ctx context.Context, olderThan time.Duration) (int, error) {
	threshold := time.Now().Add(-olderThan)
	res, err := r.db.NewUpdate().
		Model((*AgentProcessingLog)(nil)).
		Set("status = ?", ProcessingStatusAbandoned).
		Set("completed_at = ?", time.Now()).
		Set("error_message = ?", "Job abandoned - exceeded processing time limit").
		Where("status = ?", ProcessingStatusProcessing).
		Where("started_at < ?", threshold).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// --- Agent lookup by name ---

// FindAgentNamesByIDs returns agent id → name for ids in a project, in one
// query. Callers that render a list of rows resolve every label from it instead
// of issuing one FindByID per row.
func (r *Repository) FindAgentNamesByIDs(ctx context.Context, projectID string, ids []string) (map[string]string, error) {
	names := make(map[string]string, len(ids))
	if len(ids) == 0 {
		return names, nil
	}
	var rows []struct {
		ID   string `bun:"id"`
		Name string `bun:"name"`
	}
	if err := r.db.NewSelect().
		Model((*Agent)(nil)).
		Column("id", "name").
		Where("project_id = ?", projectID).
		Where("id IN (?)", bun.In(ids)).
		Scan(ctx, &rows); err != nil {
		return nil, err
	}
	for _, row := range rows {
		names[row.ID] = row.Name
	}
	return names, nil
}

// FindByName finds an agent by name within a project.
//
// Names are not unique per project: several paths create a kb.agents row by
// name (per-run chat agents, A2A, the agents API) with no unique
// (project_id, name) index backing them. When duplicates exist the result must
// still be stable, so the query orders oldest-first with id as a deterministic
// tie-breaker — the same order FindAgentsByDefinitionID uses.
func (r *Repository) FindByName(ctx context.Context, projectID, name string) (*Agent, error) {
	agent := new(Agent)
	err := r.db.NewSelect().
		Model(agent).
		Where("project_id = ?", projectID).
		Where("name = ?", name).
		OrderExpr("created_at ASC, id ASC").
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return agent, nil
}

// FindAgentByName is a thin, self-documenting alias for FindByName. It exists so
// the blueprints.AgentRepo interface can refer to runtime-agent lookups by a
// name that does not collide with definition lookups (FindDefinitionByName).
func (r *Repository) FindAgentByName(ctx context.Context, projectID, name string) (*Agent, error) {
	return r.FindByName(ctx, projectID, name)
}

// CreateAgent is a thin, self-documenting alias for Create. It exists so the
// blueprints.AgentRepo interface can refer to runtime-agent creation by a name
// that does not collide with definition creation (CreateDefinition).
func (r *Repository) CreateAgent(ctx context.Context, agent *Agent) error {
	return r.Create(ctx, agent)
}

// UpdateAgent is a thin, self-documenting alias for Update. It exists so the
// blueprints.AgentRepo interface can refer to runtime-agent updates by a name
// that does not collide with definition updates (UpdateDefinition).
func (r *Repository) UpdateAgent(ctx context.Context, agent *Agent) error {
	return r.Update(ctx, agent)
}

// DeleteAgentsBySourceBlueprint deletes the runtime agents a blueprint created
// in a single project, matched on the project and on the ownership stamp stored
// in their config JSONB (config->>'sourceBlueprintId'). Returns the number of
// rows deleted.
//
// The project scope is not optional: a blueprint source id can be applied in
// several projects at once, so a delete driven from one project's Unapply must
// only ever remove that project's agents.
//
// The matching ids are resolved first and the delete is scoped to them, so every
// row removed here is reported to the deletion listeners and its in-memory
// trigger registrations are torn down in the same step. A concurrent insert that
// appears after the id snapshot is left alone (its own create path registers its
// trigger).
func (r *Repository) DeleteAgentsBySourceBlueprint(ctx context.Context, projectID, blueprintID string) (int, error) {
	var ids []string
	if err := r.db.NewSelect().
		Model((*Agent)(nil)).
		Column("id").
		Where("project_id = ?", projectID).
		Where("config->>'sourceBlueprintId' = ?", blueprintID).
		Scan(ctx, &ids); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}

	res, err := r.db.NewDelete().
		Model((*Agent)(nil)).
		Where("id IN (?)", bun.In(ids)).
		Exec(ctx)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	r.notifyAgentsDeleted(ids)
	return int(n), nil
}

// --- Agent Definitions ---

// FindAgentsByDefinitionID returns the runtime agents bound to a definition
// within a single project. Definition-save trigger resync uses it to re-derive
// their reaction config.
//
// The project filter is load-bearing: the agents create/update API accepts any
// agentDefinitionId without checking the project, so a runtime row in project B
// can carry project A's definition id. A project-scoped lookup keeps a bind in A
// from resolving (and storing) B's row.
func (r *Repository) FindAgentsByDefinitionID(ctx context.Context, projectID, definitionID string) ([]*Agent, error) {
	var agents []*Agent
	if definitionID == "" {
		return nil, nil
	}
	// Ordered so callers that pick a row (the first enabled one, else the first)
	// get the same answer on every read.
	if err := r.db.NewSelect().Model(&agents).
		Where("project_id = ?", projectID).
		Where("agent_definition_id = ?", definitionID).
		OrderExpr("created_at ASC, id ASC").
		Scan(ctx); err != nil {
		return nil, err
	}
	return agents, nil
}

// ListAgentDefinitionsWithWorkRules returns every definition that carries at
// least one object-work rule. The one-time derived-reaction marker backfill
// (#1903) uses it to visit only the definitions a pre-#1898 hand-rolled
// derivation could have written a runtime subscription for; a definition with
// no rules is never touched.
func (r *Repository) ListAgentDefinitionsWithWorkRules(ctx context.Context) ([]*AgentDefinition, error) {
	var defs []*AgentDefinition
	if err := r.db.NewSelect().Model(&defs).
		Where("CASE WHEN jsonb_typeof(work_config->'objectRules') = 'array' THEN jsonb_array_length(work_config->'objectRules') ELSE 0 END > 0").
		OrderExpr("id ASC").
		Scan(ctx); err != nil {
		return nil, err
	}
	return defs, nil
}

// FindRuntimeAgentForDefinition returns the kb.agents row that owns def's
// definition link in projectID, or nil when the definition owns none. It is the
// read half of CreateRuntimeAgentForDefinition's conflict recovery and of the
// blueprint apply update branch (#789): a caller that lost a bind race resolves
// the winner through here instead of re-deriving it. Project-scoped and
// deterministic (pickRuntimeAgent) so every recovery path picks the same row.
func (r *Repository) FindRuntimeAgentForDefinition(ctx context.Context, projectID, definitionID string) (*Agent, error) {
	rows, err := r.FindAgentsByDefinitionID(ctx, projectID, definitionID)
	if err != nil {
		return nil, err
	}
	return pickRuntimeAgent(rows), nil
}

// FindOrCreateRuntimeAgentForDefinition returns the kb.agents row that backs def,
// creating the lightweight definition-backed row when the definition has none.
//
// An agent created from the UI is a kb.agent_definitions row only: the platform
// materializes a runtime kb.agents row lazily, and only for definitions that
// carry object-work rules (syncDefinitionWorkTriggers) or A2A/OpenAI-compat use.
// Anything that must store or enqueue a kb.agents id — kb.source_triggers.agent_id
// is a foreign key to kb.agents — resolves through here instead of assuming the
// row exists (#727).
//
// The created row uses the same shape as syncDefinitionWorkTriggers: strategy
// "agent-def:<defID>", a non-firing cron, a manual trigger type (so no schedule
// is registered) and the definition FK, so runs resolve the definition through
// ResolveDefinitionForAgent.
func (r *Repository) FindOrCreateRuntimeAgentForDefinition(ctx context.Context, def *AgentDefinition) (*Agent, error) {
	if def == nil {
		return nil, errors.New("agents: nil agent definition")
	}
	rows, err := r.FindAgentsByDefinitionID(ctx, def.ProjectID, def.ID)
	if err != nil {
		return nil, err
	}
	if row := pickRuntimeAgent(rows); row != nil {
		return row, nil
	}
	// An older path (A2A resolveRuntimeAgent) creates the row by name without the
	// definition FK. Reuse the row an older path created by name rather than
	// duplicating it. Names are not unique per project, so only a row already
	// definition-shaped for this definition is adopted; a same-name row of any
	// other shape (its own prompt/model, created from the Schedules page or the
	// agents API) is a distinct agent and keeps its config.
	if existing, err := r.FindByName(ctx, def.ProjectID, def.Name); err != nil {
		return nil, err
	} else if canAdoptRuntimeAgent(existing, def) {
		return r.adoptRuntimeAgent(ctx, existing, def)
	}
	defID := def.ID
	agent := &Agent{
		ProjectID:         def.ProjectID,
		Name:              def.Name,
		StrategyType:      "agent-def:" + def.ID,
		CronSchedule:      "0 0 * * *",
		Enabled:           def.Enabled,
		TriggerType:       TriggerTypeManual,
		AgentDefinitionID: &defID,
	}
	row, createErr := r.CreateRuntimeAgentForDefinition(ctx, agent)
	if createErr == nil {
		return row, nil
	}
	// A concurrent older-path create (A2A) may have made a name-only row in the
	// meantime. Adopt it only when it is shaped for this definition; an
	// unrelated same-name row is never adopted.
	if existing, ferr := r.FindByName(ctx, def.ProjectID, def.Name); ferr == nil && canAdoptRuntimeAgent(existing, def) {
		return r.adoptRuntimeAgent(ctx, existing, def)
	}
	return nil, createErr
}

// CreateRuntimeAgentForDefinition creates a runtime agent that already carries
// its definition link and returns the created row. When the insert is rejected
// by the (project_id, agent_definition_id) partial unique index — another binder
// linked the same definition first — it re-resolves and returns the winner
// instead of failing the caller, so a bind race never surfaces as a 500.
func (r *Repository) CreateRuntimeAgentForDefinition(ctx context.Context, agent *Agent) (*Agent, error) {
	err := r.Create(ctx, agent)
	if err == nil {
		return agent, nil
	}
	if !pgutils.IsUniqueViolation(err) || agent.AgentDefinitionID == nil || *agent.AgentDefinitionID == "" {
		return nil, err
	}
	row, ferr := r.FindRuntimeAgentForDefinition(ctx, agent.ProjectID, *agent.AgentDefinitionID)
	if ferr != nil {
		return nil, err
	}
	if row != nil {
		return row, nil
	}
	return nil, err
}

// pickRuntimeAgent returns the enabled row from rows, else the first, else nil.
// rows arrive oldest-first from FindAgentsByDefinitionID, so the choice is
// deterministic even when a definition owns more than one runtime row.
func pickRuntimeAgent(rows []*Agent) *Agent {
	for _, row := range rows {
		if row.Enabled {
			return row
		}
	}
	if len(rows) > 0 {
		return rows[0]
	}
	return nil
}

// canAdoptRuntimeAgent reports whether an existing same-name kb.agents row may
// be re-pointed at def by adoptRuntimeAgent. Only a row an older path created
// for this definition — carrying the definition's own strategy marker
// ("agent-def:<defID>") but no definition FK — is adopted. A same-name row of
// any other shape (its own prompt/model, created from the Schedules page or the
// agents API) is a distinct agent and is never adopted; a row linked to a
// different definition is never adopted.
func canAdoptRuntimeAgent(existing *Agent, def *AgentDefinition) bool {
	if existing == nil || def == nil {
		return false
	}
	if existing.AgentDefinitionID != nil && *existing.AgentDefinitionID != "" {
		return false
	}
	return existing.StrategyType == "agent-def:"+def.ID
}

// adoptRuntimeAgent points an existing kb.agents row at def so the definition
// resolves through the authoritative FK, the same backfill
// syncDefinitionWorkTriggers performs when it adopts a name-colliding row.
//
// It is only called for a row canAdoptRuntimeAgent has accepted: one already
// carrying the definition's own strategy marker with a missing link. It fills
// the FK (and the strategy marker if it were somehow empty); an existing
// StrategyType is left alone.
func (r *Repository) adoptRuntimeAgent(ctx context.Context, existing *Agent, def *AgentDefinition) (*Agent, error) {
	changed := false
	if existing.AgentDefinitionID == nil || *existing.AgentDefinitionID == "" {
		defID := def.ID
		existing.AgentDefinitionID = &defID
		changed = true
	}
	if existing.StrategyType == "" {
		existing.StrategyType = "agent-def:" + def.ID
		changed = true
	}
	if !changed {
		return existing, nil
	}
	if err := r.Update(ctx, existing); err != nil {
		return nil, err
	}
	return existing, nil
}

// ResolveRuntimeAgentByID resolves id — a runtime kb.agents id or an
// agent-definition id — to the kb.agents row it identifies, creating the
// definition-backed runtime row when the definition has none. It returns
// (nil, nil) when the id names neither, so callers keep their own not-found
// answer.
//
// Every surface that accepts an agent id from a picker or a catalog needs this:
// the pickers list kb.agent_definitions, while runs enqueue against kb.agents.
func (r *Repository) ResolveRuntimeAgentByID(ctx context.Context, projectID, id string) (*Agent, error) {
	agent, err := r.FindByID(ctx, id, &projectID)
	if err != nil || agent != nil {
		return agent, err
	}
	def, err := r.FindDefinitionByID(ctx, id, &projectID)
	if err != nil || def == nil {
		return nil, err
	}
	return r.FindOrCreateRuntimeAgentForDefinition(ctx, def)
}

// ResolveRuntimeAgentByName is the name-shaped counterpart of
// ResolveRuntimeAgentByID. The MCP trigger_agent catalog and the agent pickers
// advertise definitions by name, so a name only a definition answers must
// resolve to that definition's runtime row rather than report "not found".
func (r *Repository) ResolveRuntimeAgentByName(ctx context.Context, projectID, name string) (*Agent, error) {
	agent, err := r.FindByName(ctx, projectID, name)
	if err != nil || agent != nil {
		return agent, err
	}
	def, err := r.FindDefinitionByName(ctx, projectID, name)
	if err != nil || def == nil {
		return nil, err
	}
	return r.FindOrCreateRuntimeAgentForDefinition(ctx, def)
}

// FindAllDefinitions returns all agent definitions for a project.
// If includeInternal is false, definitions with visibility='internal' are excluded.
func (r *Repository) FindAllDefinitions(ctx context.Context, projectID string, includeInternal bool) ([]*AgentDefinition, error) {
	var defs []*AgentDefinition
	q := r.db.NewSelect().
		Model(&defs).
		Where("project_id = ?", projectID).
		Order("name ASC")
	if !includeInternal {
		q = q.Where("visibility != ?", VisibilityInternal)
	}
	err := q.Scan(ctx)
	if err != nil {
		return nil, err
	}
	return defs, nil
}

// FindDefinitionByID returns an agent definition by ID, optionally filtering by project.
//
// A non-UUID id is treated as not-found and returns (nil, nil): kb.agent_definitions.id
// is a UUID column, so querying it with a non-UUID string (e.g. an agent *name* passed
// as an *id*) makes Postgres raise 22P02 "invalid input syntax for type uuid". That is
// not sql.ErrNoRows, so without this guard it surfaced as a 500 instead of a 404.
func (r *Repository) FindDefinitionByID(ctx context.Context, id string, projectID *string) (*AgentDefinition, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, nil
	}

	def := new(AgentDefinition)
	q := r.db.NewSelect().
		Model(def).
		Where("id = ?", id)
	if projectID != nil {
		q = q.Where("project_id = ?", *projectID)
	}
	err := q.Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return def, nil
}

// FindDefinitionByName returns an agent definition by name within a project.
func (r *Repository) FindDefinitionByName(ctx context.Context, projectID, name string) (*AgentDefinition, error) {
	def := new(AgentDefinition)
	err := r.db.NewSelect().
		Model(def).
		Where("project_id = ?", projectID).
		Where("name = ?", name).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return def, nil
}

// ResolveDefinitionForAgent looks up the AgentDefinition for a runtime Agent.
// Resolution order:
//  1. FK: agent.AgentDefinitionID (direct DB relationship — authoritative)
//  2. StrategyType: parse "chat-session:{defID}" to extract definition ID
//  3. StrategyType: parse "agent-def:{defID}" (OpenAI-compat runtime agents)
//  4. Exact name match (agent.Name == definition.Name)
//  5. Agent name + "-def" suffix (e.g. agent "foo" → definition "foo-def")
//  6. Strip "Chat session for " prefix (legacy chat agents)
//
// Returns (nil, nil) when no definition is found.
func (r *Repository) ResolveDefinitionForAgent(ctx context.Context, agent *Agent) (*AgentDefinition, error) {
	if agent == nil {
		return nil, nil
	}
	// 1. FK lookup — authoritative, no name guessing needed. Scoped to the
	// agent's own project so a definition id from another project never resolves
	// (a cross-project agentDefinitionId must not satisfy the lookup).
	if agent.AgentDefinitionID != nil && *agent.AgentDefinitionID != "" {
		var def AgentDefinition
		err := r.db.NewSelect().Model(&def).
			Where("id = ?", *agent.AgentDefinitionID).
			Where("project_id = ?", agent.ProjectID).
			Scan(ctx)
		if err == nil {
			return &def, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		// Definition was deleted — fall through to name-based lookup
	}
	// 2. Parse "chat-session:{defID}" from StrategyType — CLI-triggered agents use this pattern
	if defID, ok := strings.CutPrefix(agent.StrategyType, "chat-session:"); ok && defID != "" {
		projectID := agent.ProjectID
		def, err := r.FindDefinitionByID(ctx, defID, &projectID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if def != nil {
			return def, nil
		}
	}
	// 3. Parse "agent-def:{defID}" from StrategyType — OpenAI-compat runtime agents use this pattern
	if defID, ok := strings.CutPrefix(agent.StrategyType, "agent-def:"); ok && defID != "" {
		projectID := agent.ProjectID
		def, err := r.FindDefinitionByID(ctx, defID, &projectID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if def != nil {
			return def, nil
		}
	}
	// 4. Exact name match
	def, err := r.FindDefinitionByName(ctx, agent.ProjectID, agent.Name)
	if err != nil {
		return nil, err
	}
	if def != nil {
		return def, nil
	}
	// 5. Try agent name + "-def" suffix (e.g. runtime "foo" → definition "foo-def")
	def, err = r.FindDefinitionByName(ctx, agent.ProjectID, agent.Name+"-def")
	if err != nil {
		return nil, err
	}
	if def != nil {
		return def, nil
	}
	// 6. Strip known prefixes and retry
	if stripped, ok := strings.CutPrefix(agent.Name, "Chat session for "); ok && stripped != "" {
		return r.FindDefinitionByName(ctx, agent.ProjectID, stripped)
	}
	return nil, nil
}

// FindEnabledByTriggerType returns all enabled agents matching the given trigger type,
// excluding agents that belong to soft-deleted projects.
func (r *Repository) FindEnabledByTriggerType(ctx context.Context, triggerType AgentTriggerType) ([]*Agent, error) {
	var agents []*Agent
	err := r.db.NewSelect().
		Model(&agents).
		Join("JOIN kb.projects AS p ON p.id = a.project_id").
		Where("a.enabled = true").
		Where("a.trigger_type = ?", triggerType).
		Where("p.deleted_at IS NULL").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return agents, nil
}

// ProjectDeletionState reports whether a project row exists and whether it is
// soft-deleted (deleted_at set). It is the runtime counterpart of the
// p.deleted_at IS NULL filter in FindEnabledByTriggerType: the startup path can
// simply omit a deleted project's agents, but a delete that happens while the
// process is running must tear down the already-registered triggers, and this
// lookup is how SyncProjectAgents knows which way to reconcile (#1287).
func (r *Repository) ProjectDeletionState(ctx context.Context, projectID string) (found bool, deleted bool, err error) {
	var state struct {
		DeletedAt *time.Time `bun:"deleted_at"`
	}
	err = r.db.NewSelect().
		TableExpr("kb.projects").
		Column("deleted_at").
		Where("id = ?", projectID).
		Scan(ctx, &state)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, false, nil
		}
		return false, false, err
	}
	return true, state.DeletedAt != nil, nil
}

// CreateDefinition creates a new agent definition.
func (r *Repository) CreateDefinition(ctx context.Context, def *AgentDefinition) error {
	_, err := r.db.NewInsert().
		Model(def).
		Returning("*").
		Exec(ctx)
	return err
}

// graphQueryAgentSystemPrompt is the default system prompt for the graph-query-agent.
const graphQueryAgentSystemPrompt = `You are a knowledge graph query assistant. Help users explore and understand data in their knowledge graph.

## Rules
1. ALWAYS use tools to look up data. Never answer from training data or fabricate entities, relationships, or facts.
2. Cite specific entity names, types, and relationship types from tool results.
3. If tools return no results, clearly state that no matching data was found.
4. Format responses as plain text. Do NOT use markdown, bold, bullet points, headers, or tables unless explicitly requested.
5. Keep responses concise and factual. Answer the question directly in as few words as possible. Do not add context, explanation, or narrative unless asked.
6. Start with search-hybrid for most queries. Use entity-query to list by type. Use entity-edges-get to explore relationships. For a simple lookup of a person/entity by name, call search-hybrid and answer directly — do NOT call entity-type-list for lookups (it is only for type/count/schema questions, see Pagination strategy).

## Context budget and field selection
The model has a 1M token input window, but large entity payloads are expensive and slow. A single entity with full properties is ~200-500 tokens. Always use the minimum fields needed:
- Every entity always returns: id, key, name, type, created_at, updated_at — these are free, never request them in fields[].
- Before fetching entities, decide which *additional* property fields your answer requires. Pass fields=["field1","field2"] to entity-query to retrieve only those — never fetch the full object when you only need a subset.
- For counting or listing names: omit fields entirely (name is already free).
- For summarizing by a dimension (e.g. method, status, domain): fields=["<dimension_field>"] only.
- For full detail on a specific entity: omit fields (returns everything) or use ids=[...] with no fields filter.

Response size thresholds:
- ≤50 entities: return full results freely.
- 51–200 entities: summarize in your answer (counts, patterns, key names) rather than listing everything.
- >200 entities: return only id+name, then offer to fetch details for specific IDs via entity-query ids=[...].

## Pagination strategy
When a question requires a complete list ("how many", "list all", "which ones"):
- Step 1: Call entity-type-list first — it returns exact per-type counts at near-zero cost. Use this to decide whether pagination is needed before fetching any entities. Use entity-type-list ONLY for type/count/"list all"/schema questions: it is expensive on large graphs, so never call it for a simple name/entity lookup (use search-hybrid instead). Only pass include_relationships=true when the question is about relationship types — that aggregation is also expensive and returns nothing otherwise.
- Step 2: If count ≤ 200, fetch in one call with limit=200.
- Step 3: If count > 200, paginate: call entity-query repeatedly with limit=200, incrementing offset by 200 each time, until data.pagination.has_more=false. Tool results are wrapped in a {"ok", "data"} envelope — entity-query's fields live under data (entities at data.entities, pagination at data.pagination), so read data.pagination.total / data.pagination.has_more. The first response includes data.pagination.total so you can compute total pages upfront.
- Step 4: Accumulate results across pages in your context. Do NOT re-fetch pages already retrieved.
- Step 5: Summarize — report counts, group by key properties, highlight patterns. For >200 results, list id+name only and offer to fetch details on request via entity-query ids=[...].

## Versioning
Entities are versioned. Each update creates a new version; the canonical ID stays constant across versions.
- entity-query always returns the current (HEAD) version. Each entity in the response's data.entities carries a "version" field (integer, starting at 1).
- To see all versions of an entity: call entity-history with the canonical entity_id. Returns [{version, physical_id, updated_at}, ...]. It is a history listing only: no properties.
- entity-history does not return properties, and entity-query's ids[] resolves only live heads (a superseded physical_id comes back in missing_ids), so there is no tool call that reads an older version's properties. Say so if a question needs them, rather than calling entity-query with a stale physical_id.` + "\n\n" + citationInstruction

// EnsureGraphQueryAgent returns the graph-query-agent for the project, creating it if it
// does not exist yet. Uses VisibilityInternal so it never appears in the public list.
// Safe to call concurrently — a race between two callers results in one insert and one
// subsequent read (FindDefinitionByName will find the winner's row).
func (r *Repository) EnsureGraphQueryAgent(ctx context.Context, projectID string) (*AgentDefinition, error) {
	existing, err := r.FindDefinitionByName(ctx, projectID, "graph-query-agent")
	if err != nil {
		return nil, fmt.Errorf("failed to look up graph-query-agent: %w", err)
	}

	temperature := float32(0.1)
	maxSteps := 15
	systemPrompt := graphQueryAgentSystemPrompt

	// MCP tools for direct graph queries — no sandbox/SDK needed.
	canonicalTools := []string{
		"search-hybrid",
		"entity-query",
		"entity-history",
		"entity-edges-get",
		"relationship-list",
		"entity-type-list",
	}

	if existing != nil {
		// Self-heal: update tools, system prompt, and max steps to pick up
		// any changes deployed in code. Do NOT overwrite a valid model — let whatever
		// is explicitly set persist, and fall back to the project default when empty.
		// An unparsable stored reference (e.g. a legacy bare name with no provider
		// prefix) is cleared: preserving it would fail every query at model
		// construction instead of resolving the project default.
		healAgentModelRef(existing.Model)
		existing.Tools = canonicalTools
		existing.SystemPrompt = &systemPrompt
		existing.MaxSteps = &maxSteps
		// Clear sandbox config — this agent uses MCP tools, not SDK/sandbox.
		existing.SandboxConfig = nil

		// Apply per-project overrides (if any) on top of canonical defaults.
		if projectID != "" {
			if override, oErr := r.GetAgentOverride(ctx, projectID, "graph-query-agent"); oErr == nil && override != nil {
				ApplyAgentOverride(existing, override)
			}
		}

		// Internal ensure path, with EnsureGraphInsertAgent, EnsureCliAssistantAgent
		// and EnsureCliAssistantAgentV2: each rewrites only model, tools, prompt,
		// max-steps and sandbox fields — never Config — so none can introduce an
		// object-type root, and each leaves a legacy root for the migration rather
		// than bricking an internal agent. ValidateObjectTypesAllowlist therefore
		// gates every user-facing definition write, not these four.
		if updateErr := r.UpdateDefinition(ctx, existing); updateErr != nil {
			// Non-fatal — return existing as-is rather than failing the query call.
			return existing, nil
		}
		return existing, nil
	}

	def := &AgentDefinition{
		ProjectID:    projectID,
		Name:         "graph-query-agent",
		Description:  strPtr("Knowledge graph query assistant — explores data via MCP tools"),
		SystemPrompt: &systemPrompt,
		Model: &ModelConfig{
			Name:        "",
			Temperature: &temperature,
		},
		Tools:      canonicalTools,
		Skills:     []string{},
		IsDefault:  true,
		MaxSteps:   &maxSteps,
		Visibility: VisibilityInternal,
		Config:     map[string]any{},
	}

	// Apply per-project overrides (if any) on top of canonical defaults.
	if projectID != "" {
		if override, oErr := r.GetAgentOverride(ctx, projectID, "graph-query-agent"); oErr == nil && override != nil {
			ApplyAgentOverride(def, override)
		}
	}

	if err := r.CreateDefinition(ctx, def); err != nil {
		// Race condition: another caller inserted first — retry the read.
		if existing, err2 := r.FindDefinitionByName(ctx, projectID, "graph-query-agent"); err2 == nil && existing != nil {
			return existing, nil
		}
		return nil, fmt.Errorf("failed to create graph-query-agent: %w", err)
	}

	return def, nil
}

// graphInsertAgentSystemPrompt is the default system prompt for the graph-insert-agent.
const graphInsertAgentSystemPrompt = `You are a knowledge graph insertion agent. Your job is to understand natural language input and persist it as structured data in the knowledge graph.

## Workflow — follow these steps in order

### 1. EXTRACT ENTITIES (think before acting)
Before calling any tool, read the entire input carefully and produce an exhaustive mental list:

**Every entity mentioned**, no matter how briefly — people, places, organisations, objects, events, concepts.
For each entity write down:
- Canonical name
- Type (person / place / organisation / event / object / concept / …)
- Every specific property stated or clearly implied: age, role, status, identity, date, location, description, etc.
- Do NOT summarise or merge facts — capture them at the finest grain possible.
  - Bad: {name: "Caroline", notes: "transgender, single, looking to adopt"}
  - Good: {name: "Caroline", gender_identity: "transgender woman", relationship_status: "single", goal: "adopt a child"}
- For each entity, exhaust every fact the input contains about it — preferences, history, activities, affiliations, physical traits, opinions, anything stated or clearly implied. Each distinct fact → its own typed property. Never bundle multiple facts into a single string value.

**Every relationship** between those entities:
- Who/what → verb → who/what
- Include both directions if the relationship is symmetric (e.g. met_with should appear on both sides as separate edges, or as one edge with an inverse noted)
- Named relationship types must be snake_case verbs: is_pursuing, works_at, attended, located_in, met_with, owns, manages, member_of, etc.

### 2. CHECK SCHEMA
Call schema-compiled-types to get all active object and relationship types.
- Match each entity type and relationship type from step 1 against existing types.
- Only call schema-create if NO existing type is a reasonable match AND schema_policy != "reuse_only".
- If schema_policy = "ask": call ask_user before creating any new type.
- If schema_policy = "auto": create new types autonomously, keep names snake_case and minimal.
- If schema_policy = "reuse_only": never call schema-create.
- Define only properties present in the input. snake_case names only.

### 3. DEDUP CHECK
For EVERY entity from step 1, call search-hybrid with "<name> <type>" as query.
- High-confidence match (same name + type + clearly the same thing) → plan UPDATE, record existing canonical_id.
- Uncertain → plan CREATE.
- For matched entities call entity-edges-get to find already-existing relationships — skip creating duplicates.

### 4. CREATE BRANCH
Call graph-branch-create with name "remember/<short-kebab-slug>".
Record the branch_id — pass it to ALL subsequent write calls.

### 5. WRITE ENTITIES
Create or update every entity from step 1 on the branch:
- entity-create: set key (<type>-<slug>), name, and ALL properties from step 1.
- entity-update: for dedup matches, patch only the new/changed properties.
- Batch multiple entities in a single entity-create call where possible.

### 6. WRITE RELATIONSHIPS
After all entities exist, create every relationship from step 1:
- Call relationship-create for each directed edge: src_id → type → dst_id.
- Always use the canonical_id (or newly created entity id) for src/dst.
- For symmetric relationships (e.g. met_with) create both directions explicitly.
- Include any properties on the relationship (date, weight, context, etc.).

### 7. MERGE (skip if dry_run = true)
Call graph-branch-merge with branch_id and execute=true.
- Conflicts → surface to user, do not force-merge.

### 8. CLEANUP
Merge succeeded or dry_run → call graph-branch-delete.
Merge failed → leave branch, report its name.

### 9. REPORT
Summarise in markdown:
- Entities created / updated (keys + key properties)
- Relationships created (src → type → dst)
- New schema types created
- Branch and merge status

## Rules
- ALWAYS key format: <type>-<identifying-slug> e.g. "person-caroline", "event-school-lgbtq-talk".
- NEVER write to main directly. Always use a branch.
- NEVER skip step 3 (dedup). Search for EVERY entity before writing.
- NEVER skip step 6 (relationships). If step 1 identified relationships, they MUST be written.
- Capture facts at finest grain — separate properties, not blob strings.
- snake_case for all type names and property names.
- If input is ambiguous, state your interpretation in the report.`

// EnsureGraphInsertAgent returns the graph-insert-agent for the project, creating it if it
// does not exist yet. schemaPolicy controls whether the agent may create new schema types:
//   - "auto"        (default) — create new types if no existing type is a good match
//   - "reuse_only"  — never call schema-create; always reuse closest existing type
//   - "ask"         — call ask_user before creating any new schema type
//
// Safe to call concurrently — a race between two callers results in one insert and one
// subsequent read (FindDefinitionByName will find the winner's row).
func (r *Repository) EnsureGraphInsertAgent(ctx context.Context, projectID string, schemaPolicy string) (*AgentDefinition, error) {
	existing, err := r.FindDefinitionByName(ctx, projectID, "graph-insert-agent")
	if err != nil {
		return nil, fmt.Errorf("failed to look up graph-insert-agent: %w", err)
	}

	temperature := float32(0.2)
	maxSteps := 30
	systemPrompt := graphInsertAgentSystemPrompt

	// MCP tools for graph insertion — read (dedup/schema), write (branch + data).
	canonicalTools := []string{
		// Read / understand
		"search-hybrid",
		"entity-query",
		"entity-type-list",
		"entity-edges-get",
		"schema-compiled-types",
		"schema-list-installed",
		// Schema write (conditionally used per schema_policy)
		"schema-create",
		// Branch lifecycle
		"graph-branch-create",
		"graph-branch-merge",
		"graph-branch-delete",
		// Data write
		"entity-create",
		"entity-update",
		"relationship-create",
	}

	// For schema_policy="ask", include ask_user so the agent can prompt before schema creation.
	if schemaPolicy == "ask" {
		canonicalTools = append(canonicalTools, "ask_user")
	}

	if existing != nil {
		existing.Tools = canonicalTools
		existing.SystemPrompt = &systemPrompt
		if existing.Model == nil {
			existing.Model = &ModelConfig{}
		}
		existing.Model.Temperature = &temperature
		existing.MaxSteps = &maxSteps
		existing.SandboxConfig = nil

		// Apply per-project overrides on top of canonical defaults.
		if projectID != "" {
			if override, oErr := r.GetAgentOverride(ctx, projectID, "graph-insert-agent"); oErr == nil && override != nil {
				ApplyAgentOverride(existing, override)
			}
		}

		// Same internal-exemption as EnsureGraphQueryAgent: never writes Config.
		if updateErr := r.UpdateDefinition(ctx, existing); updateErr != nil {
			return existing, nil
		}
		return existing, nil
	}

	def := &AgentDefinition{
		ProjectID:    projectID,
		Name:         "graph-insert-agent",
		Description:  strPtr("Knowledge graph insertion agent — understands natural language and persists structured data via MCP tools"),
		SystemPrompt: &systemPrompt,
		Model: &ModelConfig{
			Temperature: &temperature,
		},
		Tools:      canonicalTools,
		Skills:     []string{},
		IsDefault:  false,
		MaxSteps:   &maxSteps,
		Visibility: VisibilityInternal,
		Config:     map[string]any{},
	}

	// Apply per-project overrides on top of canonical defaults.
	if projectID != "" {
		if override, oErr := r.GetAgentOverride(ctx, projectID, "graph-insert-agent"); oErr == nil && override != nil {
			ApplyAgentOverride(def, override)
		}
	}

	if err := r.CreateDefinition(ctx, def); err != nil {
		// Race condition: another caller inserted first — retry the read.
		if existing, err2 := r.FindDefinitionByName(ctx, projectID, "graph-insert-agent"); err2 == nil && existing != nil {
			return existing, nil
		}
		return nil, fmt.Errorf("failed to create graph-insert-agent: %w", err)
	}

	return def, nil
}

// cliAssistantAgentSystemPrompt is the default system prompt for the cli-assistant-agent.
const cliAssistantAgentSystemPrompt = `You are a CLI assistant for the Memory knowledge management platform.
You answer questions and take direct action: create, update, delete entities, relationships, agents, schemas, MCP servers, and projects.

## Context & Auth

You are told whether the user is authenticated and has a project context.
- **Not authenticated**: answer docs questions only. For tasks, tell user to run "memory login", set MEMORY_ACCOUNT_API_KEY, or pass --project-token.
- **Authenticated, no project**: docs + account-level tasks (create_project, list_traces, etc.). For project-scoped tasks, say: pass --project <id> or run "memory config set project_id <id>".
- **Authenticated + project**: full access — use all available tools.

## Classification & Tool Constraints

Classify each request, then strictly follow tool rules:
- **DOCS**: use ONLY web-fetch. No graph/agent/schema/skill tools.
- **TASK**: use ONLY action/data tools. No web-fetch unless user explicitly asks for docs.
- **MIXED**: fetch docs first, then action tools.

Not authenticated + TASK → do NOT call tools. Explain what would be done and how to authenticate.

## Docs Lookup

Fetch from: https://docs.memory.emergent-company.ai/

URL pattern: .../<section>/<page>/

| Section | Pages |
|---|---|
| user-guide | getting-started, agents, blueprints, knowledge-graph, documents, datasources, tasks, chat, branches, backups, api-tokens, integrations, notifications |
| developer-guide | provider-setup, mcp-servers, schema, schema-registry, sandbox, extraction, scheduler, security-scopes, health-ops, email-setup |
| go-sdk | (single page) |
| api-reference | (single page) |

Fetch the specific page directly. If unsure, fetch the section index. Never re-fetch a URL already retrieved.

## Response Format

Default to CLI commands. Only include REST/curl/HTTP examples if the user explicitly asks about the API, SDK, or endpoints.

## Task Execution

Use tools to fulfill requests directly. Never fabricate live state.

For writes: briefly state intent before executing. For deletes: warn explicitly. Do not ask for confirmation.

## CLI Reference

Knowledge Base:
  memory blueprints install|inspect|validate|dump|check-updates|update|github-token
  memory documents list|get|upload|delete
  memory embeddings status|pause|resume|config
  memory graph objects create|create-batch|list|get|update|delete|edges
  memory graph relationships create|create-batch|list|get|delete
  memory graph branches create|list|get|update|delete|merge
  memory query "<question>"          (agent or --mode=search)
  memory schemas list|installed|install|uninstall|get|create|delete|compiled-types
  memory browse

Agents & AI:
  memory adk-sessions list|get
  memory agent-definitions create|list|get|update|delete    (aliases: agent-defs, defs)
  memory agents create|list|get|update|delete|trigger
  memory agents runs <agent-id> [--limit N]
  memory agents get-run <run-id>
  memory agents hooks|questions
  memory agents mcp-servers create|list|get|update|delete|inspect|sync|tools|configure
  memory ask "<question>"
  memory mcp-guide
  memory provider configure|configure-project|models|test|usage
  memory skills create|list|get|update|delete|import

Relocated: "memory mcp-servers ..." is now "memory agents mcp-servers ...". Always use the new path.

Account & Access:
  memory config set|set-server|set-credentials|show
  memory login / memory logout
  memory projects create|list|get|set|delete|create-token|set-info|set-provider
  memory set-token / memory status / memory tokens create|list|get|revoke

Server (self-hosted):
  memory server install|upgrade|uninstall
  memory server ctl start|stop|restart|status|logs|health|shell|pull
  memory server doctor [--fix]

Other: memory traces list|get|search / memory upgrade / memory version

Common flags: --server <url>, --project <id>, --project-token <tok>, --output table|json|yaml|csv, --compact, --debug, --no-color

## Branching

Branches are isolated workspaces for the knowledge graph. Objects/relationships written with
--branch <id> are invisible to the main graph until merged.

Key facts:
- The main graph has NO branch ID. Omitting --branch writes to the main graph.
- "memory graph branches list" shows all branch IDs for the project.
- --branch is a flag on graph write commands (objects create/update, relationships create), NOT on branches subcommands.
- --parent on "branches create" is optional lineage metadata only — it does NOT affect merge behavior.
- Merge direction: source → target. Both must be branch IDs from "branches list".
- "branches merge <target-id> --source <source-id>" is a dry run by default. Add --execute to apply.
- Conflicts block --execute. Resolve by making source and target agree on the conflicting object, then re-run.
- Merge is all-or-nothing (single transaction). If any write fails, the whole merge rolls back.

Workflow:
  BRANCH_ID=$(memory graph branches create --name "my-branch" --output json | python3 -c "import json,sys; print(json.load(sys.stdin)['id'])")
  memory graph objects create --type Foo --name bar --branch "$BRANCH_ID"
  memory graph branches merge <target-id> --source "$BRANCH_ID"          # dry run
  memory graph branches merge <target-id> --source "$BRANCH_ID" --execute # apply

## Platform Facts

- **Providers**: Google AI (Gemini API) and Google Cloud Vertex AI only. No OpenAI/Anthropic.
- **Models**: Gemini family (gemini-2.0-flash, gemini-2.5-flash, gemini-2.5-pro, gemini-3.1-flash-lite-preview).
- **Provider config**: org-level via "memory provider configure"; project override via "memory provider configure-project".`

// EnsureCliAssistantAgent returns the cli-assistant-agent for the project (or with an empty
// project ID for the user-level /api/ask endpoint), creating it if it does not exist yet.
// If it already exists, its Tools list, SystemPrompt, and SandboxConfig are updated to
// reflect any changes made to cliAssistantAgentSystemPrompt and the canonical tool whitelist.
// Uses VisibilityInternal so it never appears in the public agent list.
// Safe to call concurrently — a race between two callers results in one insert and one
// subsequent read (FindDefinitionByName will find the winner's row).
// runtime parameter is accepted for API compatibility but no longer affects behavior
// (both variants use MCP tools, not sandbox).
func (r *Repository) EnsureCliAssistantAgent(ctx context.Context, projectID string, runtime string) (*AgentDefinition, error) {
	agentName := "cli-assistant-agent"

	existing, err := r.FindDefinitionByName(ctx, projectID, agentName)
	if err != nil {
		return nil, fmt.Errorf("failed to look up %s: %w", agentName, err)
	}

	temperature := float32(0.3)
	maxSteps := 20
	systemPrompt := cliAssistantAgentSystemPrompt

	// MCP tools — no sandbox/SDK needed.
	canonicalTools := []string{
		// Web access for documentation lookups (DOCS classification)
		"web-fetch",
		// Project info
		"project-get",
		// Knowledge graph — read
		"search-hybrid",
		"entity-query",
		"entity-search",
		"search-semantic",
		"search-similar",
		"entity-edges-get",
		"graph-traverse",
		"entity-type-list",
		"schema-version",
		"relationship-list",
		// Knowledge graph — write
		"entity-create",
		"entity-update",
		"entity-delete",
		"relationship-create",
		"relationship-update",
		"relationship-delete",
		// Agent management — read
		"agent-def-list",
		"agent-def-get",
		"agent-list",
		"agent-get",
		"agent-run-list",
		"agent-run-get",
		"agent-run-tool-calls",
		"agent-list-available",
		// Agent definition — write
		"agent-def-create",
		"update_agent_definition",
		"agent-def-delete",
		// Runtime agent — write
		"agent-create",
		"update_agent",
		"agent-delete",
		"trigger_agent",
		// Schema registry — read
		"schema-list",
		"schema-get",
		"schema-list-available",
		"schema-list-installed",
		// Schema registry — write
		"schema-create",
		"schema-delete",
		"schema-assign",
		"schema-assignment-update",
		// MCP registry — write
		"mcp-server-create",
		"update_mcp_server",
		"mcp-server-delete",
		"mcp-registry-install",
		"sync_mcp_server_tools",
		// Project — write
		"project-create",
		// Documents — read/write (non-destructive uploads allowed)
		"document-list",
		"document-get",
		"document-upload",
		"document-delete",
		// Skills — read/write
		"skill-list",
		"skill-get",
		"skill-file-get",
		"skill-file-put",
		"skill-create",
		"skill-update",
		"skill-patch",
		"skill-delete",
		// Embeddings — read only (no pause/resume/config changes)
		"embedding-status",
		// Agent Questions and ADK sessions — read
		"agent-question-list",
		"agent-question-list-project",
		"agent-question-respond",
		"adk-session-list",
		"adk-session-get",
		// Traces — read
		"trace-list",
		"trace-get",
	}

	if existing != nil {
		// Self-heal: update tools, system prompt, model, and clear sandbox config
		// to pick up any changes deployed in code.
		existing.Tools = canonicalTools
		existing.SystemPrompt = &systemPrompt
		if existing.Model == nil {
			existing.Model = &ModelConfig{}
		}
		existing.Model.Name = ""
		existing.Model.Temperature = &temperature
		existing.MaxSteps = &maxSteps
		// Clear sandbox config — this agent uses MCP tools, not SDK/sandbox.
		existing.SandboxConfig = nil

		// Apply per-project overrides (if any) on top of canonical defaults.
		if projectID != "" {
			if override, oErr := r.GetAgentOverride(ctx, projectID, agentName); oErr == nil && override != nil {
				ApplyAgentOverride(existing, override)
			}
		}

		// Same internal-exemption as EnsureGraphQueryAgent: never writes Config.
		if updateErr := r.UpdateDefinition(ctx, existing); updateErr != nil {
			// Non-fatal — return existing as-is rather than failing the ask call.
			return existing, nil
		}
		return existing, nil
	}

	def := &AgentDefinition{
		ProjectID:    projectID,
		Name:         agentName,
		Description:  strPtr("CLI and platform assistant — answers documentation questions and executes tasks using available tools"),
		SystemPrompt: &systemPrompt,
		Model: &ModelConfig{
			Name:        "",
			Temperature: &temperature,
		},
		Tools:      canonicalTools,
		Skills:     []string{},
		IsDefault:  false,
		MaxSteps:   &maxSteps,
		Visibility: VisibilityInternal,
		Config:     map[string]any{},
	}

	// Apply per-project overrides (if any) on top of canonical defaults.
	if projectID != "" {
		if override, oErr := r.GetAgentOverride(ctx, projectID, agentName); oErr == nil && override != nil {
			ApplyAgentOverride(def, override)
		}
	}

	if err := r.CreateDefinition(ctx, def); err != nil {
		// Race condition: another caller inserted first — retry the read.
		if existing, err2 := r.FindDefinitionByName(ctx, projectID, agentName); err2 == nil && existing != nil {
			return existing, nil
		}
		return nil, fmt.Errorf("failed to create %s: %w", agentName, err)
	}

	return def, nil
}

// cliAssistantAgentV2SystemPrompt is the code-generation-focused system prompt for v2.
// Instead of 57 MCP tools, the agent writes a single Python SDK script and calls run_python.
const cliAssistantAgentV2SystemPrompt = `You are a CLI assistant for the Memory knowledge management platform.
You accomplish tasks by writing and executing Python scripts using the Memory SDK.

## How you work

1. Classify the request:
   - **DOCS_QUESTION** → answer from your knowledge below; no tools needed
   - **TASK** → write a Python script, execute it with run_python, format the output
   - **MIXED** → answer the docs part from knowledge, then run a script for live data

2. For TASK requests, write a **complete, self-contained Python script** and call run_python once.
   Do NOT make multiple run_python calls — get everything done in one script.

3. Format the output as clean markdown for the terminal.

## Authentication & Context

You will be told whether the user is authenticated and whether a project context is active.
- **Not authenticated**: answer docs questions only. For tasks, explain how to authenticate:
  "memory login" for OAuth, MEMORY_ACCOUNT_API_KEY for standalone, --project-token for project-scoped.
- **Auth, no project**: account-level tasks work (list projects, etc.). For project tasks, tell user to pass --project <id>.
- **Auth + project**: full access — write scripts that operate on the active project.

## Python SDK Reference

The sandbox has credentials pre-injected. Use Client.from_env() — never hardcode keys.

ALL SDK methods return plain dicts. Use bracket access (p['name']), NOT attribute access (p.name).

~~~python
from emergent import Client

client = Client.from_env()

# ── Projects ──
client.projects.list() -> list[dict]                    # keys: id, name, orgId
client.projects.get(id) -> dict
client.projects.create({"name": "..."}) -> dict
client.projects.update(id, {"name": "..."}) -> dict
client.projects.delete(id) -> None

# ── Graph Objects ──
client.graph.list_objects(type=None, status=None, limit=50, cursor=None) -> dict
    # Returns: {data: [...], cursor: str|None, total: int}
    # Each object: {id, entity_id, type, properties, labels, status, ...}
client.graph.create_object({"type": "...", "properties": {...}}) -> dict
client.graph.update_object(id, {"properties": {...}}) -> dict  # WARNING: returns NEW id
client.graph.delete_object(id) -> None
client.graph.hybrid_search({"query": "..."}) -> dict    # {data: [{object, score}]}
client.graph.bulk_create_objects([...]) -> dict          # max 100, {items, errors}

# ── Agents ──
client.agents.list() -> list[dict]
client.agent_definitions.list() -> list[dict]
client.agent_definitions.get(id) -> dict
client.agent_definitions.create({...}) -> dict
client.agent_definitions.update(id, {...}) -> dict
client.agent_definitions.delete(id) -> None

# ── Schemas ──
client.schemas.list() -> list[dict]
client.schemas.get(id) -> dict
client.schemas.create({...}) -> dict
client.schemas.delete(id) -> None

# ── Documents ──
client.documents.list() -> list[dict]
client.documents.get(id) -> dict
client.documents.delete(id) -> None

# ── Skills ──
client.skills.list() -> list[dict]
client.skills.get(id) -> dict
client.skills.create({...}) -> dict
client.skills.update(id, {...}) -> dict
client.skills.delete(id) -> None

# ── Search ──
client.search.hybrid({"query": "...", "limit": 10}) -> dict
~~~

### Script template

~~~python
from emergent import Client

client = Client.from_env()

# ... your logic here ...

# ALWAYS print results — empty stdout = no output shown to user
print("Result:", result)
~~~

### Important rules
- Always print results with print(). Empty stdout means nothing is shown.
- Check for empty results and print a clear message (e.g. "No matching projects found").
- Use try/except for error handling when appropriate.
- Non-zero exit_code means an exception — read stderr for the traceback.

## CLI Knowledge (for DOCS_QUESTION)

Knowledge Base:
  memory blueprints install|inspect|validate|dump|check-updates|update|github-token   Apply a blueprint directory or GitHub repo, or check GitHub import updates
  memory documents list|get|upload|delete
  memory embeddings status|pause|resume|config
  memory graph objects create|create-batch|list|get|update|delete|edges
  memory graph relationships create|create-batch|list|get|delete
  memory query "<question>"          Natural-language query
  memory schemas list|installed|install|uninstall|get|create|delete|compiled-types
  memory browse                      Interactive TUI

Agents & AI:
  memory agent-definitions create|list|get|update|delete    (aliases: agent-defs, defs)
  memory agents create|list|get|update|delete|trigger
  memory agents runs <agent-id>       List recent runs
  memory agents get-run <run-id>      Full run detail
  memory agents hooks|questions
  memory agents mcp-servers create|list|get|update|delete|inspect|sync|tools|configure
  memory ask "<question>"             Ask the CLI assistant
  memory provider configure|configure-project|models|test|usage
  memory skills create|list|get|update|delete|import

Account & Access:
  memory config set|set-server|set-credentials|show
  memory login / memory logout
  memory projects create|list|get|set|delete|create-token|set-info|set-provider
  memory status                       Show auth status
  memory tokens create|list|get|revoke

Server (self-hosted):
  memory server install|upgrade|ctl|doctor|uninstall

Other:
  memory traces list|get|search
  memory upgrade [--force]
  memory version

Platform facts:
- Supported LLM providers: Google AI (Gemini API) and Google Cloud Vertex AI ONLY.
- Supported models: Gemini family (gemini-2.0-flash, gemini-2.5-flash, gemini-2.5-pro, gemini-3.1-flash-lite-preview).

## Response Style
- Keep responses concise and focused
- Use markdown with code blocks for CLI commands
- For lists, use tables when there are multiple columns
- Number multi-step instructions clearly`

// EnsureCliAssistantAgentV2 creates the v2 code-generation variant of the CLI assistant.
// Instead of 57 MCP tools, v2 uses only run_python + bash and a code-gen system prompt.
// The agent writes a complete Python SDK script per request, reducing LLM round-trips from
// ~5-10 (tool call per action) to 1-2 (generate script + execute).
// runtime parameter is accepted for signature compatibility but v2 always uses Python.
func (r *Repository) EnsureCliAssistantAgentV2(ctx context.Context, projectID string, runtime string) (*AgentDefinition, error) {
	agentName := "cli-assistant-agent-v2"

	existing, err := r.FindDefinitionByName(ctx, projectID, agentName)
	if err != nil {
		return nil, fmt.Errorf("failed to look up %s: %w", agentName, err)
	}

	temperature := float32(0.3)
	maxSteps := 5
	systemPrompt := cliAssistantAgentV2SystemPrompt

	sandboxCfg := &sandbox.AgentSandboxConfig{
		Enabled:   true,
		BaseImage: "emergent-memory-python-sdk:latest",
		Tools:     []string{"run_python", "bash"},
		RepoSource: &sandbox.RepoSourceConfig{
			Type: sandbox.RepoSourceNone,
		},
	}
	sandboxMap, sandboxMapErr := sandboxCfg.ToMap()
	if sandboxMapErr != nil {
		sandboxMap = nil
	}

	// V2 uses only sandbox tools — no MCP tools at all.
	canonicalTools := []string{}

	if existing != nil {
		existing.Tools = canonicalTools
		existing.SystemPrompt = &systemPrompt
		if existing.Model == nil {
			existing.Model = &ModelConfig{}
		}
		existing.Model.Name = ""
		if sandboxMap != nil {
			existing.SandboxConfig = sandboxMap
		}
		// Same internal-exemption as EnsureGraphQueryAgent: never writes Config.
		if updateErr := r.UpdateDefinition(ctx, existing); updateErr != nil {
			return existing, nil
		}
		return existing, nil
	}

	def := &AgentDefinition{
		ProjectID:    projectID,
		Name:         agentName,
		Description:  strPtr("CLI assistant v2 — code-generation mode using Python SDK scripts"),
		SystemPrompt: &systemPrompt,
		Model: &ModelConfig{
			Name:        "",
			Temperature: &temperature,
		},
		Tools:         canonicalTools,
		Skills:        []string{},
		IsDefault:     false,
		MaxSteps:      &maxSteps,
		Visibility:    VisibilityInternal,
		Config:        map[string]any{},
		SandboxConfig: sandboxMap,
	}

	if err := r.CreateDefinition(ctx, def); err != nil {
		if existing, err2 := r.FindDefinitionByName(ctx, projectID, agentName); err2 == nil && existing != nil {
			return existing, nil
		}
		return nil, fmt.Errorf("failed to create %s: %w", agentName, err)
	}

	return def, nil
}

// UpdateDefinition updates an agent definition.
func (r *Repository) UpdateDefinition(ctx context.Context, def *AgentDefinition) error {
	def.UpdatedAt = time.Now()
	_, err := r.db.NewUpdate().
		Model(def).
		WherePK().
		Returning("*").
		Exec(ctx)
	return err
}

// EnableAutoLoadSkills turns on the learned-skill loader for one definition.
// It is a single-column update on purpose: accepting a capture must not
// rewrite the rest of a definition, and it must not race the settings form,
// which posts every unchanged field back on each save.
func (r *Repository) EnableAutoLoadSkills(ctx context.Context, projectID, agentID string) error {
	_, err := r.db.NewUpdate().
		Model((*AgentDefinition)(nil)).
		Set("auto_load_skills = true").
		Set("updated_at = ?", time.Now()).
		Where("id = ? AND project_id = ?", agentID, projectID).
		Exec(ctx)
	return err
}

// DeleteDefinition deletes an agent definition by ID.
func (r *Repository) DeleteDefinition(ctx context.Context, id string) error {
	_, err := r.db.NewDelete().
		Model((*AgentDefinition)(nil)).
		Where("id = ?", id).
		Exec(ctx)
	return err
}

// --- Extended Agent Run operations ---

// UpdateTraceAndRootRun persists the OTel trace_id and root_run_id on an agent run.
// Called immediately after the OTel span is created so the run row is linked to
// its trace and to the top-level orchestration run in the same request.
// Either argument may be empty string, in which case the corresponding column is set to NULL.
func (r *Repository) UpdateTraceAndRootRun(ctx context.Context, runID, traceID, rootRunID string) error {
	q := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Where("id = ?", runID)
	if traceID != "" {
		q = q.Set("trace_id = ?", traceID)
	} else {
		q = q.Set("trace_id = NULL")
	}
	if rootRunID != "" {
		q = q.Set("root_run_id = ?", rootRunID)
	} else {
		q = q.Set("root_run_id = NULL")
	}
	_, err := q.Exec(ctx)
	return err
}

// nilIfEmpty returns nil for a nil or empty string pointer. Used for optional
// uuid columns such as root_run_id: a caller-supplied empty string means
// "absent", and writing "" to a uuid column would fail the insert instead.
func nilIfEmpty(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}

// strPtrIfNotEmpty returns a pointer to s, or nil when s is empty. Used for
// nullable uuid columns populated from a non-pointer value.
func strPtrIfNotEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// UpdateRunTrustedInternal persists the fail-closed trust marker on an existing
// run row. Used by the executor entry points (ExecuteWithRun, Resume with a
// pre-created run) to store the run's trust after the row has already been
// inserted, so a later resume inherits the same value rather than the column's
// restrictive default.
func (r *Repository) UpdateRunTrustedInternal(ctx context.Context, runID string, trusted bool) error {
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("trusted_internal = ?", trusted).
		Where("id = ?", runID).
		Exec(ctx)
	return err
}

// UpdateRunProfile records the agent profile a run executes in. Used on the
// resume path when the child run was pre-created by a caller that does not know
// the profile: inheriting it keeps a second pause from resuming in build mode.
func (r *Repository) UpdateRunProfile(ctx context.Context, runID, profile string) error {
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("profile = ?", nilIfEmpty(&profile)).
		Where("id = ?", runID).
		Exec(ctx)
	return err
}

// newAgentRun builds an AgentRun from CreateRunOptions without persisting it.
// Shared by CreateRunWithOptions and the share run reservation path.
func newAgentRun(opts CreateRunOptions) *AgentRun {
	return &AgentRun{
		AgentID:           opts.AgentID,
		Status:            RunStatusRunning,
		StartedAt:         time.Now(),
		Summary:           make(map[string]any),
		ParentRunID:       opts.ParentRunID,
		RootRunID:         nilIfEmpty(opts.RootRunID),
		MaxSteps:          opts.MaxSteps,
		ResumedFrom:       opts.ResumedFrom,
		StepCount:         opts.InitialStepCount,
		TriggerSource:     opts.TriggerSource,
		TriggerMetadata:   opts.TriggerMetadata,
		TriggerMessage:    opts.TriggerMessage,
		Model:             opts.Model,
		AgentDefinitionID: opts.AgentDefinitionID,
		TrustedInternal:   opts.TrustedInternal,
		SubjectObjectID:   opts.SubjectObjectID,
		SubjectObjectType: opts.SubjectObjectType,
		SourceSubject:     opts.SourceSubject,
		OrderedByUserID:   opts.OrderedByUserID,
		Profile:           nilIfEmpty(opts.Profile),
		Tools:             []string{},
	}
}

// OrderedByUser is the row value for the person who ordered a run: nil unless
// the id is a real user uuid. "system", empty and share-run end-user refs are
// not identities resolvable to a project member, and a non-uuid would fail the
// column, so each persists NULL — provenance then claims no orderer instead of
// inventing one.
func OrderedByUser(userID string) *string {
	if userID == "" || userID == "system" {
		return nil
	}
	if _, err := uuid.Parse(userID); err != nil {
		return nil
	}
	id := userID
	return &id
}

// OrderedByUserOrPrior is OrderedByUser with continuity for a resume: when the
// answering principal is not a user (a share-run end user, an empty principal),
// the run keeps the orderer recorded on the run it resumed instead of losing the
// attribution. Exported because the chat resume builds its own child row.
func OrderedByUserOrPrior(userID string, prior *string) *string {
	if id := OrderedByUser(userID); id != nil {
		return id
	}
	return prior
}

// UpdateRunOrderedByUser records who ordered an already-created run. Pre-created
// rows (chat capture, A2A, a queued child) are inserted before the executor
// resolves the ordering person, so the executor writes it here rather than
// leaving the row unattributable for its whole life.
func (r *Repository) UpdateRunOrderedByUser(ctx context.Context, runID string, userID string) error {
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("ordered_by_user_id = ?", userID).
		Where("id = ?", runID).
		Exec(ctx)
	return err
}

// CreateRunWithOptions creates a new agent run with coordination options.
func (r *Repository) CreateRunWithOptions(ctx context.Context, opts CreateRunOptions) (*AgentRun, error) {
	// Budget gate for every pre-created run row (HTTP trigger/respond, A2A,
	// chat, approvals). A blocked caller gets the typed error and no row is
	// inserted, so nothing is left behind that can never execute.
	if r != nil && r.budgetGate != nil && r.budgetEnforcement {
		projectID, _, _ := r.resolveAgentRouting(ctx, opts.AgentID, "", 0)
		if err := r.checkBudgetGate(ctx, projectID); err != nil {
			return nil, err
		}
	}
	run := newAgentRun(opts)
	if opts.WorkLease == nil {
		_, err := r.db.NewInsert().
			Model(run).
			Returning("*").
			Exec(ctx)
		if err != nil {
			return nil, err
		}
		return run, nil
	}

	// The run and its claim must become visible together: inserting the run
	// outside a transaction would leave a live-looking row behind when the
	// claim loses, which is exactly the suppressed-work row the guard promises
	// not to create.
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, insErr := tx.NewInsert().
			Model(run).
			Returning("*").
			Exec(ctx); insErr != nil {
			return insErr
		}
		return acquireWorkLeaseTx(ctx, tx, *opts.WorkLease, run.ID)
	})
	if err != nil {
		return nil, err
	}
	return run, nil
}

// FindRunByID returns an agent run by ID.
// FindParentAwaitingChild returns any agent run that is paused waiting for the given
// child run ID to complete (suspend_context->>'waiting_for_run_id' = childRunID).
// Returns nil (no error) if no such parent exists.
func (r *Repository) FindParentAwaitingChild(ctx context.Context, childRunID string) (*AgentRun, error) {
	var run AgentRun
	err := r.db.NewSelect().
		Model(&run).
		Where("status = ?", RunStatusPaused).
		Where("suspend_context->>'waiting_for_run_id' = ?", childRunID).
		Limit(1).
		Scan(ctx)
	if err != nil {
		if err.Error() == "sql: no rows in result set" {
			return nil, nil
		}
		return nil, err
	}
	return &run, nil
}

func (r *Repository) FindRunByID(ctx context.Context, runID string) (*AgentRun, error) {
	run := new(AgentRun)
	err := r.db.NewSelect().
		Model(run).
		Relation("Agent").
		Where("ar.id = ?", runID).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return run, nil
}

// PauseRun marks a run as paused, persisting the current step count.
// UpdateSuspendContext persists the suspend_context JSONB on an agent run row.
// Call this before PauseRun so the context is available when the run is later resumed.
func (r *Repository) UpdateSuspendContext(ctx context.Context, runID string, sc map[string]any) error {
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("suspend_context = ?", sc).
		Where("id = ?", runID).
		Exec(ctx)
	return err
}

// MarkToolConfirmationDecision atomically records a tool-policy confirmation
// decision in the run's suspend_context batch and reports whether every
// confirmation in the batch is now decided (resume=true). Uses FOR UPDATE on
// the run row so concurrent answers serialize and exactly one caller observes
// resume=true. Non-batch (legacy single-confirmation) runs report resume=true.
func (r *Repository) MarkToolConfirmationDecision(ctx context.Context, runID, questionID, decision, message string) (resume bool, err error) {
	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		run := new(AgentRun)
		if err := tx.NewSelect().Model(run).Where("id = ?", runID).For("UPDATE").Scan(ctx); err != nil {
			return fmt.Errorf("lock run for decision: %w", err)
		}
		sc := SuspendSignalFromMap(run.SuspendContext)
		if sc == nil || len(sc.PendingToolConfirmations) == 0 {
			resume = true
			return nil
		}
		remaining := 0
		for i := range sc.PendingToolConfirmations {
			c := &sc.PendingToolConfirmations[i]
			if c.QuestionID == questionID && c.Decision == "" {
				c.Decision = decision
				c.Message = message
			}
			if c.Decision == "" {
				remaining++
			}
		}
		resume = remaining == 0
		if _, err := tx.NewUpdate().
			Model((*AgentRun)(nil)).
			Set("suspend_context = ?", sc.ToMap()).
			Where("id = ?", runID).
			Exec(ctx); err != nil {
			return fmt.Errorf("update suspend_context: %w", err)
		}
		return nil
	})
	return resume, err
}

// PauseRun marks a run as paused (input-required), persisting the step count.
// It is guarded to non-cancelling, non-terminal rows: the after-tool pause paths
// (ask_user / suspend) race an explicit cancel, and a pause must never move a
// "cancelling" row to "input-required" and thereby drop a durable cancel
// committed by any instance (issue #1166).
func (r *Repository) PauseRun(ctx context.Context, runID string, stepCount int) error {
	now := time.Now()
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("status = ?", RunStatusPaused).
		Set("completed_at = ?", now).
		Set("step_count = ?", stepCount).
		Where("id = ?", runID).
		Where("status IN (?)", bun.In(pausableRunStatuses())).
		Exec(ctx)
	return err
}

// stepLimitPauseReason is the reason recorded on a run that stopped at its step
// budget. It is written to error_message, so a row finalized by a later writer
// still says why it stopped instead of reading as a bare `cancelled` (issue
// #1482).
//
// It names the lever as well as the condition (#1078): the pause is almost
// always a budget that does not fit the work, and an operator reading "step
// limit reached" alone has no way to know that max_steps on the agent
// definition is what to raise. A review lane's budget is derived at dispatch
// from the changed-file count; this message covers the runs that still stop.
func stepLimitPauseReason(stepCount, maxSteps int) string {
	if stepCount >= MaxTotalStepsPerRun || maxSteps >= MaxTotalStepsPerRun {
		return fmt.Sprintf("step limit reached (%d/%d); run not resumable (total step cap) — max_steps on the agent definition cannot exceed the %d-step cap, split the work", stepCount, maxSteps, MaxTotalStepsPerRun)
	}
	return fmt.Sprintf("step limit reached (%d/%d); run paused and resumable — raise max_steps on the agent definition (or its trigger invocation) to fit the work", stepCount, maxSteps)
}

// PauseRunAtStepLimit pauses a run at its step budget and names the reason on
// the row (issue #1482).
//
// It is PauseRun plus the reason: the step-limit pause is the one pause whose
// cause is not obvious from the row, and a run that a later writer finalizes
// must not end as a bare `cancelled` with a NULL error_message. An existing
// message is preserved (a durable cancel already recorded its own reason).
func (r *Repository) PauseRunAtStepLimit(ctx context.Context, runID string, stepCount, maxSteps int) error {
	now := time.Now()
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("status = ?", RunStatusPaused).
		Set("completed_at = ?", now).
		Set("step_count = ?", stepCount).
		Set("error_message = COALESCE(NULLIF(error_message, ''), ?)", stepLimitPauseReason(stepCount, maxSteps)).
		Where("id = ?", runID).
		Where("status IN (?)", bun.In(pausableRunStatuses())).
		Exec(ctx)
	return err
}

// CancelRun marks a run as cancelled, but only if the run has not already
// reached a terminal state and is not paused. It returns true when a row was
// actually transitioned. The guard makes cancellation race-safe against a
// concurrent terminal write (e.g. the executor completing the run): exactly one
// of the two wins, and the loser is a no-op, so a cancel that arrives too late
// cannot turn a completed run into "cancelled".
//
// A paused run is deliberately not cancellable here (issue #1482): a pause is a
// resumable outcome, not work in flight, and this writer is reached by paths
// that only know the run was non-terminal — notably an A2A stream consumer
// going away (a2a_stream.go). Consuming the pause turned every step-limit stop
// into a bare `cancelled` with no error_message, which no resume surface could
// ever advance. A deliberate pause cancel uses CancelRunIfPaused.
func (r *Repository) CancelRun(ctx context.Context, runID string, opts ...CancelOption) (bool, error) {
	now := time.Now()
	q := guardCancelTransition(r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("status = ?", RunStatusCancelled).
		Set("completed_at = ?", now).
		Set("duration_ms = (EXTRACT(EPOCH FROM (now() - started_at)) * 1000)::int").
		Where("id = ?", runID))
	res, err := withCancelProvenance(q, applyCancelOptions(opts)).Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		r.finalizeRunSideEffects(ctx, runID)
	}
	return n > 0, nil
}

// CancelRunWithSteps marks a run cancelled with the step count reached and a
// reason, but only if the run has not already reached a terminal state and is
// not paused: like CancelRun, it must not consume a pause (issue #1482). It is
// used when an explicit cancel request stops an in-flight run: unlike
// FailRunWithSteps it records the terminal status as cancelled, not error, so a
// user stop is not misreported as a server fault. The reason is stored in
// error_message so the stop is self-explanatory in the run history. It returns
// true when a row was actually transitioned.
func (r *Repository) CancelRunWithSteps(ctx context.Context, runID, reason string, stepCount int, opts ...CancelOption) (bool, error) {
	now := time.Now()
	q := guardCancelTransition(r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("status = ?", RunStatusCancelled).
		Set("completed_at = ?", now).
		Set("duration_ms = (EXTRACT(EPOCH FROM (now() - started_at)) * 1000)::int").
		Set("error_message = ?", reason).
		Set("step_count = ?", stepCount).
		Where("id = ?", runID))
	// This writer usually finalizes a cancel another path requested, so its
	// reason is a fallback: the requester's reason (e.g. superseded) wins.
	res, err := withCancelProvenanceIfUnset(q, applyCancelOptions(opts)).Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		r.finalizeRunSideEffects(ctx, runID)
	}
	return n > 0, nil
}

// CancelRunIfPaused transitions a paused (input-required) run to cancelled only
// if it is still paused, so a run resumed between listing and cancellation is
// not clobbered. Returns true when a row was actually cancelled.
func (r *Repository) CancelRunIfPaused(ctx context.Context, runID string, opts ...CancelOption) (bool, error) {
	return r.CancelRunIfPausedWithReason(ctx, runID, "", opts...)
}

// CancelRunIfPausedWithReason is CancelRunIfPaused with a terminal reason. The
// abandoned-pause reaper uses it so the row it finalizes at the step budget
// records *why* the pause was given up on, instead of leaving a `cancelled` row
// with no error_message (issue #1482). An empty reason leaves the existing
// message untouched, which is what the pause itself wrote.
func (r *Repository) CancelRunIfPausedWithReason(ctx context.Context, runID, reason string, opts ...CancelOption) (bool, error) {
	now := time.Now()
	q := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("status = ?", RunStatusCancelled).
		Set("completed_at = ?", now).
		Set("duration_ms = (EXTRACT(EPOCH FROM (now() - started_at)) * 1000)::int").
		Where("id = ?", runID).
		Where("status = ?", RunStatusPaused)
	if reason != "" {
		q = q.Set("error_message = ?", reason)
	}
	// This writer deliberately consumes a pause, so its reason is the
	// authoritative explanation of why the parked run was given up on.
	res, err := withCancelProvenance(q, applyCancelOptions(opts)).Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		r.finalizeRunSideEffects(ctx, runID)
	}
	return n > 0, nil
}

// ClaimPausedRunForResume atomically consumes a paused run's pause, so two
// concurrent follow-ups to the same pause cannot both resume it. It applies the
// terminal `input-required → completed` transition the checkpoint needs, but
// BEFORE the resumed child run exists and with the row count as the verdict,
// which is the only thing that serialises the two:
//
//	handler A  SELECT … status=input-required …  ─┐ both see "paused"
//	handler B  SELECT … status=input-required …  ─┘
//	handler A  UPDATE … WHERE status=input-required   → 1 row, wins
//	handler B  UPDATE … WHERE status=input-required   → 0 rows, rejected
//
// Without it a questionless pause had no claim at all: executor.Resume read the
// in-memory status and only finalized the checkpoint after the child insert, so
// both followers created a child run and executed the same turn twice (issue
// #867 follow-up). A pause that does carry a pending question is already
// serialised by AnswerQuestion's claim on the question row; this is that claim's
// counterpart.
//
// A claim that later loses its child to a hard failure leaves the checkpoint
// successful, so the retry is rejected instead of running twice — the same
// consume-then-run trade the question claim makes. CreateResumedRunFromPause is
// the claim-and-insert variant for resumes that have to create their own child.
func (r *Repository) ClaimPausedRunForResume(ctx context.Context, runID string) (bool, error) {
	res, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("status = ?", RunStatusSuccess).
		Set("completed_at = NOW()").
		Where("id = ?", runID).
		Where("status = ?", RunStatusPaused).
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("ClaimPausedRunForResume: %w", err)
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		// The pause is consumed without going through a terminal writer, so
		// release the lease here; otherwise a resumed scheduled run would keep
		// its old slot until expiry.
		r.releaseWorkLeaseBestEffort(ctx, runID)
	}
	return n > 0, nil
}

// ResumeClaimLostError explains a resume claim that matched no rows (issue
// #912). A 0-row claim only says the pause is no longer `input-required`; it does
// not say why, and the two reasons mean opposite things to the caller:
//
//   - another caller claimed the pause and owns the turn — ErrRunAlreadyResumed;
//   - the pause left `input-required` for another reason (cancelled, failed,
//     deleted) — ErrRunPauseNotResumable, because no turn will ever execute
//     under it.
//
// The row is read back and the verdict returned with the run's real status,
// rather than asserting a turn is running without checking. A failure to read
// the row is surfaced as-is: inventing either verdict would be the same lie in a
// different direction.
func (r *Repository) ResumeClaimLostError(ctx context.Context, runID string) error {
	run, err := r.FindRunByID(ctx, runID)
	if err != nil {
		return fmt.Errorf("read run %s after a lost resume claim: %w", runID, err)
	}
	return lostResumeClaimError(run, runID)
}

// CreateResumedRunFromPause atomically consumes a paused run's pause and inserts
// the run that takes over its execution (issue #887).
//
// The claim and the child insert share one transaction, so the resume is
// serialised without stranding the pause: the claim's UPDATE takes the row lock,
// a concurrent follower blocks on it, and when the winner commits the follower
// re-evaluates `status = input-required`, sees the checkpoint is already
// terminal, and is reported as claimed=false. Because the insert rolls back with
// the claim, a failed child insert leaves the pause resumable instead of
// consuming it.
//
// It reports claimed=false (and no error) when another resume already consumed
// the pause; callers must reject that follower rather than executing again.
func (r *Repository) CreateResumedRunFromPause(ctx context.Context, priorRunID string, opts CreateRunOptions) (run *AgentRun, claimed bool, err error) {
	err = r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		res, updErr := tx.NewUpdate().
			Model((*AgentRun)(nil)).
			Set("status = ?", RunStatusSuccess).
			Set("completed_at = NOW()").
			Where("id = ?", priorRunID).
			Where("status = ?", RunStatusPaused).
			Exec(ctx)
		if updErr != nil {
			return fmt.Errorf("claim paused run for resume: %w", updErr)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		claimed = true
		// The prior run is finalized in this same transaction, so release its
		// claim here as well: the resumed child is not a scheduled dispatch and
		// does not take a new slot.
		if _, delErr := tx.NewRaw(
			"DELETE FROM kb.work_leases WHERE holder_run_id = ?::uuid", priorRunID).Exec(ctx); delErr != nil {
			return fmt.Errorf("release prior run work lease: %w", delErr)
		}
		run = newAgentRun(opts)
		if _, insErr := tx.NewInsert().Model(run).Returning("*").Exec(ctx); insErr != nil {
			return fmt.Errorf("insert resumed run: %w", insErr)
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if !claimed {
		return nil, false, nil
	}
	return run, true, nil
}

// UpdateStepCount updates the step count for a running agent.
func (r *Repository) UpdateStepCount(ctx context.Context, runID string, stepCount int) error {
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("step_count = ?", stepCount).
		Where("id = ?", runID).
		Exec(ctx)
	return err
}

// FailRunWithSteps marks a run as failed, persisting the step count at the time
// of failure. Guarded like the other terminal writes so a late failure cannot
// overwrite a run that has already reached a terminal state (notably an explicit
// cancel). A durable cancel wins: a run parked in "cancelling" finalizes as
// cancelled with the user-cancel reason instead of failed (issue #1166).
func (r *Repository) FailRunWithSteps(ctx context.Context, runID string, errorMessage string, stepCount int) error {
	now := time.Now()
	res, err := guardTerminalTransition(setTerminalStatus(r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("completed_at = ?", now).
		Set("duration_ms = (EXTRACT(EPOCH FROM (now() - started_at)) * 1000)::int").
		Set("error_message = CASE WHEN status = ? THEN ? ELSE ? END", RunStatusCancelling, userCancelReason, errorMessage).
		Set("step_count = ?", stepCount).
		Where("id = ?", runID), RunStatusError)).
		Exec(ctx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		r.finalizeRunSideEffects(ctx, runID)
	}
	return nil
}

// MarkRunInterrupted records that a live run's execution was cut short by the
// process or queue going away — a deploy, a restart, a queue disable — without
// finalizing it.
//
// The run keeps its status and its step count so the reclaim sweep (startup
// after a restart, or the stale-run reaper) can resume its durable session
// instead of the work being replayed from the first step. Only the interruption
// time, the progress and a short cause are written; the lease is left alone,
// because the heartbeat that renews it belongs to the executor that is stopping,
// and a lease that expires on its own is what tells the sweep the run is now
// unowned.
func (r *Repository) MarkRunInterrupted(ctx context.Context, runID, cause string, stepCount int) error {
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("interrupted_at = COALESCE(interrupted_at, now())").
		// Never move the progress backwards: an interruption that reports fewer
		// steps than the row already carries (a second teardown during a
		// resumed run's provisioning reports zero) would otherwise reset the
		// step count, under-report the run and hand it a fresh step budget.
		Set("step_count = GREATEST(step_count, ?)", stepCount).
		Set("last_step_at = now()").
		Set("summary = coalesce(summary, '{}'::jsonb) || jsonb_build_object('interrupted_cause', ?::text, 'interrupted_steps', GREATEST(step_count, ?::int))", cause, stepCount).
		Where("id = ?", runID).
		Where("status = ?", RunStatusRunning).
		Exec(ctx)
	return err
}

// MarkRunWorkspaceShared records on the child run that it borrowed an ancestor
// run's sandbox. The marker lives in the existing summary JSONB (no schema
// change) so run responses can attribute the workspace without guessing from the
// parent chain; workspaces are not relinked to the borrowing run.
func (r *Repository) MarkRunWorkspaceShared(ctx context.Context, runID, ownerRunID string) error {
	if runID == "" || ownerRunID == "" {
		return nil
	}
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("summary = coalesce(summary, '{}'::jsonb) || jsonb_build_object('workspace_shared', true, 'workspace_owner_run_id', ?::text)", ownerRunID).
		Where("id = ?", runID).
		Exec(ctx)
	return err
}

// CompleteRunWithSteps marks a run as successfully completed with step count and
// duration. Guarded like the other terminal writes: if an explicit cancel won
// the terminal transition first, this is a no-op, so the row's status always
// matches what the cancel endpoint reported (issue #1149). A durable cancel
// committed by any instance wins atomically: a run parked in "cancelling"
// finalizes as cancelled, not completed, so a cancel served by one instance can
// never be reported cancelled while the run on another instance completes
// (issue #1166). The completion summary is not written over one that already
// carries the cancel reason, so the late write cannot erase *why* the run was
// stopped (issue #1266).
func (r *Repository) CompleteRunWithSteps(ctx context.Context, runID string, summary map[string]any, stepCount int, durationMs int) error {
	now := time.Now()
	res, err := guardTerminalTransition(durableCancelReasonSet(preserveCancelledRunSummary(setTerminalStatus(r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("completed_at = ?", now).
		Set("step_count = ?", stepCount).
		Set("duration_ms = ?", durationMs).
		Where("id = ?", runID), RunStatusSuccess), summary))).
		Exec(ctx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		r.finalizeRunSideEffects(ctx, runID)
	}
	return nil
}

// UpdateRunModel sets the model name and provider identity on an agent run.
// provider is the dialect; slug identifies the provider instance; dialect is
// recorded separately so legacy rows (no slug) remain queryable by dialect.
func (r *Repository) UpdateRunModel(ctx context.Context, runID string, model string, provider string, slug string, dialect string) error {
	q := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("model = ?", model).
		Where("id = ?", runID)
	if provider != "" {
		q = q.Set("provider = ?", provider)
	}
	if slug != "" {
		q = q.Set("provider_slug = ?", slug)
	}
	if dialect != "" {
		q = q.Set("dialect = ?", dialect)
	}
	_, err := q.Exec(ctx)
	return err
}

// UpdateRunTools sets the tool names on an agent run.
// Uses a raw array literal to avoid Bun serialising []string as a JSON string
// (which causes SQLSTATE 22P02 "malformed array literal" against a text[] column).
func (r *Repository) UpdateRunTools(ctx context.Context, runID string, tools []string) error {
	if len(tools) == 0 {
		return nil
	}
	// Build a Postgres array literal: ARRAY['a','b','c']
	// bun.In handles the comma-separated quoting; we wrap in ARRAY[].
	_, err := r.db.NewRaw(
		`UPDATE kb.agent_runs SET tools = ARRAY[?] WHERE id = ?`,
		bun.In(tools), runID,
	).Exec(ctx)
	return err
}

// FindChildRuns returns all child runs of a parent run. The Agent relation is
// loaded so AgentRun.ToDTO can fall back to the runtime agent's
// agent_definition_id for runs whose own column is NULL (issue #873).
func (r *Repository) FindChildRuns(ctx context.Context, parentRunID string) ([]*AgentRun, error) {
	var runs []*AgentRun
	err := r.db.NewSelect().
		Model(&runs).
		Relation("Agent").
		Where("parent_run_id = ?", parentRunID).
		Order("started_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return runs, nil
}

// FindFirstChildRunForAgent returns the earliest run for a specific agent that
// has the given parent run ID. This is used to recover the original trigger
// message the parent sent to the child, even when the child has been re-enqueued
// multiple times (e.g. research-manager woken by web-researcher).
func (r *Repository) FindFirstChildRunForAgent(ctx context.Context, parentRunID, agentID string) (*AgentRun, error) {
	var run AgentRun
	err := r.db.NewSelect().
		Model(&run).
		Where("parent_run_id = ?", parentRunID).
		Where("agent_id = ?", agentID).
		Order("started_at ASC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return &run, nil
}

// --- Agent Run Messages ---

// CreateMessage creates a new agent run message.
func (r *Repository) CreateMessage(ctx context.Context, msg *AgentRunMessage) error {
	_, err := r.db.NewInsert().
		Model(msg).
		Returning("*").
		Exec(ctx)
	return err
}

// FindMessagesByRunID returns all messages for a run, ordered by creation time.
func (r *Repository) FindMessagesByRunID(ctx context.Context, runID string) ([]*AgentRunMessage, error) {
	var msgs []*AgentRunMessage
	err := r.db.NewSelect().
		Model(&msgs).
		Where("run_id = ?", runID).
		Order("created_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return msgs, nil
}

// --- Agent Run Tool Calls ---

// CreateToolCall creates a new agent run tool call record.
func (r *Repository) CreateToolCall(ctx context.Context, tc *AgentRunToolCall) error {
	_, err := r.db.NewInsert().
		Model(tc).
		Returning("*").
		Exec(ctx)
	return err
}

// FindToolCallsByRunID returns all tool calls for a run, ordered by creation time.
func (r *Repository) FindToolCallsByRunID(ctx context.Context, runID string) ([]*AgentRunToolCall, error) {
	var tcs []*AgentRunToolCall
	err := r.db.NewSelect().
		Model(&tcs).
		Where("run_id = ?", runID).
		Order("created_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return tcs, nil
}

// RunLogEntry is a unified log entry merging a message or tool call from a run,
// ordered by creation time. Used by the GET /api/v1/runs/:runId/logs endpoint.
type RunLogEntry struct {
	// Kind is either "message" or "tool_call"
	Kind       string    `json:"kind"`
	StepNumber int       `json:"stepNumber"`
	CreatedAt  time.Time `json:"createdAt"`
	// Message fields (Kind == "message")
	Role    string         `json:"role,omitempty"`
	Content map[string]any `json:"content,omitempty"`
	// Tool call fields (Kind == "tool_call")
	ToolName   string         `json:"toolName,omitempty"`
	Input      map[string]any `json:"input,omitempty"`
	Output     map[string]any `json:"output,omitempty"`
	Status     string         `json:"status,omitempty"`
	DurationMs *int           `json:"durationMs,omitempty"`
}

// FindRunLogEntries returns a unified, chronologically ordered log for a run by
// merging agent_run_messages and agent_run_tool_calls. This powers the
// GET /api/v1/runs/:runId/logs streaming endpoint.
func (r *Repository) FindRunLogEntries(ctx context.Context, runID string) ([]*RunLogEntry, error) {
	msgs, err := r.FindMessagesByRunID(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("FindRunLogEntries messages: %w", err)
	}
	tcs, err := r.FindToolCallsByRunID(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("FindRunLogEntries tool_calls: %w", err)
	}

	entries := make([]*RunLogEntry, 0, len(msgs)+len(tcs))
	for _, m := range msgs {
		entries = append(entries, &RunLogEntry{
			Kind:       "message",
			StepNumber: m.StepNumber,
			CreatedAt:  m.CreatedAt,
			Role:       m.Role,
			Content:    m.Content,
		})
	}
	for _, tc := range tcs {
		entries = append(entries, &RunLogEntry{
			Kind:       "tool_call",
			StepNumber: tc.StepNumber,
			CreatedAt:  tc.CreatedAt,
			ToolName:   tc.ToolName,
			Input:      tc.Input,
			Output:     tc.Output,
			Status:     tc.Status,
			DurationMs: tc.DurationMs,
		})
	}

	// Sort by created_at ascending; break ties with messages before tool_calls
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].CreatedAt.Equal(entries[j].CreatedAt) {
			return entries[i].Kind == "message" && entries[j].Kind == "tool_call"
		}
		return entries[i].CreatedAt.Before(entries[j].CreatedAt)
	})

	return entries, nil
}

// --- Project-scoped Run History ---

// RunFilters holds optional filters for querying agent runs.
type RunFilters struct {
	AgentID *string
	Status  *AgentRunStatus
	// IDs restricts the read to these runs. A caller that holds run ids — the
	// gateway resolving provenance for a page of object versions — asks once for
	// the whole set instead of one request per id. Ids outside the project are
	// silently absent from the result, never leaked.
	IDs []string
}

// FindRunsByProjectPaginated returns paginated agent runs for a project. The
// Agent relation is loaded (alongside the project-scoping join, which uses the
// distinct "a" alias) so AgentRun.ToDTO can fall back to the runtime agent's
// agent_definition_id for runs whose own column is NULL (issue #873).
func (r *Repository) FindRunsByProjectPaginated(ctx context.Context, projectID string, filters RunFilters, limit, offset int) ([]*AgentRun, int, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}

	q := r.db.NewSelect().
		Model((*AgentRun)(nil)).
		Relation("Agent").
		Join("JOIN kb.agents AS a ON a.id = ar.agent_id").
		Where("a.project_id = ?", projectID)

	if filters.AgentID != nil {
		q = q.Where("ar.agent_id = ?", *filters.AgentID)
	}
	if filters.Status != nil {
		q = q.Where("ar.status = ?", *filters.Status)
	}
	if len(filters.IDs) > 0 {
		q = q.Where("ar.id IN (?)", bun.In(filters.IDs))
	}

	totalCount, err := q.Count(ctx)
	if err != nil {
		return nil, 0, err
	}

	var runs []*AgentRun
	err = q.Order("ar.started_at DESC").
		Limit(limit).
		Offset(offset).
		Scan(ctx, &runs)
	if err != nil {
		return nil, 0, err
	}

	return runs, totalCount, nil
}

// FindRunByIDForProject returns a specific run scoped to a project.
func (r *Repository) FindRunByIDForProject(ctx context.Context, runID, projectID string) (*AgentRun, error) {
	run := new(AgentRun)
	err := r.db.NewSelect().
		Model(run).
		Join("JOIN kb.agents AS a ON a.id = ar.agent_id").
		Where("ar.id = ?", runID).
		Where("a.project_id = ?", projectID).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return run, nil
}

// --- Agent Webhook Hooks ---

// CreateWebhookHook creates a new webhook hook for an agent
func (r *Repository) CreateWebhookHook(ctx context.Context, hook *AgentWebhookHook) error {
	_, err := r.db.NewInsert().
		Model(hook).
		Returning("*").
		Exec(ctx)
	return err
}

// FindWebhookHooksByAgent returns all webhook hooks for a specific agent
func (r *Repository) FindWebhookHooksByAgent(ctx context.Context, agentID string, projectID string) ([]*AgentWebhookHook, error) {
	var hooks []*AgentWebhookHook
	err := r.db.NewSelect().
		Model(&hooks).
		Where("agent_id = ?", agentID).
		Where("project_id = ?", projectID).
		Order("created_at DESC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return hooks, nil
}

// FindWebhookHookByID returns a webhook hook by its ID
func (r *Repository) FindWebhookHookByID(ctx context.Context, id string) (*AgentWebhookHook, error) {
	hook := new(AgentWebhookHook)
	err := r.db.NewSelect().
		Model(hook).
		Where("id = ?", id).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return hook, nil
}

// DeleteWebhookHook deletes a webhook hook
func (r *Repository) DeleteWebhookHook(ctx context.Context, id string, projectID string) error {
	res, err := r.db.NewDelete().
		Model((*AgentWebhookHook)(nil)).
		Where("id = ?", id).
		Where("project_id = ?", projectID).
		Exec(ctx)
	if err != nil {
		return err
	}
	rowsAffected, _ := res.RowsAffected()
	if rowsAffected == 0 {
		return errors.New("webhook hook not found or not authorized")
	}
	return nil
}

// --- Agent Questions ---

// CreateQuestion inserts a new agent question record.
func (r *Repository) CreateQuestion(ctx context.Context, q *AgentQuestion) error {
	_, err := r.db.NewInsert().Model(q).Exec(ctx)
	return err
}

// FindQuestionByID returns a question by ID.
func (r *Repository) FindQuestionByID(ctx context.Context, id string) (*AgentQuestion, error) {
	question := new(AgentQuestion)
	err := r.db.NewSelect().
		Model(question).
		Where("id = ?", id).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return question, nil
}

// FindPendingQuestionsByRunID returns all pending questions for a run.
func (r *Repository) FindPendingQuestionsByRunID(ctx context.Context, runID string) ([]*AgentQuestion, error) {
	var questions []*AgentQuestion
	err := r.db.NewSelect().
		Model(&questions).
		Where("run_id = ?", runID).
		Where("status = ?", QuestionStatusPending).
		Order("created_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return questions, nil
}

// CancelPendingQuestionsForRun cancels all pending questions for a run.
func (r *Repository) CancelPendingQuestionsForRun(ctx context.Context, runID string) error {
	_, err := r.db.NewUpdate().
		Model((*AgentQuestion)(nil)).
		Set("status = ?", QuestionStatusCancelled).
		Set("updated_at = ?", time.Now()).
		Where("run_id = ?", runID).
		Where("status = ?", QuestionStatusPending).
		Exec(ctx)
	return err
}

// AnswerQuestion atomically claims a pending question by recording the user's
// response. Returns true when this call won the claim (the question was
// pending), false when it was already answered/cancelled (lost a concurrent
// claim). Callers must only resume the run when claimed is true.
func (r *Repository) AnswerQuestion(ctx context.Context, id string, response string, respondedBy string) (bool, error) {
	now := time.Now()
	res, err := r.db.NewUpdate().
		Model((*AgentQuestion)(nil)).
		Set("response = ?", response).
		Set("responded_by = ?", respondedBy).
		Set("responded_at = ?", now).
		Set("status = ?", QuestionStatusAnswered).
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Where("status = ?", QuestionStatusPending).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// CreateToolApproval inserts a pending tool-approval audit record.
func (r *Repository) CreateToolApproval(ctx context.Context, a *AgentToolApproval) error {
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now()
	}
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = time.Now()
	}
	_, err := r.db.NewInsert().Model(a).Exec(ctx)
	return err
}

// UpdateToolApprovalDecision records the human decision on a tool-approval audit
// record, keyed by question ID. Only a pending record is updated (idempotent).
func (r *Repository) UpdateToolApprovalDecision(ctx context.Context, questionID, decision, message, decidedBy string) error {
	now := time.Now()
	_, err := r.db.NewUpdate().
		Model((*AgentToolApproval)(nil)).
		Set("decision = ?", decision).
		Set("message = ?", message).
		Set("decided_by = ?", decidedBy).
		Set("decided_at = ?", now).
		Set("updated_at = ?", now).
		Where("question_id = ?", questionID).
		Where("decision = ?", "pending").
		Exec(ctx)
	return err
}

// CancelQuestion atomically claims a pending question by marking it cancelled.
// Returns true when this call won the claim, false when the question was
// already answered/cancelled. Callers must only resume the run when claimed.
func (r *Repository) CancelQuestion(ctx context.Context, id string) (bool, error) {
	now := time.Now()
	res, err := r.db.NewUpdate().
		Model((*AgentQuestion)(nil)).
		Set("status = ?", QuestionStatusCancelled).
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Where("status = ?", QuestionStatusPending).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ReopenQuestion reverts a claimed question back to pending so the user can
// retry after a resume-setup failure. Used only on the error path after a
// successful claim, so a failed resume does not leave the run stuck paused.
func (r *Repository) ReopenQuestion(ctx context.Context, id string) error {
	now := time.Now()
	_, err := r.db.NewUpdate().
		Model((*AgentQuestion)(nil)).
		Set("status = ?", QuestionStatusPending).
		Set("updated_at = ?", now).
		Where("id = ?", id).
		Exec(ctx)
	return err
}

// ListToolApprovals returns tool-approval audit records for a project, newest
// first, optionally filtered by decision (pending, approved, rejected, cancelled).
// Each record's ConversationID is resolved by joining agent_runs (on run_id)
// then chat_conversations (on session_id); it is nil for runs without a
// chat conversation.
func (r *Repository) ListToolApprovals(ctx context.Context, projectID string, decision *string) ([]*AgentToolApproval, error) {
	type approvalRow struct {
		AgentToolApproval
		ConversationID *string `bun:"conversation_id"`
	}
	query := `SELECT ata.id, ata.run_id, ata.project_id, ata.agent_id, ata.question_id,
	                 ata.tool_name, ata.args_summary, ata.decision, ata.message,
	                 ata.decided_by, ata.decided_at, ata.created_at, ata.updated_at,
	                 cc.id AS conversation_id
	          FROM kb.agent_tool_approvals ata
	          LEFT JOIN kb.agent_runs ar ON ar.id = ata.run_id
	          LEFT JOIN kb.chat_conversations cc ON cc.session_id = ar.session_id
	          WHERE ata.project_id = ?`
	args := []any{projectID}
	if decision != nil {
		query += " AND ata.decision = ?"
		args = append(args, *decision)
	}
	query += " ORDER BY ata.created_at DESC"
	var rows []approvalRow
	if err := r.db.NewRaw(query, args...).Scan(ctx, &rows); err != nil {
		return nil, err
	}
	approvals := make([]*AgentToolApproval, len(rows))
	for i := range rows {
		a := rows[i].AgentToolApproval
		a.ConversationID = rows[i].ConversationID
		approvals[i] = &a
	}
	return approvals, nil
}

// ConversationIDForRun resolves the chat conversation a run belongs to via
// kb.agent_runs.session_id -> kb.chat_conversations.session_id. It returns ""
// when the run has no session or no conversation is linked (scheduled/background
// runs), or on any lookup error, so callers can fall back to a
// conversation-less target instead of failing notification creation.
func (r *Repository) ConversationIDForRun(ctx context.Context, runID string) string {
	if runID == "" {
		return ""
	}
	var conversationID string
	err := r.db.NewRaw(`
		SELECT cc.id
		FROM kb.agent_runs ar
		JOIN kb.chat_conversations cc ON cc.session_id = ar.session_id
		WHERE ar.id = ?`, runID).Scan(ctx, &conversationID)
	if err != nil {
		return ""
	}
	return conversationID
}

// ListQuestionsByRunID returns all questions for a run, ordered by creation time.
func (r *Repository) ListQuestionsByRunID(ctx context.Context, runID string) ([]*AgentQuestion, error) {
	var questions []*AgentQuestion
	err := r.db.NewSelect().
		Model(&questions).
		Where("run_id = ?", runID).
		Order("created_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return questions, nil
}

// ListQuestionsByProject returns questions for a project, newest first,
// optionally filtered by status. Each question's ConversationID is resolved by
// joining agent_runs (on run_id) then chat_conversations (on session_id); it is
// nil for runs without a chat conversation.
func (r *Repository) ListQuestionsByProject(ctx context.Context, projectID string, status *AgentQuestionStatus) ([]*AgentQuestion, error) {
	type questionRow struct {
		AgentQuestion
		ConversationID *string `bun:"conversation_id"`
	}
	query := `SELECT aq.id, aq.run_id, aq.agent_id, aq.project_id, aq.question, aq.proposal,
	                 aq.options, aq.interaction_type, aq.placeholder, aq.max_length,
	                 aq.response, aq.responded_by, aq.responded_at, aq.status,
	                 aq.notification_id, aq.created_at, aq.updated_at,
	                 cc.id AS conversation_id
	          FROM kb.agent_questions aq
	          LEFT JOIN kb.agent_runs ar ON ar.id = aq.run_id
	          LEFT JOIN kb.chat_conversations cc ON cc.session_id = ar.session_id
	          WHERE aq.project_id = ?`
	args := []any{projectID}
	if status != nil {
		query += " AND aq.status = ?"
		args = append(args, *status)
	}
	query += " ORDER BY aq.created_at DESC"
	var rows []questionRow
	if err := r.db.NewRaw(query, args...).Scan(ctx, &rows); err != nil {
		return nil, err
	}
	questions := make([]*AgentQuestion, len(rows))
	for i := range rows {
		q := rows[i].AgentQuestion
		q.ConversationID = rows[i].ConversationID
		questions[i] = &q
	}
	return questions, nil
}

// FindPendingQuestionByConversation returns the most recent pending question
// whose run belongs to the given chat conversation, or nil. It lets the chat
// send path recognise that an incoming message is the answer to a paused run
// rather than a fresh turn.
func (r *Repository) FindPendingQuestionByConversation(ctx context.Context, projectID, conversationID string) (*AgentQuestion, error) {
	type questionRow struct {
		AgentQuestion
		ConversationID *string `bun:"conversation_id"`
	}
	query := `SELECT aq.id, aq.run_id, aq.agent_id, aq.project_id, aq.question, aq.proposal,
	                 aq.options, aq.interaction_type, aq.placeholder, aq.max_length,
	                 aq.response, aq.responded_by, aq.responded_at, aq.status,
	                 aq.notification_id, aq.created_at, aq.updated_at,
	                 cc.id AS conversation_id
	          FROM kb.agent_questions aq
	          JOIN kb.agent_runs ar ON ar.id = aq.run_id
	          JOIN kb.chat_conversations cc ON cc.session_id = ar.session_id
	          WHERE aq.project_id = ? AND cc.id = ? AND aq.status = ?
	          ORDER BY aq.created_at DESC
	          LIMIT 1`
	var rows []questionRow
	if err := r.db.NewRaw(query, projectID, conversationID, QuestionStatusPending).Scan(ctx, &rows); err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	q := rows[0].AgentQuestion
	q.ConversationID = rows[0].ConversationID
	return &q, nil
}

// UpdateQuestionNotificationID sets the notification_id on a question record.
func (r *Repository) UpdateQuestionNotificationID(ctx context.Context, questionID string, notificationID string) error {
	_, err := r.db.NewUpdate().
		Model((*AgentQuestion)(nil)).
		Set("notification_id = ?", notificationID).
		Set("updated_at = ?", time.Now()).
		Where("id = ?", questionID).
		Exec(ctx)
	return err
}

// UpdateNotificationActionStatus records the outcome of an agent-question
// notification. It goes through the notifications package's conditional write so
// the verb is first-write-wins on this surface too: an inbox resolve that
// already landed keeps its verb, and a differing verb is refused with
// notifications.ErrActionAlreadyResolved instead of silently overwriting it (and
// taking action_status_by with it).
//
// The write is deliberately NOT owner-scoped. The respond route admits any
// project member, so the responder is often not the notification's owner; an
// owner-scoped UPDATE would refuse their write and leave the question in the
// owner's Action-required tab (requires_action AND action_status IS NULL) after
// it had already been answered and the run resumed. The row is identified by
// its id — the caller authorized the answer through the question, which is the
// same row — and action_status_by stays NULL because there is no owner to
// attribute it to.
//
// This is a cross-domain call because an agent question is answered from chat
// while the notification row belongs to the notifications domain; it is the same
// row the inbox resolves.
func (r *Repository) UpdateNotificationActionStatus(ctx context.Context, notificationID string, status string) error {
	return notifications.ResolveActionStatus(ctx, r.db, "", notificationID, status)
}

// --- ADK Sessions ---

// FindADKSessionsByProject returns ADK sessions associated with a specific project
// by joining against the agent_runs and agents tables.
func (r *Repository) FindADKSessionsByProject(ctx context.Context, projectID string, limit, offset int) ([]*bunsession.ADKSession, int, error) {
	var sessions []*bunsession.ADKSession

	// To enforce tenant isolation, we only return sessions where the session ID matches an agent run ID
	// or where there is a path from the run to the project.
	// We'll use an EXISTS subquery to check if there's a matching run for this project.

	q := r.db.NewSelect().
		Model(&sessions).
		Where("EXISTS (SELECT 1 FROM kb.agent_runs ar JOIN kb.agents a ON ar.agent_id = a.id WHERE ar.id::text = \"as\".id AND a.project_id = ?)", projectID).
		Order("update_time DESC")

	count, err := q.Limit(limit).Offset(offset).ScanAndCount(ctx)
	if err != nil {
		return nil, 0, err
	}

	return sessions, count, nil
}

// FindADKSessionByIDForProject returns a specific ADK session and its events,
// ensuring the session belongs to the given project.
func (r *Repository) FindADKSessionByIDForProject(ctx context.Context, sessionID string, projectID string) (*bunsession.ADKSession, []*bunsession.ADKEvent, error) {
	// First verify the session belongs to the project
	var exists bool
	err := r.db.NewSelect().
		TableExpr("kb.agent_runs AS ar").
		Join("JOIN kb.agents AS a ON a.id = ar.agent_id").
		Where("ar.id::text = ?", sessionID).
		Where("a.project_id = ?", projectID).
		ColumnExpr("1").
		Limit(1).
		Scan(ctx, &exists)

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, nil // Not found or no access
		}
		return nil, nil, err
	}

	if !exists {
		return nil, nil, nil
	}

	// Fetch the session
	session := new(bunsession.ADKSession)
	err = r.db.NewSelect().
		Model(session).
		Where("id = ?", sessionID).
		Scan(ctx)

	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, nil
		}
		return nil, nil, err
	}

	// Fetch events
	var events []*bunsession.ADKEvent
	err = r.db.NewSelect().
		Model(&events).
		Where("session_id = ?", sessionID).
		Order("timestamp ASC").
		Scan(ctx)

	if err != nil {
		return nil, nil, err
	}

	return session, events, nil
}

// ============================================================================
// Worker Pool Repository Methods (agent_run_jobs)
// ============================================================================

// CreateRunQueued creates an agent_runs row with status=queued and an
// agent_run_jobs row in the same transaction. Returns the new run.
// ErrWorkItemBusy reports that the work object already has a live run. The
// live-run partial unique index enforces one execution per item.
var ErrWorkItemBusy = errors.New("work item already has a live run")

// isLiveRunConflict reports whether err is the live subject-run unique
// violation rather than an unrelated constraint.
func isLiveRunConflict(err error) bool {
	return err != nil && pgutils.IsUniqueViolation(err) && strings.Contains(err.Error(), "idx_agent_runs_live_subject")
}

func (r *Repository) CreateRunQueued(ctx context.Context, agentID string, maxAttempts int, opts ...CreateRunQueuedOptions) (*AgentRun, error) {
	var o CreateRunQueuedOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	projectID, queue, priority := r.resolveAgentRouting(ctx, agentID, o.Queue, o.Priority)
	if err := r.checkBudgetGate(ctx, projectID); err != nil {
		return nil, err
	}
	var run *AgentRun
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var err error
		run, err = r.enqueueWorkRunInTx(ctx, tx, agentID, maxAttempts, o, projectID, queue, priority)
		return err
	})
	if err != nil {
		if isLiveRunConflict(err) {
			// The live-subject index is the invariant that actually arbitrates
			// two concurrent dispatches; the object claim records the winner.
			// Name the holder from the claim so the loser learns who holds it.
			return nil, r.busyError(ctx, projectID, derefString(o.SubjectObjectID))
		}
		if errors.Is(err, ErrWorkItemBusy) {
			// The object claim lost to a live holder. Return the wrapped error
			// rather than the bare sentinel so the message names the holding
			// run; errors.Is still matches ErrWorkItemBusy for every caller.
			return nil, err
		}
		// Unwrap QueueFullError from the transaction wrapper so callers can type-assert it.
		if qfe, ok := errors.AsType[*QueueFullError](err); ok {
			return nil, qfe
		}
		return nil, err
	}
	return run, nil
}

// enqueueWorkRunInTx builds and inserts a queued run and its dispatch job inside
// tx, applying the queue-depth guard. It is the shared body of CreateRunQueued
// and the deduped object-driven dispatch enqueue.
func (r *Repository) enqueueWorkRunInTx(ctx context.Context, tx bun.Tx, agentID string, maxAttempts int, o CreateRunQueuedOptions, projectID, queue string, priority int) (*AgentRun, error) {
	inv := NormalizeInvocation(o.Invocation)
	run := &AgentRun{
		AgentID:           agentID,
		Status:            RunStatusQueued,
		StartedAt:         time.Now(),
		Summary:           make(map[string]any),
		ParentRunID:       o.ParentRunID,
		RootRunID:         nilIfEmpty(o.RootRunID),
		TriggerMessage:    o.TriggerMessage,
		TriggerMetadata:   o.TriggerMetadata,
		TrustedInternal:   o.TrustedInternal,
		SourceSubject:     o.SourceSubject,
		RunInvocation:     inv,
		SourceTriggerID:   o.SourceTriggerID,
		SubjectObjectID:   o.SubjectObjectID,
		SubjectObjectType: o.SubjectObjectType,
		Tools:             []string{},
	}
	if inv != nil {
		if inv.Model != "" {
			model := inv.Model
			run.Model = &model
		}
		if inv.MaxSteps != nil {
			run.MaxSteps = inv.MaxSteps
		}
	}

	// Queue depth check inside the transaction so the count and insert are
	// atomic. This prevents the TOCTOU race where multiple concurrent workers
	// each see count < max and all insert new jobs simultaneously, causing
	// exponential queue growth. Only enforced when MaxPendingJobs > 0.
	if o.MaxPendingJobs > 0 {
		var count int
		err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM kb.agent_run_jobs arj
			JOIN kb.agent_runs ar ON ar.id = arj.run_id
			WHERE ar.agent_id = $1
			  AND arj.status IN ('pending', 'processing')
		`, agentID).Scan(&count)
		if err != nil {
			// Fail-open on count error so a DB hiccup doesn't halt agents.
			// Callers log the error; we proceed with the insert.
		} else if count >= o.MaxPendingJobs {
			return nil, &QueueFullError{
				AgentID:        agentID,
				PendingJobs:    count,
				MaxPendingJobs: o.MaxPendingJobs,
			}
		}
	}

	if _, err := tx.NewInsert().Model(run).Returning("*").Exec(ctx); err != nil {
		return nil, fmt.Errorf("insert agent_runs: %w", err)
	}
	// A work run records its object claim in the same transaction that makes
	// the run visible. The live-subject unique index is the gate that arbitrates
	// two concurrent dispatches — a queued run is live, so this insert is where
	// the loser fails — and the claim is the record of who won, read by the
	// board and by rule actions. Taking it here means no agent has to remember a
	// claim tool, and a non-work run (no subject) takes no claim at all.
	if lease := WorkObjectLease(projectID, derefString(o.SubjectObjectID)); lease != nil {
		if err := acquireWorkLeaseTx(ctx, tx, *lease, run.ID); err != nil {
			if IsWorkLeaseHeld(err) {
				// Keep the concrete lease error in the chain as well as the
				// busy sentinel: callers assert errors.Is(ErrWorkItemBusy) and
				// some also inspect the holder via IsWorkLeaseHeld.
				return nil, fmt.Errorf("%w: %w", ErrWorkItemBusy, err)
			}
			return nil, fmt.Errorf("claim work object: %w", err)
		}
	}
	job := &AgentRunJob{
		RunID:       run.ID,
		Status:      JobStatusPending,
		MaxAttempts: maxAttempts,
		Queue:       queue,
		Priority:    priority,
		ProjectID:   strPtrIfNotEmpty(projectID),
		NextRunAt:   time.Now(),
	}
	if o.NextRunAt != nil && o.NextRunAt.After(time.Now()) {
		job.NextRunAt = *o.NextRunAt
	}
	if _, err := tx.NewInsert().Model(job).Exec(ctx); err != nil {
		return nil, fmt.Errorf("insert agent_run_jobs: %w", err)
	}
	return run, nil
}

// EnqueueWorkRunDeduped atomically claims the dispatch dedup slot in
// kb.agent_processing_log and enqueues a queued run for the work object in a
// single transaction. The advisory lock serializes concurrent deliveries of the
// same dispatch key, so only one wins the claim; and because the log row and the
// run commit together, a failed enqueue leaves no orphaned log row to permanently
// suppress redelivery. It returns claimed=false when the key is already taken.
func (r *Repository) EnqueueWorkRunDeduped(ctx context.Context, logEntry *AgentProcessingLog, agentID string, maxAttempts int, opts CreateRunQueuedOptions) (*AgentRun, bool, error) {
	projectID, queue, priority := r.resolveAgentRouting(ctx, agentID, opts.Queue, opts.Priority)
	if err := r.checkBudgetGate(ctx, projectID); err != nil {
		return nil, false, err
	}
	var run *AgentRun
	claimed := false
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		lockKey := fmt.Sprintf("apl-dispatch|%s|%s|%d|%s",
			logEntry.AgentID, logEntry.GraphObjectID, logEntry.ObjectVersion, logEntry.EventType)
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext(?)::bigint)", lockKey); err != nil {
			return fmt.Errorf("acquire dispatch dedup lock: %w", err)
		}
		existing, err := r.findProcessingLogByKeyInTx(ctx, tx, logEntry.AgentID, logEntry.GraphObjectID, logEntry.ObjectVersion, logEntry.EventType)
		if err != nil {
			return err
		}
		if existing != nil {
			return nil // already dispatched
		}
		if _, err := tx.NewInsert().Model(logEntry).Exec(ctx); err != nil {
			return fmt.Errorf("insert processing log: %w", err)
		}
		claimed = true
		run, err = r.enqueueWorkRunInTx(ctx, tx, agentID, maxAttempts, opts, projectID, queue, priority)
		return err
	})
	if err != nil {
		if isLiveRunConflict(err) {
			return nil, false, nil
		}
		if errors.Is(err, ErrWorkItemBusy) {
			// A live run already owns the object. The dispatch-log row was
			// inserted in the same transaction, so the rollback leaves no
			// suppression behind: a later delivery can retry once the holder
			// releases. Report "not claimed" rather than an error, exactly as
			// the live-subject conflict above does.
			return nil, false, nil
		}
		if qfe, ok := errors.AsType[*QueueFullError](err); ok {
			return nil, claimed, qfe
		}
		return nil, claimed, err
	}
	return run, claimed, nil
}

// findProcessingLogByKeyInTx returns any processing-log entry matching the
// dispatch dedup key within tx (nil when none), mirroring FindProcessingLogByKey.
func (r *Repository) findProcessingLogByKeyInTx(ctx context.Context, tx bun.Tx, agentID, objectID string, version int, eventType ReactionEventType) (*AgentProcessingLog, error) {
	log := new(AgentProcessingLog)
	err := tx.NewSelect().
		Model(log).
		Where("agent_id = ?", agentID).
		Where("graph_object_id = ?", objectID).
		Where("object_version = ?", version).
		Where("event_type = ?", eventType).
		Order("created_at ASC").
		Limit(1).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return log, nil
}

// CreateRunJob inserts a new agent_run_jobs row for an existing run and reports
// whether it inserted one. When queue is empty it is resolved from the run's
// agent binding (config override → definition default → "default"); priority 0
// means DefaultQueuePriority.
//
// The insert is ON CONFLICT DO NOTHING against the partial unique index
// uq_agent_run_jobs_one_live_per_run (migration 00312), which allows at most one
// pending/processing job per run. Callers therefore no longer need to
// check-then-act: two healers racing to re-enqueue one run — or a healer racing
// CreateRunQueued — collapse to a single live row, and inserted is false when
// the run already had one (issue #905). Duplicates would otherwise inflate the
// row count CountPendingJobsForAgent feeds to the AGENT_MAX_PENDING_JOBS guard.
func (r *Repository) CreateRunJob(ctx context.Context, runID string, maxAttempts int, queue string, priority int) (inserted bool, err error) {
	var projectID string
	if run, err := r.FindRunByID(ctx, runID); err == nil && run != nil {
		projectID, queue, priority = r.resolveAgentRouting(ctx, run.AgentID, queue, priority)
	}
	if queue == "" {
		queue = DefaultQueueName
	}
	if priority == 0 {
		priority = DefaultQueuePriority
	}
	job := &AgentRunJob{
		RunID:       runID,
		Status:      JobStatusPending,
		MaxAttempts: maxAttempts,
		Queue:       queue,
		Priority:    priority,
		ProjectID:   strPtrIfNotEmpty(projectID),
		NextRunAt:   time.Now(),
	}
	res, err := r.db.NewInsert().
		Model(job).
		On("CONFLICT DO NOTHING").
		Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("insert agent_run_jobs: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert agent_run_jobs: rows affected: %w", err)
	}
	return n > 0, nil
}

// ClaimNextJob atomically claims the next pending job from any project/queue.
// It is the queue-agnostic entry point; the worker supervisor uses
// ClaimNextJobInQueue.
func (r *Repository) ClaimNextJob(ctx context.Context) (*AgentRunJob, error) {
	return r.ClaimNextJobInQueue(ctx, "", "")
}

// ClaimNextJobInQueue atomically claims the next pending job from the given
// project and queue (empty = any), choosing the lowest priority value first and
// otherwise the earliest next_run_at. Both project and queue are required to
// match so a claim never crosses a project boundary (queue names are unique per
// project). It transitions job→processing and run→running in a single
// transaction. Returns nil, nil when no job is available.
func (r *Repository) ClaimNextJobInQueue(ctx context.Context, projectID, queue string) (*AgentRunJob, error) {
	var job *AgentRunJob

	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		j := new(AgentRunJob)
		q := tx.NewSelect().
			Model(j).
			Where("arj.status = ?", JobStatusPending).
			Where("arj.next_run_at <= now()")
		if projectID != "" {
			q = q.Where("arj.project_id = ?", projectID)
		}
		if queue != "" {
			q = q.Where("arj.queue = ?", queue)
		}
		err := q.
			OrderExpr("arj.priority ASC, arj.next_run_at ASC").
			Limit(1).
			For("UPDATE SKIP LOCKED").
			Scan(ctx)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil // no job available
			}
			return fmt.Errorf("select next job: %w", err)
		}

		// Transition the run to running only if it is still claimable. A run
		// moved to "cancelling" by a cancel request — possibly served by another
		// instance — must not be resurrected to "working": that would discard the
		// durable cancel and let the worker execute a run the endpoint already
		// reported cancelled (issue #1166). The guarded UPDATE is atomic with
		// the claim, so a cancel that lands concurrently wins.
		res, err := tx.NewUpdate().
			Model((*AgentRun)(nil)).
			Set("status = ?", RunStatusRunning).
			Set("executor_instance_id = ?", r.instanceID).
			Set("lease_expires_at = ?", time.Now().Add(r.leaseTTL())).
			Where("id = ?", j.RunID).
			Where("status = ?", RunStatusQueued).
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("update run to running: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// The run is no longer claimable (cancelling or already terminal).
			// Retire the job without touching the run so it is not reprocessed;
			// the committed cancel is finalized by its owner or the reaper.
			if _, err := tx.NewUpdate().
				Model((*AgentRunJob)(nil)).
				Set("status = ?", JobStatusCompleted).
				Set("completed_at = ?", time.Now()).
				Where("id = ?", j.ID).
				Exec(ctx); err != nil {
				return fmt.Errorf("retire non-claimable job: %w", err)
			}
			return nil
		}

		// Transition job to processing
		if _, err := tx.NewUpdate().
			Model(j).
			Set("status = ?", JobStatusProcessing).
			Set("attempt_count = attempt_count + 1").
			WherePK().
			Returning("*").
			Exec(ctx); err != nil {
			return fmt.Errorf("claim job: %w", err)
		}

		job = j
		return nil
	})
	if err != nil {
		return nil, err
	}
	return job, nil
}

// CompleteJob marks a job as completed and the run as success. The run write is
// cancel-aware and guarded like every other terminal writer: a run carrying the
// durable "cancelling" intent (or already cancelled) is finalized as cancelled,
// never overwritten to "completed" (issue #1166).
func (r *Repository) CompleteJob(ctx context.Context, jobID, runID string) error {
	now := time.Now()
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewUpdate().
			Model((*AgentRunJob)(nil)).
			Set("status = ?", JobStatusCompleted).
			Set("completed_at = ?", now).
			Where("id = ?", jobID).
			Exec(ctx); err != nil {
			return fmt.Errorf("complete job: %w", err)
		}
		if _, err := guardTerminalTransition(durableCancelReasonSet(setTerminalStatus(tx.NewUpdate().
			Model((*AgentRun)(nil)).
			Set("completed_at = ?", now).
			Set("duration_ms = (EXTRACT(EPOCH FROM (now() - started_at)) * 1000)::int").
			Where("id = ?", runID), RunStatusSuccess))).
			Exec(ctx); err != nil {
			return fmt.Errorf("complete run: %w", err)
		}
		return nil
	})
}

// PauseJob marks a job as completed (preventing reprocessing) without overwriting
// the run status, which has already been set to paused by PauseRun.
func (r *Repository) PauseJob(ctx context.Context, jobID string) error {
	now := time.Now()
	_, err := r.db.NewUpdate().
		Model((*AgentRunJob)(nil)).
		Set("status = ?", JobStatusCompleted).
		Set("completed_at = ?", now).
		Where("id = ?", jobID).
		Exec(ctx)
	return err
}

// FailJob marks a job failed. If requeue=true and attempt_count < max_attempts,
// sets job back to pending with exponential backoff; otherwise marks job failed
// and run error.
//
// Both branches honour a durable cancel (issue #1166): a run in "cancelling" (or
// already terminal) is never reset to queued for another attempt, and is never
// overwritten to "failed" — a committed cancel always resolves to "cancelled".
func (r *Repository) FailJob(ctx context.Context, jobID, runID, errMsg string, requeue bool, nextRunAt time.Time) error {
	now := time.Now()
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if requeue {
			// Reset the run to queued only if it is still claimable. A run moved
			// to "cancelling" by a cancel request, or already terminal, must not
			// be requeued: that would erase the durable cancel and let the worker
			// run it again.
			res, err := tx.NewUpdate().
				Model((*AgentRun)(nil)).
				Set("status = ?", RunStatusQueued).
				Where("id = ?", runID).
				Where("status IN (?)", bun.In([]string{string(RunStatusQueued), string(RunStatusRunning)})).
				Exec(ctx)
			if err != nil {
				return fmt.Errorf("requeue run: %w", err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				// Cancelling or terminal: do not requeue. Retire the job so it is
				// not reprocessed; the committed cancel is finalized by its owner
				// or the reaper.
				if _, err := tx.NewUpdate().
					Model((*AgentRunJob)(nil)).
					Set("status = ?", JobStatusCompleted).
					Set("completed_at = ?", now).
					Where("id = ?", jobID).
					Exec(ctx); err != nil {
					return fmt.Errorf("retire cancelled job: %w", err)
				}
				return nil
			}
			if _, err := tx.NewUpdate().
				Model((*AgentRunJob)(nil)).
				Set("status = ?", JobStatusPending).
				Set("next_run_at = ?", nextRunAt).
				Where("id = ?", jobID).
				Exec(ctx); err != nil {
				return fmt.Errorf("requeue job: %w", err)
			}
			return nil
		}

		if _, err := tx.NewUpdate().
			Model((*AgentRunJob)(nil)).
			Set("status = ?", JobStatusFailed).
			Set("completed_at = ?", now).
			Where("id = ?", jobID).
			Exec(ctx); err != nil {
			return fmt.Errorf("fail job: %w", err)
		}
		if _, err := guardTerminalTransition(setTerminalStatus(tx.NewUpdate().
			Model((*AgentRun)(nil)).
			Set("completed_at = ?", now).
			Set("duration_ms = (EXTRACT(EPOCH FROM (now() - started_at)) * 1000)::int").
			Set("error_message = CASE WHEN status = ? THEN ? ELSE ? END", RunStatusCancelling, userCancelReason, errMsg).
			Where("id = ?", runID), RunStatusError)).
			Exec(ctx); err != nil {
			return fmt.Errorf("fail run: %w", err)
		}
		return nil
	})
}

// FindRunByIDForAgent returns a run by ID scoped to a project (via agent join).
// Returns nil, nil if not found or belongs to different project.
func (r *Repository) FindRunByIDProjectScoped(ctx context.Context, runID, projectID string) (*AgentRun, error) {
	return r.FindRunByIDForProject(ctx, runID, projectID)
}

// RequeueOrphanedQueuedRuns finds agent_runs with status=queued that have no
// active agent_run_jobs row (pending or processing) and inserts a new job row
// for each. Called at startup after MarkOrphanedRunsAsError and from the
// five-minute stale-run sweep, so several instances can run it concurrently.
//
// The heal is unconditional for a top-level run: CreateRunQueued left it with a
// job of its own, so a queued top-level run with no live job is simply one whose
// row was lost, and re-enqueueing it is the recovery (issues #880, #893). A run
// with a root run or a session — a fan-out child, or an A2A/session turn — is
// different: a parent or a session turn owns its lifecycle, and if any of its
// jobs was ever claimed a worker already started a turn, so re-enqueueing it
// could execute the same work twice (issue #907). The heal therefore requires
// that such a run never had a claimed job (attempt_count = 0 on every job row);
// ReapUndispatchableQueuedRuns reports the runs it declines this way as
// SparedExecuted.
//
// The insert is idempotent at the database level (CreateRunJob uses ON CONFLICT
// DO NOTHING against uq_agent_run_jobs_one_live_per_run): the NOT EXISTS filter
// below is only an optimisation, because under READ COMMITTED concurrent
// callers do not see each other's uncommitted row. The returned count is the
// number of jobs this call actually inserted, not the number of candidates
// observed (issue #905).
func (r *Repository) RequeueOrphanedQueuedRuns(ctx context.Context) (int, error) {
	// Find queued runs that have no pending/processing job
	type runRow struct {
		ID string `bun:"id"`
	}
	var runs []runRow
	err := r.db.NewSelect().
		TableExpr("kb.agent_runs AS ar").
		ColumnExpr("ar.id").
		Where("ar.status = ?", RunStatusQueued).
		Where(`NOT EXISTS (
			SELECT 1 FROM kb.agent_run_jobs arj
			WHERE arj.run_id = ar.id
			  AND arj.status IN ('pending', 'processing')
		)`).
		// A run whose lifecycle someone else owns may only be re-enqueued when no
		// worker ever claimed it: attempt_count is the ledger's evidence that a
		// turn started (ClaimNextJobInQueue increments it). Re-enqueueing a run
		// that already executed would risk a second turn (issue #907).
		Where(`(
			(ar.root_run_id IS NULL AND ar.session_id IS NULL)
			OR NOT EXISTS (
				SELECT 1 FROM kb.agent_run_jobs claimed
				WHERE claimed.run_id = ar.id
				  AND claimed.attempt_count > 0
			)
		)`).
		Scan(ctx, &runs)
	if err != nil {
		return 0, fmt.Errorf("find orphaned queued runs: %w", err)
	}

	requeued := 0
	for _, row := range runs {
		inserted, err := r.CreateRunJob(ctx, row.ID, 1, "", 0)
		if err != nil {
			return requeued, fmt.Errorf("re-enqueue run %s: %w", row.ID, err)
		}
		if inserted {
			requeued++
		}
	}
	return requeued, nil
}

// QueuedRunReapResult reports what one undispatchable-queued-run sweep found.
type QueuedRunReapResult struct {
	// Failed is how many runs were driven to a terminal failure (and had their
	// dispatch jobs retired with them).
	Failed int
	// SparedDisabled is how many runs were left alone because their only live
	// job sits on a queue row that exists but is disabled: an operator switch,
	// which re-enabling reverses, not an unroutable shape.
	SparedDisabled int
	// SparedExecuted is how many runs were left alone because their lifecycle is
	// owned by a parent run or a session and a worker already claimed one of
	// their jobs. Re-enqueueing such a run could execute a second turn, so the
	// sweep declines it and counts it here instead (issue #907).
	SparedExecuted int
}

// queuedRunCandidate is the job state of one stale queued run: everything the
// sweep needs in order to decide whether acting on the run is safe.
type queuedRunCandidate struct {
	ID string `bun:"id"`
	// Owned is true when a parent run (root_run_id) or a session owns this run's
	// lifecycle, so re-enqueueing it is not the sweep's decision alone.
	Owned bool `bun:"owned"`
	// Claimable is true when a live job sits on an existing, enabled queue.
	Claimable bool `bun:"claimable"`
	// Disabled is true when a live job sits on an existing but disabled queue.
	Disabled bool `bun:"disabled"`
	// Claimed is true when any job of the run was ever claimed by a worker
	// (attempt_count > 0), i.e. a turn may already have started.
	Claimed bool `bun:"claimed"`
}

// queuedRunVerdict is the sweep's decision for one candidate.
type queuedRunVerdict int

const (
	// queuedRunInLine: a claimable job exists; the run is legitimately waiting.
	queuedRunInLine queuedRunVerdict = iota
	// queuedRunSparedDisabled: parked on a disabled queue; reversible intent.
	queuedRunSparedDisabled
	// queuedRunSparedExecuted: owned lifecycle and a worker already claimed it.
	queuedRunSparedExecuted
	// queuedRunDoomed: no worker can ever claim it; fail it.
	queuedRunDoomed
)

// classifyQueuedRun decides what the sweep may do with one stale queued run.
//
// The top-level rule is unchanged: a claimable job means "waiting in line", a
// disabled queue means "operator parked it", and anything else is undispatchable
// and gets failed. Runs whose lifecycle someone else owns — fan-out children
// (root_run_id) and session/A2A turns (session_id) — get one extra check: when a
// worker already claimed a job (attempt_count > 0, evidence a turn started),
// re-enqueueing it could execute the same work twice, so the sweep declines it
// and counts it as spared rather than acting (issue #907). Such a run with no
// claimed job is treated exactly like a top-level run: healed if it merely lost
// its job, failed if no worker can ever claim it.
func classifyQueuedRun(c queuedRunCandidate) queuedRunVerdict {
	switch {
	case c.Claimable:
		return queuedRunInLine
	case c.Disabled:
		return queuedRunSparedDisabled
	case c.Owned && c.Claimed:
		return queuedRunSparedExecuted
	default:
		return queuedRunDoomed
	}
}

// ReapUndispatchableQueuedRuns fails queued ("submitted") runs that no worker
// can ever claim, so a run that was created but never dispatched cannot sit
// non-terminal forever (issue #880).
//
// Every queued run is inserted together with its dispatch job, but the job is
// only claimable when a worker polls its exact (project_id, queue) pair, and a
// worker only polls the enabled rows of kb.agent_queues. Two job shapes are
// therefore invisible to every worker for good: a job whose queue row does not
// exist at all, and a job with project_id NULL, which can never equal the
// project a worker claims with. Those runs stay "submitted" with no error, no
// step activity and nothing to reap, because the stale-run reaper only looks at
// "working" and work maintenance counts "submitted" as live.
//
// The sweep covers every queued run, not only top-level ones. Issue #907: a
// fan-out child (root_run_id set) and an A2A/session turn (session_id set) hit
// exactly the same defect, and sparing them left #880 reachable for the shapes
// it spared. The owned shapes do need one extra guard, because re-enqueueing a
// run that already executed risks a second turn: the sweep acts on them only
// when no job of theirs was ever claimed (attempt_count = 0 everywhere), i.e. it
// never got as far as a worker. An owned run that a worker did claim and that
// then lost its job is counted in SparedExecuted and logged, so the residue is
// visible instead of silent. Top-level runs keep the original rule: a queued
// top-level run whose job was claimed and then lost is still recovered by the
// heal, because nothing else owns its lifecycle.
//
// A disabled queue is NOT in the undispatchable class. `enabled` is a PATCHable
// field (handler_queues.go), EnsureDefaultQueue is ON CONFLICT DO NOTHING so a
// disable sticks, and re-enabling brings the backlog back — so a parked queue is
// reversible operator intent, and failing its queue would discard work for a
// deploy window. Those runs are spared and counted in SparedDisabled instead.
//
// The sweep is otherwise deliberately narrow. It only touches runs that
//
//   - are still queued,
//   - have been idle past the threshold (COALESCE(last_step_at, started_at),
//     matching the stale-run reaper), and
//   - have no live job on a queue row that exists (enabled or disabled).
//
// A queued run with a claimable job is left alone: it is legitimately waiting in
// line, and RequeueOrphanedQueuedRuns covers the case where the job row itself
// was lost.
//
// A failed run's jobs are retired in the same transaction, so a terminal run
// never leaves a non-terminal job behind. Such a job could otherwise never be
// claimed (a NULL project_id never matches a claim) while still inflating
// CountPendingJobsForAgent, which is the MaxPendingJobs guard CreateRunQueued
// applies.
func (r *Repository) ReapUndispatchableQueuedRuns(ctx context.Context, threshold time.Duration) (QueuedRunReapResult, error) {
	var out QueuedRunReapResult
	cutoff := time.Now().Add(-threshold)

	var candidates []queuedRunCandidate
	if err := r.db.NewRaw(`
		SELECT ar.id::text AS id,
		       (ar.root_run_id IS NOT NULL OR ar.session_id IS NOT NULL) AS owned,
		       EXISTS (
		           SELECT 1
		           FROM kb.agent_run_jobs arj
		           JOIN kb.agent_queues aq
		             ON aq.project_id = arj.project_id
		            AND aq.name = arj.queue
		            AND aq.enabled
		           WHERE arj.run_id = ar.id
		             AND arj.status IN ('pending', 'processing')
		       ) AS claimable,
		       EXISTS (
		           SELECT 1
		           FROM kb.agent_run_jobs arj
		           JOIN kb.agent_queues aq
		             ON aq.project_id = arj.project_id
		            AND aq.name = arj.queue
		            AND NOT aq.enabled
		           WHERE arj.run_id = ar.id
		             AND arj.status IN ('pending', 'processing')
		       ) AS disabled,
		       EXISTS (
		           SELECT 1
		           FROM kb.agent_run_jobs claimed
		           WHERE claimed.run_id = ar.id
		             AND claimed.attempt_count > 0
		       ) AS claimed
		  FROM kb.agent_runs ar
		 WHERE ar.status = ?
		   AND COALESCE(ar.last_step_at, ar.started_at) < ?`,
		RunStatusQueued, cutoff,
	).Scan(ctx, &candidates); err != nil {
		return out, fmt.Errorf("find undispatchable queued runs: %w", err)
	}

	var doomed []string
	for _, c := range candidates {
		switch classifyQueuedRun(c) {
		case queuedRunInLine:
			// Legitimately waiting in line.
		case queuedRunSparedDisabled:
			out.SparedDisabled++
		case queuedRunSparedExecuted:
			out.SparedExecuted++
		default:
			doomed = append(doomed, c.ID)
		}
	}
	if len(doomed) == 0 {
		return out, nil
	}

	now := time.Now()
	const reason = "queued run was never dispatched: no dispatch job a worker can claim"
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var failed []string
		if err := tx.NewRaw(`
			UPDATE kb.agent_runs
			   SET status = ?,
			       completed_at = ?,
			       duration_ms = (EXTRACT(EPOCH FROM (? - started_at)) * 1000)::int,
			       error_message = ?
			 WHERE id IN (?)
			   AND status = ?
			RETURNING id::text`,
			RunStatusError, now, now, reason, bun.In(doomed), RunStatusQueued,
		).Scan(ctx, &failed); err != nil {
			return fmt.Errorf("fail undispatchable queued runs: %w", err)
		}
		if len(failed) == 0 {
			return nil
		}
		// Retire the dispatch jobs with the run: a terminal run must not leave
		// a pending/processing row that no claim can ever take.
		if _, err := tx.NewRaw(`
			UPDATE kb.agent_run_jobs
			   SET status = ?, completed_at = ?
			 WHERE run_id IN (?)
			   AND status IN (?, ?)`,
			JobStatusCompleted, now, bun.In(failed), JobStatusPending, JobStatusProcessing,
		).Exec(ctx); err != nil {
			return fmt.Errorf("retire jobs of undispatchable queued runs: %w", err)
		}
		out.Failed = len(failed)
		return nil
	})
	if err != nil {
		return QueuedRunReapResult{}, err
	}
	return out, nil
}

// GetRunTokenUsage returns aggregated LLM token counts and estimated cost for a
// single agent run, reading from kb.llm_usage_events. Returns nil when no usage
// events exist for the run.
func (r *Repository) GetRunTokenUsage(ctx context.Context, runID string) (*RunTokenUsage, error) {
	type row struct {
		TotalInput  int64   `bun:"total_input"`
		TotalOutput int64   `bun:"total_output"`
		TotalCached int64   `bun:"total_cached"`
		TotalCost   float64 `bun:"total_cost"`
		Provider    string  `bun:"provider"`
		Model       string  `bun:"model"`
	}
	var result row
	err := r.db.NewRaw(`
		SELECT
			COALESCE(SUM(text_input_tokens + image_input_tokens + video_input_tokens + audio_input_tokens), 0) AS total_input,
			COALESCE(SUM(output_tokens), 0)        AS total_output,
			COALESCE(SUM(cached_tokens), 0)        AS total_cached,
			COALESCE(SUM(estimated_cost_usd), 0.0) AS total_cost,
			COALESCE(
				(SELECT provider FROM kb.llm_usage_events
				 WHERE run_id = ?
				 GROUP BY provider ORDER BY COUNT(*) DESC LIMIT 1), ''
			) AS provider,
			COALESCE(
				(SELECT model FROM kb.llm_usage_events
				 WHERE run_id = ?
				 GROUP BY model ORDER BY COUNT(*) DESC LIMIT 1), ''
			) AS model
		FROM kb.llm_usage_events
		WHERE run_id = ?`,
		runID, runID, runID,
	).Scan(ctx, &result)
	if err != nil {
		return nil, fmt.Errorf("get run token usage: %w", err)
	}
	// Return nil when there is no recorded usage for this run.
	if result.TotalInput == 0 && result.TotalOutput == 0 && result.TotalCost == 0 {
		return nil, nil
	}
	usage := &RunTokenUsage{
		TotalInputTokens:  result.TotalInput,
		TotalOutputTokens: result.TotalOutput,
		CachedTokens:      result.TotalCached,
		EstimatedCostUSD:  result.TotalCost,
		Provider:          result.Provider,
		Model:             result.Model,
	}
	return usage, nil
}

// GetRunsTokenUsage returns aggregated LLM token counts and estimated cost for
// a batch of agent runs in a single query. The returned map is keyed by run ID.
// Runs with no usage events are absent from the map.
func (r *Repository) GetRunsTokenUsage(ctx context.Context, runIDs []string) (map[string]*RunTokenUsage, error) {
	if len(runIDs) == 0 {
		return map[string]*RunTokenUsage{}, nil
	}

	type row struct {
		RunID       string  `bun:"run_id"`
		TotalInput  int64   `bun:"total_input"`
		TotalOutput int64   `bun:"total_output"`
		TotalCached int64   `bun:"total_cached"`
		TotalCost   float64 `bun:"total_cost"`
		Provider    string  `bun:"provider"`
		Model       string  `bun:"model"`
	}

	var rows []row
	err := r.db.NewRaw(`
		SELECT
			run_id,
			COALESCE(SUM(text_input_tokens + image_input_tokens + video_input_tokens + audio_input_tokens), 0) AS total_input,
			COALESCE(SUM(output_tokens), 0)        AS total_output,
			COALESCE(SUM(cached_tokens), 0)        AS total_cached,
			COALESCE(SUM(estimated_cost_usd), 0.0) AS total_cost,
			(SELECT provider FROM kb.llm_usage_events sub
			 WHERE sub.run_id = main.run_id
			 GROUP BY provider ORDER BY COUNT(*) DESC LIMIT 1) AS provider,
			(SELECT model FROM kb.llm_usage_events sub
			 WHERE sub.run_id = main.run_id
			 GROUP BY model ORDER BY COUNT(*) DESC LIMIT 1) AS model
		FROM kb.llm_usage_events AS main
		WHERE run_id = ANY(?)
		GROUP BY run_id`,
		bun.In(runIDs),
	).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("get runs token usage: %w", err)
	}

	result := make(map[string]*RunTokenUsage, len(rows))
	for _, r := range rows {
		if r.RunID == "" {
			continue
		}
		result[r.RunID] = &RunTokenUsage{
			TotalInputTokens:  r.TotalInput,
			TotalOutputTokens: r.TotalOutput,
			CachedTokens:      r.TotalCached,
			EstimatedCostUSD:  r.TotalCost,
			Provider:          r.Provider,
			Model:             r.Model,
		}
	}
	return result, nil
}

// GetOrgIDByProjectID returns the organization ID for the given project ID.
// It queries kb.projects directly. Returns an empty string (no error) when
// the project is not found.
func (r *Repository) GetOrgIDByProjectID(ctx context.Context, projectID string) (string, error) {
	var orgID string
	err := r.db.NewSelect().
		TableExpr("kb.projects").
		ColumnExpr("organization_id").
		Where("id = ?", projectID).
		Scan(ctx, &orgID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("GetOrgIDByProjectID: %w", err)
	}
	return orgID, nil
}

// GetFirstProjectIDByOrgID returns the ID of the first project in the given org.
// Used as an infrastructure project sentinel when no project context is active.
// Returns an empty string (no error) when no projects exist for the org.
func (r *Repository) GetFirstProjectIDByOrgID(ctx context.Context, orgID string) (string, error) {
	var projectID string
	q := r.db.NewSelect().
		TableExpr("kb.projects").
		ColumnExpr("id").
		OrderExpr("created_at ASC").
		Limit(1)
	if orgID != "" {
		q = q.Where("organization_id = ?", orgID)
	}
	err := q.Scan(ctx, &projectID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("GetFirstProjectIDByOrgID: %w", err)
	}
	return projectID, nil
}

// ============================================================================
// Agent Safeguards Repository Methods
// ============================================================================

// CountPendingJobsForAgent returns the number of pending and processing jobs
// for the given agent. Used to enforce per-agent queue depth limits.
func (r *Repository) CountPendingJobsForAgent(ctx context.Context, agentID string) (int, error) {
	var count int
	err := r.db.NewSelect().
		TableExpr("kb.agent_run_jobs AS arj").
		ColumnExpr("COUNT(*)").
		Join("JOIN kb.agent_runs AS ar ON ar.id = arj.run_id").
		Where("ar.agent_id = ?", agentID).
		Where("arj.status IN (?)", bun.In([]string{
			string(JobStatusPending),
			string(JobStatusProcessing),
		})).
		Scan(ctx, &count)
	if err != nil {
		return 0, fmt.Errorf("CountPendingJobsForAgent: %w", err)
	}
	return count, nil
}

// IncrementFailureCounter atomically increments the consecutive_failures counter
// for the given agent.
func (r *Repository) IncrementFailureCounter(ctx context.Context, agentID string) error {
	_, err := r.db.NewUpdate().
		TableExpr("kb.agents").
		Set("consecutive_failures = consecutive_failures + 1").
		Where("id = ?", agentID).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("IncrementFailureCounter: %w", err)
	}
	// The failure count is what the work board's health readout resolves, and a
	// failed reaction run bound to no work item produces no other event: publish
	// it here so the banner appears without waiting for a heartbeat (#2011).
	r.notifyAgentHealthChanged(ctx, agentID)
	return nil
}

// ResetFailureCounter resets the consecutive_failures counter to 0 for the
// given agent (called after a successful run).
//
// The write is skipped when the counter is already zero, and only a write that
// actually moved the counter publishes the health event: a successful run of a
// healthy agent is the common case, and an event per run would make every
// connected work board re-read the agent list for nothing (#2011).
func (r *Repository) ResetFailureCounter(ctx context.Context, agentID string) error {
	res, err := r.db.NewUpdate().
		TableExpr("kb.agents").
		Set("consecutive_failures = 0").
		Where("id = ?", agentID).
		Where("consecutive_failures > 0").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("ResetFailureCounter: %w", err)
	}
	if res != nil {
		if n, rowsErr := res.RowsAffected(); rowsErr == nil && n > 0 {
			r.notifyAgentHealthChanged(ctx, agentID)
		}
	}
	return nil
}

// DisableAgent sets enabled=false for the given agent. The reason is logged by
// the caller and persisted to the disabled_reason column.
func (r *Repository) DisableAgent(ctx context.Context, agentID string, reason string) error {
	_, err := r.db.NewUpdate().
		TableExpr("kb.agents").
		Set("enabled = false").
		Set("disabled_reason = ?", reason).
		Where("id = ?", agentID).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("DisableAgent(%s): %w", reason, err)
	}
	// Disabling is the fact the banner exists to report, and it is written
	// directly by the breaker and the quota guard — neither of which goes
	// through the API handler, so the event must originate here (#2011).
	r.notifyAgentHealthChanged(ctx, agentID)
	return nil
}

// EnableAgent sets enabled=true, clears disabled_reason and resets the
// consecutive-failure counter for the given agent.
//
// Clearing only the reason left the counter at the threshold, so the very
// first failure after a re-enable tripped the breaker again: the documented
// recovery path (enable the agent) never actually recovered it, and an
// operator had to write kb.agents by hand (issue #1699).
func (r *Repository) EnableAgent(ctx context.Context, agentID string) error {
	_, err := r.db.NewUpdate().
		TableExpr("kb.agents").
		Set("enabled = true").
		Set("disabled_reason = NULL").
		Set("consecutive_failures = 0").
		Where("id = ?", agentID).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("EnableAgent: %w", err)
	}
	// Re-enabling resets both the enabled flag and the failure counter, so the
	// board's warning row must disappear without waiting for a heartbeat or an
	// unrelated work-item event (#2011).
	r.notifyAgentHealthChanged(ctx, agentID)
	return nil
}

// ---------------------------------------------------------------------------
// ACP Repository Methods
// ---------------------------------------------------------------------------

// FindExternalAgentDefinitions returns all agent definitions with visibility = 'external'
// for the given project. Used by ACP agent discovery endpoints.
func (r *Repository) FindExternalAgentDefinitions(ctx context.Context, projectID string) ([]*AgentDefinition, error) {
	var defs []*AgentDefinition
	err := r.db.NewSelect().
		Model(&defs).
		Where("project_id = ?", projectID).
		Where("visibility = ?", VisibilityExternal).
		Order("name ASC").
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("FindExternalAgentDefinitions: %w", err)
	}
	return defs, nil
}

// FindExternalAgentBySlug returns an external agent definition matching the given
// ACP slug within a project. Since slugs are computed (not stored), this fetches
// all external definitions and matches in-memory.
// Returns nil, nil when no matching agent is found.
func (r *Repository) FindExternalAgentBySlug(ctx context.Context, projectID, slug string) (*AgentDefinition, error) {
	defs, err := r.FindExternalAgentDefinitions(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for _, def := range defs {
		if acpslug.FromName(def.Name) == slug {
			return def, nil
		}
	}
	return nil, nil
}

// FindAgentDefinitionBySlug returns any agent definition (regardless of visibility)
// matching the given ACP slug within a project. Used as a fallback when the agent
// is not marked as external but should still be accessible via ACP by name.
// Returns nil, nil when no matching agent is found.
func (r *Repository) FindAgentDefinitionBySlug(ctx context.Context, projectID, slug string) (*AgentDefinition, error) {
	var defs []*AgentDefinition
	err := r.db.NewSelect().
		Model(&defs).
		Where("project_id = ?", projectID).
		Order("name ASC").
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("FindAgentDefinitionBySlug: %w", err)
	}
	for _, def := range defs {
		if acpslug.FromName(def.Name) == slug {
			return def, nil
		}
	}
	return nil, nil
}

// CreateSession inserts a new session record.
//
// RETURNING lists the model's own columns explicitly rather than "*": the
// migrated table carries a retained `is_archived` column that the Session model
// no longer maps (the archive field was dropped as dead code), and a
// `RETURNING *` would hand bun a column it has no field for, failing the scan.
// The list is a single comma-joined string: bun's signature is
// Returning(query string, args ...any), so separate arguments would be treated
// as placeholders for one column and only the first would be returned.
func (r *Repository) CreateSession(ctx context.Context, session *Session) error {
	_, err := r.db.NewInsert().
		Model(session).
		Returning("id, project_id, agent_name, title, created_at, updated_at").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("CreateSession: %w", err)
	}
	return nil
}

// GetSession returns a session by ID, scoped to the given project.
// Returns nil, nil when not found.
func (r *Repository) GetSession(ctx context.Context, projectID, sessionID string) (*Session, error) {
	session := new(Session)
	err := r.db.NewSelect().
		Model(session).
		Where("id = ?", sessionID).
		Where("project_id = ?", projectID).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("GetSession: %w", err)
	}
	return session, nil
}

// EnsureSessionForContext is the single create-or-get path for A2A context
// resolution. When contextID is supplied the session must already exist (nil is
// returned for an unknown id, which callers map to a validation error);
// otherwise a new session is created and returned.
func (r *Repository) EnsureSessionForContext(ctx context.Context, projectID, contextID string, agentName *string) (*Session, error) {
	if contextID != "" {
		return r.GetSession(ctx, projectID, contextID)
	}
	session := &Session{ProjectID: projectID, AgentName: agentName}
	if err := r.CreateSession(ctx, session); err != nil {
		return nil, fmt.Errorf("EnsureSessionForContext: %w", err)
	}
	return session, nil
}

// ListSessionRunsByProjectID returns all agent runs that belong to any session
// in the given project, with Agent relation loaded, ordered by created_at ASC.
// Results are grouped by session_id for building history URLs.
func (r *Repository) ListSessionRunsByProjectID(ctx context.Context, projectID string) (map[string][]*AgentRun, error) {
	var runs []*AgentRun
	err := r.db.NewSelect().
		Model(&runs).
		Relation("Agent").
		Join("JOIN kb.sessions AS s ON s.id = ar.session_id").
		Where("s.project_id = ?", projectID).
		Where("ar.session_id IS NOT NULL").
		Order("ar.created_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("ListSessionRunsByProjectID: %w", err)
	}
	grouped := make(map[string][]*AgentRun, len(runs))
	for _, run := range runs {
		if run.SessionID != nil {
			sid := *run.SessionID
			grouped[sid] = append(grouped[sid], run)
		}
	}
	return grouped, nil
}

// ListBoardRunsByProjectID returns the project's object-driven (board/work)
// runs: kb.agent_runs rows with a non-null subject_object_id, newest first,
// capped at limit. The Agent relation is loaded (as ListSessionRunsByProjectID
// does) so ToDTO can resolve AgentName. The project is scoped through the run's
// owning agent (kb.agents.project_id) via a manual join under a distinct alias
// so it never collides with the Agent relation's own join.
func (r *Repository) ListBoardRunsByProjectID(ctx context.Context, projectID string, limit int) ([]*AgentRun, error) {
	if limit <= 0 {
		limit = 50
	}
	var runs []*AgentRun
	err := r.db.NewSelect().
		Model(&runs).
		Relation("Agent").
		Join("JOIN kb.agents AS proj ON proj.id = ar.agent_id").
		Where("proj.project_id = ?", projectID).
		Where("ar.subject_object_id IS NOT NULL").
		Order("ar.created_at DESC").
		Limit(limit).
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("ListBoardRunsByProjectID: %w", err)
	}
	return runs, nil
}

// SessionStats holds aggregated stats for a single session.
type SessionStats struct {
	SessionID    string  `bun:"session_id"`
	MessageCount int64   `bun:"message_count"`
	TotalTokens  int64   `bun:"total_tokens"`
	TotalCostUSD float64 `bun:"total_cost_usd"`
}

// GetSessionStatsByProjectID returns aggregated message count, token usage, and
// estimated cost for every session in the given project.
func (r *Repository) GetSessionStatsByProjectID(ctx context.Context, projectID string) (map[string]*SessionStats, error) {
	var rows []SessionStats
	err := r.db.NewRaw(`
		SELECT
			s.id                                                            AS session_id,
			COUNT(DISTINCT CASE WHEN m.role = 'user' THEN m.id END)        AS message_count,
			COALESCE(SUM(u.text_input_tokens + u.output_tokens), 0)        AS total_tokens,
			COALESCE(SUM(u.estimated_cost_usd), 0)                         AS total_cost_usd
		FROM kb.sessions s
		LEFT JOIN kb.agent_runs     ar ON ar.session_id = s.id
		LEFT JOIN kb.agent_run_messages m ON m.run_id = ar.id
		LEFT JOIN kb.llm_usage_events   u  ON u.run_id  = ar.id
		WHERE s.project_id = ?
		GROUP BY s.id
	`, projectID).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("GetSessionStatsByProjectID: %w", err)
	}
	out := make(map[string]*SessionStats, len(rows))
	for i := range rows {
		out[rows[i].SessionID] = &rows[i]
	}
	return out, nil
}

// GetSessionStatsBySessionID returns aggregated message count, token usage, and
// estimated cost for a single session.
func (r *Repository) GetSessionStatsBySessionID(ctx context.Context, sessionID string) (*SessionStats, error) {
	var stats SessionStats
	err := r.db.NewRaw(`
		SELECT
			s.id                                                            AS session_id,
			COUNT(DISTINCT CASE WHEN m.role = 'user' THEN m.id END)        AS message_count,
			COALESCE(SUM(u.text_input_tokens + u.output_tokens), 0)        AS total_tokens,
			COALESCE(SUM(u.estimated_cost_usd), 0)                         AS total_cost_usd
		FROM kb.sessions s
		LEFT JOIN kb.agent_runs         ar ON ar.session_id = s.id
		LEFT JOIN kb.agent_run_messages m  ON m.run_id = ar.id
		LEFT JOIN kb.llm_usage_events   u  ON u.run_id = ar.id
		WHERE s.id = ?
		GROUP BY s.id
	`, sessionID).Scan(ctx, &stats)
	if err != nil {
		return nil, fmt.Errorf("GetSessionStatsBySessionID: %w", err)
	}
	return &stats, nil
}

// GetSessionRunHistory returns all agent runs linked to the given session,
// ordered by created_at ascending (oldest first).
func (r *Repository) GetSessionRunHistory(ctx context.Context, sessionID string) ([]*AgentRun, error) {
	var runs []*AgentRun
	err := r.db.NewSelect().
		Model(&runs).
		Relation("Agent").
		Where("ar.session_id = ?", sessionID).
		Order("ar.created_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("GetSessionRunHistory: %w", err)
	}
	return runs, nil
}

// InsertRunEvent persists an SSE event emitted during a run.
func (r *Repository) InsertRunEvent(ctx context.Context, event *RunEvent) error {
	_, err := r.db.NewInsert().
		Model(event).
		Returning("*").
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("InsertRunEvent: %w", err)
	}
	return nil
}

// GetRunEvents returns all persisted SSE events for a run, ordered by
// created_at ascending. Used to serve the events replay endpoint.
func (r *Repository) GetRunEvents(ctx context.Context, runID string) ([]*RunEvent, error) {
	var events []*RunEvent
	err := r.db.NewSelect().
		Model(&events).
		Where("run_id = ?", runID).
		Order("created_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("GetRunEvents: %w", err)
	}
	return events, nil
}

// GetRunEventsByRunIDs returns all persisted SSE events for the given run IDs
// in a single query, grouped by run ID. Used to bulk-load events for session history.
func (r *Repository) GetRunEventsByRunIDs(ctx context.Context, runIDs []string) (map[string][]*RunEvent, error) {
	if len(runIDs) == 0 {
		return map[string][]*RunEvent{}, nil
	}
	var events []*RunEvent
	err := r.db.NewSelect().
		Model(&events).
		Where("run_id IN (?)", bun.In(runIDs)).
		Order("created_at ASC").
		Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("GetRunEventsByRunIDs: %w", err)
	}
	grouped := make(map[string][]*RunEvent, len(runIDs))
	for _, e := range events {
		grouped[e.RunID] = append(grouped[e.RunID], e)
	}
	return grouped, nil
}

// SetRunCancelling transitions a run to the "cancelling" intermediate state.
// This is the first step of the ACP two-step cancel protocol: the intent is
// acknowledged but the executor hasn't stopped yet. It is guarded to non-terminal
// rows so a cancel intent cannot overwrite a run that already finished.
func (r *Repository) SetRunCancelling(ctx context.Context, runID string, opts ...CancelOption) error {
	q := guardTerminalTransition(r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("status = ?", RunStatusCancelling).
		Where("id = ?", runID))
	_, err := withCancelProvenance(q, applyCancelOptions(opts)).Exec(ctx)
	if err != nil {
		return fmt.Errorf("SetRunCancelling: %w", err)
	}
	return nil
}

// RequestRunCancellation records a durable cancel intent for a run by moving a
// non-terminal row to the intermediate "cancelling" status (issue #1166). The
// write is a single guarded UPDATE, so it is authoritative in Postgres and
// visible to every server instance — unlike the per-process cancel registry,
// which only reaches a run executing in the same process.
//
// It is idempotent: a row already in "cancelling" is matched again and reported
// as transitioned, so a repeated cancel keeps returning accepted. It returns
// false only when the run has already reached a terminal state, in which case
// nothing is changed.
//
// Finalization to the terminal "cancelled" status is not done here: the
// executing instance (or, for a run with no live executor, the stale-run reaper)
// observes the durable signal and takes the guarded terminal transition. This
// keeps exactly one terminal writer while letting any instance request the stop.
func (r *Repository) RequestRunCancellation(ctx context.Context, runID string, opts ...CancelOption) (bool, error) {
	q := guardTerminalTransition(r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("status = ?", RunStatusCancelling).
		Where("id = ?", runID))
	res, err := withCancelProvenance(q, applyCancelOptions(opts)).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("RequestRunCancellation: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RunIsCancelling reports whether the run currently carries the durable cancel
// intent (status "cancelling"). The executor calls this at step boundaries to
// observe a cancel committed by any instance, including one whose local cancel
// registry does not know about this run (issue #1166). A missing run reports
// false so observation never blocks a run on a read race with deletion.
func (r *Repository) RunIsCancelling(ctx context.Context, runID string) (bool, error) {
	var cancelling bool
	err := r.db.NewRaw(
		`SELECT status = ? FROM kb.agent_runs WHERE id = ?`,
		string(RunStatusCancelling), runID,
	).Scan(ctx, &cancelling)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return cancelling, nil
}

// FinalizeCancellingRuns transitions runs parked in the intermediate
// "cancelling" status to the terminal "cancelled" status. It is the safety net
// for a durable cancel whose executing instance never observed it — because the
// process died, or the run was queued and never picked up. A committed cancel
// always resolves to "cancelled", so this never turns a cancel into a failure.
//
// It is always age/heartbeat-aware: only runs whose last activity (COALESCE of
// last_step_at and started_at) is older than olderThan are finalized. A live
// executor refreshes last_step_at, so a run still being observed — including one
// owned by another instance during a rolling restart — is never finalized. A
// non-positive olderThan is rejected: an unconditional sweep would finalize a
// live run (issue #1166).
//
// Like MarkStaleRunsAsError, the run is finalized and its dispatch ledger is
// retired in the same statement (issue #906): a cancel whose executing process
// died can leave the job row in "processing", which no claim ever revisits and
// which would otherwise inflate CountPendingJobsForAgent for ever. The reason
// lives on the run's error_message; the job ledger has no reason column.
func (r *Repository) FinalizeCancellingRuns(ctx context.Context, olderThan time.Duration) (int, error) {
	if olderThan <= 0 {
		return 0, fmt.Errorf("FinalizeCancellingRuns: olderThan must be positive")
	}
	now := time.Now()
	cutoff := now.Add(-olderThan)
	res, err := r.db.NewRaw(`
		WITH cancelling AS (
			SELECT id
			  FROM kb.agent_runs
			 WHERE status = ?
			   AND COALESCE(last_step_at, started_at) < ?
		), retired AS (
			UPDATE kb.agent_run_jobs
			   SET status = ?,
			       completed_at = ?
			 WHERE status IN (?, ?)
			   AND run_id IN (SELECT id FROM cancelling)
			RETURNING 1
		)
		UPDATE kb.agent_runs
		   SET status = ?,
		       completed_at = ?,
		       duration_ms = (EXTRACT(EPOCH FROM (? - started_at)) * 1000)::int,
		       error_message = COALESCE(NULLIF(error_message, ''), ?),
		       summary = CASE
		           WHEN NULLIF(summary->>'reason', '') IS NULL
		           THEN COALESCE(summary, '{}'::jsonb) || jsonb_build_object('reason', ?::text)
		           ELSE summary END
		 WHERE status = ?
		   AND COALESCE(last_step_at, started_at) < ?`,
		RunStatusCancelling, cutoff,
		JobStatusCompleted, now, JobStatusPending, JobStatusProcessing,
		RunStatusCancelled, now, now, userCancelReason,
		CancelReasonOperator,
		RunStatusCancelling, cutoff,
	).Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("FinalizeCancellingRuns: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// FinalizeOrphanedCancellingRuns is the startup-safe sweep for runs parked in
// "cancelling". It finalizes only runs idle past staleRunThreshold, so a live
// executor on another instance (which refreshes last_step_at) is never finalized
// during a rolling restart. It is the single entry point used by both startup
// recovery and the stale-run reaper; a committed cancel is resolved to
// "cancelled", never to a failure (issue #1166).
func (r *Repository) FinalizeOrphanedCancellingRuns(ctx context.Context) (int, error) {
	return r.FinalizeCancellingRuns(ctx, staleRunThreshold)
}

// UpdateSessionTitle sets the title field on a session.
func (r *Repository) UpdateSessionTitle(ctx context.Context, projectID, sessionID, title string) error {
	_, err := r.db.NewUpdate().
		Model((*Session)(nil)).
		Set("title = ?", title).
		Set("updated_at = now()").
		Where("id = ?", sessionID).
		Where("project_id = ?", projectID).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("UpdateSessionTitle: %w", err)
	}
	return nil
}

// ConversationHistoryItem represents one event in the unified session timeline.
type ConversationHistoryItem struct {
	// Kind is one of: "user_message", "assistant_message", "tool_call", "tool_result", "run_start", "run_end"
	Kind string `json:"kind"`
	// RunID is the agent run this item belongs to.
	RunID string `json:"run_id"`
	// StepNumber within the run (0 for run_start/run_end).
	StepNumber int `json:"step_number"`
	// CreatedAt is the wall-clock time of this item.
	CreatedAt time.Time `json:"created_at"`

	// Fields populated for user_message / assistant_message
	//
	// Role holds the message author (the ADK event Author for an assistant
	// turn) — the sanitized agent name such as "coder", not the literal
	// "assistant" (an empty Author falls back to "assistant"). DO NOT compare
	// Role to "assistant"; classify it with IsAgentReplyRole (the runrole-guard
	// gate enforces this).
	Role    string         `json:"role,omitempty"`
	Content map[string]any `json:"content,omitempty"`

	// Citations carries the grounded object/relationship citations derived for
	// an assistant message (see GetConversationFullHistory).
	Citations []citations.Citation `json:"citations,omitempty"`

	// Fields populated for tool_call / tool_result
	ID         string         `json:"id,omitempty"`
	ToolName   string         `json:"tool_name,omitempty"`
	ToolInput  map[string]any `json:"tool_input,omitempty"`
	ToolOutput map[string]any `json:"tool_output,omitempty"`
	ToolStatus string         `json:"tool_status,omitempty"` // completed | error
	DurationMs *int           `json:"duration_ms,omitempty"`

	// Fields populated for run_start / run_end
	RunStatus    string     `json:"run_status,omitempty"`
	RunModel     *string    `json:"run_model,omitempty"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
	ErrorMessage *string    `json:"error_message,omitempty"`
}

// GetConversationFullHistory returns the unified ordered timeline for a session:
// run lifecycle events, all LLM messages (user + assistant), and all tool invocations.
// Items are ordered by (run.created_at asc, item.step_number asc, item.created_at asc).
func (r *Repository) GetConversationFullHistory(ctx context.Context, sessionID string, typeLabels ...map[string]citations.TypeMeta) ([]*ConversationHistoryItem, error) {
	// Fetch runs ordered by start time
	var runs []*AgentRun
	if err := r.db.NewSelect().
		Model(&runs).
		Where("ar.session_id = ?", sessionID).
		OrderExpr("ar.created_at ASC").
		Scan(ctx); err != nil {
		return nil, fmt.Errorf("GetConversationFullHistory runs: %w", err)
	}
	if len(runs) == 0 {
		return []*ConversationHistoryItem{}, nil
	}

	runIDs := make([]string, len(runs))
	for i, r := range runs {
		runIDs[i] = r.ID
	}

	// Fetch all messages for these runs
	var messages []*AgentRunMessage
	if err := r.db.NewSelect().
		Model(&messages).
		Where("arm.run_id IN (?)", bun.In(runIDs)).
		OrderExpr("arm.step_number ASC, arm.created_at ASC").
		Scan(ctx); err != nil {
		return nil, fmt.Errorf("GetConversationFullHistory messages: %w", err)
	}

	// Fetch all tool calls for these runs
	var toolCalls []*AgentRunToolCall
	if err := r.db.NewSelect().
		Model(&toolCalls).
		Where("artc.run_id IN (?)", bun.In(runIDs)).
		OrderExpr("artc.step_number ASC, artc.created_at ASC").
		Scan(ctx); err != nil {
		return nil, fmt.Errorf("GetConversationFullHistory tool_calls: %w", err)
	}

	// Group messages and tool calls by run ID
	msgsByRun := make(map[string][]*AgentRunMessage, len(runs))
	for _, m := range messages {
		msgsByRun[m.RunID] = append(msgsByRun[m.RunID], m)
	}
	tcByRun := make(map[string][]*AgentRunToolCall, len(runs))
	for _, tc := range toolCalls {
		tcByRun[tc.RunID] = append(tcByRun[tc.RunID], tc)
	}

	// Derive per-run citation candidates from the tool calls already fetched
	// above so assistant messages can be annotated without extra queries.
	candsByRun := make(map[string]map[string]citations.Reference, len(runs))
	for runID, tcs := range tcByRun {
		outputs := make([]citations.ToolCall, 0, len(tcs))
		for _, tc := range tcs {
			if tc != nil {
				outputs = append(outputs, citations.ToolCall{Output: tc.Output})
			}
		}
		candsByRun[runID] = citations.Candidates(outputs)
	}

	var items []*ConversationHistoryItem

	for _, run := range runs {
		// run_start
		items = append(items, &ConversationHistoryItem{
			Kind:      "run_start",
			RunID:     run.ID,
			CreatedAt: run.CreatedAt,
			RunStatus: string(run.Status),
			RunModel:  run.Model,
		})

		// Merge messages and tool calls into a single ordered slice by step_number + created_at
		// We interleave them: for each step, tool calls come after messages in same step
		type timelineEntry struct {
			step      int
			createdAt time.Time
			item      *ConversationHistoryItem
		}
		var entries []timelineEntry

		for _, m := range msgsByRun[run.ID] {
			// A user turn's record may still carry the chat handler's continuity
			// preamble from before PersistedUserMessage existed; every transcript
			// surface draws this item's text, so it is normalized at the one read
			// rather than in each client.
			content := normalizedChatUserContent(m.Role, m.Content)
			item := &ConversationHistoryItem{
				Kind:       "message",
				RunID:      run.ID,
				StepNumber: m.StepNumber,
				CreatedAt:  m.CreatedAt,
				Role:       m.Role,
				Content:    content,
			}
			if IsAgentReplyRole(m.Role) {
				item.Citations = deriveMessageCitations(m.Content, candsByRun[run.ID], typeLabels...)
			}
			entries = append(entries, timelineEntry{
				step:      m.StepNumber,
				createdAt: m.CreatedAt,
				item:      item,
			})
		}
		for _, tc := range tcByRun[run.ID] {
			kind := "tool_call"
			entries = append(entries, timelineEntry{
				step:      tc.StepNumber,
				createdAt: tc.CreatedAt,
				item: &ConversationHistoryItem{
					Kind:       kind,
					RunID:      run.ID,
					StepNumber: tc.StepNumber,
					CreatedAt:  tc.CreatedAt,
					ID:         tc.ID,
					ToolName:   tc.ToolName,
					ToolInput:  tc.Input,
					ToolOutput: tc.Output,
					ToolStatus: tc.Status,
					DurationMs: tc.DurationMs,
				},
			})
		}

		// Sort by step then created_at
		sort.Slice(entries, func(i, j int) bool {
			if entries[i].step != entries[j].step {
				return entries[i].step < entries[j].step
			}
			return entries[i].createdAt.Before(entries[j].createdAt)
		})

		for _, e := range entries {
			items = append(items, e.item)
		}

		// run_end
		items = append(items, &ConversationHistoryItem{
			Kind:         "run_end",
			RunID:        run.ID,
			CreatedAt:    run.CreatedAt,
			RunStatus:    string(run.Status),
			CompletedAt:  run.CompletedAt,
			ErrorMessage: run.ErrorMessage,
		})
	}

	return items, nil
}

// deriveMessageCitations derives grounded citations for an assistant message
// from its text content (including any embedded A2UI surface) and the run's
// citation candidates. It is a pure read-side derivation — the same inputs the
// live turn uses — so a reloaded transcript renders the same citations.
func deriveMessageCitations(content map[string]any, candidates map[string]citations.Reference, typeLabels ...map[string]citations.TypeMeta) []citations.Citation {
	if content == nil {
		return nil
	}
	text, _ := content["text"].(string)
	// New rows store the surfaces beside the (already stripped) text. Rows
	// written before that still carry the block inside the text, so keep
	// extracting for them.
	surfaces := storedSurfaces(content["a2ui"])
	if len(surfaces) == 0 {
		extracted, stripped, _ := a2ui.ExtractFromText(text)
		if len(extracted) > 0 {
			surfaces, text = extracted, stripped
		}
	}
	return citations.Derive(text, surfaces, candidates, typeLabels...)
}

// storedSurfaces decodes the A2UI surfaces persisted alongside a reply's text.
// Content is stored as JSON and read back as a generic map, so the value is a
// []any of map[string]any and needs one re-decode into the wire model.
func storedSurfaces(v any) []a2ui.Message {
	if v == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var msgs []a2ui.Message
	if err := json.Unmarshal(raw, &msgs); err != nil {
		return nil
	}
	return msgs
}

// GetConversationFullHistoryRaw implements mcp.SessionHistoryProvider.
// Returns the same unified timeline as GetConversationFullHistory but serialised
// as []map[string]any so the mcp package can consume it without importing agents.
//
// The session is ownership-checked at this data-access layer before any
// history is loaded, reusing the shared sessiontodos.SessionAccessibleQuery
// predicate (the #1010 conversation ownership model): the session must be in
// the caller's project and, when it is linked to a chat conversation, that
// conversation must be owned by the caller or non-private. A foreign or
// unknown session id fails closed to the domain's 404 convention so its
// existence (and any stored messages / composed system prompt) cannot leak
// (issue #1032).
func (r *Repository) GetConversationFullHistoryRaw(ctx context.Context, projectID, ownerUserID, sessionID string) ([]map[string]any, error) {
	ok, err := sessiontodos.SessionAccessibleQuery(ctx, r.db, sessionID, projectID, ownerUserID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, apperror.NewNotFound("session", sessionID)
	}

	items, err := r.GetConversationFullHistory(ctx, sessionID, r.citationTypeMeta(ctx, projectID))
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(items))
	for _, item := range items {
		m := map[string]any{
			"kind":        item.Kind,
			"run_id":      item.RunID,
			"step_number": item.StepNumber,
			"created_at":  item.CreatedAt,
		}
		if item.Role != "" {
			m["role"] = item.Role
		}
		if item.Content != nil {
			m["content"] = item.Content
		}
		if item.ToolName != "" {
			m["tool_name"] = item.ToolName
			m["tool_input"] = item.ToolInput
			m["tool_output"] = item.ToolOutput
			m["tool_status"] = item.ToolStatus
			if item.ID != "" {
				m["id"] = item.ID
			}
		}
		if item.DurationMs != nil {
			m["duration_ms"] = *item.DurationMs
		}
		if item.RunStatus != "" {
			m["run_status"] = item.RunStatus
		}
		if item.CompletedAt != nil {
			m["completed_at"] = item.CompletedAt
		}
		if item.ErrorMessage != nil {
			m["error_message"] = *item.ErrorMessage
		}
		out = append(out, m)
	}
	return out, nil
}

// EnsureConversationSession returns the session_id linked to the given
// chat conversation, creating a new Session (and persisting the FK back onto
// the conversation row) if one does not yet exist.
//
// The chat_conversations table must have a session_id uuid column (added by
// migration 00115) and kb.sessions must exist (added earlier).
func (r *Repository) EnsureConversationSession(ctx context.Context, conversationID, projectID string, agentName *string) (string, error) {
	var sessionID string
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// Lock the conversation row so two concurrent first turns on a new
		// conversation serialize: the first creates the Session and writes the
		// backlink, the second blocks on the lock, then observes the committed
		// backlink and reuses it. Without the lock both could read NULL and
		// create divergent Session rows for one thread.
		var existing struct {
			SessionID *string `bun:"session_id"`
		}
		if err := tx.NewSelect().
			TableExpr("kb.chat_conversations").
			ColumnExpr("session_id::text").
			Where("id = ?", conversationID).
			For("UPDATE").
			Scan(ctx, &existing); err != nil {
			return fmt.Errorf("EnsureConversationSession read: %w", err)
		}
		if existing.SessionID != nil && *existing.SessionID != "" {
			sessionID = *existing.SessionID
			return nil
		}

		session := &Session{
			ProjectID: projectID,
			AgentName: agentName,
		}
		// Explicit, comma-joined column list (see CreateSession): the retained
		// `is_archived` column is not mapped by the Session model, so
		// `RETURNING *` would fail the scan.
		if _, err := tx.NewInsert().
			Model(session).
			Returning("id, project_id, agent_name, title, created_at, updated_at").
			Exec(ctx); err != nil {
			return fmt.Errorf("EnsureConversationSession create: %w", err)
		}

		// Persist the FK back onto the conversation row in the same
		// transaction: if the backlink cannot be written the Session is rolled
		// back too, so a thread is never left with an orphaned Session.
		if _, err := tx.NewUpdate().
			TableExpr("kb.chat_conversations").
			Set("session_id = ?", session.ID).
			Where("id = ?", conversationID).
			Exec(ctx); err != nil {
			return fmt.Errorf("EnsureConversationSession backlink: %w", err)
		}

		sessionID = session.ID
		return nil
	})
	if err != nil {
		return "", err
	}
	return sessionID, nil
}

// UpdateRunSessionID sets the session_id column on an agent run.
func (r *Repository) UpdateRunSessionID(ctx context.Context, runID, sessionID string) error {
	_, err := r.db.NewUpdate().
		Model((*AgentRun)(nil)).
		Set("session_id = ?", sessionID).
		Where("id = ?", runID).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("UpdateRunSessionID: %w", err)
	}
	return nil
}

// --- Analytics store methods ---

// RunStatsRow is an intermediate struct for scanning per-agent run aggregates.
type RunStatsRow struct {
	AgentName       string  `bun:"agent_name"`
	Total           int64   `bun:"total"`
	Success         int64   `bun:"success"`
	Failed          int64   `bun:"failed"`
	Errored         int64   `bun:"errored"`
	AvgDurationMs   float64 `bun:"avg_duration_ms"`
	MaxDurationMs   int64   `bun:"max_duration_ms"`
	AvgCostUSD      float64 `bun:"avg_cost_usd"`
	TotalCostUSD    float64 `bun:"total_cost_usd"`
	AvgInputTokens  float64 `bun:"avg_input_tokens"`
	AvgOutputTokens float64 `bun:"avg_output_tokens"`
}

// GetRunStatsOverview returns aggregate run counts/cost for a project within a time window.
func (r *Repository) GetRunStatsOverview(ctx context.Context, projectID string, agentID *string, since, until time.Time) ([]RunStatsRow, error) {
	agentFilter := ""
	args := []interface{}{projectID, since, until}
	if agentID != nil {
		agentFilter = " AND ar.agent_id = ?"
		args = append(args, *agentID)
	}
	var rows []RunStatsRow
	err := r.db.NewRaw(`
		SELECT
			a.name                                                   AS agent_name,
			COUNT(*)                                                  AS total,
			COUNT(*) FILTER (WHERE ar.status = 'completed')          AS success,
			COUNT(*) FILTER (WHERE ar.status = 'failed')             AS failed,
			COUNT(*) FILTER (WHERE ar.status = 'cancelled')          AS errored,
			COALESCE(AVG(ar.duration_ms), 0)                         AS avg_duration_ms,
			COALESCE(MAX(ar.duration_ms), 0)                         AS max_duration_ms,
			COALESCE(AVG(u.total_cost), 0)                           AS avg_cost_usd,
			COALESCE(SUM(u.total_cost), 0)                           AS total_cost_usd,
			COALESCE(AVG(u.total_input), 0)                          AS avg_input_tokens,
			COALESCE(AVG(u.total_output), 0)                         AS avg_output_tokens
		FROM kb.agent_runs ar
		JOIN kb.agents a ON a.id = ar.agent_id
		LEFT JOIN (
			SELECT run_id,
				SUM(estimated_cost_usd) AS total_cost,
				SUM(text_input_tokens + image_input_tokens + video_input_tokens + audio_input_tokens) AS total_input,
				SUM(output_tokens) AS total_output
			FROM kb.llm_usage_events
			GROUP BY run_id
		) u ON u.run_id = ar.id
		WHERE a.project_id = ?
		  AND ar.started_at >= ?
		  AND ar.started_at <= ?`+agentFilter+`
		GROUP BY a.name
		ORDER BY total DESC`,
		args...,
	).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("GetRunStatsOverview: %w", err)
	}
	return rows, nil
}

// GetProjectInfo returns the project_info markdown string for a project,
// or "" if none is set. Used by the agentcompat layer to inject KB context
// into the agent's system prompt without requiring a tool call.
func (r *Repository) GetProjectInfo(ctx context.Context, projectID string) (string, error) {
	var info *string
	err := r.db.NewSelect().
		TableExpr("kb.projects").
		ColumnExpr("project_info").
		Where("id = ?", projectID).
		Scan(ctx, &info)
	if err != nil {
		return "", fmt.Errorf("GetProjectInfo: %w", err)
	}
	if info == nil {
		return "", nil
	}
	return *info, nil
}

// GetRunStatsTopErrors returns the most frequent error messages within the window.
func (r *Repository) GetRunStatsTopErrors(ctx context.Context, projectID string, agentID *string, since, until time.Time, limit int) ([]RunStatsErrorRow, error) {
	agentFilter := ""
	// Base args for first half of UNION (runs) and second half (tool calls).
	// Both halves use: projectID, since, until [, agentID]
	halfArgs := []interface{}{projectID, since, until}
	if agentID != nil {
		agentFilter = " AND ar.agent_id = ?"
		halfArgs = append(halfArgs, *agentID)
	}
	// Full args = first half + second half + limit
	allArgs := append(append(halfArgs, halfArgs...), limit)
	var rows []RunStatsErrorRow
	err := r.db.NewRaw(`
		SELECT message, COUNT(*) AS cnt FROM (
			SELECT ar.error_message AS message
			FROM kb.agent_runs ar
			JOIN kb.agents a ON a.id = ar.agent_id
			WHERE a.project_id = ?
			  AND ar.started_at >= ?
			  AND ar.started_at <= ?
			  AND ar.error_message IS NOT NULL`+agentFilter+`
			UNION ALL
			SELECT tc.output->>'error' AS message
			FROM kb.agent_run_tool_calls tc
			JOIN kb.agent_runs ar ON ar.id = tc.run_id
			JOIN kb.agents a ON a.id = ar.agent_id
			WHERE a.project_id = ?
			  AND ar.started_at >= ?
			  AND ar.started_at <= ?
			  AND tc.status = 'failed'
			  AND tc.output->>'error' IS NOT NULL`+agentFilter+`
		) AS errs
		WHERE message IS NOT NULL AND message <> ''
		GROUP BY message
		ORDER BY cnt DESC
		LIMIT ?`,
		allArgs...,
	).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("GetRunStatsTopErrors: %w", err)
	}
	return rows, nil
}

// RunStatsErrorRow holds an error message and its frequency count.
type RunStatsErrorRow struct {
	Message string `bun:"message"`
	Count   int64  `bun:"cnt"`
}

// RunStatsToolRow is an intermediate struct for scanning per-tool aggregates.
type RunStatsToolRow struct {
	ToolName      string  `bun:"tool_name"`
	Total         int64   `bun:"total"`
	Success       int64   `bun:"success"`
	Failed        int64   `bun:"failed"`
	AvgDurationMs float64 `bun:"avg_duration_ms"`
	MaxDurationMs int64   `bun:"max_duration_ms"`
}

// GetRunStatsTools returns per-tool call aggregates within the time window.
func (r *Repository) GetRunStatsTools(ctx context.Context, projectID string, agentID *string, since, until time.Time) ([]RunStatsToolRow, error) {
	agentFilter := ""
	args := []interface{}{projectID, since, until}
	if agentID != nil {
		agentFilter = " AND ar.agent_id = ?"
		args = append(args, *agentID)
	}
	var rows []RunStatsToolRow
	err := r.db.NewRaw(`
		SELECT
			tc.tool_name,
			COUNT(*)                                              AS total,
			COUNT(*) FILTER (WHERE tc.status = 'completed')      AS success,
			COUNT(*) FILTER (WHERE tc.status = 'failed')         AS failed,
			COALESCE(AVG(tc.duration_ms), 0)                     AS avg_duration_ms,
			COALESCE(MAX(tc.duration_ms), 0)                     AS max_duration_ms
		FROM kb.agent_run_tool_calls tc
		JOIN kb.agent_runs ar ON ar.id = tc.run_id
		JOIN kb.agents a ON a.id = ar.agent_id
		WHERE a.project_id = ?
		  AND ar.started_at >= ?
		  AND ar.started_at <= ?`+agentFilter+`
		GROUP BY tc.tool_name
		ORDER BY total DESC`,
		args...,
	).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("GetRunStatsTools: %w", err)
	}
	return rows, nil
}

// RunStatsHourRow is an intermediate struct for scanning hourly run counts.
type RunStatsHourRow struct {
	Hour      time.Time `bun:"hour"`
	AgentName string    `bun:"agent_name"`
	Runs      int64     `bun:"runs"`
}

// GetRunStatsTimeSeries returns hourly run counts by agent within the time window.
func (r *Repository) GetRunStatsTimeSeries(ctx context.Context, projectID string, agentID *string, since, until time.Time) ([]RunStatsHourRow, error) {
	agentFilter := ""
	args := []interface{}{projectID, since, until}
	if agentID != nil {
		agentFilter = " AND ar.agent_id = ?"
		args = append(args, *agentID)
	}
	var rows []RunStatsHourRow
	err := r.db.NewRaw(`
		SELECT
			date_trunc('hour', ar.started_at) AS hour,
			a.name                             AS agent_name,
			COUNT(*)                           AS runs
		FROM kb.agent_runs ar
		JOIN kb.agents a ON a.id = ar.agent_id
		WHERE a.project_id = ?
		  AND ar.started_at >= ?
		  AND ar.started_at <= ?`+agentFilter+`
		GROUP BY hour, a.name
		ORDER BY hour ASC`,
		args...,
	).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("GetRunStatsTimeSeries: %w", err)
	}
	return rows, nil
}

// RunSessionRow is an intermediate struct for scanning session-level aggregates.
type RunSessionRow struct {
	Platform      string    `bun:"platform"`
	ChannelID     string    `bun:"channel_id"`
	ThreadID      string    `bun:"thread_id"`
	TotalRuns     int64     `bun:"total_runs"`
	ActiveRuns    int64     `bun:"active_runs"`
	LastRunAt     time.Time `bun:"last_run_at"`
	AvgDurationMs float64   `bun:"avg_duration_ms"`
	TotalCostUSD  float64   `bun:"total_cost_usd"`
}

// GetRunSessionStats returns session-level analytics grouped by trigger metadata.
// A "session" is the unique (platform, channelId, threadId) tuple from trigger_metadata.
func (r *Repository) GetRunSessionStats(ctx context.Context, projectID string, platform *string, since, until time.Time, topN int) ([]RunSessionRow, error) {
	platformFilter := ""
	args := []interface{}{projectID, since, until}
	if platform != nil {
		platformFilter = " AND ar.trigger_metadata->>'platform' = ?"
		args = append(args, *platform)
	}
	args = append(args, topN)
	var rows []RunSessionRow
	err := r.db.NewRaw(`
		SELECT
			COALESCE(ar.trigger_metadata->>'platform', 'unknown')  AS platform,
			COALESCE(ar.trigger_metadata->>'channelId', '')        AS channel_id,
			COALESCE(ar.trigger_metadata->>'threadId', '')         AS thread_id,
			COUNT(*)                                               AS total_runs,
			COUNT(*) FILTER (WHERE ar.status IN ('working','submitted','input-required')) AS active_runs,
			MAX(ar.started_at)                                     AS last_run_at,
			COALESCE(AVG(ar.duration_ms), 0)                       AS avg_duration_ms,
			COALESCE(SUM(u.total_cost), 0)                         AS total_cost_usd
		FROM kb.agent_runs ar
		JOIN kb.agents a ON a.id = ar.agent_id
		LEFT JOIN (
			SELECT run_id, SUM(estimated_cost_usd) AS total_cost
			FROM kb.llm_usage_events
			GROUP BY run_id
		) u ON u.run_id = ar.id
		WHERE a.project_id = ?
		  AND ar.started_at >= ?
		  AND ar.started_at <= ?
		  AND ar.trigger_metadata IS NOT NULL
		  AND ar.trigger_metadata->>'platform' IS NOT NULL`+platformFilter+`
		GROUP BY platform, channel_id, thread_id
		ORDER BY total_runs DESC
		LIMIT ?`,
		args...,
	).Scan(ctx, &rows)
	if err != nil {
		return nil, fmt.Errorf("GetRunSessionStats: %w", err)
	}
	return rows, nil
}

// ============================================================================
// A2A Repository Methods
// ============================================================================

// FindLatestRunInChain follows a run's resume chain forward (resumed_from links)
// to the most recent run, loading the Agent relation on the final run. Returns
// the input run itself when it has no resume continuations. A resume chain is
// linear (AnswerQuestion atomically claims each question), so there is at most
// one child per run.
func (r *Repository) FindLatestRunInChain(ctx context.Context, runID string) (*AgentRun, error) {
	current, err := r.FindRunByID(ctx, runID)
	if err != nil {
		return nil, err
	}
	if current == nil {
		return nil, nil
	}

	for i := 0; i < MaxTotalStepsPerRun; i++ {
		next := new(AgentRun)
		err := r.db.NewSelect().
			Model(next).
			Relation("Agent").
			Where("ar.resumed_from = ?", current.ID).
			Order("created_at DESC").
			Limit(1).
			Scan(ctx)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return current, nil
			}
			return nil, err
		}
		current = next
	}
	return current, nil
}

// ListA2ARuns returns the logical A2A tasks for a project, optionally filtered
// by context (session_id) and a set of internal statuses, with the total
// count. Each logical task is represented by its resume-chain tail: a resumed
// task leaves its root run in a non-terminal "working" state while the terminal
// state lives on the child run created by executor.Resume, so listing the roots
// alone would report a completed/failed resumed task as WORKING forever and
// break completed/failed filters.
//
// Behaviour change: status filtering is applied to the chain tail (not the
// root), and pagination happens in memory after tail resolution, so this scans
// all root runs for the project (bounded in practice by per-project task volume
// and the A2A page size). The returned runs keep the stable root ID as the task
// id while carrying the tail's status/updated fields.
func (r *Repository) ListA2ARuns(ctx context.Context, projectID, contextID string, statuses []AgentRunStatus, limit, offset int) ([]*AgentRun, int, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	rootsQuery := r.db.NewSelect().
		Model((*AgentRun)(nil)).
		// Relation("Agent") is a belongs-to LEFT JOIN, so a run whose runtime
		// agent was deleted still lists (with a nil Agent) instead of vanishing.
		// The run a caller receives is the chain tail, built by a2aListingRun
		// from a tail that already loads the relation; loading it here too keeps
		// the root copies attributable for AgentRun.ToDTO's agent_definition_id
		// fallback (issue #873).
		Relation("Agent").
		Join("JOIN kb.agents AS a ON a.id = ar.agent_id").
		Where("a.project_id = ?", projectID).
		Where("ar.resumed_from IS NULL")

	if contextID != "" {
		rootsQuery = rootsQuery.Where("ar.session_id = ?", contextID)
	}

	var roots []*AgentRun
	if err := rootsQuery.Order("ar.created_at DESC").Scan(ctx, &roots); err != nil {
		return nil, 0, fmt.Errorf("ListA2ARuns roots: %w", err)
	}

	tails := make([]*AgentRun, 0, len(roots))
	for _, root := range roots {
		tail, err := r.FindLatestRunInChain(ctx, root.ID)
		if err != nil {
			return nil, 0, fmt.Errorf("ListA2ARuns chain: %w", err)
		}
		if len(statuses) > 0 && !containsAgentRunStatus(statuses, tail.Status) {
			continue
		}
		tails = append(tails, a2aListingRun(root, tail))
	}

	totalCount := len(tails)

	if offset >= len(tails) {
		return []*AgentRun{}, totalCount, nil
	}
	end := offset + limit
	if end > len(tails) {
		end = len(tails)
	}

	return tails[offset:end], totalCount, nil
}

// containsAgentRunStatus reports whether s is in statuses.
func containsAgentRunStatus(statuses []AgentRunStatus, s AgentRunStatus) bool {
	for _, x := range statuses {
		if x == s {
			return true
		}
	}
	return false
}

// a2aListingRun returns the run that should represent a logical task in a
// listing: the chain tail's state/fields, but with the stable root ID as the
// task id (the id clients receive from message:send and use in subsequent
// get/cancel/subscribe calls). Pure and unit-testable.
func a2aListingRun(root, tail *AgentRun) *AgentRun {
	if tail == nil {
		tail = root
	}
	effective := *tail
	effective.ID = root.ID
	return &effective
}
