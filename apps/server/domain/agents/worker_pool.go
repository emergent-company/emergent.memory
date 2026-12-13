package agents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"
)

// WorkerPool executes queued agent runs using per-queue worker sets. A
// supervisor reconciles the enabled queues (kb.agent_queues) on an interval and
// maintains each queue's configured number of workers; each worker claims jobs
// from its own queue using FOR UPDATE SKIP LOCKED and executes them via
// AgentExecutor.
type WorkerPool struct {
	repo         *Repository
	executor     *AgentExecutor
	log          *slog.Logger
	globalSize   int
	pollInterval time.Duration

	// workObjects performs the versioned claim transition for object-driven
	// runs (nil disables the claim path, e.g. in unit tests).
	workObjects WorkObjectStore

	// workInvocation re-resolves a source trigger's invocation when a failed or
	// timed-out item is re-enqueued, so the retry runs under the trigger row's
	// current model, context, env and credential request rather than relying only
	// on the previous attempt's snapshot (#1719). The step budget does not depend
	// on it — a requeue never inherits the previous run's budget either way. Nil
	// disables only the re-resolution, e.g. in unit tests.
	workInvocation WorkInvocationResolver

	// refreshInterval is how often the supervisor reconciles queue configuration.
	refreshInterval time.Duration

	cancel context.CancelCauseFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	workers map[queueRef]*queueWorkerSet
	workWG  sync.WaitGroup

	// workerFunc is the body of one queue worker (nil selects runQueueWorker).
	// Tests install a fake so resize/drain behaviour can be exercised without a
	// database-backed Repository.
	workerFunc func(ctx context.Context, set *queueWorkerSet, slot *queueWorkerSlot)
}

// SetWorkObjectStore injects the graph work-object surface used for the
// ready→in_progress claim transition of object-driven runs.
func (p *WorkerPool) SetWorkObjectStore(store WorkObjectStore) {
	p.workObjects = store
}

// queueRef identifies a queue by project + name. Queue names are unique per
// project, so workers and claims must be keyed by both to keep projects isolated.
type queueRef struct {
	ProjectID string
	Name      string
}

// NewWorkerPool creates a WorkerPool. size=0 disables the pool; otherwise size
// is the number of workers for the "default" queue (non-default queues use
// their own configured concurrency).
func NewWorkerPool(repo *Repository, executor *AgentExecutor, log *slog.Logger, size int, pollInterval time.Duration) *WorkerPool {
	return &WorkerPool{
		repo:            repo,
		executor:        executor,
		log:             log,
		globalSize:      size,
		pollInterval:    pollInterval,
		refreshInterval: 30 * time.Second,
		workers:         make(map[queueRef]*queueWorkerSet),
	}
}

// SetRefreshInterval overrides how often the supervisor reconciles queues.
func (p *WorkerPool) SetRefreshInterval(d time.Duration) {
	if d > 0 {
		p.refreshInterval = d
	}
}

// SetWorkInvocationResolver installs the source-trigger invocation resolver the
// pool re-resolves on requeue (#1719). With it, a source-dispatched item's retry
// reads its trigger row again — so a changed model, context, env allowlist or
// credential request takes effect. Without it the retry still runs under the
// configuration in force now (workRunInvocation falls back to the definition's
// matched work trigger, and the step budget is never inherited), but an item
// whose trigger row is the only source of its invocation keeps the previous
// run's snapshot for those fields.
func (p *WorkerPool) SetWorkInvocationResolver(r WorkInvocationResolver) {
	p.workInvocation = r
}

// Start launches the supervisor. It is idempotent — safe to call once.
func (p *WorkerPool) Start(ctx context.Context) error {
	if p.globalSize <= 0 {
		p.log.Info("agent worker pool disabled (AGENT_WORKER_POOL_SIZE=0)")
		return nil
	}

	ctx, p.cancel = context.WithCancelCause(ctx)
	p.log.Info("starting agent worker pool",
		slog.Int("default_queue_size", p.globalSize),
		slog.Duration("poll_interval", p.pollInterval),
	)

	p.wg.Add(1)
	go p.supervise(ctx)
	return nil
}

// Stop signals the supervisor and all queue workers to stop and waits for them.
func (p *WorkerPool) Stop() {
	if p.cancel == nil {
		return
	}
	p.cancel(&QueueTeardownCause{Reason: "worker pool stopping"})
	p.wg.Wait()
	p.workWG.Wait()
	p.log.Info("agent worker pool stopped")
}

// supervise reconciles per-queue worker sets on an interval.
func (p *WorkerPool) supervise(ctx context.Context) {
	defer p.wg.Done()

	interval := p.refreshInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	p.reconcile(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			p.stopAllWorkers()
			return
		case <-ticker.C:
			p.reconcile(ctx)
		}
	}
}

