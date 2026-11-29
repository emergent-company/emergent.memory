package agents

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrQueueNotEmpty is returned when deleting a queue that still has pending or
// processing jobs.
var ErrQueueNotEmpty = errors.New("agent queue has pending or processing jobs")

// ErrQueueNotFound is returned when a queue does not exist for the project.
var ErrQueueNotFound = errors.New("agent queue not found")

// EnsureDefaultQueue creates the project's default queue if it does not exist.
func (r *Repository) EnsureDefaultQueue(ctx context.Context, projectID string) error {
	q := &AgentQueue{
		ProjectID:   projectID,
		Name:        DefaultQueueName,
		DisplayName: "Default",
		Description: "Default agent work queue",
		Concurrency: 5,
		Priority:    DefaultQueuePriority,
		Enabled:     true,
	}
	if _, err := r.db.NewInsert().Model(q).
		On("CONFLICT (project_id, name) DO NOTHING").
		Exec(ctx); err != nil {
		return fmt.Errorf("ensure default queue: %w", err)
	}
	return nil
}

// EnsureDefaultQueues creates a default queue for every project that lacks one.
// Idempotent; safe to run periodically from the worker supervisor so projects
// created after the migration still have a routable default queue.
func (r *Repository) EnsureDefaultQueues(ctx context.Context) error {
	if _, err := r.db.NewRaw(`
		INSERT INTO kb.agent_queues (project_id, name, display_name, description, concurrency, priority, enabled)
		SELECT p.id, 'default', 'Default', 'Default agent work queue', 5, 100, TRUE
		FROM kb.projects p
		ON CONFLICT (project_id, name) DO NOTHING`).Exec(ctx); err != nil {
		return fmt.Errorf("ensure default queues: %w", err)
	}
	return nil
}

// ListEnabledQueues returns all enabled queues across projects for the worker
// supervisor to size its per-queue worker sets.
func (r *Repository) ListEnabledQueues(ctx context.Context) ([]AgentQueue, error) {
	var queues []AgentQueue
	if err := r.db.NewSelect().Model(&queues).
		Where("aq.enabled = true").
		Scan(ctx); err != nil {
		return nil, fmt.Errorf("list enabled queues: %w", err)
	}
	return queues, nil
}

// ListQueues returns a project's queues with live pending/processing depth.
func (r *Repository) ListQueues(ctx context.Context, projectID string) ([]AgentQueue, error) {
	var queues []AgentQueue
	if err := r.db.NewSelect().Model(&queues).
		Where("aq.project_id = ?", projectID).
		OrderExpr("aq.name ASC").
		Scan(ctx); err != nil {
		return nil, fmt.Errorf("list agent queues: %w", err)
	}
	depths, err := r.queueDepths(ctx, projectID)
	if err != nil {
		return nil, err
	}
	for i := range queues {
		if d, ok := depths[queues[i].Name]; ok {
			queues[i].Pending = d.pending
			queues[i].Processing = d.processing
			queues[i].OldestPendingSeconds = d.oldestPendingSeconds
			queues[i].Stalled = d.stalled
		}
	}
	return queues, nil
}

// GetQueue returns a single queue by project and name.
func (r *Repository) GetQueue(ctx context.Context, projectID, name string) (*AgentQueue, error) {
	q := new(AgentQueue)
	err := r.db.NewSelect().Model(q).
		Where("aq.project_id = ?", projectID).
		Where("aq.name = ?", name).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrQueueNotFound
		}
		return nil, fmt.Errorf("get agent queue: %w", err)
	}
	return q, nil
}

// UpsertQueue inserts or updates a queue by (project_id, name).
func (r *Repository) UpsertQueue(ctx context.Context, q *AgentQueue) error {
	q.UpdatedAt = time.Now()
	if _, err := r.db.NewInsert().Model(q).
		On(`CONFLICT (project_id, name) DO UPDATE SET
			display_name = EXCLUDED.display_name,
			description  = EXCLUDED.description,
			concurrency  = EXCLUDED.concurrency,
			priority     = EXCLUDED.priority,
			enabled      = EXCLUDED.enabled,
			updated_at   = now()`).
		Exec(ctx); err != nil {
		return fmt.Errorf("upsert agent queue: %w", err)
	}
	return nil
}

// UpdateQueue updates a queue's mutable fields.
func (r *Repository) UpdateQueue(ctx context.Context, q *AgentQueue) error {
	q.UpdatedAt = time.Now()
	res, err := r.db.NewUpdate().Model(q).
		Column("display_name", "description", "concurrency", "priority", "enabled", "updated_at").
		WherePK().
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("update agent queue: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrQueueNotFound
	}
	return nil
}

