package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/pipeline"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// BranchRowGCTask deletes the graph rows left behind by closed (merged)
// extraction branches once they are past the project's retention window.
//
// When an extraction branch merges, its content is written onto the main graph
// (the target objects carry the merged content; the source head rows are
// stamped with merged_to_canonical_id to record the merge). The source branch's
// own object rows — and the relationships between them — are never cleaned up,
// so every closed branch leaves ~15-24 redundant head rows plus their edges and
// history on the branch forever. This sweep is the consumer of the policy field
// merge.branch_retention_days: once a closed branch is older than retention, and
// every live head row on it is merged (so nothing on the branch is data that is
// missing from main), the branch's rows are deleted.
//
// It is deliberately conservative: if any live head row has no
// merged_to_canonical_id (an unmerged residue that exists only on the branch),
// the whole branch is skipped — the sweep never deletes data that is not already
// on main.
type BranchRowGCTask struct {
	db        *bun.DB
	log       *slog.Logger
	batchSize int

	// notifications is optional: when set, the branch's review-ready rows are
	// resolved in the same transaction that removes it. Merge already resolves
	// them, so this is defense in depth for a row re-raised after the merge or
	// left by an older release — the same hole that left 405 rows pointing at
	// branches that no longer existed.
	notifications branchNotificationResolver
}

// branchNotificationResolver clears the action-required rows a branch raised.
// Satisfied by *notifications.Service; optional so the task still runs without
// the notifications domain (tests, CLI wiring).
type branchNotificationResolver interface {
	ResolveByBranchTx(ctx context.Context, db bun.IDB, projectID, branchID string) error
}

// defaultBranchRowGCRetentionDays is the fallback retention used when a
// project's resolved policy leaves merge.branch_retention_days unset (<= 0) or
// the policy cannot be read. It mirrors pipeline's suggest() baseline.
const defaultBranchRowGCRetentionDays = 7

// defaultBranchRowGCBatchSize bounds the burst a first run over a large backlog
// of closed branches creates.
const defaultBranchRowGCBatchSize = 100

// branchRowGCLockKey is a stable, arbitrary Postgres session-level advisory-lock
// key so concurrent sweepers (several server replicas share one database)
// cannot both act on the same branch set.
const branchRowGCLockKey int64 = 0x6272616e63686763 // "branchgc"

// NewBranchRowGCTask creates the sweep. A non-positive batchSize falls back to
// the default.
func NewBranchRowGCTask(db *bun.DB, log *slog.Logger, batchSize int) *BranchRowGCTask {
	if batchSize <= 0 {
		batchSize = defaultBranchRowGCBatchSize
	}
	return &BranchRowGCTask{
		db:        db,
		log:       log.With(logger.Scope("scheduler.branch_row_gc")),
		batchSize: batchSize,
	}
}

// branchRowGCCandidate is one closed extraction branch the sweep selected.
type branchRowGCCandidate struct {
	BranchID  uuid.UUID `bun:"id"`
	ProjectID uuid.UUID `bun:"project_id"`
	MergedAt  time.Time `bun:"merged_at"`
}

// branchRowGCQuery selects a bounded FIFO batch of closed extraction branches
// that are already past their project's retention window, oldest merge first.
//
// The retention window is per-project. A project's policy is always stored fully
// resolved (pipeline.ParseComplete rejects a sparse write, and an empty policy
// resolves to the mode's preset), so the window can be read straight from the
// policy JSONB with the same fallback the Go resolver applies: unset, an empty
// policy, or an explicit 0 all mean the default. The default is a query
// parameter so this filter can never drift from defaultBranchRowGCRetentionDays.
//
// Applying retention in the SQL matters for correctness of the batch, not just
// speed: the candidates are ordered oldest-merge-first and `LIMIT`ed, so with
// the filter in Go a project with a long retention (up to 365 days) would sit at
// the head of every batch, be skipped each time, and starve younger but
// already-eligible branches from other projects indefinitely.
//
// Selection is still a plain read — each branch is re-checked (and the retention
// re-applied) inside its deletion transaction, and the advisory lock in Run
// serialises the remaining race between concurrent sweepers.
const branchRowGCQuery = `
	SELECT b.id, b.project_id, b.merged_at
	FROM kb.branches b
	JOIN kb.projects p ON p.id = b.project_id
	WHERE b.origin = 'extraction'
	  AND b.merged_at IS NOT NULL
	  AND b.merged_at < now() - make_interval(days => COALESCE(
	        NULLIF(
	          CASE WHEN jsonb_typeof(p.pipeline_policy->'merge'->'branch_retention_days') = 'number'
	               THEN (p.pipeline_policy->'merge'->>'branch_retention_days')::int
	          END, 0),
	        ?))
	ORDER BY b.merged_at ASC, b.id ASC
	LIMIT ?`

// gcOutcome classifies a single branch's sweep result for the summary log.
type gcOutcome int

const (
	gcOutcomeDeleted gcOutcome = iota
	gcOutcomeSkippedRecent
	gcOutcomeSkippedUnmerged
	gcOutcomeSkippedNoop
)

