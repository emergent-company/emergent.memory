package agents

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/uptrace/bun"
)

// Work leases are the hard mutual-exclusion half of the scheduled-run guard.
//
// gateSingleFlight is deliberately cheap and read-only: it answers "is a run
// already in flight?" before any work is done. That answer races the run
// creation that follows it (two replicas can both read "none" in the same
// instant), so the actually-binding claim is taken at run creation in
// CreateRunWithOptions. A run row and its lease row commit together, and a
// unique index makes a second holder for the same slot impossible.
//
// The first (and today only) scope is one agent's scheduled run slots. The
// table is shaped so a later scope can claim project-wide or per-object work
// without a new mechanism.
const (
	// WorkLeaseScopeAgentRun claims a concurrent-run slot for one agent.
	// target_id carries the agent id; slot is 0..maxConcurrentRuns-1.
	WorkLeaseScopeAgentRun = "agent_run"

	// DefaultWorkLeaseTTL is the crash backstop for a lease whose holder never
	// reaches a terminal status (a killed process). The normal release is an
	// explicit delete in finalizeRunSideEffects, so this only bounds how long a
	// dead holder can block new dispatches. It is generous because a legitimate
	// run can be long and a paused run stays non-terminal while it waits.
	DefaultWorkLeaseTTL = 24 * time.Hour
)

// ErrWorkLeaseHeld reports that a run creation lost the atomic claim to a
// still-live holder. Callers record a terminal skipped run naming the holder
// instead of starting the run.
var ErrWorkLeaseHeld = errors.New("work lease held")

// WorkLeaseHeldError carries the holder a losing dispatch names in its skipped
// run. It unwraps to ErrWorkLeaseHeld, so callers can use errors.Is/As without
// depending on the concrete type.
type WorkLeaseHeldError struct {
	Scope         string
	TargetID      string
	HolderRunID   string
	MaxConcurrent int
}

func (e *WorkLeaseHeldError) Error() string {
	if e == nil {
		return ErrWorkLeaseHeld.Error()
	}
	return fmt.Sprintf("work lease for %s %s held by run %s (max %d concurrent)",
		e.Scope, e.TargetID, e.HolderRunID, e.MaxConcurrent)
}

func (e *WorkLeaseHeldError) Unwrap() error { return ErrWorkLeaseHeld }

// IsWorkLeaseHeld reports whether err is a lost work-lease claim.
func IsWorkLeaseHeld(err error) bool { return errors.Is(err, ErrWorkLeaseHeld) }

// WorkLeaseRequest describes the claim to take while creating a run. An empty
// Scope/TargetID is not valid for an agent-run claim: the caller must name what
// the run is claiming.
type WorkLeaseRequest struct {
	ProjectID     string
	Scope         string
	TargetID      string
	MaxConcurrent int
	// TTL bounds the claim when the holder never releases it. Zero uses
	// DefaultWorkLeaseTTL.
	TTL time.Duration
}

func (l WorkLeaseRequest) normalized() WorkLeaseRequest {
	if l.MaxConcurrent < 1 {
		l.MaxConcurrent = 1
	}
	if l.TTL <= 0 {
		l.TTL = DefaultWorkLeaseTTL
	}
	return l
}

// workLeaseHolder is one live claim read while choosing a slot. It is a scan
// projection, not a bun model: the table is only ever addressed by the claim /
// release SQL below.
type workLeaseHolder struct {
	Slot        int    `bun:"slot"`
	HolderRunID string `bun:"holder_run_id"`
}