// DeleteQueue removes a queue that has no pending or processing jobs.
func (r *Repository) DeleteQueue(ctx context.Context, projectID, name string) error {
	pending, processing, err := r.CountQueueJobs(ctx, projectID, name)
	if err != nil {
		return err
	}
	if pending+processing > 0 {
		return ErrQueueNotEmpty
	}
	res, err := r.db.NewDelete().Model((*AgentQueue)(nil)).
		Where("project_id = ?", projectID).
		Where("name = ?", name).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("delete agent queue: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrQueueNotFound
	}
	return nil
}

// CountQueueJobs returns the pending and processing job counts for a queue.
func (r *Repository) CountQueueJobs(ctx context.Context, projectID, name string) (pending, processing int, err error) {
	depths, err := r.queueDepths(ctx, projectID)
	if err != nil {
		return 0, 0, err
	}
	d := depths[name]
	return d.pending, d.processing, nil
}

// StalledQueueGrace is the wait after which a queue holding pending work with no
// job processing is reported as stalled. It is a flap guard, not a budget: a
// worker claims the next job within a second of the previous run ending, so the
// window only has to be longer than the gap between a run ending and its
// successor being claimed.
//
// One definition serves both readers — the reaper's sweep (which logs) and the
// board's queue readout (which renders a warning) — because two definitions
// disagreeing is how a board says "stalled" while the log says nothing.
const StalledQueueGrace = 3 * time.Minute

type queueDepth struct {
	pending    int
	processing int
	// oldestPendingSeconds is how long the longest-waiting pending job has
	// waited. Depth alone cannot separate a queue draining a backlog from one
	// nothing is claiming; the age of the oldest waiter can.
	oldestPendingSeconds int
	// stalled is true when work is due and nothing is processing it: pending
	// jobs whose next_run_at has passed the grace, no job in processing, and a
	// queue that exists and is enabled. A retry in backoff is not stalled (no
	// worker should claim it yet) and neither is a queue an operator disabled
	// (the backlog is expected to wait).
	stalled bool
}

func (r *Repository) queueDepths(ctx context.Context, projectID string) (map[string]queueDepth, error) {
	type row struct {
		Queue                string `bun:"queue"`
		Pending              int    `bun:"pending"`
		Processing           int    `bun:"processing"`
		OldestPendingSeconds int    `bun:"oldest_pending_seconds"`
		OldestReadySeconds   int    `bun:"oldest_ready_seconds"`
		QueueEnabled         bool   `bun:"queue_enabled"`
	}
	var rows []row
	// The scan is deliberately limited to live jobs (pending / processing). It
	// renders on every board frame, and the live set is bounded by the one-live-
	// job-per-run index (00312) however large the job history grows. Liveness
	// ("has this queue completed anything lately") is not derived here: the
	// stalled-queue sweep answers the actionable half of it — work waiting with
	// nothing processing — without reading history on a render path.
	//
	// Two ages are read, and they answer different questions. `created_at` is how
	// long the work has waited (what the board prints). `next_run_at` is when the
	// work became claimable, which is what decides a stall: a job requeued with
	// exponential backoff keeps its `created_at` but carries a future
	// `next_run_at`, so a queue holding only a retry is not a queue nothing
	// claims. The left join is the queue row, because a disabled queue is
	// operator intent: its backlog is expected to wait (the worker only polls
	// enabled rows) and must not be reported as a dead consumer.
	if err := r.db.NewRaw(`
		SELECT arj.queue AS queue,
		       COUNT(*) FILTER (WHERE arj.status = 'pending')    AS pending,
		       COUNT(*) FILTER (WHERE arj.status = 'processing') AS processing,
		       COALESCE(EXTRACT(EPOCH FROM (
		           now() - MIN(arj.created_at) FILTER (WHERE arj.status = 'pending')
		       ))::int, 0) AS oldest_pending_seconds,
		       COALESCE(EXTRACT(EPOCH FROM (
		           now() - MIN(arj.next_run_at) FILTER (WHERE arj.status = 'pending')
		       ))::int, 0) AS oldest_ready_seconds,
		       COALESCE(bool_or(aq.enabled), false) AS queue_enabled
		FROM kb.agent_run_jobs arj
		JOIN kb.agent_runs ar ON ar.id = arj.run_id
		JOIN kb.agents a ON a.id = ar.agent_id
		LEFT JOIN kb.agent_queues aq ON aq.project_id = a.project_id AND aq.name = arj.queue
		WHERE a.project_id = ?
		  AND arj.status IN ('pending', 'processing')
		GROUP BY arj.queue`, projectID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("queue depths: %w", err)
	}
	m := make(map[string]queueDepth, len(rows))
	for _, rw := range rows {
		m[rw.Queue] = queueDepth{
			pending:              rw.Pending,
			processing:           rw.Processing,
			oldestPendingSeconds: rw.OldestPendingSeconds,
			stalled: rw.Pending > 0 && rw.Processing == 0 && rw.QueueEnabled &&
				rw.OldestReadySeconds > int(StalledQueueGrace.Seconds()),
		}
	}
	return m, nil
}