// reconcile sizes each enabled queue's worker set to its configured concurrency.
func (p *WorkerPool) reconcile(ctx context.Context) {
	if err := p.repo.EnsureDefaultQueues(ctx); err != nil {
		p.log.Warn("ensure default queues failed", slog.String("error", err.Error()))
	}
	queues, err := p.repo.ListEnabledQueues(ctx)
	if err != nil {
		p.log.Warn("queue refresh failed", slog.String("error", err.Error()))
		return
	}

	desired := make(map[queueRef]int, len(queues))
	for _, q := range queues {
		c := q.Concurrency
		if q.Name == DefaultQueueName && p.globalSize > 0 {
			c = p.globalSize
		}
		if c < 1 {
			c = 1
		}
		desired[queueRef{ProjectID: q.ProjectID, Name: q.Name}] = c
	}

	p.reconcileDesired(ctx, desired)
}

// reconcileDesired applies desired queue sizes. Growing a set only starts
// additional workers and never touches the ones already running; shrinking it
// drains, retiring idle workers first and letting a busy worker finish its job
// before its slot is torn down (issue #1360). Removing a queue drains the same
// way instead of cancelling the run it is executing.
func (p *WorkerPool) reconcileDesired(ctx context.Context, desired map[queueRef]int) {
	p.mu.Lock()
	defer p.mu.Unlock()

	for ref, set := range p.workers {
		if _, ok := desired[ref]; !ok {
			set.retireAll(&QueueTeardownCause{
				ProjectID: ref.ProjectID,
				Queue:     ref.Name,
				Reason:    "queue disabled or removed",
			})
			delete(p.workers, ref)
		}
	}
	for ref, count := range desired {
		set, ok := p.workers[ref]
		if !ok {
			set = p.newQueueWorkerSet(ctx, ref)
			p.workers[ref] = set
		}
		if set.resize(count) {
			p.log.Info("adjusted queue workers",
				slog.String("project_id", ref.ProjectID),
				slog.String("queue", ref.Name),
				slog.Int("workers", count),
			)
		}
	}
}

// newQueueWorkerSet builds an empty worker set for ref whose slots derive from
// base (the supervisor context, so a pool stop cancels every slot with the
// teardown cause).
func (p *WorkerPool) newQueueWorkerSet(base context.Context, ref queueRef) *queueWorkerSet {
	set := &queueWorkerSet{ref: ref, base: base}
	set.spawn = func(slot *queueWorkerSlot) {
		fn := p.workerFunc
		if fn == nil {
			fn = p.runQueueWorker
		}
		p.workWG.Add(1)
		go func() {
			defer p.workWG.Done()
			defer slot.cancel(nil)
			fn(slot.ctx, set, slot)
		}()
	}
	return set
}

// queueWorkerSet is the live worker slots for one queue. Each slot owns its own
// context so the set can retire a worker without cancelling a run another
// worker is executing (issue #1360).
type queueWorkerSet struct {
	ref  queueRef
	base context.Context

	mu     sync.Mutex
	slots  []*queueWorkerSlot
	nextID int

	// spawn starts one slot's goroutine. Set when the set is created so a test
	// can install a fake worker that needs no database.
	spawn func(slot *queueWorkerSlot)
}

// queueWorkerSlot is one queue worker. busy and draining are guarded by the
// owning set's mutex: draining is set when the slot has been retired, while
// busy says whether the slot currently holds a claimed job.
type queueWorkerSlot struct {
	id       int
	ctx      context.Context
	cancel   context.CancelCauseFunc
	busy     bool
	draining bool
}

// resize adjusts the set to count live workers and reports whether the size
// changed. Growing starts workers and leaves the running ones alone. Shrinking
// retires an idle worker first; when every worker is busy it flags one
// draining and leaves its context alone so the current job can finish.
func (s *queueWorkerSet) resize(count int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := len(s.slots) != count
	for len(s.slots) < count {
		s.spawnLocked()
	}
	for len(s.slots) > count {
		s.retireLocked(s.idleIndexLocked(), nil)
	}
	return changed
}

func (s *queueWorkerSet) spawnLocked() {
	ctx, cancel := context.WithCancelCause(s.base)
	slot := &queueWorkerSlot{id: s.nextID, ctx: ctx, cancel: cancel}
	s.nextID++
	s.slots = append(s.slots, slot)
	s.spawn(slot)
}

