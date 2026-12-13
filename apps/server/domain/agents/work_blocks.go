package agents

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/tasks"
)

// WorkBlock is the durable blocked state for a work item. It is keyed by the
// object's stable canonical id (the physical graph row changes per version) and
// suppresses dispatch, claim, and reconciliation while present. The workflow
// status is untouched.
// Table: kb.work_blocks
type WorkBlock struct {
	bun.BaseModel `bun:"table:kb.work_blocks,alias:wb"`

	CanonicalID  string  `bun:"canonical_id,pk,type:uuid" json:"canonicalId"`
	ProjectID    string  `bun:"project_id,type:uuid,notnull" json:"projectId"`
	Reason       string  `bun:"reason,notnull" json:"reason"`
	FailureClass *string `bun:"failure_class" json:"failureClass,omitempty"`
	// HeadSHA is the subject head a run-scoped block describes. It is empty for
	// a deliberate item-level stop (a human unblock/cancel, a deterministic
	// poison). The reconciler ignores a run-scoped block whose head is not the
	// subject's live head: a new head is new work (#1822).
	HeadSHA   *string   `bun:"head_sha" json:"headSha,omitempty"`
	BlockedAt time.Time `bun:"blocked_at,notnull" json:"blockedAt"`
	BlockedBy *string   `bun:"blocked_by" json:"blockedBy,omitempty"`
	Note      *string   `bun:"note" json:"note,omitempty"`
	RunID     *string   `bun:"run_id,type:uuid" json:"runId,omitempty"`
	CreatedAt time.Time `bun:"created_at,notnull" json:"createdAt"`
	UpdatedAt time.Time `bun:"updated_at,notnull" json:"updatedAt"`
}

// UpsertWorkBlock records (or refreshes) a block row.
func (r *Repository) UpsertWorkBlock(ctx context.Context, b *WorkBlock) error {
	_, err := r.upsertWorkBlockReportInserted(ctx, b)
	return err
}

// upsertWorkBlockReportInserted performs the work-block upsert and reports
// whether this call created the row (true) or refreshed an existing one
// (false). Callers that own a one-shot side effect (the budget park's
// escalation task) use the flag instead of reading first and writing second,
// so two concurrent deliveries for one item cannot both mint the side effect.
func (r *Repository) upsertWorkBlockReportInserted(ctx context.Context, b *WorkBlock) (bool, error) {
	now := time.Now()
	if b.BlockedAt.IsZero() {
		b.BlockedAt = now
	}
	var inserted bool
	err := r.db.NewRaw(`
		INSERT INTO kb.work_blocks
			(canonical_id, project_id, reason, failure_class, head_sha, blocked_at, blocked_by, note, run_id, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?, ?, ?, ?, ?, ?, ?::uuid, ?, ?)
		ON CONFLICT (canonical_id) DO UPDATE SET
			project_id = EXCLUDED.project_id,
			reason = EXCLUDED.reason,
			failure_class = EXCLUDED.failure_class,
			head_sha = EXCLUDED.head_sha,
			blocked_at = EXCLUDED.blocked_at,
			blocked_by = EXCLUDED.blocked_by,
			note = EXCLUDED.note,
			run_id = EXCLUDED.run_id,
			updated_at = EXCLUDED.updated_at
		RETURNING (xmax = 0)`,
		b.CanonicalID, b.ProjectID, b.Reason, b.FailureClass, b.HeadSHA, b.BlockedAt, b.BlockedBy, b.Note, b.RunID, now, now,
	).Scan(ctx, &inserted)
	return inserted, err
}