// Run deletes rows of closed extraction branches past retention. It is
// best-effort: a per-branch failure is logged and skipped (the next tick retries
// it), and the sweep never fails hard, so one poison branch cannot stall the
// whole backlog.
func (t *BranchRowGCTask) Run(ctx context.Context) error {
	start := time.Now()

	release, err := t.acquireLock(ctx)
	if err != nil {
		t.log.Warn("branch row gc skipped: could not determine lock", logger.Error(err))
		return nil
	}
	if release == nil {
		t.log.Debug("branch row gc skipped: another sweep is running")
		return nil
	}
	defer release()

	var candidates []branchRowGCCandidate
	if err := t.db.NewRaw(branchRowGCQuery, defaultBranchRowGCRetentionDays, t.batchSize).Scan(ctx, &candidates); err != nil {
		return fmt.Errorf("select closed extraction branches: %w", err)
	}
	if len(candidates) == 0 {
		t.log.Debug("branch row gc: no closed extraction branches")
		return nil
	}

	deleted := 0
	skippedRecent := 0
	skippedUnmerged := 0
	skippedError := 0
	for _, c := range candidates {
		if ctx.Err() != nil {
			break
		}
		retention := t.resolveRetentionDays(ctx, c.ProjectID)
		if c.MergedAt.After(time.Now().Add(-time.Duration(retention) * 24 * time.Hour)) {
			skippedRecent++
			continue
		}
		outcome, err := t.gcBranch(ctx, c, retention)
		if err != nil {
			t.log.Warn("branch row gc: could not gc branch, skipping",
				slog.String("project_id", c.ProjectID.String()),
				slog.String("branch_id", c.BranchID.String()),
				logger.Error(err))
			skippedError++
			continue
		}
		switch outcome {
		case gcOutcomeDeleted:
			deleted++
		case gcOutcomeSkippedRecent:
			skippedRecent++
		case gcOutcomeSkippedUnmerged:
			skippedUnmerged++
		}
	}

	if deleted > 0 || skippedRecent > 0 || skippedUnmerged > 0 || skippedError > 0 {
		t.log.Info("branch row gc completed",
			slog.Int("selected", len(candidates)),
			slog.Int("deleted", deleted),
			slog.Int("skipped_recent", skippedRecent),
			slog.Int("skipped_unmerged_residue", skippedUnmerged),
			slog.Int("skipped_error", skippedError),
			slog.Duration("duration", time.Since(start)))
	} else {
		t.log.Debug("branch row gc completed",
			slog.Int("selected", len(candidates)),
			slog.Duration("duration", time.Since(start)))
	}
	return nil
}