// idleIndexLocked returns the index of an idle slot when there is one, else 0
// (so a fully busy set still sheds a worker, by draining it).
func (s *queueWorkerSet) idleIndexLocked() int {
	for i, slot := range s.slots {
		if !slot.busy {
			return i
		}
	}
	return 0
}

// retireLocked removes slot i from the live set. An idle worker is cancelled to
// wake it from its claim/sleep wait — safe, because it is not executing a run;
// a busy worker is only flagged draining and stops after the job it holds.
func (s *queueWorkerSet) retireLocked(i int, cause error) {
	slot := s.slots[i]
	s.slots = append(s.slots[:i], s.slots[i+1:]...)
	slot.draining = true
	if !slot.busy {
		slot.cancel(cause)
	}
}

// retireAll drains the whole set, used when the queue is disabled or removed.
func (s *queueWorkerSet) retireAll(cause error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(s.slots) > 0 {
		s.retireLocked(0, cause)
	}
}

// beginTask marks the slot busy before it claims a job. It returns false when
// the slot has been retired, so the worker exits without claiming.
func (s *queueWorkerSet) beginTask(slot *queueWorkerSlot) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot.draining {
		return false
	}
	slot.busy = true
	return true
}

// endTask marks the slot idle again after a claim attempt or a finished job.
func (s *queueWorkerSet) endTask(slot *queueWorkerSlot) {
	s.mu.Lock()
	slot.busy = false
	s.mu.Unlock()
}

// draining reports whether the slot has been retired.
func (s *queueWorkerSet) draining(slot *queueWorkerSlot) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slot.draining
}

// QueueTeardownCause is installed as the context cancellation cause when the
// worker pool retires the queue workers a run is executing on. A run cancelled
// by such a teardown records this cause instead of the generic "context
// cancelled", which is indistinguishable from a user cancel, a restart and a
// queue disable (issue #1360).
type QueueTeardownCause struct {
	ProjectID string
	Queue     string
	Reason    string
}

// Error implements error.
func (c *QueueTeardownCause) Error() string { return c.RunCancelledMessage() }

// RunCancelledMessage is the terminal error message a run records when this
// teardown cancelled it.
func (c *QueueTeardownCause) RunCancelledMessage() string {
	queue := "agent queue"
	if c.Queue != "" {
		queue = fmt.Sprintf("agent queue %q", c.Queue)
	}
	reason := c.Reason
	if reason == "" {
		reason = "workers retired"
	}
	return fmt.Sprintf("Run cancelled: %s workers retired (%s)", queue, reason)
}

// queueTeardownCancel returns the message naming the queue teardown that
// cancelled ctx, if any. It lets a run report the real cause rather than the
// generic context-cancelled text shared by user cancels, restarts and disables.
func queueTeardownCancel(ctx context.Context) (string, bool) {
	if cause, ok := context.Cause(ctx).(*QueueTeardownCause); ok {
		return cause.RunCancelledMessage(), true
	}
	return "", false
}

func (p *WorkerPool) stopAllWorkers() {
	p.mu.Lock()
	defer p.mu.Unlock()
	cause := &QueueTeardownCause{Reason: "worker pool stopping"}
	for ref, set := range p.workers {
		set.retireAll(cause)
		delete(p.workers, ref)
	}
}

// runQueueWorker is the main loop for a single queue worker.
func (p *WorkerPool) runQueueWorker(ctx context.Context, set *queueWorkerSet, slot *queueWorkerSlot) {
	ref := set.ref
	log := p.log.With(slog.String("project_id", ref.ProjectID), slog.String("queue", ref.Name), slog.Int("worker", slot.id))
	log.Debug("queue worker started")

	for {
		select {
		case <-ctx.Done():
			log.Debug("queue worker stopping")
			return
		default:
		}

		// Mark the slot busy before claiming so a concurrent resize treats a
		// worker that may already hold a job as busy and drains it instead of
		// cancelling it (issue #1360).
		if !set.beginTask(slot) {
			log.Debug("queue worker drained; stopping")
			return
		}

		job, err := p.repo.ClaimNextJobInQueue(ctx, ref.ProjectID, ref.Name)
		if err != nil {
			set.endTask(slot)
			if ctx.Err() != nil {
				return
			}
			log.Warn("failed to claim next job", slog.String("error", err.Error()))
			p.sleep(ctx)
			continue
		}

		if job == nil {
			// No job available — idle sleep
			set.endTask(slot)
			p.sleep(ctx)
			continue
		}

		p.executeJob(ctx, log, job)
		set.endTask(slot)
		if set.draining(slot) {
			log.Debug("queue worker finished its job while draining; stopping")
			return
		}
	}
}