// ReapOrphanedWorkBlocks deletes block rows whose canonical identity no longer
// has a live HEAD object. It returns how many rows it removed.
//
// The block is keyed by canonical_id and suppresses dispatch for the HEAD of
// that identity. Once every version is superseded by a tombstone (or the chain
// has no live HEAD at all), there is no live subject for the block to suppress,
// so nothing in the system can observe or clear it: the reconciler only lists
// live main-graph HEADs (ListWorkObjectsByStatus), the board projects the HEAD,
// and the step-limit derivation has no run to judge. Without this sweep such
// rows accumulate silently and over-report "parked" items forever (prod #1253).
//
// A HEAD on any branch counts as live: a branch copy shares the canonical id,
// and a merge can bring the object back onto the main graph, so its park must
// survive. The delete therefore removes only identities that are gone in every
// live form — the class of row the delete is meant to close.
func (r *Repository) ReapOrphanedWorkBlocks(ctx context.Context) (int, error) {
	if r == nil {
		return 0, nil
	}
	res, err := r.db.NewRaw(`
		DELETE FROM kb.work_blocks wb
		 WHERE NOT EXISTS (
		       SELECT 1
		         FROM kb.graph_objects go
		        WHERE go.canonical_id = wb.canonical_id
		          AND go.supersedes_id IS NULL
		          AND go.deleted_at IS NULL)`,
	).Exec(ctx)
	if err != nil {
		return 0, fmt.Errorf("reap orphaned work blocks: %w", err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// ClearWorkBlock removes the block row. It returns whether a row existed.
func (r *Repository) ClearWorkBlock(ctx context.Context, canonicalID string) (bool, error) {
	res, err := r.db.NewDelete().
		Model((*WorkBlock)(nil)).
		Where("canonical_id = ?", canonicalID).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ClearWorkBlockForHead removes the block row only while its recorded head is
// still headSHA. It returns whether a row was deleted.
//
// The reconciler reads a block, judges it stale for the subject's live head,
// and then clears it. Deleting by canonical id alone races with a run for the
// new head that writes a fresh block between the read and the delete: the fresh
// park would be discarded and a run enqueued against it. Matching the stale head
// makes the compare-and-delete keep "a failed clear leaves the item parked"
// true (#1822 review).
func (r *Repository) ClearWorkBlockForHead(ctx context.Context, canonicalID, headSHA string) (bool, error) {
	res, err := r.db.NewDelete().
		Model((*WorkBlock)(nil)).
		Where("canonical_id = ?", canonicalID).
		Where("head_sha = ?", headSHA).
		Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// CountStepLimitExhaustions returns how many runs on this subject have stopped
// at their step budget. The reconciler bounds automatic resumption with it: the
// first exhaustions are a dead or over-long run (not a failed item) and get a
// fresh dispatch, while a repeated exhaustion is a signal for a human rather
// than another run.
//
// A stop counts when the run persisted the step-limit marker OR consumed its
// whole budget: the marker is derived data that an older binary never wrote, and
// recognising only the marker is what left the pre-#1189 parks unresumable. A
// run that finished successfully is never a stop, even if it used its last step.
func (r *Repository) CountStepLimitExhaustions(ctx context.Context, subjectObjectID string) (int, error) {
	if r == nil || subjectObjectID == "" {
		return 0, nil
	}
	var n int
	err := r.db.NewRaw(`
		SELECT count(*)
		  FROM kb.agent_runs
		 WHERE subject_object_id = ?
		   AND status <> ?
		   AND (COALESCE(suspend_context->>'reason', '') = ?
		        OR (max_steps IS NOT NULL AND max_steps > 0 AND step_count >= max_steps))`,
		subjectObjectID, string(RunStatusSuccess), string(SuspendReasonStepLimit),
	).Scan(ctx, &n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

// RunExhaustedStepBudget reports whether a run stopped at its step budget,
// either because it persisted the step-limit suspend marker or because it
// consumed its whole configured budget. The second test is what lets a block
// written before the failure class existed be recognised: the class is derived
// data, the run is the record.
func (r *Repository) RunExhaustedStepBudget(ctx context.Context, runID string) (bool, error) {
	if r == nil || runID == "" {
		return false, nil
	}
	var exhausted bool
	err := r.db.NewRaw(`
		SELECT status <> ?
		   AND (COALESCE(suspend_context->>'reason', '') = ?
		        OR (max_steps IS NOT NULL AND max_steps > 0 AND step_count >= max_steps))
		  FROM kb.agent_runs
		 WHERE id = ?::uuid`,
		string(RunStatusSuccess), string(SuspendReasonStepLimit), runID,
	).Scan(ctx, &exhausted)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return exhausted, nil
}

// ClassifyWorkBlockStepLimit records the step-limit class on a block that was
// written without it, so the reconciler derives the verdict once rather than on
// every pass. It never overwrites a class another writer recorded: a budget or
// protocol block keeps its own meaning.
//
// It reports whether this call is the one that recorded the class. A false
// return with a nil error means the row was already classed — by a writer that
// won the race, or by an earlier pass — and the caller must honour that class
// rather than the verdict it derived from its own stale read. (A nil repository
// or an empty id also returns false, so callers treat "false" as "this call did
// not decide the class", never as proof of what the class is.)
func (r *Repository) ClassifyWorkBlockStepLimit(ctx context.Context, canonicalID string) (bool, error) {
	if r == nil || canonicalID == "" {
		return false, nil
	}
	res, err := r.db.NewRaw(`
		UPDATE kb.work_blocks
		   SET failure_class = ?,
		       updated_at = ?
		 WHERE canonical_id = ?::uuid
		   AND failure_class IS NULL`,
		string(FailureClassStepLimit), time.Now(), canonicalID,
	).Exec(ctx)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// GetWorkBlock returns the block row, or nil when not blocked.
func (r *Repository) GetWorkBlock(ctx context.Context, canonicalID string) (*WorkBlock, error) {
	var b WorkBlock
	err := r.db.NewSelect().
		Model(&b).
		Where("canonical_id = ?", canonicalID).
		Scan(ctx)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &b, nil
}

// IsWorkBlocked reports whether the item has a block row.
func (r *Repository) IsWorkBlocked(ctx context.Context, canonicalID string) (bool, error) {
	exists, err := r.db.NewSelect().
		Model((*WorkBlock)(nil)).
		Where("canonical_id = ?", canonicalID).
		Exists(ctx)
	if err != nil {
		return false, err
	}
	return exists, nil
}

// budgetParkBlockedBy is the blocked_by marker for a durable park recorded by
// the enqueue-time spending gate.
const budgetParkBlockedBy = "budget-gate"

// WorkBudgetParkedEvent describes a work dispatch the project spending gate
// refused before a run or job row could be created. Listeners use it to publish
// a caller-visible state (for example a head-bound review check) instead of
// leaving an in-progress check waiting for a run that was never scheduled.
type WorkBudgetParkedEvent struct {
	ProjectID   string
	CanonicalID string
	ObjectType  string
	AgentID     string
	AgentName   string
	Reason      string
	Head        *graph.WorkObjectHead
}

// WorkBudgetParkListener observes an enqueue-time budget refusal. It runs on the
// dispatch path, so implementations must be quick and must not fail the park.
type WorkBudgetParkListener func(ctx context.Context, ev WorkBudgetParkedEvent)

// AddWorkBudgetParkListener registers a listener for budget-parked dispatches.
// Registered once at construction by the sources module; nil-safe.
func (r *Repository) AddWorkBudgetParkListener(fn WorkBudgetParkListener) {
	if r == nil || fn == nil {
		return
	}
	r.workBudgetParkMu.Lock()
	defer r.workBudgetParkMu.Unlock()
	r.workBudgetParkListeners = append(r.workBudgetParkListeners, fn)
}

// NotifyWorkBudgetParked fans a budget-park event out to every listener. A
// listener panic must not take down the triggering dispatch goroutine, and a
// listener error is that listener's responsibility to log.
func (r *Repository) NotifyWorkBudgetParked(ctx context.Context, ev WorkBudgetParkedEvent) {
	if r == nil {
		return
	}
	r.workBudgetParkMu.RLock()
	listeners := append([]WorkBudgetParkListener(nil), r.workBudgetParkListeners...)
	r.workBudgetParkMu.RUnlock()
	for _, fn := range listeners {
		func() {
			defer func() { _ = recover() }()
			fn(ctx, ev)
		}()
	}
}

// ParkWorkItemForBudget records the durable parked state for an item whose
// dispatch the spending gate refused. The block is the stop condition for the
// reconciler: while it is present the item is neither claimed nor re-enqueued,
// so a capped project stops logging a refusal per tick. The state is
// recoverable: when the cap is raised or the window reset the reconciler
// clears a budget block, and a human can always unblock or retry the item.
//
// A dead-letter task is created only for the first park; refreshing an existing
// block (a duplicate delivery) must not pile up duplicate escalations.
func (r *Repository) ParkWorkItemForBudget(ctx context.Context, projectID, canonicalID, reason string) error {
	if r == nil || canonicalID == "" {
		return nil
	}
	class := string(FailureClassBudget)
	blockedBy := budgetParkBlockedBy
	// The insert reports whether this call created the block. Only the creator
	// escalates, so a duplicate or concurrent delivery for the same item cannot
	// pile up duplicate work-escalation tasks.
	inserted, err := r.upsertWorkBlockReportInserted(ctx, &WorkBlock{
		CanonicalID:  canonicalID,
		ProjectID:    projectID,
		Reason:       reason,
		FailureClass: &class,
		BlockedBy:    &blockedBy,
	})
	if err != nil {
		return err
	}
	if !inserted {
		return nil
	}
	// The run the board displays must carry the class too: the block row alone
	// is not what the work-item projection reads.
	_ = r.SetLatestSubjectRunFailureClass(ctx, canonicalID, FailureClassBudget)
	desc := fmt.Sprintf("class=%s: %s", FailureClassBudget, reason)
	sourceType := "work_object"
	_, err = r.CreateWorkTask(ctx, &tasks.Task{
		ProjectID:   projectID,
		Title:       "Work item parked (budget)",
		Description: &desc,
		Type:        "work-escalation",
		Status:      "pending",
		SourceType:  &sourceType,
		SourceID:    &canonicalID,
	})
	return err
}

// EscalateStepLimitExhausted makes an exhausted step-limit park terminal for
// the reconciler and mints exactly one human escalation task. Past
// stepLimitAutoResumeLimit the item must be discoverable without someone
// watching the board, exactly like a budget park (#1189 follow-up).
//
// The marker update is the single-writer gate: concurrent reconcilers race on
// it and only the one whose UPDATE changes the row creates the task. A later
// pass sees the marker and skips both the count query and the escalation, so a
// permanently parked item costs nothing per minute.
func (r *Repository) EscalateStepLimitExhausted(ctx context.Context, projectID, canonicalID string, exhaustions int) error {
	if r == nil || canonicalID == "" {
		return nil
	}
	marker := stepLimitExhaustedBlockedBy
	res, err := r.db.NewRaw(`
		UPDATE kb.work_blocks
		   SET blocked_by = ?, updated_at = ?
		 WHERE canonical_id = ?::uuid
		   AND failure_class = ?
		   AND blocked_by IS DISTINCT FROM ?`,
		marker, time.Now(), canonicalID, string(FailureClassStepLimit), marker,
	).Exec(ctx)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		// Another reconciler already escalated this park (or it is no longer a
		// step-limit block): do not mint a duplicate.
		return nil
	}
	desc := fmt.Sprintf(
		"class=%s: automatic resume budget exhausted after %d step-limit stops. The item is still blocked; unblock or retry it to continue, and raise max_steps on the owning agent definition if the work does not fit its budget.",
		FailureClassStepLimit, exhaustions,
	)
	sourceType := "work_object"
	_, err = r.CreateWorkTask(ctx, &tasks.Task{
		ProjectID:   projectID,
		Title:       "Work item parked (step limit)",
		Description: &desc,
		Type:        "work-escalation",
		Status:      "pending",
		SourceType:  &sourceType,
		SourceID:    &canonicalID,
	})
	return err
}

// headScopedFailureClass reports whether a block of this class describes one run
// against one head rather than a deliberate stop on the item. Only these blocks
// are stamped with the head they were written against, and only these are
// ignored once the subject's head moves: a new head is new work (#1822).
func headScopedFailureClass(class FailureClass) bool {
	switch class {
	case FailureClassProtocol, FailureClassNoArtifact, FailureClassRetryable, FailureClassTimeout, FailureClassStepWatchdog:
		return true
	default:
		return false
	}
}

// workObjectHeadSHA returns the head SHA a subject work object carries, or "".
// Only source-mirrored objects (a GitHubReviewLane, a pull request) carry one.
func workObjectHeadSHA(h *graph.WorkObjectHead) string {
	if h == nil || h.Properties == nil {
		return ""
	}
	sha, _ := h.Properties["head_sha"].(string)
	return strings.TrimSpace(sha)
}

// blockAppliesToHead reports whether a durable block still describes the head
// being enqueued. A block with no recorded head (a human unblock/cancel, a
// deterministic poison) or a subject with no head (an issue) applies to every
// head; a block recorded against a different head does not.
func blockAppliesToHead(block *WorkBlock, h *graph.WorkObjectHead) bool {
	if block == nil || block.HeadSHA == nil {
		return true
	}
	blockHead := strings.TrimSpace(*block.HeadSHA)
	if blockHead == "" {
		return true
	}
	headSHA := workObjectHeadSHA(h)
	return headSHA == "" || blockHead == headSHA
}

// UpsertWorkBlockForHead records a block and, for a run-scoped failure class,
// stamps the subject head it describes. The stamp is what lets the reconciler
// distinguish a park that outlived its head from one still in force (#1822):
// the block row is keyed on the canonical id, so without it a new head inherits
// the previous head's park forever.
func (r *Repository) UpsertWorkBlockForHead(ctx context.Context, b *WorkBlock, head *graph.WorkObjectHead) error {
	if b == nil {
		return nil
	}
	if b.HeadSHA == nil && b.FailureClass != nil && headScopedFailureClass(FailureClass(*b.FailureClass)) {
		if sha := workObjectHeadSHA(head); sha != "" {
			b.HeadSHA = &sha
		}
	}
	return r.UpsertWorkBlock(ctx, b)
}

// WorkBlockedEvent describes a work item that just acquired a durable block.
// Listeners use it to publish a caller-visible cause (for example the
// head-bound `reviewed` check on a parked review lane) instead of leaving the
// item invisible outside the database (#1822).
type WorkBlockedEvent struct {
	ProjectID    string
	CanonicalID  string
	ObjectType   string
	Reason       string
	FailureClass string
	Head         *graph.WorkObjectHead
}

// WorkBlockedListener observes a newly recorded durable block. It runs on the
// run-finalization path, so implementations must be quick and must not fail the
// block.
type WorkBlockedListener func(ctx context.Context, ev WorkBlockedEvent)

// AddWorkBlockedListener registers a listener for newly recorded work blocks.
// Registered once at construction by the sources module; nil-safe.
func (r *Repository) AddWorkBlockedListener(fn WorkBlockedListener) {
	if r == nil || fn == nil {
		return
	}
	r.workBlockMu.Lock()
	defer r.workBlockMu.Unlock()
	r.workBlockListeners = append(r.workBlockListeners, fn)
}

// NotifyWorkBlocked fans a block event out to every listener. A listener panic
// must not take down the run-finalization goroutine.
func (r *Repository) NotifyWorkBlocked(ctx context.Context, b *WorkBlock, head *graph.WorkObjectHead) {
	if r == nil || b == nil {
		return
	}
	ev := WorkBlockedEvent{
		ProjectID:   b.ProjectID,
		CanonicalID: b.CanonicalID,
		Reason:      b.Reason,
		Head:        head,
	}
	if b.FailureClass != nil {
		ev.FailureClass = *b.FailureClass
	}
	if head != nil {
		ev.ObjectType = head.Type
	}
	r.workBlockMu.RLock()
	listeners := append([]WorkBlockedListener(nil), r.workBlockListeners...)
	r.workBlockMu.RUnlock()
	for _, fn := range listeners {
		func() {
			defer func() { _ = recover() }()
			fn(ctx, ev)
		}()
	}
}
