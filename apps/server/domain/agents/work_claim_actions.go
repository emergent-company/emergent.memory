package agents

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// WorkClaimAction is one vocabulary-stable action a work rule may take on the
// object claim stored in kb.work_leases (scope work_object).
//
// The actions are deliberately a thin surface over the existing claim
// primitive: taking, keeping and releasing one row. They are not a second
// claim mechanism, and the automatic claim taken at enqueue and released by
// the run lifecycle is unchanged.
type WorkClaimAction string

const (
	// WorkClaimActionTake only takes the object's claim when it is free (or
	// already held by the calling run). A claim held by another run is reported
	// back as "held" instead of failing the run.
	WorkClaimActionTake WorkClaimAction = "take"

	// WorkClaimActionHold keeps the calling run's claim alive by taking it when
	// free and refreshing its expiry. It is the explicit "hold this" action.
	WorkClaimActionHold WorkClaimAction = "hold"

	// WorkClaimActionHandOff releases the calling run's claim. When the action
	// names an assignee, the object is also routed to that agent so its rule
	// can pick the item up; it is the explicit "hand it on" action.
	WorkClaimActionHandOff WorkClaimAction = "hand_off"
)

// ParseWorkClaimAction resolves the claim-action vocabulary. Values are
// case-insensitive and surrounding whitespace is ignored; an unknown value is
// rejected so a rule cannot silently spell an action that will never run.
func ParseWorkClaimAction(raw string) (WorkClaimAction, bool) {
	switch WorkClaimAction(strings.ToLower(strings.TrimSpace(raw))) {
	case WorkClaimActionTake:
		return WorkClaimActionTake, true
	case WorkClaimActionHold:
		return WorkClaimActionHold, true
	case WorkClaimActionHandOff:
		return WorkClaimActionHandOff, true
	default:
		return "", false
	}
}

// WorkClaimActionValues returns the canonical vocabulary in display order.
func WorkClaimActionValues() []WorkClaimAction {
	return []WorkClaimAction{WorkClaimActionTake, WorkClaimActionHold, WorkClaimActionHandOff}
}

// AllowsClaimAction reports whether the rule permits an action. An absent rule
// or an empty list permits none: a run only gets the claim tools its rule
// explicitly grants, while the automatic claim still happens outside this
// surface.
func (r *AgentObjectRule) AllowsClaimAction(action WorkClaimAction) bool {
	if r == nil {
		return false
	}
	for _, raw := range r.ClaimActions {
		if canonical, ok := ParseWorkClaimAction(string(raw)); ok && canonical == action {
			return true
		}
	}
	return false
}

// HasClaimActions reports whether the rule grants any claim action.
func (r *AgentObjectRule) HasClaimActions() bool { return r != nil && len(r.ClaimActions) > 0 }

// WorkObjectClaim is the projection of one object's live claim. It is a read
// shape over kb.work_leases joined to the holder run's agent, not a second
// source of truth.
type WorkObjectClaim struct {
	ProjectID       string    `bun:"project_id"`
	CanonicalID     string    `bun:"canonical_id"`
	HolderRunID     string    `bun:"holder_run_id"`
	HolderAgentName string    `bun:"holder_agent_name"`
	AcquiredAt      time.Time `bun:"acquired_at"`
	ExpiresAt       time.Time `bun:"expires_at"`
}

// GetWorkObjectClaim returns the object's claim, or nil when it is free. The
// holder run's agent name is joined in because a rule deciding what to do with
// a busy claim needs to know who has it, not only the run id.
func (r *Repository) GetWorkObjectClaim(ctx context.Context, projectID, canonicalID string) (*WorkObjectClaim, error) {
	if r == nil || strings.TrimSpace(projectID) == "" || strings.TrimSpace(canonicalID) == "" {
		return nil, nil
	}
	var claim WorkObjectClaim
	err := r.db.NewRaw(`
		SELECT l.project_id,
		       l.target_id AS canonical_id,
		       l.holder_run_id,
		       COALESCE(a.name, '') AS holder_agent_name,
		       l.acquired_at,
		       l.expires_at
		  FROM kb.work_leases l
		  LEFT JOIN kb.agent_runs ar ON ar.id = l.holder_run_id
		  LEFT JOIN kb.agents a ON a.id = ar.agent_id
		 WHERE l.project_id = ?::uuid
		   AND l.scope = ?
		   AND l.target_id = ?::uuid`,
		projectID, WorkLeaseScopeWorkObject, canonicalID).Scan(ctx, &claim)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("read work object claim: %w", err)
	}
	return &claim, nil
}

