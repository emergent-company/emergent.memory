package agents

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	// staleRunThreshold is how long a run can be in "running" status with no
	// step activity before the reaper marks it as errored.
	staleRunThreshold = 30 * time.Minute

	// staleRunReaperInterval is how often the reaper checks for stale runs.
	staleRunReaperInterval = 5 * time.Minute

	// defaultRunHeartbeatInterval is how often a live executor refreshes its
	// run's last_step_at via StartRunHeartbeat. Kept well below
	// staleRunThreshold (15 ticks per window) so a run whose executor goroutine
	// is alive is never reaped, even across long blocking phases such as
	// workspace provisioning/build or a slow in-flight model/tool call.
	defaultRunHeartbeatInterval = 2 * time.Minute

	// queuedRunDispatchThreshold is how long a queued ("submitted") run may sit
	// with no dispatch job any worker can claim before the reaper fails it
	// (issue #880). It matches the stale-run window: a run that has been idle
	// this long was never dispatched at all, not merely waiting in line.
	queuedRunDispatchThreshold = 30 * time.Minute

	// pausedWorkRunParkThreshold is how long a paused (input-required) work run
	// with nothing pending may hold its subject's claim before the reaper
	// cancels it and blocks the work item (issue #993). A pause that is waiting
	// on a human (question, tool confirmation, child run) is never reaped; this
	// window only bounds a pause nothing can wake, such as a step-limit park.
	pausedWorkRunParkThreshold = 30 * time.Minute

	// awaitingChildWakeupThreshold is how long a child run may have been
	// terminal while its parent is still paused awaiting it before the reaper
	// resumes the parent. The normal completion wake runs at the instant the
	// child finishes, so anything still parked after this window was finalised
	// by a route that does not own that wake (issue #1355).
	awaitingChildWakeupThreshold = 30 * time.Minute
)

// StaleRunReaper periodically scans for agent runs stuck in "running" status
// and marks them as errored. This handles cases where the CLI connection drops
// without a graceful close, leaving runs in "running" forever. It also bounds
// paused work runs that nothing can resume: a step-limit park is not terminal
// and counts as live, so without this sweep it would suppress its subject's
// dispatch for ever (issue #993).
type StaleRunReaper struct {
	repo    *Repository
	log     *slog.Logger
	stopCh  chan struct{}
	doneCh  chan struct{}
	mu      sync.Mutex
	running bool
	// stalledQueues is the set of queues reported stalled on the previous sweep,
	// so the log carries transitions ("started", "recovered") instead of a
	// warning every five minutes for one unchanged state. Touched only by the
	// sweep goroutine.
	stalledQueues map[string]bool

	// Restart/abandon recovery. autoResume switches the "running" sweep from
	// failing stale runs to putting their resumable ones back on the queue;
	// recoveryGrace and maxResumeAttempts bound that (see ReclaimPolicy).
	autoResume        bool
	recoveryGrace     time.Duration
	maxResumeAttempts int
	// workspaces releases the sandbox row of a run that is resumed on a fresh
	// workspace. Optional: nil skips the release.
	workspaces runWorkspaceReleaser

	// parentWaker resumes a parent parked on SuspendReasonAwaitingChild once its
	// child is terminal. Optional: nil disables the sweep (unit tests and a
	// deployment with no executor).
	parentWaker awaitingChildParentWaker
}

// runWorkspaceReleaser is the slice of the sandbox store needed to release the
// workspace of a run whose executor disappeared.
type runWorkspaceReleaser interface {
	StopByRunIDs(ctx context.Context, runIDs []string) (int, error)
}

// SetResumePolicy configures how the "running" sweep treats a run whose
// executor is gone. With autoResume false the sweep keeps the historical
// behaviour and fails the run at staleRunThreshold.
func (r *StaleRunReaper) SetResumePolicy(autoResume bool, grace time.Duration, maxAttempts int) {
	r.autoResume = autoResume
	r.recoveryGrace = grace
	r.maxResumeAttempts = maxAttempts
}

// SetWorkspaceReleaser installs the store used to release the workspace left by
// a dead executor when its run is resumed.
func (r *StaleRunReaper) SetWorkspaceReleaser(store runWorkspaceReleaser) {
	r.workspaces = store
}

