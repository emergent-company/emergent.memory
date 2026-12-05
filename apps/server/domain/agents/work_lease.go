package agents

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/runstatus"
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
// Two scopes share the table: one agent's scheduled run slots, and the work
// object a run is executing. Both are the same shape — a row naming the holder
// and an expiry — so a claim is a visible, releasable record rather than a fact
// inferred from a run's status.
const (
	// WorkLeaseScopeAgentRun claims a concurrent-run slot for one agent.
	// target_id carries the agent id; slot is 0..maxConcurrentRuns-1.
	WorkLeaseScopeAgentRun = "agent_run"

	// WorkLeaseScopeWorkObject claims one work object for the run executing it.
	// target_id carries the object's canonical id and slot is always 0: an
	// object has exactly one holder, and concurrency is expressed by distinct
	// objects rather than by two runs sharing one.
	WorkLeaseScopeWorkObject = "work_object"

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

// WorkObjectLease is the claim a work run holds on its subject object. It is
// the object-claim scope of the same lease table, with one holder per object.
// It returns nil when either id is empty, so a caller can assign it
// unconditionally and a run with no subject simply takes no object claim.
func WorkObjectLease(projectID, canonicalID string) *WorkLeaseRequest {
	if strings.TrimSpace(projectID) == "" || strings.TrimSpace(canonicalID) == "" {
		return nil
	}
	return &WorkLeaseRequest{
		ProjectID:     projectID,
		Scope:         WorkLeaseScopeWorkObject,
		TargetID:      canonicalID,
		MaxConcurrent: 1,
	}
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

	// Sweep dead claims under the claim lock, so a dead holder frees its slot
	// before the count below without a separate background job.
	//
	// The two scopes are swept by different rules on purpose. An object claim
	// whose holder run has reached a TERMINAL status is dead by fact (a crash
	// between the terminal write and the release hook), so it is swept
	// immediately: a leaked claim must not pin an object for a whole TTL. The
	// test is "holder is terminal", never "holder is not live": `cancelling` is
	// absent from runstatus.Live() but is still executing while the stop is
	// acknowledged, and the live-subject index does not cover it, so the claim
	// is the only gate for a cancelling holder — sweeping it would let a second
	// run execute the same object. Terminality comes from the runstatus
	// vocabulary rather than respelled here, and it fails safe: a status the
	// vocabulary does not call terminal keeps its claim.
	//
	// Expiry is NOT applied to object claims — that claim is the record of who
	// holds the object, and a run parked on a human can outlive any TTL.
	//
	// The agent-run slot keeps exactly the expiry rule it had: a killed process
	// can leave a run row live for ever, so the TTL is the backstop. A status
	// based sweep must not be added there — `cancelling` still owns its slot
	// while the stop is acknowledged, so sweeping by status would free it and
	// let maxConcurrentRuns be exceeded.
	terminal := bun.In(runstatus.TerminalStrings())
	var sweepErr error
	if req.Scope == WorkLeaseScopeWorkObject {
		_, sweepErr = db.NewRaw(`
			DELETE FROM kb.work_leases l
			 USING kb.agent_runs ar
			 WHERE l.holder_run_id = ar.id
			   AND l.project_id = ?::uuid
			   AND l.scope = ?
			   AND l.target_id IS NOT DISTINCT FROM ?::uuid
			   AND ar.status IN (?)`,
			req.ProjectID, req.Scope, target, terminal).Exec(ctx)
	} else {
		_, sweepErr = db.NewRaw(`
			DELETE FROM kb.work_leases
			 WHERE project_id = ?::uuid
			   AND scope = ?
			   AND target_id IS NOT DISTINCT FROM ?::uuid
			   AND expires_at <= now()`,
			req.ProjectID, req.Scope, target).Exec(ctx)
	}
	if sweepErr != nil {
		return fmt.Errorf("sweep dead work leases: %w", sweepErr)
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

// workObjectHolder names the run holding an object's claim, for an error
// message. It is best effort: a failed read yields "" and the caller still
// learns the object is busy.
func (r *Repository) workObjectHolder(ctx context.Context, projectID, canonicalID string) string {
	if r == nil || projectID == "" || canonicalID == "" {
		return ""
	}
	var holder string
	if err := r.db.NewRaw(`
		SELECT holder_run_id
		  FROM kb.work_leases
		 WHERE project_id = ?::uuid AND scope = ? AND target_id = ?::uuid`,
		projectID, WorkLeaseScopeWorkObject, canonicalID).Scan(ctx, &holder); err != nil {
		return ""
	}
	return holder
}

// busyError reports an object as taken, naming its holder when one is known.
// Every ErrWorkItemBusy caller already treats the object as unavailable;
// naming the holding run is what turns "someone has it" into an actionable
// answer. It returns the bare sentinel when no holder row can be read, so
// errors.Is keeps working on both paths.
func (r *Repository) busyError(ctx context.Context, projectID, canonicalID string) error {
	if holder := r.workObjectHolder(ctx, projectID, canonicalID); holder != "" {
		return fmt.Errorf("%w: held by run %s", ErrWorkItemBusy, holder)
	}
	return ErrWorkItemBusy
}

// EnsureWorkObjectClaim makes runID the holder of the object's work claim. It
// exists for a resume, where the successor run is created by a different path
// than a queued dispatch and the prior holder has already been finalized: the
// claim is inherited if its predecessor is terminal, or acquired if it is free.
// A claim held by a run that may still execute is left alone — including
// `cancelling`, which is not in runstatus.Live() but is still running, and is
// not covered by the live-subject index. The resumed run must not displace it.
func (r *Repository) EnsureWorkObjectClaim(ctx context.Context, projectID, canonicalID, runID string) error {
	lease := WorkObjectLease(projectID, canonicalID)
	if lease == nil || runID == "" {
		return nil
	}
	res, err := r.db.NewRaw(`
		UPDATE kb.work_leases l
		   SET holder_run_id = ?::uuid, acquired_at = now(), expires_at = ?
		  FROM kb.agent_runs ar
		 WHERE ar.id = l.holder_run_id
		   AND l.holder_run_id <> ?::uuid
		   AND l.project_id = ?::uuid
		   AND l.scope = ?
		   AND l.target_id = ?::uuid
		   AND ar.status IN (?)`,
		runID, time.Now().Add(DefaultWorkLeaseTTL), runID, projectID, WorkLeaseScopeWorkObject, canonicalID,
		bun.In(runstatus.TerminalStrings())).Exec(ctx)
	if err != nil {
		return fmt.Errorf("inherit work object claim: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	return r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return acquireWorkLeaseTx(ctx, tx, *lease, runID)
	})
}

// releaseWorkLeaseBestEffort is the terminal-transition hook. The terminal write
// has already committed, so a release failure is logged by nobody and retried by
// nobody; the next acquire sweeps a claim whose holder has finalized, so a
// leaked row cannot pin the object for ever.
func (r *Repository) releaseWorkLeaseBestEffort(ctx context.Context, holderRunID string) {
	_ = r.ReleaseWorkLease(ctx, holderRunID)
}