// TakeWorkObjectClaim takes the object's claim for runID only when it is free,
// or already held by that run. It returns (claim, true, nil) on success and
// (nil, false, nil) when another run holds the claim; a busy claim is a normal
// answer to "only take it when the claim is free", not an error.
func (r *Repository) TakeWorkObjectClaim(ctx context.Context, projectID, canonicalID, runID string) (*WorkObjectClaim, bool, error) {
	if r == nil || runID == "" {
		return nil, false, errors.New("take work object claim: run id is required")
	}
	claim, err := r.GetWorkObjectClaim(ctx, projectID, canonicalID)
	if err != nil {
		return nil, false, err
	}
	if claim != nil && claim.HolderRunID == runID {
		return claim, true, nil
	}
	if err := r.EnsureWorkObjectClaim(ctx, projectID, canonicalID, runID); err != nil {
		if IsWorkLeaseHeld(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("take work object claim: %w", err)
	}
	claim, err = r.GetWorkObjectClaim(ctx, projectID, canonicalID)
	if err != nil {
		return nil, false, err
	}
	if claim == nil || claim.HolderRunID != runID {
		return nil, false, nil
	}
	return claim, true, nil
}

// HoldWorkObjectClaim takes the claim when free and refreshes its expiry when
// this run already holds it. It is the explicit "hold this" action: a rule can
// say that a long-running run keeps the object instead of leaving it to lapse.
// Another holder is returned as (nil, false, nil), exactly like take.
func (r *Repository) HoldWorkObjectClaim(ctx context.Context, projectID, canonicalID, runID string) (*WorkObjectClaim, bool, error) {
	// Take first, discarding the projection: the expiry refresh below changes
	// it, so the claim is re-read from the database before it is returned.
	_, taken, err := r.TakeWorkObjectClaim(ctx, projectID, canonicalID, runID)
	if err != nil || !taken {
		return nil, taken, err
	}
	expiresAt := time.Now().Add(DefaultWorkLeaseTTL)
	if _, err := r.db.NewRaw(`
		UPDATE kb.work_leases
		   SET expires_at = ?
		 WHERE project_id = ?::uuid
		   AND scope = ?
		   AND target_id = ?::uuid
		   AND holder_run_id = ?::uuid`,
		expiresAt, projectID, WorkLeaseScopeWorkObject, canonicalID, runID).Exec(ctx); err != nil {
		return nil, false, fmt.Errorf("hold work object claim: %w", err)
	}
	claim, err := r.GetWorkObjectClaim(ctx, projectID, canonicalID)
	if err != nil {
		return nil, false, err
	}
	if claim == nil || claim.HolderRunID != runID {
		return nil, false, nil
	}
	return claim, true, nil
}

// HandOffWorkObjectClaim releases the claim held by runID, moving the object
// from "this run owns it" back to "any rule may take it". It reports whether a
// claim was actually released: a run that is not the holder cannot hand off
// someone else's claim.
func (r *Repository) HandOffWorkObjectClaim(ctx context.Context, projectID, canonicalID, runID string) (bool, error) {
	if r == nil || runID == "" {
		return false, errors.New("hand off work object claim: run id is required")
	}
	res, err := r.db.NewRaw(`
		DELETE FROM kb.work_leases
		 WHERE project_id = ?::uuid
		   AND scope = ?
		   AND target_id = ?::uuid
		   AND holder_run_id = ?::uuid`,
		projectID, WorkLeaseScopeWorkObject, canonicalID, runID).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("hand off work object claim: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("hand off work object claim: %w", err)
	}
	return n > 0, nil
}