// executeJob runs a claimed job and updates its status.
func (p *WorkerPool) executeJob(ctx context.Context, log *slog.Logger, job *AgentRunJob) {
	log = log.With(slog.String("job_id", job.ID), slog.String("run_id", job.RunID))
	log.Info("executing queued agent run")

	// Look up the agent run
	run, err := p.repo.FindRunByID(ctx, job.RunID)
	if err != nil || run == nil {
		errMsg := "run not found"
		if err != nil {
			errMsg = err.Error()
		}
		log.Warn("job run not found; failing job", slog.String("error", errMsg))
		_ = p.repo.FailJob(ctx, job.ID, job.RunID, "run record not found: "+errMsg, false, time.Time{})
		return
	}

	// Look up the agent
	agent, err := p.repo.FindByID(ctx, run.AgentID, nil)
	if err != nil || agent == nil {
		errMsg := "agent not found"
		if err != nil {
			errMsg = err.Error()
		}
		log.Warn("job agent not found; failing job", slog.String("error", errMsg))
		_ = p.repo.FailJob(ctx, job.ID, job.RunID, "agent not found: "+errMsg, false, time.Time{})
		return
	}

	// Look up definition (optional). Resolved before the disabled-agent check so
	// the skip path can honour the agent's custom work statuses.
	agentDef, _ := p.repo.ResolveDefinitionForAgent(ctx, agent)

	// Skip disabled agents so workers don't waste cycles on queue entries left
	// over from a now-disabled agent. The old path failed the job and returned,
	// leaving the source-event claim pending and the work item claimed; because
	// ClaimSourceSubject only re-claims a terminal claim, every later delivery
	// was then skipped as a duplicate and the required `reviewed` check stayed
	// in_progress for ever (issue #1699). A disabled agent is an operator
	// decision, not a run fault, so skip the run and release the item instead.
	if !agent.Enabled {
		p.skipDisabledAgent(ctx, log, job, run, agent, agentDef)
		return
	}

	userMessage := "Execute agent tasks"
	if run.TriggerMessage != nil && *run.TriggerMessage != "" {
		userMessage = *run.TriggerMessage
	} else if agent.Prompt != nil && *agent.Prompt != "" {
		userMessage = *agent.Prompt
	}

	// A run reclaimed after its executor disappeared resumes on the durable ADK
	// session, which already holds the original trigger as its first user turn.
	// Re-sending it would read as a second, duplicate request; a continuation
	// turn instead says what happened and what to do about the call that may
	// have been cut off.
	if run.InterruptedAt != nil {
		userMessage = interruptedRunContinuationMessage(userMessage)
	}

	// Resolve org ID for the agent's project so the tracking model can attribute
	// LLM usage events to the correct tenant.
	orgID, _ := p.repo.GetOrgIDByProjectID(ctx, agent.ProjectID)

	// Object-driven claim: before executing, transition the work object
	// ready→in_progress under the versioned write model. A lost race (the object
	// was already claimed or is no longer ready) skips the run without burning
	// failure budget or touching the breaker.
	if run.SubjectObjectID != nil && *run.SubjectObjectID != "" {
		claimed, claimErr := p.claimWorkObject(ctx, run, agent, agentDef)
		if claimErr != nil {
			log.Warn("work object claim failed", slog.String("error", claimErr.Error()))
			_ = p.repo.FailJob(ctx, job.ID, job.RunID, claimErr.Error(), false, time.Time{})
			p.handleFailure(ctx, log, agent)
			p.reenqueueParent(ctx, log, run, agent.Name, "", "failed")
			return
		}
		if !claimed {
			log.Info("work object already claimed or not ready; skipping run",
				slog.String("run_id", run.ID),
				slog.String("canonical_id", *run.SubjectObjectID),
			)
			if err := p.repo.SkipRun(ctx, run.ID, "work object already claimed or not ready"); err != nil {
				log.Warn("failed to mark skipped run", slog.String("error", err.Error()))
			}
			if err := p.repo.CompleteJob(ctx, job.ID, job.RunID); err != nil {
				log.Warn("failed to complete skipped job", slog.String("error", err.Error()))
			}
			return
		}
	}

	result, execErr := p.executor.ExecuteWithRun(ctx, run, ExecuteRequest{
		Agent:           agent,
		AgentDefinition: agentDef,
		ProjectID:       agent.ProjectID,
		OrgID:           orgID,
		UserMessage:     userMessage,
		// Inherit the queued run's persisted trust marker rather than forcing
		// true: the trust is fixed at run creation by whichever transport enqueued
		// it (scheduler, trigger_agent, parent wake), and the worker is a deferred
		// executor, not a transport surface that may upgrade it.
		TrustedInternal: run.TrustedInternal,
		// This execution was claimed from a dispatch job, so a teardown can hand
		// it back to the queue instead of finalizing it.
		QueuedDispatch: true,
	})
	if result != nil && result.Cleanup != nil {
		defer result.Cleanup()
	}

	// Object-driven runs map their terminal outcome to an item transition and a
	// failure-budget effect (design.md "Run-end → item-transition mapping"),
	// which replaces the generic job/run completion below.
	if run.SubjectObjectID != nil && *run.SubjectObjectID != "" {
		p.finishWorkRun(ctx, log, job, run, agent, agentDef, result, execErr)
		return
	}

	if execErr != nil {
		log.Warn("queued agent run failed", slog.String("error", execErr.Error()))

		// A cancellation that surfaced as an error is not the agent's fault:
		// its execution context went away (a deploy, a lost worker). The
		// executor records most cancellations as a result status, but a run
		// unwinding through an error can still arrive here; counting it tripped
		// the failure breaker on work nobody failed (issue #2010). Retire the
		// job and wake the parent, like the cancelled-status branch below.
		if errors.Is(execErr, context.Canceled) && !errors.Is(execErr, context.DeadlineExceeded) {
			if err := p.repo.PauseJob(ctx, job.ID); err != nil {
				log.Warn("failed to retire cancelled job", slog.String("error", err.Error()))
			}
			p.reenqueueParent(ctx, log, run, agent.Name, "", "cancelled")
			return
		}

		// A budget block is neither a run failure nor the agent's fault: retire
		// the job without requeue and skip the consecutive-failure counter, so a
		// long budget window cannot auto-disable every agent in the project.
		if isBudgetFailure(execErr) {
			if err := p.repo.FailJob(ctx, job.ID, job.RunID, execErr.Error(), false, time.Time{}); err != nil {
				log.Warn("failed to retire budget-blocked job", slog.String("error", err.Error()))
			}
			// Wake the parent with a distinct status so it is not left waiting;
			// the parent's own enqueue is budget-gated too, so this cannot storm.
			p.reenqueueParent(ctx, log, run, agent.Name, "", "budget_blocked")
			return
		}

		requeue := job.AttemptCount < job.MaxAttempts
		nextRunAt := time.Now().Add(backoff(job.AttemptCount))
		if err := p.repo.FailJob(ctx, job.ID, job.RunID, execErr.Error(), requeue, nextRunAt); err != nil {
			log.Warn("failed to update job status after failure", slog.String("error", err.Error()))
		}

		// Track consecutive failures and auto-disable the agent if threshold exceeded.
		p.handleFailure(ctx, log, agent)

		// Still wake parent on failure so it can handle the error
		p.reenqueueParent(ctx, log, run, agent.Name, "", "failed")
		return
	}

	// If the run terminated with an error status (e.g. MALFORMED_FUNCTION_CALL,
	// LLM safety block, timeout absorbed into the result), fail the job and
	// re-enqueue the parent with status:error so it can retry or escalate.
	// This must happen BEFORE CompleteJob, which would otherwise overwrite the
	// error status already set by FailRunWithSteps inside runPipeline.
	if result != nil && result.Status == RunStatusError {
		errMsg := ""
		if e, ok := result.Summary["error"].(string); ok {
			errMsg = e
		}
		log.Warn("queued agent run returned error status",
			slog.String("agent", agent.Name),
			slog.String("run_id", run.ID),
			slog.String("error", errMsg),
		)
		// Mark the job failed (no requeue — the parent decides whether to retry).
		if err := p.repo.FailJob(ctx, job.ID, job.RunID, errMsg, false, time.Time{}); err != nil {
			log.Warn("failed to mark job failed after run error", slog.String("error", err.Error()))
		}

		// Track consecutive failures and auto-disable the agent if threshold exceeded.
		p.handleFailure(ctx, log, agent)

		p.reenqueueParent(ctx, log, run, agent.Name, errMsg, "failed")
		return
	}

	// If the run paused awaiting human input, mark the job completed (to prevent
	// reprocessing) but do NOT overwrite the run status (already set to paused)
	// and do NOT re-enqueue the parent — the parent will be woken when the human
	// responds and the resumed run completes.
	if result != nil && result.Status == RunStatusPaused {
		log.Info("queued agent run paused awaiting human input",
			slog.String("agent", agent.Name),
			slog.String("run_id", run.ID),
		)
		if err := p.repo.PauseJob(ctx, job.ID); err != nil {
			log.Warn("failed to mark job paused", slog.String("error", err.Error()))
		}
		return
	}

	// A durable cancel — possibly served by another instance — is a normal
	// terminal outcome: the run is already finalized as cancelled. Retire the
	// job without overwriting the run, and wake the parent with a cancelled
	// status so it is not left waiting (issue #1166).
	if result != nil && result.Status == RunStatusCancelled {
		log.Info("queued agent run was cancelled",
			slog.String("agent", agent.Name),
			slog.String("run_id", run.ID),
		)
		if err := p.repo.PauseJob(ctx, job.ID); err != nil {
			log.Warn("failed to retire cancelled job", slog.String("error", err.Error()))
		}
		p.reenqueueParent(ctx, log, run, agent.Name, "", "cancelled")
		return
	}

	// An interrupted run is neither complete nor failed: the executor kept its
	// status, steps and durable session, and the reclaim sweep resets the job and
	// resumes it. Leave both alone here — completing the job would strand a run
	// the sweep can then no longer dispatch.
	if result != nil && result.Status == RunStatusQueued {
		log.Info("queued agent run interrupted; left resumable for the reclaim sweep",
			slog.String("agent", agent.Name),
			slog.String("run_id", run.ID),
		)
		return
	}

	// Mark job and run as complete
	if err := p.repo.CompleteJob(ctx, job.ID, job.RunID); err != nil {
		log.Warn("failed to mark job completed", slog.String("error", err.Error()))
	} else {
		log.Info("queued agent run completed successfully")
	}

	// Reset consecutive failure counter on success.
	if resetErr := p.repo.ResetFailureCounter(ctx, agent.ID); resetErr != nil {
		log.Warn("failed to reset failure counter", slog.String("agent_id", agent.ID), slog.String("error", resetErr.Error()))
	}

	// Re-enqueue parent run (if any) with child's result as trigger_message.
	// If the agent's final response contains "DEFER_PARENT", the agent is
	// signalling that it has re-triggered a new child and does not want its
	// parent woken yet — the parent will be woken when that next child finishes.
	finalResponse := ""
	if result != nil {
		if fr, ok := result.Summary["final_response"].(string); ok {
			finalResponse = fr
		}
	}
	if strings.Contains(finalResponse, "DEFER_PARENT") {
		log.Info("agent deferred parent re-enqueue via DEFER_PARENT sentinel",
			slog.String("agent", agent.Name),
			slog.String("run_id", run.ID),
		)
		return
	}
	p.reenqueueParent(ctx, log, run, agent.Name, finalResponse, "completed")
}