// gcBranch deletes one closed extraction branch's rows transactionally. It
// re-checks, inside the transaction, that the branch is still closed, still
// past retention, and that every live head row is merged; any violation skips
// the branch without deleting anything. Returns an outcome for accounting.
func (t *BranchRowGCTask) gcBranch(ctx context.Context, c branchRowGCCandidate, retentionDays int) (gcOutcome, error) {
	tx, err := t.db.BeginTx(ctx, nil)
	if err != nil {
		return gcOutcomeSkippedNoop, fmt.Errorf("begin branch gc tx: %w", err)
	}
	defer tx.Rollback() //nolint:errcheck

	var mergedAt *time.Time
	if err := tx.NewRaw(`SELECT merged_at FROM kb.branches WHERE id = ?`, c.BranchID).Scan(ctx, &mergedAt); err != nil {
		return gcOutcomeSkippedNoop, fmt.Errorf("re-read branch: %w", err)
	}
	if mergedAt == nil {
		// Re-opened since selection: never delete an open branch.
		return gcOutcomeSkippedNoop, nil
	}
	if mergedAt.After(time.Now().Add(-time.Duration(retentionDays) * 24 * time.Hour)) {
		return gcOutcomeSkippedRecent, nil
	}

	// Conservative precondition: every live head row on the branch must be
	// merged. A head row with merged_to_canonical_id NULL is data that exists
	// only on the branch, not on main — skip the whole branch rather than risk
	// deleting it.
	var unmerged int
	if err := tx.NewRaw(
		`SELECT COUNT(*) FROM kb.graph_objects
		 WHERE branch_id = ?
		   AND supersedes_id IS NULL
		   AND deleted_at IS NULL
		   AND merged_to_canonical_id IS NULL`,
		c.BranchID).Scan(ctx, &unmerged); err != nil {
		return gcOutcomeSkippedNoop, fmt.Errorf("count unmerged head rows: %w", err)
	}
	if unmerged > 0 {
		return gcOutcomeSkippedUnmerged, nil
	}

	// Relationships first (they reference the branch objects' canonical ids),
	// then the objects, then the branch lineage, then the branch row itself.
	//
	// The src_id/dst_id predicates are scoped to canonical ids that exist ONLY on
	// this branch: an endpoint is matched only when no row for its canonical id
	// exists on main (branch_id IS NULL) or on any other branch
	// (branch_id IS DISTINCT FROM this branch). A canonical shared with main —
	// or carried onto a sibling/child branch by a fork — is therefore never
	// treated as branch-only, so a relationship on a live branch that references
	// it is left untouched. Only this branch's own rows and edges into canonical
	// ids unique to it can be removed.
	if _, err := tx.NewRaw(
		`DELETE FROM kb.graph_relationships
		 WHERE branch_id = ?
		    OR src_id IN (
		        SELECT go.canonical_id FROM kb.graph_objects go
		        WHERE go.branch_id = ?
		          AND NOT EXISTS (
		              SELECT 1 FROM kb.graph_objects m
		              WHERE m.canonical_id = go.canonical_id
		                AND m.branch_id IS DISTINCT FROM ?
		          )
		    )
		    OR dst_id IN (
		        SELECT go.canonical_id FROM kb.graph_objects go
		        WHERE go.branch_id = ?
		          AND NOT EXISTS (
		              SELECT 1 FROM kb.graph_objects m
		              WHERE m.canonical_id = go.canonical_id
		                AND m.branch_id IS DISTINCT FROM ?
		          )
		    )`,
		c.BranchID, c.BranchID, c.BranchID, c.BranchID, c.BranchID).Exec(ctx); err != nil {
		return gcOutcomeSkippedNoop, fmt.Errorf("delete branch relationships: %w", err)
	}
	if _, err := tx.NewRaw(`DELETE FROM kb.graph_objects WHERE branch_id = ?`, c.BranchID).Exec(ctx); err != nil {
		return gcOutcomeSkippedNoop, fmt.Errorf("delete branch objects: %w", err)
	}
	if _, err := tx.NewRaw(
		`DELETE FROM kb.branch_lineage WHERE branch_id = ? OR ancestor_branch_id = ?`,
		c.BranchID, c.BranchID).Exec(ctx); err != nil {
		return gcOutcomeSkippedNoop, fmt.Errorf("delete branch lineage: %w", err)
	}
	// The branch stops existing here, so any actionable row that still names it
	// can never be satisfied. Resolve in the same transaction: a failure rolls
	// the removal back and the next run retries, rather than leaving a row that
	// outlives the thing it asks about.
	if t.notifications != nil {
		if err := t.notifications.ResolveByBranchTx(ctx, tx, c.ProjectID.String(), c.BranchID.String()); err != nil {
			return gcOutcomeSkippedNoop, fmt.Errorf("resolve branch notifications: %w", err)
		}
	}
	if _, err := tx.NewRaw(`DELETE FROM kb.branches WHERE id = ?`, c.BranchID).Exec(ctx); err != nil {
		return gcOutcomeSkippedNoop, fmt.Errorf("delete branch: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return gcOutcomeSkippedNoop, fmt.Errorf("commit branch gc: %w", err)
	}
	return gcOutcomeDeleted, nil
}

// resolveRetentionDays resolves the project's effective branch retention (days)
// from its pipeline policy, giving merge.branch_retention_days its consumer.
// It reads kb.projects directly (the projects domain package would create an
// import cycle with the scheduler). Any failure, or an unset (<= 0) retention,
// falls back to the sane default so a broken project row can never block the
// sweep — and never causes an over-eager delete.
func (t *BranchRowGCTask) resolveRetentionDays(ctx context.Context, projectID uuid.UUID) int {
	var row struct {
		PipelineMode   string `bun:"pipeline_mode"`
		PipelinePolicy string `bun:"pipeline_policy"`
	}
	if err := t.db.NewRaw(
		`SELECT pipeline_mode, pipeline_policy::text AS pipeline_policy FROM kb.projects WHERE id = ?`,
		projectID,
	).Scan(ctx, &row); err != nil {
		return defaultBranchRowGCRetentionDays
	}

	pol, err := pipeline.Resolve(row.PipelineMode, json.RawMessage(row.PipelinePolicy))
	if err != nil {
		return defaultBranchRowGCRetentionDays
	}
	if pol.Merge.BranchRetentionDays <= 0 {
		return defaultBranchRowGCRetentionDays
	}
	return pol.Merge.BranchRetentionDays
}

// acquireLock takes a cross-process session-level advisory lock so concurrent
// sweepers do not both process the same branch set. It returns a release func on
// success, or (nil, nil) when another process holds the lock (caller skips).
func (t *BranchRowGCTask) acquireLock(ctx context.Context) (func(), error) {
	conn, err := t.db.DB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire branch row gc lock connection: %w", err)
	}
	var locked bool
	if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", branchRowGCLockKey).Scan(&locked); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("acquire branch row gc advisory lock: %w", err)
	}
	if !locked {
		_ = conn.Close()
		return nil, nil
	}
	return func() {
		defer conn.Close()
		releaseCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := conn.ExecContext(releaseCtx, "SELECT pg_advisory_unlock($1)", branchRowGCLockKey); err != nil {
			t.log.Warn("failed to release branch row gc advisory lock", logger.Error(err))
		}
	}, nil
}