// awaitingChildParentWaker is the resume surface used to wake a parent parked
// on SuspendReasonAwaitingChild. AgentExecutor implements it; the interface
// keeps the reaper (and its tests) independent of the whole executor.
type awaitingChildParentWaker interface {
	WakeAwaitingChildParent(parentRun, childRun *AgentRun)
}

// SetAwaitingChildParentWaker installs the resume surface for stranded
// awaiting-child parents. Nil leaves the sweep inert.
func (r *StaleRunReaper) SetAwaitingChildParentWaker(w awaitingChildParentWaker) {
	r.parentWaker = w
}

// NewStaleRunReaper creates a new reaper.
func NewStaleRunReaper(repo *Repository, log *slog.Logger) *StaleRunReaper {
	return &StaleRunReaper{
		repo:          repo,
		log:           log.With("component", "stale-run-reaper"),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
		stalledQueues: map[string]bool{},
	}
}

// Start begins the periodic reaper goroutine.
func (r *StaleRunReaper) Start(ctx context.Context) {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return
	}
	r.running = true
	r.mu.Unlock()

	go func() {
		defer close(r.doneCh)

		ticker := time.NewTicker(staleRunReaperInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				r.reap(ctx)
			case <-r.stopCh:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
}

// Stop signals the reaper to stop and waits for it to finish.
func (r *StaleRunReaper) Stop() {
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	close(r.stopCh)
	<-r.doneCh
}

// reclaimInterrupted puts runs whose executor disappeared back on the queue
// (continued on their durable ADK session) instead of failing them, and
// releases the workspace each one left behind — the resumed execution gets a
// fresh workspace.
func (r *StaleRunReaper) reclaimInterrupted(ctx context.Context) {
	res, err := r.repo.ReclaimInterruptedRuns(ctx, ReclaimPolicy{
		Grace:       r.recoveryGrace,
		MaxAttempts: r.maxResumeAttempts,
	})
	if err != nil {
		r.log.Warn("failed to reclaim interrupted agent runs",
			slog.String("error", err.Error()),
		)
		return
	}
	if res.Resumed > 0 {
		r.log.Info("resuming agent runs whose executor disappeared",
			slog.Int("count", res.Resumed),
		)
		if r.workspaces != nil {
			if n, err := r.workspaces.StopByRunIDs(ctx, res.ResumedRunIDs); err != nil {
				r.log.Warn("failed to release workspaces of resumed agent runs",
					slog.String("error", err.Error()),
				)
			} else if n > 0 {
				r.log.Info("released workspaces of resumed agent runs",
					slog.Int("count", n),
				)
			}
		}
	}
	if res.Failed > 0 {
		r.log.Warn("failed agent runs whose executor disappeared and could not be resumed",
			slog.Int("count", res.Failed),
		)
	}
}

// reap finds and marks stale runs. Each sweep is independent: a failure in one
// must not starve the others, because a database error in the running-run sweep
// has nothing to do with whether queued or cancelling runs can be finalized.
func (r *StaleRunReaper) reap(ctx context.Context) {
	if r.autoResume {
		r.reclaimInterrupted(ctx)
	} else if n, err := r.repo.MarkStaleRunsAsError(ctx, staleRunThreshold); err != nil {
		r.log.Warn("failed to mark stale runs",
			slog.String("error", err.Error()),
		)
	} else if n > 0 {
		r.log.Info("marked stale agent runs as error",
			slog.Int("count", n),
		)
	}

	// A queued ("submitted") run whose dispatch job no worker can ever claim has
	// nothing left to drive it: a job whose queue row is missing, or with a NULL
	// project_id, never matches a claim. Neither the running-run sweep above nor
	// work maintenance (which counts "submitted" as live) will ever terminate it,
	// so no error would surface and the run would sit non-terminal forever
	// (issue #880).
	//
	// Heal first, then fail: a queued run that merely lost its job row is
	// re-enqueued — the same recovery the startup hook performs — and only a run
	// that still has no claimable job after being idle past the threshold is
	// failed. This covers fan-out children and session/A2A turns too, because
	// their shape is reachable by the same defect; the repository declines to act
	// on one a worker already claimed and reports it as spared instead (issue
	// #907). A run whose queue row exists but is disabled is spared: disabling is
	// reversible operator intent and re-enabling must bring the backlog back.
	if k, err := r.repo.RequeueOrphanedQueuedRuns(ctx); err != nil {
		r.log.Warn("failed to requeue orphaned queued runs",
			slog.String("error", err.Error()),
		)
	} else if k > 0 {
		r.log.Info("re-enqueued orphaned queued agent runs",
			slog.Int("count", k),
		)
	}
	if res, err := r.repo.ReapUndispatchableQueuedRuns(ctx, queuedRunDispatchThreshold); err != nil {
		r.log.Warn("failed to reap undispatchable queued runs",
			slog.String("error", err.Error()),
		)
	} else {
		if res.Failed > 0 {
			r.log.Info("marked undispatchable queued agent runs as error",
				slog.Int("count", res.Failed),
			)
		}
		if res.SparedDisabled > 0 {
			r.log.Info("spared queued agent runs parked on disabled queues",
				slog.Int("count", res.SparedDisabled),
			)
		}
		if res.SparedExecuted > 0 {
			// Residue, not a silent spare: a run whose lifecycle a parent or a
			// session owns and that a worker already claimed cannot be
			// re-enqueued without risking a second turn (issue #907).
			r.log.Info("spared queued agent runs already claimed by a worker",
				slog.Int("count", res.SparedExecuted),
			)
		}
	}

	// A durable cancel whose executing instance never observed it (the process
	// died, or a queued run was cancelled before it was claimed) must not sit in
	// the intermediate "cancelling" state forever. Finalize it as cancelled once
	// it has been idle past the same threshold; the sweep is heartbeat-aware, so
	// a run still owned by a live executor is spared. A committed cancel always
	// resolves to cancelled, never to a failure (issue #1166).
	if m, err := r.repo.FinalizeOrphanedCancellingRuns(ctx); err != nil {
		r.log.Warn("failed to finalize stale cancelling runs",
			slog.String("error", err.Error()),
		)
	} else if m > 0 {
		r.log.Info("finalized stale cancelling agent runs as cancelled",
			slog.Int("count", m),
		)
	}

	// A terminal run whose dispatch job never closed — a cancel handled by a
	// worker that then died, a pause reaped elsewhere, an error written after
	// the job row was already claimed — leaves a row nothing can claim while
	// every depth and liveness read still counts it. Close the class here, so
	// the ledger invariant does not depend on every writer remembering it.
	if k, err := r.repo.ReapOrphanedRunJobs(ctx); err != nil {
		r.log.Warn("failed to retire orphaned dispatch jobs",
			slog.String("error", err.Error()),
		)
	} else if k > 0 {
		r.log.Info("retired dispatch jobs whose run is already terminal",
			slog.Int("count", k),
		)
	}

	// A work block whose object is no longer a live HEAD can never be observed
	// or cleared: the reconciler only lists live main-graph HEADs, so it never
	// reaches the row, and the board projects the HEAD. Such rows accumulate as
	// phantom "parked" items and over-report blocked work (prod #1253). Every
	// durable block is written while its item is live, so an identity with no
	// live HEAD left has no block that can still mean anything.
	if k, err := r.repo.ReapOrphanedWorkBlocks(ctx); err != nil {
		r.log.Warn("failed to reap orphaned work blocks",
			slog.String("error", err.Error()),
		)
	} else if k > 0 {
		r.log.Info("removed work blocks whose object is no longer a live HEAD",
			slog.Int("count", k),
		)
	}

	r.reapAbandonedPausedWorkRuns(ctx)
	r.reapAwaitingChildParents(ctx)
	r.reportStalledQueues(ctx)
}

// reportStalledQueues logs the queues that hold waiting work with nothing
// processing it. Nothing is mutated: a stall is a property of the worker, not of
// the queued runs, so cancelling or retrying them would destroy real work to
// make a dashboard look better. The signal is the point — a queue that is
// claimed from normally drains on its own, so a report here means no worker is
// claiming, which used to be indistinguishable from a long queue and therefore
// went unreported.
//
// It logs the transition, not the state: the sweep runs every five minutes and a
// stopped worker stays stopped, so warning per sweep would write 288 lines a day
// per queue for one unchanged fact and bury the moment it started. A queue that
// leaves the stalled set is reported once as recovered, so the log has both
// edges.
func (r *StaleRunReaper) reportStalledQueues(ctx context.Context) {
	stalls, err := r.repo.StalledQueues(ctx, StalledQueueGrace)
	if err != nil {
		r.log.Warn("failed to list stalled agent queues",
			slog.String("error", err.Error()),
		)
		return
	}
	current := make(map[string]bool, len(stalls))
	for _, s := range stalls {
		key := s.ProjectID + "|" + s.Queue
		current[key] = true
		if r.stalledQueues[key] {
			continue
		}
		r.log.Warn("agent queue is stalled: work is waiting and nothing is processing it",
			slog.String("project_id", s.ProjectID),
			slog.String("queue", s.Queue),
			slog.Int("pending", s.Pending),
			slog.Int("oldest_pending_seconds", s.OldestPendingSeconds),
		)
	}
	for key := range r.stalledQueues {
		if current[key] {
			continue
		}
		projectID, queue, _ := strings.Cut(key, "|")
		r.log.Info("agent queue is no longer stalled",
			slog.String("project_id", projectID),
			slog.String("queue", queue),
		)
	}
	r.stalledQueues = current
}

// reapAwaitingChildParents resumes paused parents whose child run has already
// reached a terminal status without waking them (issue #1355).
//
// The child-completion wake lives in AgentExecutor.maybeWakeParent, which only
// runs when the child finalises through the executor's own success path. Every
// other route — a give-up in ReclaimInterruptedRuns, a cancel served by another
// instance, a run failed after its dispatch job was already retired, an inline
// child that returned an error — leaves the parent input-required for ever.
// ListAbandonedPausedWorkRuns deliberately spares a waiting reason, so nothing
// else resolves it and an object-driven parent keeps holding its item's claim.
//
// The resume claims the pause itself (Resume → ClaimPausedRunForResume), so a
// parent woken concurrently by the normal path is claimed by exactly one
// caller: the loser is a benign no-op, not a second turn. A parent that cannot
// be resumed stays paused and is retried on the next sweep.
func (r *StaleRunReaper) reapAwaitingChildParents(ctx context.Context) {
	if r.parentWaker == nil {
		return
	}
	candidates, err := r.repo.ListPausedAwaitingTerminalChildRuns(ctx, awaitingChildWakeupThreshold, 500)
	if err != nil {
		r.log.Warn("failed to list parents awaiting a terminal child run",
			slog.String("error", err.Error()),
		)
		return
	}
	for _, c := range candidates {
		parent, err := r.repo.FindRunByID(ctx, c.ParentRunID)
		if err != nil {
			r.log.Warn("failed to load parent run awaiting a terminal child",
				slog.String("parent_run_id", c.ParentRunID),
				slog.String("child_run_id", c.ChildRunID),
				slog.String("error", err.Error()),
			)
			continue
		}
		if parent == nil || parent.Status != RunStatusPaused {
			// Resumed (or cancelled) between the list and this read.
			continue
		}
		child, err := r.repo.FindRunByID(ctx, c.ChildRunID)
		if err != nil {
			r.log.Warn("failed to load child run that stranded its parent",
				slog.String("parent_run_id", c.ParentRunID),
				slog.String("child_run_id", c.ChildRunID),
				slog.String("error", err.Error()),
			)
			continue
		}
		if child == nil {
			// A row that no longer exists can never wake the parent. Surface it
			// as a failed child so the orchestration finishes rather than
			// parking the parent (and any work claim it holds) for ever.
			child = &AgentRun{
				ID:           c.ChildRunID,
				Status:       RunStatusError,
				ErrorMessage: strPtr("child run record no longer exists"),
			}
		}
		r.parentWaker.WakeAwaitingChildParent(parent, child)
		r.log.Info("resuming parent run parked on a terminal child run",
			slog.String("parent_run_id", parent.ID),
			slog.String("child_run_id", child.ID),
			slog.String("child_status", string(child.Status)),
		)
	}
}

// reapAbandonedPausedWorkRuns cancels paused work runs with nothing pending and
// blocks their work items when no human resumes them within the park threshold.
//
// A paused run is non-terminal by design and counts as live for its subject, so
// the dispatch reconciler skips the item and no error ever surfaces. Cancelling
// the run is what releases the claim. Blocking the item (the durable
// kb.work_blocks ledger, which preserves the workflow status) then keeps the
// reconciler from instantly re-dispatching a fresh run into the same exhausted
// budget, and gives the board a reason to show. A human unblock or retry clears
// the block and starts a new run.
//
// The cancel is guarded (CancelRunIfPaused): if a resume won the race between
// listing and this update, the run is no longer paused and is left alone.
func (r *StaleRunReaper) reapAbandonedPausedWorkRuns(ctx context.Context) {
	candidates, err := r.repo.ListAbandonedPausedWorkRuns(ctx, pausedWorkRunParkThreshold, 500)
	if err != nil {
		r.log.Warn("failed to list abandoned paused work runs",
			slog.String("error", err.Error()),
		)
		return
	}
	for _, c := range candidates {
		// Name the reason on the row as it is finalized (issue #1482): this is
		// the one writer that turns a paused, resumable run into a terminal
		// row, and a step-limit park must not end as a bare `cancelled`.
		cancelled, err := r.repo.CancelRunIfPausedWithReason(ctx, c.RunID, abandonedPausedWorkRunTerminalReason(c, pausedWorkRunParkThreshold), CancelledBy(abandonedPausedWorkRunCancelReason(c), ""))
		if err != nil {
			r.log.Warn("failed to cancel abandoned paused work run",
				slog.String("run_id", c.RunID),
				slog.String("canonical_id", c.SubjectObjectID),
				slog.String("error", err.Error()),
			)
			continue
		}
		if !cancelled {
			// A human resumed the pause between the list and the guarded update.
			continue
		}
		// Defensive: the query only lists runs with no pending question, but a
		// question must never outlive the run it belongs to.
		_ = r.repo.CancelPendingQuestionsForRun(ctx, c.RunID)

		// A second live run can exist only if the live-subject index is inert
		// (issue #992) or a dispatch raced the cancel. If one does, it owns the
		// item: blocking now would strand a run that is still working.
		otherLive, err := r.repo.HasLiveRunForSubject(ctx, c.SubjectObjectID)
		if err != nil {
			r.log.Warn("failed to check other live runs after reaping paused run",
				slog.String("run_id", c.RunID),
				slog.String("canonical_id", c.SubjectObjectID),
				slog.String("error", err.Error()),
			)
			continue
		}
		if otherLive {
			r.log.Info("cancelled abandoned paused work run but spared its item: another live run owns it",
				slog.String("run_id", c.RunID),
				slog.String("canonical_id", c.SubjectObjectID),
			)
			continue
		}

		reason := abandonedPausedWorkRunBlockReason(c, pausedWorkRunParkThreshold)
		block := &WorkBlock{
			CanonicalID: c.SubjectObjectID,
			ProjectID:   c.ProjectID,
			Reason:      reason,
			RunID:       &c.RunID,
		}
		// Classify a step-budget park so the reconciler can tell it apart from a
		// poison item: a run that stopped at its step budget is auto-recoverable
		// (a fresh run with a new budget and a continuation note), while a human
		// or deterministic block is not (issue #993 follow-up).
		if c.PauseReason == string(SuspendReasonStepLimit) {
			class := string(FailureClassStepLimit)
			block.FailureClass = &class
		}
		if err := r.repo.UpsertWorkBlock(ctx, block); err != nil {
			r.log.Warn("failed to block work item after reaping paused run",
				slog.String("run_id", c.RunID),
				slog.String("canonical_id", c.SubjectObjectID),
				slog.String("error", err.Error()),
			)
			continue
		}
		// Write the class on the run too, not only on the block: one query on
		// the run the board displays must answer why the item stopped.
		if c.PauseReason == string(SuspendReasonStepLimit) {
			_ = r.repo.SetRunFailureClass(ctx, c.RunID, FailureClassStepLimit)
		}
		r.log.Warn("cancelled abandoned paused work run and blocked its work item",
			slog.String("run_id", c.RunID),
			slog.String("canonical_id", c.SubjectObjectID),
			slog.Int("step_count", c.StepCount),
			slog.String("pause_reason", c.PauseReason),
		)
	}
}