// acquireWorkLeaseTx takes one free slot for (project, scope, target).
//
// It is called inside the same transaction that inserts the holder run, after
// the run row exists. The transaction-level advisory lock serialises competing
// claims for the same key; the unique index is the invariant that survives a
// missed lock (for example an out-of-band insert). Expired rows for the key are
// removed first, so a crashed holder cannot pin a slot for ever.
func acquireWorkLeaseTx(ctx context.Context, db bun.IDB, req WorkLeaseRequest, holderRunID string) error {
	req = req.normalized()
	if holderRunID == "" {
		return errors.New("work lease: empty holder run id")
	}
	if req.Scope == "" {
		return errors.New("work lease: empty scope")
	}

	// Serialise claim-then-insert for this key. hashtext is stable within a
	// database and the lock is released at commit/rollback, so a losing
	// transaction never leaves a lock behind.
	// A NUL separator would be rejected by PostgreSQL text parameters; "|" is
	// unambiguous here because the components are uuids and a closed scope name.
	lockKey := req.ProjectID + "|" + req.Scope + "|" + req.TargetID
	if _, err := db.NewRaw("SELECT pg_advisory_xact_lock(hashtext(?))", lockKey).Exec(ctx); err != nil {
		return fmt.Errorf("lock work lease key: %w", err)
	}

	target := any(nil)
	if req.TargetID != "" {
		target = req.TargetID
	}

	// Expiry is the crash backstop. Sweeping it under the claim lock means an
	// expired holder frees its slot before the count below, without a separate
	// background job.
	if _, err := db.NewRaw(`
		DELETE FROM kb.work_leases
		 WHERE project_id = ?::uuid
		   AND scope = ?
		   AND target_id IS NOT DISTINCT FROM ?::uuid
		   AND expires_at <= now()`,
		req.ProjectID, req.Scope, target).Exec(ctx); err != nil {
		return fmt.Errorf("sweep expired work leases: %w", err)
	}

	var holders []workLeaseHolder
	if err := db.NewRaw(`
		SELECT slot, holder_run_id
		  FROM kb.work_leases
		 WHERE project_id = ?::uuid
		   AND scope = ?
		   AND target_id IS NOT DISTINCT FROM ?::uuid
		 ORDER BY slot`,
		req.ProjectID, req.Scope, target).Scan(ctx, &holders); err != nil {
		return fmt.Errorf("read work lease holders: %w", err)
	}

	used := make(map[int]struct{}, len(holders))
	for _, h := range holders {
		used[h.Slot] = struct{}{}
	}
	slot := -1
	for i := 0; i < req.MaxConcurrent; i++ {
		if _, taken := used[i]; !taken {
			slot = i
			break
		}
	}
	if slot < 0 {
		holder := ""
		if len(holders) > 0 {
			holder = holders[0].HolderRunID
		}
		return &WorkLeaseHeldError{
			Scope:         req.Scope,
			TargetID:      req.TargetID,
			HolderRunID:   holder,
			MaxConcurrent: req.MaxConcurrent,
		}
	}

	if _, err := db.NewRaw(`
		INSERT INTO kb.work_leases
			(project_id, scope, target_id, slot, holder_run_id, expires_at)
		VALUES (?::uuid, ?, ?::uuid, ?, ?::uuid, ?)`,
		req.ProjectID, req.Scope, target, slot, holderRunID,
		time.Now().Add(req.TTL)).Exec(ctx); err != nil {
		return fmt.Errorf("insert work lease: %w", err)
	}
	return nil
}

// ReleaseWorkLease deletes the claim held by a run. Terminal transitions call
// it through finalizeRunSideEffects; it is exported so an explicit release in a
// wider transaction can use the same statement.
func (r *Repository) ReleaseWorkLease(ctx context.Context, holderRunID string) error {
	if r == nil || holderRunID == "" {
		return nil
	}
	if _, err := r.db.NewRaw(
		"DELETE FROM kb.work_leases WHERE holder_run_id = ?::uuid", holderRunID).Exec(ctx); err != nil {
		return fmt.Errorf("release work lease: %w", err)
	}
	return nil
}

// releaseWorkLeaseBestEffort is the terminal-transition hook. The terminal write
// has already committed, so a release failure is logged by nobody and retried
// by nobody; expires_at is the backstop that keeps it from leaking for ever.
func (r *Repository) releaseWorkLeaseBestEffort(ctx context.Context, holderRunID string) {
	_ = r.ReleaseWorkLease(ctx, holderRunID)
}