// skipDisabledAgent retires a queued run whose agent was disabled underneath
// it without turning the skip into a failure.
//
// The run is marked skipped and its job retired; a work item it had claimed is
// returned to its pickup status so the WorkReconciler can dispatch it once the
// agent is enabled again (the reconciler only routes enabled listeners, so this
// is not a busy loop). The source-event listener then releases the claim the
// run held and publishes a terminal head-bound check, so a later delivery can
// re-claim the subject instead of being suppressed as a duplicate for ever
// (issue #1699).
func (p *WorkerPool) skipDisabledAgent(ctx context.Context, log *slog.Logger, job *AgentRunJob, run *AgentRun, agent *Agent, agentDef *AgentDefinition) {
	log.Info("skipping job for disabled agent; releasing the item for a later retry",
		slog.String("agent", agent.Name),
		slog.String("agent_id", agent.ID),
		slog.String("run_id", run.ID),
	)
	if err := p.repo.SkipRun(ctx, run.ID, "agent is disabled"); err != nil {
		log.Warn("failed to mark run skipped for disabled agent", slog.String("error", err.Error()))
	}
	if err := p.repo.PauseJob(ctx, job.ID); err != nil {
		log.Warn("failed to retire job for disabled agent", slog.String("error", err.Error()))
	}

	ev := AgentDisabledSkipEvent{
		ProjectID:     agent.ProjectID,
		RunID:         run.ID,
		AgentID:       agent.ID,
		AgentName:     agent.Name,
		Reason:        stringValue(agent.DisabledReason),
		SourceSubject: run.SourceSubject,
	}
	if run.SubjectObjectID != nil && *run.SubjectObjectID != "" {
		ev.SubjectObjectID = *run.SubjectObjectID
		if run.SubjectObjectType != nil {
			ev.ObjectType = *run.SubjectObjectType
		}
		if p.workObjects != nil {
			if head, err := p.workObjects.GetHeadObject(ctx, agent.ProjectID, ev.SubjectObjectID); err == nil && head != nil {
				ev.Head = head
				// The claim is an assertion in the current model, so the item is
				// still in its pickup status. A legacy in-progress row would stay
				// stranded, so release it explicitly.
				if st := agentDef.EffectiveWorkStatus(ev.ObjectType); head.Status == st.InProgress {
					p.transitionToReady(ctx, log, ev.SubjectObjectID, agent.ProjectID, ev.ObjectType, agentDef)
				}
			}
		}
	}
	p.repo.NotifyAgentDisabledSkip(ctx, ev)
}