// AgentQueueStall is a queue whose work is waiting with nothing processing it:
// the starvation shape, across every project. It is what a queue looks like when
// the worker that claims from it is not running — the state that reads on a
// board as "the agent never picks anything up" and, before this, as a work item
// that hangs with no error and no log line.
type AgentQueueStall struct {
	ProjectID            string `json:"projectId" bun:"project_id"`
	Queue                string `json:"queue" bun:"queue"`
	Pending              int    `json:"pending" bun:"pending"`
	OldestPendingSeconds int    `json:"oldestPendingSeconds" bun:"oldest_pending_seconds"`
}

// StalledQueues lists the queues that hold waiting work with no job in
// processing and whose oldest claimable job has passed grace.
//
// The test is structural rather than a tuned budget: a healthy queue drains
// because a worker claims the next job the moment a run ends, so waiting work
// with nothing processing means no claimer, whatever the queue's normal
// throughput. The grace window only absorbs the sub-second gap between one run
// finishing and the worker claiming the next.
//
// Three shapes are excluded because reporting them would be false: a retry in
// backoff (its `next_run_at` is in the future, so no worker should claim it yet
// — `created_at` would call it stalled for the whole backoff), a disabled queue
// (an operator's reversible intent; the worker only polls enabled rows and the
// backlog is expected to wait), and a job whose queue row is gone (already the
// undispatchable sweep's business, not a dead consumer's).
//
// It reads live jobs only, so it stays cheap enough to run on every reaper
// sweep regardless of how much job history a project has accumulated.
func (r *Repository) StalledQueues(ctx context.Context, grace time.Duration) ([]AgentQueueStall, error) {
	out := make([]AgentQueueStall, 0)
	err := r.db.NewRaw(`
		SELECT a.project_id::text AS project_id,
		       arj.queue AS queue,
		       COUNT(*) FILTER (WHERE arj.status = 'pending') AS pending,
		       EXTRACT(EPOCH FROM (
		           now() - MIN(arj.created_at) FILTER (WHERE arj.status = 'pending')
		       ))::int AS oldest_pending_seconds
		  FROM kb.agent_run_jobs arj
		  JOIN kb.agent_runs ar ON ar.id = arj.run_id
		  JOIN kb.agents a ON a.id = ar.agent_id
		  JOIN kb.agent_queues aq ON aq.project_id = a.project_id AND aq.name = arj.queue
		 WHERE arj.status IN ('pending', 'processing')
		   AND aq.enabled
		 GROUP BY a.project_id, arj.queue
		HAVING COUNT(*) FILTER (WHERE arj.status = 'pending') > 0
		   AND COUNT(*) FILTER (WHERE arj.status = 'processing') = 0
		   AND MIN(arj.next_run_at) FILTER (WHERE arj.status = 'pending') < now() - make_interval(secs => ?)`,
		grace.Seconds(),
	).Scan(ctx, &out)
	if err != nil {
		return nil, fmt.Errorf("stalled queues: %w", err)
	}
	return out, nil
}

// resolveAgentRouting resolves the project, dispatch queue, and priority for an
// agent, preferring an explicit override, then the runtime agent's config, then
// the definition's binding, then the default queue. The project scopes the
// queue so claims never cross project boundaries.
func (r *Repository) resolveAgentRouting(ctx context.Context, agentID, override string, priority int) (projectID, queue string, prio int) {
	queue = override
	if agent, err := r.FindByID(ctx, agentID, nil); err == nil && agent != nil {
		projectID = agent.ProjectID
		if queue == "" {
			if v, ok := agent.Config["queue"].(string); ok && v != "" {
				queue = v
			} else if def, _ := r.ResolveDefinitionForAgent(ctx, agent); def != nil && def.DefaultQueue != "" {
				queue = def.DefaultQueue
			}
		}
	}
	if queue == "" {
		queue = DefaultQueueName
	}
	prio = priority
	if prio == 0 {
		prio = DefaultQueuePriority
	}
	return projectID, queue, prio
}