// stringValue dereferences an optional string, returning "" for nil.
func stringValue(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// interruptedRunContinuationMessage is the user turn that resumes a run whose
// executor disappeared mid-flight. The original task is included so a run whose
// session was never persisted (killed before its first step) still has its
// instructions, while a run with history is told not to start over.
func interruptedRunContinuationMessage(original string) string {
	return "Your previous turn was interrupted: the server restarted while you were working, and this run has been resumed.\n\n" +
		"- Continue from where you left off. Do not start the task over from the beginning: the work already recorded in this conversation stands.\n" +
		"- Any tool call that was in flight has an unknown outcome and was NOT re-run. Re-check its effect before relying on it, and redo it only if the check shows it did not happen.\n" +
		"- When the task is complete, finish with your normal final answer.\n\n" +
		"Original task, for reference:\n\n" + original
}

// claimWorkObject performs the versioned ready→in_progress claim transition for
// an object-driven run. It returns claimed=false when the object was already
// claimed (a lost race) or is not in the ready status, so the caller can skip
// the run without consuming the failure budget.
func (p *WorkerPool) claimWorkObject(ctx context.Context, run *AgentRun, agent *Agent, agentDef *AgentDefinition) (bool, error) {
	if p.workObjects == nil {
		return false, fmt.Errorf("no work object store configured")
	}
	subjectType := ""
	if run.SubjectObjectType != nil {
		subjectType = *run.SubjectObjectType
	}
	st := AgentWorkStatusConfig{}
	if agentDef != nil {
		st = agentDef.EffectiveWorkStatus(subjectType)
	} else {
		st = st.withDefaults()
	}
	if run.SubjectObjectID == nil || *run.SubjectObjectID == "" {
		return false, nil
	}

	// Blocked is a durable execution state: no new run may claim the item.
	if p.repo != nil {
		if blocked, err := p.repo.IsWorkBlocked(ctx, *run.SubjectObjectID); err != nil {
			return false, err
		} else if blocked {
			return false, nil
		}
	}

	head, err := p.workObjects.GetHeadObject(ctx, agent.ProjectID, *run.SubjectObjectID)
	if err != nil {
		return false, err
	}
	if head == nil {
		return false, nil
	}

	// Claim is an assertion, not a status write: the single live run for the
	// object (enforced by a partial unique index) holds the claim, and the item
	// stays in its pickup status while the agent works.
	expected := ""
	if isReworkRun(run) {
		expected = st.Revision
	} else {
		switch claimTriggerEvent(run) {
		case EventTypeStatusChanged, EventTypeCreated:
			expected, _ = run.TriggerMetadata["work_claim_status"].(string)
			if expected == "" {
				expected = st.Ready
			}
		case EventTypeAssigned:
			return true, nil
		default:
			// Re-enqueued/retry/unblock runs carry only the claim status; prefer
			// it over the ready default so a custom pickup status is not skipped.
			expected = st.Ready
			if cs, _ := run.TriggerMetadata["work_claim_status"].(string); cs != "" {
				expected = cs
			}
		}
	}
	if head.Status != expected {
		return false, nil
	}
	return true, nil
}

// claimTriggerEvent returns the work_trigger_event recorded at enqueue, or "" for
// legacy dispatches that carry no trigger metadata.
func claimTriggerEvent(run *AgentRun) ReactionEventType {
	if run == nil || run.TriggerMetadata == nil {
		return ""
	}
	ev, _ := run.TriggerMetadata["work_trigger_event"].(string)
	return ReactionEventType(ev)
}

// isReworkRun reports whether a subject-object run is a rework run enqueued by a
// request-changes action. Rework runs carry the full feedback history in their
// trigger metadata under the "work_feedback" key.
func isReworkRun(run *AgentRun) bool {
	if run == nil || run.TriggerMetadata == nil {
		return false
	}
	_, ok := run.TriggerMetadata["work_feedback"]
	return ok
}

// reenqueueParent re-enqueues the parent run of this run (if any) with a
// trigger_message containing the child's result. This implements the
// "child-triggers-parent" async coordination pattern: the parent wakes up
// with the result already in its trigger_message, so it doesn't need to poll.
func (p *WorkerPool) reenqueueParent(ctx context.Context, log *slog.Logger, run *AgentRun, childAgentName, finalResponse, status string) {
	if run.ParentRunID == nil {
		return
	}

	parentRun, err := p.repo.FindRunByID(ctx, *run.ParentRunID)
	if err != nil || parentRun == nil {
		log.Warn("failed to find parent run for re-enqueue",
			slog.String("parent_run_id", *run.ParentRunID),
		)
		return
	}

	triggerMsg := fmt.Sprintf("AGENT_COMPLETE\nagent: %s\nstatus: %s\n\nResult:\n%s",
		childAgentName, status, finalResponse)

	// Append the original trigger message the parent sent to this child so the
	// parent can recover any IDs or context it embedded there (e.g. TASK_ID,
	// WP_ID, CODING_TASK_ID). We always use the FIRST run for this child+parent
	// pair — that run holds the original message from the parent, regardless of
	// how many times the child was subsequently re-enqueued by its own children.
	//
	// Strip any nested "Child trigger message:" section before appending so the
	// chain never grows beyond one level deep (prevents context-window ballooning
	// on deep pipelines).
	originalTrigger := run.TriggerMessage
	if firstRun, ferr := p.repo.FindFirstChildRunForAgent(ctx, *run.ParentRunID, run.AgentID); ferr == nil && firstRun != nil && firstRun.TriggerMessage != nil {
		originalTrigger = firstRun.TriggerMessage
	}
	if originalTrigger != nil && *originalTrigger != "" {
		childTrigger := *originalTrigger
		const nestedMarker = "\n\n---\nChild trigger message:"
		if idx := strings.Index(childTrigger, nestedMarker); idx != -1 {
			childTrigger = childTrigger[:idx]
		}
		triggerMsg += fmt.Sprintf("\n\n---\nChild trigger message:\n%s", childTrigger)
	}

	// Queue depth check — skip parent re-enqueue if the parent agent already has
	// too many pending jobs (prevents runaway queue explosion).
	maxPending := p.executor.safeguards.MaxPendingJobs
	if maxPending <= 0 {
		maxPending = 10 // safe fallback
	}
	pendingCount, countErr := p.repo.CountPendingJobsForAgent(ctx, parentRun.AgentID)
	if countErr != nil {
		log.Warn("failed to count pending jobs for parent agent, proceeding with re-enqueue",
			slog.String("parent_agent_id", parentRun.AgentID),
			slog.String("error", countErr.Error()),
		)
	} else if pendingCount >= maxPending {
		log.Warn("skipping parent re-enqueue: queue full",
			slog.String("parent_run_id", *run.ParentRunID),
			slog.String("parent_agent_id", parentRun.AgentID),
			slog.Int("pending_jobs", pendingCount),
			slog.Int("max_pending", maxPending),
			slog.String("child_agent", childAgentName),
			slog.String("child_status", status),
		)
		return
	}

	_, err = p.repo.CreateRunQueued(ctx, parentRun.AgentID, 1, CreateRunQueuedOptions{
		TriggerMessage:  &triggerMsg,
		ParentRunID:     parentRun.ParentRunID, // propagate grandparent so the chain continues
		RootRunID:       parentRun.RootRunID,   // propagate orchestration root so the tree is not split
		TriggerMetadata: parentRun.TriggerMetadata,
		MaxPendingJobs:  p.executor.safeguards.MaxPendingJobs,
		// Re-enqueued parents inherit the parent run's persisted trust, so a
		// suspended external-facing parent stays untrusted when re-woken.
		TrustedInternal: parentRun.TrustedInternal,
	})
	if err != nil {
		log.Warn("failed to re-enqueue parent run",
			slog.String("parent_run_id", *run.ParentRunID),
			slog.String("error", err.Error()),
		)
		return
	}
	log.Info("re-enqueued parent run after child completion",
		slog.String("parent_run_id", *run.ParentRunID),
		slog.String("child_agent", childAgentName),
		slog.String("child_status", status),
	)
}

// handleFailure records a failed queued run: it increments the agent's
// consecutive-failure counter and trips the circuit breaker at the threshold.
// The accounting itself is shared with the inline (cron and legacy reaction)
// path — see recordAgentFailure — because the pool is not the only entry point
// that can fail an agent.
func (p *WorkerPool) handleFailure(ctx context.Context, log *slog.Logger, agent *Agent) {
	recordAgentFailure(ctx, p.repo, p.executor.safeguards.ConsecutiveFailureThreshold, log, agent)
}

// sleep pauses the worker for the poll interval or until context is cancelled.
func (p *WorkerPool) sleep(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-time.After(p.pollInterval):
	}
}

// backoff returns exponential backoff duration: 2^attempt * 60s.
func backoff(attempt int) time.Duration {
	seconds := math.Pow(2, float64(attempt)) * 60
	if seconds > 3600 {
		seconds = 3600
	}
	return time.Duration(seconds) * time.Second
}
