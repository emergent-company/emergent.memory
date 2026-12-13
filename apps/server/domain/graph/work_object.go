package graph

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/events"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/runstatus"
)

// WorkObjectHead is the HEAD projection of a work object the agents domain
// needs for dispatch dedup and work-item claims. It carries only the fields the
// claim/dedup/transition paths key on — the object's canonical identity, type,
// key, status, version, and assignee.
type WorkObjectHead struct {
	ProjectID   string
	CanonicalID string
	Type        string
	Key         string
	Status      string
	Version     int
	Assignee    string
	Properties  map[string]any
}

// WorkItemVersion is the narrow read projection of one board work-object version
// used by the work-insights stats endpoint (issue #1811): identity, version,
// status and the version timestamp — the only fields computeWorkItemStats reads.
//
// It is deliberately not a GraphObject. The stats read scans every version of
// every item in the project, so selecting the full detail row would drag
// `properties` (jsonb) and `fts` (tsvector) across the wire for four fields'
// worth of analysis (issue #1817). Keep it narrow: a new metric that needs a
// column extends this type and the SELECT together.
type WorkItemVersion struct {
	CanonicalID uuid.UUID `bun:"canonical_id,type:uuid"`
	Version     int       `bun:"version"`
	Status      *string   `bun:"status"`
	CreatedAt   time.Time `bun:"created_at"`
}

// workObjectHead builds a WorkObjectHead from a HEAD GraphObject.
func workObjectHead(obj *GraphObject) *WorkObjectHead {
	head := &WorkObjectHead{
		ProjectID:   obj.ProjectID.String(),
		CanonicalID: obj.CanonicalID.String(),
		Type:        obj.Type,
		Version:     obj.Version,
		Properties:  obj.Properties,
	}
	if obj.Key != nil {
		head.Key = *obj.Key
	}
	if obj.Status != nil {
		head.Status = *obj.Status
	}
	if obj.Assignee != nil {
		head.Assignee = *obj.Assignee
	}
	return head
}

// WorkItem is the Kanban projection of a board-enabled work object joined to
// its latest run (the execution badge). It carries the HEAD's work state
// (status, assignee, key, type) plus the latest run's execution status and
// failure class, the total run count, the review flag, and the derived
// unroutable flag (set by the agents domain — a board-enabled object whose type
// or assignee matches no listening agent).
type WorkItem struct {
	ProjectID   string
	CanonicalID string
	Type        string
	// Name is the object's first-class human title (the `name` column). Nil when
	// the object has none; a caller falls back to Key and then Type + short id.
	Name *string
	// Ref is the display-only "#<12 hex>" identity derived from the canonical
	// id. It is never an input.
	Ref string
	Key string
	// Properties is the HEAD's property bag, carried so a card can render the
	// same excerpt the objects page renders without a second fetch.
	Properties  map[string]any
	Status      string
	Assignee    string
	Version     int
	UpdatedAt   time.Time
	NeedsReview bool

	LatestRunStatus       string
	LatestRunFailureClass string
	LatestRunID           string
	LatestRunAgentName    string
	// IsWorking is true while the latest run is live: submitted, working, or
	// input-required (runstatus.Live).
	IsWorking bool
	// LatestRunQueued is true while the latest run is waiting for a worker: the
	// run is queued ("submitted") and no worker has claimed its newest dispatch
	// job. It is the distinction a card cannot infer from the status alone,
	// because a run queued behind a busy worker and a run that will never start
	// both read "submitted" — and a submitted run whose job has just been
	// claimed is already executing, even before the run row is updated.
	LatestRunQueued bool
	// LatestRunAgeSeconds is how long the latest run has existed, queued or
	// executing. Zero when the item has no run. It is the number that turns
	// "queued" from a state into an observation: waiting is normal, waiting for
	// two hours is the report.
	LatestRunAgeSeconds int
	// NextRunAt is the scheduled retry time for a queued run.
	NextRunAt *time.Time
	RunCount  int

	// ClaimedByRunID names the run holding the object's work claim; empty when
	// no run holds it. A claim is execution ownership and is distinct from the
	// assignee, which is the routing lane: the assignee says who should pick
	// the item up, the claim says who has it right now. A fix run therefore
	// takes an item whose assignee still names the reviewer that just finished.
	ClaimedByRunID     string
	ClaimedByAgentName string
	ClaimedAt          *time.Time
	ClaimExpiresAt     *time.Time

	// Blocked is a durable execution state; the workflow status is preserved.
	Blocked     bool
	BlockReason string
	// BlockFailureClass classifies why the item is parked (for example
	// "budget"), so a card can tell a spending-cap park from a poisoned item.
	BlockFailureClass string
	BlockedAt         *time.Time

	Unroutable bool
	// Stalled is derived by the agents domain: a ready item with no live run and
	// no pending job for longer than the stall threshold. Its shape is always
	// abnormal — a healthy queued item looks different — so the board surfaces
	// it with StalledReason, the last diagnostic attached.
	Stalled bool
	// StalledReason names the last run's status and failure class (or that no
	// run was ever enqueued) for a stalled item.
	StalledReason string
}

// WorkObjectTransition describes a single status transition applied through the
// platform's single-work-status write path. It always carries a from/to status;
// the optional fields express review and unassign side effects.
type WorkObjectTransition struct {
	// FromStatus is the status the HEAD must currently be in for the transition
	// to apply (a defensive assert, mirroring the claim's ready assert). An empty
	// value skips the assert (caller owns the check).
	FromStatus string
	// ToStatus is the new status written to both the status column and
	// properties["status"]. When KeepStatus is true it is ignored and the HEAD's
	// current status is preserved (used by the reassign path, which changes the
	// assignee without a status move).
	ToStatus string
	// KeepStatus, when true, preserves the HEAD's current status as the new
	// version's status instead of ToStatus.
	KeepStatus bool
	// SetNeedsReview, when non-nil, sets the needs_review column on the new
	// version (used by work_complete with requiresReview, and cleared by approve
	// and request-changes).
	SetNeedsReview *bool
	// ClearAssignee, when true, nulls the assignee on the new version (used by
	// the capability-failure unassign path).
	ClearAssignee bool
	// SetAssignee, when non-nil, sets the assignee on the new version; an empty
	// string clears it. Takes precedence over ClearAssignee.
	SetAssignee *string
	// SetReviewedBy, when non-nil, sets reviewed_by on the new version (approve).
	SetReviewedBy *uuid.UUID
	// SetReviewedAt, when non-nil, sets reviewed_at on the new version (approve).
	SetReviewedAt *time.Time
	// EmitAssigned, when true, emits an entity.assigned event after commit
	// instead of the status_changed event (used by the reassign path, which
	// preserves status). The event is emitted only after a successful commit.
	EmitAssigned bool
	// ReworkAgentID, when non-nil, marks the transition as a request-changes
	// rework owned by the given agent. It is carried on the emitted
	// status_changed payload under "rework_agent_id" so the event-driven
	// dispatch can suppress the owning agent's re-dispatch (the request-changes
	// action has already enqueued the feedback-carrying rework run directly).
	ReworkAgentID *uuid.UUID
	// SetProperties, when non-empty, merges these facts into the new version's
	// properties in the same write that moves the status. It is how a fact an
	// external event produced (for example a review verdict) becomes state on
	// the object instead of only an event another component reacts to.
	SetProperties map[string]any
	// RequireProperties, when non-empty, refuses the transition unless every
	// named property on the locked HEAD equals the given value. It binds a
	// property-derived transition to the exact version it describes, so a
	// stale event cannot stamp a fact onto a newer head.
	RequireProperties map[string]any
}

// GetHeadObject returns the HEAD version of a work object identified by its
// canonical ID (main graph, project-scoped). Returns (nil, nil) when the object
// is not found.
func (s *Service) GetHeadObject(ctx context.Context, projectID, canonicalID string) (*WorkObjectHead, error) {
	pid, err := uuid.Parse(projectID)
	if err != nil {
		return nil, err
	}
	cid, err := uuid.Parse(canonicalID)
	if err != nil {
		return nil, err
	}
	obj, err := s.repo.GetHeadByCanonicalID(ctx, s.repo.DB(), pid, cid, nil)
	if err != nil {
		if errors.Is(err, apperror.ErrNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if obj == nil {
		return nil, nil
	}
	return workObjectHead(obj), nil
}

// FindHeadByTypeAndKey returns the HEAD version of an object identified by
// (project, type, key) on the main graph, or (nil, nil) when not found. It
// resolves a declared work-contract deliverable to an existing object (P6).
func (s *Service) FindHeadByTypeAndKey(ctx context.Context, projectID, objType, key string) (*WorkObjectHead, error) {
	pid, err := uuid.Parse(projectID)
	if err != nil {
		return nil, err
	}
	obj, err := s.repo.FindHeadByTypeAndKey(ctx, s.repo.DB(), pid, nil, objType, key)
	if err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, nil
	}
	return workObjectHead(obj), nil
}

// ClaimWorkObject atomically transitions a work object from readyStatus to
// inProgressStatus under the versioned write model: it acquires the object's
// advisory upsert lock in a transaction, re-reads the HEAD, asserts the status
// is still readyStatus, and then creates the next version. It returns
// claimed=false (nil error) when the object is not found or is no longer in
// readyStatus (a lost race) — the caller must skip the run without consuming any
// failure budget. A key is not required: a keyless object is claimed through its
// canonical ID.
func (s *Service) ClaimWorkObject(ctx context.Context, projectID, canonicalID, readyStatus, inProgressStatus string) (bool, error) {
	return s.transitionWorkObject(ctx, projectID, canonicalID, WorkObjectTransition{
		FromStatus: readyStatus,
		ToStatus:   inProgressStatus,
	})
}

// TransitionWorkObject is the single-work-status write path: advisory lock +
// read HEAD + CreateVersion, keeping status and properties["status"] consistent.
// It returns transitioned=false (nil error) when the object is not found or is
// not in fromStatus (a lost race).
func (s *Service) TransitionWorkObject(ctx context.Context, projectID, canonicalID string, t WorkObjectTransition) (bool, error) {
	return s.transitionWorkObject(ctx, projectID, canonicalID, t)
}

// CompleteWorkObject finalizes a work object: → doneStatus, or → reviewStatus
// with needs_review=true when requiresReview. It is the transition invoked by
// the work_complete terminator.
func (s *Service) CompleteWorkObject(ctx context.Context, projectID, canonicalID, inProgressStatus, doneStatus, reviewStatus string, requiresReview bool) (bool, error) {
	if requiresReview {
		nr := true
		return s.transitionWorkObject(ctx, projectID, canonicalID, WorkObjectTransition{
			FromStatus:     inProgressStatus,
			ToStatus:       reviewStatus,
			SetNeedsReview: &nr,
		})
	}
	return s.transitionWorkObject(ctx, projectID, canonicalID, WorkObjectTransition{
		FromStatus: inProgressStatus,
		ToStatus:   doneStatus,
	})
}

// BlockWorkObject transitions a work object to the blocked status. It is the
// transition invoked by the work_block terminator (and the dead-letter path).
func (s *Service) BlockWorkObject(ctx context.Context, projectID, canonicalID, inProgressStatus, blockedStatus string) (bool, error) {
	return s.transitionWorkObject(ctx, projectID, canonicalID, WorkObjectTransition{
		FromStatus: inProgressStatus,
		ToStatus:   blockedStatus,
	})
}

// UnassignWorkObject clears the assignee and returns the object to the ready
// status (capability failure: wrong specialist). Attempt history survives.
func (s *Service) UnassignWorkObject(ctx context.Context, projectID, canonicalID, inProgressStatus, readyStatus string) (bool, error) {
	return s.transitionWorkObject(ctx, projectID, canonicalID, WorkObjectTransition{
		FromStatus:    inProgressStatus,
		ToStatus:      readyStatus,
		ClearAssignee: true,
	})
}

// ApproveWorkObject finalizes a review: it transitions review→done, sets
// reviewed_by/reviewed_at (reviewerID, now), and clears needs_review. The
// review-status assert guarantees a non-review item cannot be approved. This is
// the write path for the previously dormant reviewed_by/reviewed_at columns.
func (s *Service) ApproveWorkObject(ctx context.Context, projectID, canonicalID, reviewStatus, doneStatus, reviewerID string) (bool, error) {
	reviewedBy, err := uuid.Parse(reviewerID)
	if err != nil {
		return false, err
	}
	now := time.Now()
	nr := false
	return s.transitionWorkObject(ctx, projectID, canonicalID, WorkObjectTransition{
		FromStatus:     reviewStatus,
		ToStatus:       doneStatus,
		SetNeedsReview: &nr,
		SetReviewedBy:  &reviewedBy,
		SetReviewedAt:  &now,
	})
}

// RequestChangesWorkObject sends a review back for rework: it transitions
// review→revision and clears needs_review (the item is no longer awaiting
// review; the next work_complete re-sets it). Feedback recording and the rework
// enqueue are the agents domain's responsibility (they need the run/queue
// surface). reworkAgentID, when non-nil, records the agent that owns the rework
// dispatch so the emitted status_changed event can suppress that agent's own
// re-dispatch (the request-changes action already enqueued the feedback-carrying
// rework run).
func (s *Service) RequestChangesWorkObject(ctx context.Context, projectID, canonicalID, reviewStatus, revisionStatus string, reworkAgentID *uuid.UUID) (bool, error) {
	nr := false
	return s.transitionWorkObject(ctx, projectID, canonicalID, WorkObjectTransition{
		FromStatus:     reviewStatus,
		ToStatus:       revisionStatus,
		SetNeedsReview: &nr,
		ReworkAgentID:  reworkAgentID,
	})
}

// UpdateWorkObjectStatus sets a work object to an exact status (the human
// set-status action): an any→status transition via the single-work-status
// writer. needs_review is set true when the target equals reviewStatus, else
// cleared; reviewed_by/reviewed_at are left untouched. An agent-originated
// status write on a board-enabled type is rejected.
func (s *Service) UpdateWorkObjectStatus(ctx context.Context, projectID, canonicalID, status, reviewStatus string) (bool, error) {
	pid, err := uuid.Parse(projectID)
	if err != nil {
		return false, err
	}
	cid, err := uuid.Parse(canonicalID)
	if err != nil {
		return false, err
	}
	// Resolve the object's type so the agent-actor guard can apply the real
	// per-type board-enabled flag (rather than the removed assignee heuristic).
	head, err := s.repo.GetHeadByCanonicalID(ctx, s.repo.DB(), pid, cid, nil)
	if err != nil {
		if errors.Is(err, apperror.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if head == nil {
		return false, nil
	}
	cfg, err := s.objectTypeWorkConfig(ctx, pid, head.Type)
	if err != nil {
		return false, err
	}
	actorType, _ := actorFromContext(ctx, nil)
	if err := rejectAgentWorkStatusWrite(actorType, isBoardEnabledConfig(cfg), status != ""); err != nil {
		return false, err
	}
	nr := status == reviewStatus
	return s.transitionWorkObject(ctx, projectID, canonicalID, WorkObjectTransition{
		ToStatus:       status,
		SetNeedsReview: &nr,
	})
}

// Review verdict statuses a pull request carries as a fact. They are the values
// a work rule triggers on: an agent that owns repair declares a pickup rule for
// GitHubPullRequest/changes_requested, exactly like an issue coding rule.
const (
	ReviewVerdictApproved         = "approved"
	ReviewVerdictChangesRequested = "changes_requested"
)

// reviewVerdictStatus maps a reviewer verdict token to the status it stamps on
// the subject object. A token outside the closed set carries no fact.
func reviewVerdictStatus(verdict string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(verdict)) {
	case "MERGE":
		return ReviewVerdictApproved, true
	case "CHANGES_REQUESTED":
		return ReviewVerdictChangesRequested, true
	default:
		return "", false
	}
}

// RecordReviewVerdictFact stores an aggregate review verdict as a fact on the
// pull-request object, bound to the head that was reviewed. The status move is
// the work-rule trigger (a repair agent declares a pickup for
// changes_requested); reviewed_sha/review_verdict/review_summary are the stored
// facts a person and the next run can read without replaying a webhook.
//
// It returns false, nil when the subject does not exist or its head has already
// moved past headSHA: a verdict is about one head, and a late verdict for a
// superseded head must never be stamped onto the current one.
func (s *Service) RecordReviewVerdictFact(ctx context.Context, projectID uuid.UUID, objType string, ref ExternalRefIdentity, verdict, headSHA, summary string) (bool, error) {
	if s == nil || s.repo == nil {
		return false, nil
	}
	headSHA = strings.TrimSpace(headSHA)
	status, ok := reviewVerdictStatus(verdict)
	if !ok || headSHA == "" {
		return false, nil
	}
	head, err := s.repo.FindHeadByExternalRef(ctx, s.repo.DB(), projectID, nil, objType, ref)
	if err != nil {
		return false, err
	}
	if head == nil {
		return false, nil
	}
	storedHead, _ := head.Properties["head_sha"].(string)
	if !strings.EqualFold(strings.TrimSpace(storedHead), headSHA) {
		return false, nil
	}
	facts := map[string]any{
		"review_verdict": status,
		"reviewed_sha":   headSHA,
		"reviewed_at":    time.Now().UTC().Format(time.RFC3339),
	}
	if summary = strings.TrimSpace(summary); summary != "" {
		facts["review_summary"] = summary
	}
	return s.transitionWorkObject(ctx, projectID.String(), head.CanonicalID.String(), WorkObjectTransition{
		ToStatus:          status,
		SetProperties:     facts,
		RequireProperties: map[string]any{"head_sha": headSHA},
	})
}

// ReassignWorkObject sets or clears the assignee on a work object without a
// status move (the HEAD's current status is preserved). assignee empty clears.
func (s *Service) ReassignWorkObject(ctx context.Context, projectID, canonicalID string, assignee *string) (bool, error) {
	return s.transitionWorkObject(ctx, projectID, canonicalID, WorkObjectTransition{
		KeepStatus:   true,
		SetAssignee:  assignee,
		EmitAssigned: true,
	})
}

// CancelWorkObject closes a work item by transitioning it (from any status) to
// the cancelled status. Cancelled is terminal and distinct from blocked, so
// cancelled work is not counted as backlog (issue #1816). Cancelling the
// in-flight run is the agents domain's responsibility.
func (s *Service) CancelWorkObject(ctx context.Context, projectID, canonicalID, cancelledStatus string) (bool, error) {
	return s.transitionWorkObject(ctx, projectID, canonicalID, WorkObjectTransition{
		ToStatus: cancelledStatus,
	})
}

// propertyValuesEqual compares a stored property value with an expected one.
// JSONB decoding yields map/slice/float types that DeepEqual treats as
// distinct from the Go literal a caller would pass, so the textual form is the
// fallback — the same comparison reaction property matches use.
func propertyValuesEqual(a, b any) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	return fmt.Sprint(a) == fmt.Sprint(b)
}

// workObjectLockKey returns the advisory-lock identity a work-status write must
// serialize on. It must agree with the identity the writer uses, or two writers
// take different locks for one row and race:
//
//   - an object with an external reference is always locked by that reference,
//     because CreateOrUpdateByExternalRef upserts it under this lock;
//   - otherwise a key (content hash, entity name, seed key) identifies it;
//   - otherwise the canonical ID is the only handle, and the transition uses the
//     per-object lock.
//
// The external reference comes first on purpose: a source-synced object also
// carrying a key (a legacy row, or a key a patch set) must not be reachable
// under two different locks.
func workObjectLockKey(head *GraphObject) string {
	if head == nil {
		return ""
	}
	if ref, ok := ExternalRefFromProperties(head.Properties); ok {
		return ref.LockKey()
	}
	if head.Key != nil && *head.Key != "" {
		return *head.Key
	}
	return ""
}

// transitionWorkObject is the shared single-status writer. Board-enabled types
// never mutate status in place: every transition creates the next version under
// the per-object advisory lock and writes both the status column and
// properties["status"], so the two copies can never diverge (the ContentHash is
// computed from properties+status+key+labels, repository.go:computeContentHash).
func (s *Service) transitionWorkObject(ctx context.Context, projectID, canonicalID string, t WorkObjectTransition) (bool, error) {
	pid, err := uuid.Parse(projectID)
	if err != nil {
		return false, err
	}
	cid, err := uuid.Parse(canonicalID)
	if err != nil {
		return false, err
	}

	// Read the HEAD once to learn which identity a concurrent writer locks on:
	// the external reference when the object has one, otherwise its internal
	// key. The reference comes first deliberately — CreateOrUpdateByExternalRef
	// upserts under that lock, so a row carrying both would otherwise be
	// writable under two different locks at once. A keyless object is still a
	// claimable work item — the canonical ID is the only addressable handle it
	// needs.
	head, err := s.repo.GetHeadByCanonicalID(ctx, s.repo.DB(), pid, cid, nil)
	if err != nil {
		if errors.Is(err, apperror.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if head == nil {
		return false, nil
	}

	tx, err := s.repo.BeginTx(ctx)
	if err != nil {
		return false, err
	}
	defer s.rollbackTx(tx)

	if lockKey := workObjectLockKey(head); lockKey != "" {
		if err := s.repo.AcquireObjectUpsertLock(ctx, tx.Tx, pid, head.Type, lockKey); err != nil {
			return false, err
		}
	} else if err := s.repo.AcquireObjectLock(ctx, tx.Tx, cid); err != nil {
		return false, err
	}

	// Re-read the HEAD inside the lock so the from-status assert is serialized
	// against any concurrent writer creating a new version.
	lockedHead, err := s.repo.GetHeadByCanonicalID(ctx, tx.Tx, pid, cid, nil)
	if err != nil {
		if errors.Is(err, apperror.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if lockedHead == nil {
		return false, nil
	}

	// Work state is deliberately not gated by the source write policy (#1701):
	// status, assignee and the review fields belong to the platform, not to the
	// mirrored content, and a work item whose content is read-only must stay
	// claimable, blockable and completable. A transition writes only those
	// fields — never a property the source owns — so it cannot overwrite the
	// mirror.

	if t.FromStatus != "" {
		status := ""
		if lockedHead.Status != nil {
			status = *lockedHead.Status
		}
		if status != t.FromStatus {
			return false, nil // lost race: another writer already transitioned it
		}
	}
	// A property-bound transition describes one exact HEAD state. If the
	// properties it names no longer match, the fact belongs to an older version
	// and must not be stamped onto the current one.
	for key, want := range t.RequireProperties {
		if !propertyValuesEqual(lockedHead.Properties[key], want) {
			return false, nil
		}
	}

	actorType := ActorSystem
	assignee := lockedHead.Assignee
	if t.ClearAssignee {
		assignee = nil
	}
	if t.SetAssignee != nil {
		if *t.SetAssignee == "" {
			assignee = nil
		} else {
			v := *t.SetAssignee
			assignee = &v
		}
	}
	toStatus := t.ToStatus
	if t.KeepStatus && lockedHead.Status != nil {
		toStatus = *lockedHead.Status
	}
	prevStatus := ""
	if lockedHead.Status != nil {
		prevStatus = *lockedHead.Status
	}
	newProps := withStatusProperty(lockedHead.Properties, toStatus)
	for key, value := range t.SetProperties {
		newProps[key] = value
	}
	newVersion := &GraphObject{
		Type:       lockedHead.Type,
		Name:       lockedHead.Name,
		Key:        lockedHead.Key,
		Namespace:  lockedHead.Namespace,
		Status:     &toStatus,
		Assignee:   assignee,
		Properties: newProps,
		Labels:     lockedHead.Labels,
		ActorType:  &actorType,
		// Preserve versioned metadata from the locked HEAD so a status transition
		// never silently drops provenance, extraction confidence, review fields,
		// schema version, the merge ledger, or the migration archive.
		ExtractionConfidence: lockedHead.ExtractionConfidence,
		NeedsReview:          lockedHead.NeedsReview,
		ReviewedBy:           lockedHead.ReviewedBy,
		ReviewedAt:           lockedHead.ReviewedAt,
		SchemaVersion:        lockedHead.SchemaVersion,
		MigrationArchive:     lockedHead.MigrationArchive,
		MergedToCanonicalID:  lockedHead.MergedToCanonicalID,
	}
	if t.SetNeedsReview != nil {
		newVersion.NeedsReview = t.SetNeedsReview
	}
	if t.SetReviewedBy != nil {
		newVersion.ReviewedBy = t.SetReviewedBy
	}
	if t.SetReviewedAt != nil {
		newVersion.ReviewedAt = t.SetReviewedAt
	}
	// Record the explicit change summary for this transition. The work path is
	// the only writer of work status, so without this every board-history entry
	// for a claim/complete/block/approve/request-changes/reassign/set-status move
	// could only be *derived* by diffing versions (#1850). The summary is built
	// from the same property diff the general update path uses, plus the assignee
	// (a built-in column, appended as a synthetic `/assignee` path) so the two
	// surfaces never disagree; it is nil when nothing changed.
	newVersion.ChangeSummary = workTransitionChangeSummary(lockedHead.Properties, prevStatus, newProps, lockedHead.Assignee, assignee)
	if err := s.repo.CreateVersion(ctx, tx.Tx, lockedHead, newVersion); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}

	// Emit after commit (never inside the transaction): the event is advisory
	// and must not roll back with the write. The reassign path emits `assigned`;
	// every other status transition emits `status_changed` only when the status
	// actually moved.
	if t.EmitAssigned {
		s.emitObjectAssigned(ctx, projectID, canonicalID, head.Type, newVersion.Version, toStatus, prevStatus, assignee)
	} else if toStatus != prevStatus {
		s.emitObjectStatusChanged(ctx, projectID, canonicalID, head.Type, newVersion.Version, toStatus, prevStatus, assigneeOrEmpty(assignee), t.ReworkAgentID)
	}
	return true, nil
}

// emitObjectStatusChanged emits a graph_object entity.status_changed event
// (no-op if events not wired). The payload carries the new status, the previous
// status, and the assignee so reaction dispatch can match the status_changed
// signal without a second graph read. When reworkAgentID is non-nil it is
// carried as "rework_agent_id" so the owning agent can be suppressed from
// re-dispatch.
func (s *Service) emitObjectStatusChanged(ctx context.Context, projectID, canonicalID, objType string, version int, newStatus, previousStatus, assignee string, reworkAgentID *uuid.UUID) {
	if s.events == nil {
		return
	}
	s.events.EmitStatusChanged(ctx, events.EntityGraphObject, canonicalID, projectID, &events.EmitOptions{
		Version:    &version,
		ObjectType: objType,
		Data:       statusChangeData(newStatus, previousStatus, assignee, reworkAgentID),
	})
}

// emitObjectAssigned emits a graph_object entity.assigned event (no-op if events
// not wired). The payload carries the new status, the previous status (equal
// under a status-preserving reassign), and the new assignee.
func (s *Service) emitObjectAssigned(ctx context.Context, projectID, canonicalID, objType string, version int, newStatus, previousStatus string, assignee *string) {
	if s.events == nil {
		return
	}
	s.events.EmitAssigned(ctx, events.EntityGraphObject, canonicalID, projectID, &events.EmitOptions{
		Version:    &version,
		ObjectType: objType,
		Data:       statusChangeData(newStatus, previousStatus, assigneeOrEmpty(assignee), nil),
	})
}

// statusChangeData builds the event payload carrying the new status, previous
// status, and assignee for status_changed/assigned events. reworkAgentID, when
// non-nil, adds the "rework_agent_id" marker used to suppress the owning
// agent's re-dispatch on a request-changes transition.
func statusChangeData(newStatus, previousStatus, assignee string, reworkAgentID *uuid.UUID) map[string]any {
	data := make(map[string]any, 4)
	if newStatus != "" {
		data["status"] = newStatus
	}
	if previousStatus != "" {
		data["previousStatus"] = previousStatus
	}
	if assignee != "" {
		data["assignee"] = assignee
	}
	if reworkAgentID != nil {
		data["rework_agent_id"] = reworkAgentID.String()
	}
	return data
}

// assigneeOrEmpty dereferences a nil-able assignee pointer to a string.
func assigneeOrEmpty(a *string) string {
	if a == nil {
		return ""
	}
	return *a
}

// withStatusProperty returns a copy of props with the built-in "status" key set
// to status, keeping the status column and properties["status"] consistent so a
// later write cannot clobber the transition back to the old value.
func withStatusProperty(props map[string]any, status string) map[string]any {
	out := make(map[string]any, len(props)+1)
	for k, v := range props {
		out[k] = v
	}
	out["status"] = status
	return out
}

// workTransitionChangeSummary builds the explicit change summary for a
// single-work-status transition. It reuses computeChangeSummary for the property
// diff — the status mirror in properties is the only property a transition
// changes — but normalizes the previous status onto the old properties first, so
// the status *move* is recorded as an updated `/status` (prev → new) even on the
// first transition, when the create path stored the status only in the column.
// The assignee is a built-in column, so when it moves it is appended as a
// synthetic `/assignee` path in the same RFC 6901 shape. Recording both keeps
// the stored summary — which the board history prefers over its derived
// status/assignee diff (gateway object_preview.go) — complete, so a transition
// can never hide the assignee change. Returns nil when neither the status nor
// the assignee changed (a no-op transition records no change).
func workTransitionChangeSummary(oldProps map[string]any, oldStatus string, newProps map[string]any, oldAssignee, newAssignee *string) map[string]any {
	summary := computeChangeSummary(withStatusProperty(oldProps, oldStatus), newProps)
	if assigneeOrEmpty(oldAssignee) == assigneeOrEmpty(newAssignee) {
		return summary
	}
	if summary == nil {
		summary = map[string]any{
			"added":   map[string]any{},
			"removed": []string{},
			"updated": map[string]any{},
			"paths":   []string{},
			"meta":    map[string]any{"added": 0, "removed": 0, "updated": 0},
		}
	}
	updated, _ := summary["updated"].(map[string]any)
	if updated == nil {
		updated = map[string]any{}
		summary["updated"] = updated
	}
	updated["/assignee"] = map[string]any{
		"from": assigneeSummaryValue(oldAssignee),
		"to":   assigneeSummaryValue(newAssignee),
	}
	paths, _ := summary["paths"].([]string)
	summary["paths"] = append(paths, "/assignee")
	if meta, ok := summary["meta"].(map[string]any); ok {
		meta["updated"] = len(updated)
	}
	return summary
}

// assigneeSummaryValue renders a nullable assignee for the change summary: nil
// becomes JSON null so a cleared assignee reads as an explicit change rather
// than a missing one.
func assigneeSummaryValue(a *string) any {
	if a == nil {
		return nil
	}
	return *a
}

// ListWorkObjectsByStatus returns the HEAD projections of board-enabled work
// objects currently in the given status, on the main graph. projectID empty
// means all projects; olderThan non-zero restricts to objects whose HEAD was
// last written before olderThan.
//
// Board-enabled detection (P4): an object is board-enabled when its type carries
// the per-type `boardEnabled` schema flag, resolved from the schema packs. This
// replaces the P2 `assignee IS NOT NULL` proxy.
func (s *Service) ListWorkObjectsByStatus(ctx context.Context, projectID, status string, olderThan time.Time, limit int) ([]*WorkObjectHead, error) {
	var pid *uuid.UUID
	if projectID != "" {
		p, err := uuid.Parse(projectID)
		if err != nil {
			return nil, err
		}
		pid = &p
	}
	boardRefs, err := s.repo.listBoardEnabledTypeRefs(ctx, pid)
	if err != nil {
		return nil, err
	}
	objs, err := s.repo.listWorkObjectsByStatus(ctx, boardRefs, status, olderThan, limit)
	if err != nil {
		return nil, err
	}
	heads := make([]*WorkObjectHead, len(objs))
	for i, o := range objs {
		heads[i] = workObjectHead(o)
	}
	return heads, nil
}

// ListWorkItemVersions returns every non-deleted version of board-enabled work
// objects in a project whose canonical id is relevant to a stats window:
// currently open (HEAD status != doneStatus) or last written at/after since.
// Ordered by canonical id then version ascending. It backs the work-insights
// stats endpoint (issue #1811) and returns the narrow WorkItemVersion projection
// — identity, version, status and created_at — not full GraphObject rows, since
// it scans every version of every item in the project (issue #1817).
//
// Unlike the list-status siblings, an empty projectID is an error here rather
// than "all projects": the endpoint is always project-scoped, and the
// all-projects shape is the multi-tenant leak listBoardEnabledTypeRefs warns
// about.
func (s *Service) ListWorkItemVersions(ctx context.Context, projectID, doneStatus string, since time.Time) ([]*WorkItemVersion, error) {
	pid, err := uuid.Parse(projectID)
	if err != nil {
		return nil, fmt.Errorf("list work item versions: invalid project id: %w", err)
	}
	boardRefs, err := s.repo.listBoardEnabledTypeRefs(ctx, &pid)
	if err != nil {
		return nil, err
	}
	return s.repo.listBoardWorkObjectVersions(ctx, boardRefs, doneStatus, since)
}

// ListWorkItems returns the board projection of board-enabled work objects:
// the HEAD joined to its latest run (execution status, failure class, run
// count) via subject_object_id = canonical_id. status empty returns every
// status; typeName empty returns every board-enabled type. Items are ordered by
// updated_at descending, and limit is applied per (project, type) — the newest
// limit rows of each type — so a busy type cannot crowd the others out. The
// Unroutable flag is left false here — it is a derived, agents-domain predicate
// the caller overlays.
func (s *Service) ListWorkItems(ctx context.Context, projectID, status, typeName string, limit int) ([]*WorkItem, error) {
	var pid *uuid.UUID
	if projectID != "" {
		p, err := uuid.Parse(projectID)
		if err != nil {
			return nil, err
		}
		pid = &p
	}
	boardRefs, err := s.repo.listBoardEnabledTypeRefs(ctx, pid)
	if err != nil {
		return nil, err
	}
	objs, err := s.repo.listBoardWorkObjects(ctx, boardRefs, status, typeName, limit)
	if err != nil {
		return nil, err
	}
	return s.workItemsFromObjects(ctx, objs)
}

// ListWorkItemsWorkingOn returns the board projection of the items an agent
// definition is executing right now: the board-enabled objects whose subject
// carries a live run attributed to the definition (run.agent_definition_id,
// falling back to the agent row's — see listWorkingWorkObjects). Rows are newest
// first and limit is a plain cap: this feeds the agent dashboard's "Working on
// now" box, not a board page.
func (s *Service) ListWorkItemsWorkingOn(ctx context.Context, projectID, agentDefinitionID string, limit int) ([]*WorkItem, error) {
	var pid *uuid.UUID
	if projectID != "" {
		p, err := uuid.Parse(projectID)
		if err != nil {
			return nil, err
		}
		pid = &p
	}
	boardRefs, err := s.repo.listBoardEnabledTypeRefs(ctx, pid)
	if err != nil {
		return nil, err
	}
	objs, err := s.repo.listWorkingWorkObjects(ctx, boardRefs, agentDefinitionID, limit)
	if err != nil {
		return nil, err
	}
	return s.workItemsFromObjects(ctx, objs)
}

// workItemsFromObjects builds the board projection of already-selected HEAD
// rows: the latest run (execution status, failure class, run count) and the
// block, both keyed by canonical id so the join costs one query each.
func (s *Service) workItemsFromObjects(ctx context.Context, objs []*GraphObject) ([]*WorkItem, error) {
	canonicalIDs := make([]uuid.UUID, 0, len(objs))
	projectIDs := make([]uuid.UUID, 0, 1)
	seenProject := make(map[uuid.UUID]struct{}, 1)
	for _, o := range objs {
		canonicalIDs = append(canonicalIDs, o.CanonicalID)
		if _, ok := seenProject[o.ProjectID]; !ok {
			seenProject[o.ProjectID] = struct{}{}
			projectIDs = append(projectIDs, o.ProjectID)
		}
	}
	runs, err := s.repo.listLatestRunsForSubjects(ctx, canonicalIDs)
	if err != nil {
		return nil, err
	}
	blocks, err := s.repo.listWorkBlocksForSubjects(ctx, canonicalIDs)
	if err != nil {
		return nil, err
	}
	claims, err := s.repo.listWorkObjectClaimsForSubjects(ctx, projectIDs, canonicalIDs)
	if err != nil {
		return nil, err
	}

	items := make([]*WorkItem, 0, len(objs))
	for _, o := range objs {
		item := &WorkItem{
			ProjectID:   o.ProjectID.String(),
			CanonicalID: o.CanonicalID.String(),
			Type:        o.Type,
			Name:        o.Name,
			Ref:         ObjectRef(o.CanonicalID),
			Properties:  o.Properties,
			Version:     o.Version,
			UpdatedAt:   o.UpdatedAt,
		}
		if o.Key != nil {
			item.Key = *o.Key
		}
		if o.Status != nil {
			item.Status = *o.Status
		}
		if o.Assignee != nil {
			item.Assignee = *o.Assignee
		}
		if o.NeedsReview != nil {
			item.NeedsReview = *o.NeedsReview
		}
		if run := runs[o.CanonicalID]; run != nil {
			item.LatestRunStatus = run.Status
			item.LatestRunID = run.RunID
			item.LatestRunAgentName = run.AgentName
			item.NextRunAt = run.NextRunAt
			item.RunCount = run.RunCount
			item.IsWorking = runstatus.IsLive(runstatus.Status(run.Status))
			// Queued is "the run exists but no worker has it". The run status
			// alone cannot say that: a run is created submitted and its job goes
			// pending in the same transaction, so the job row — not the run — is
			// what changes when a worker claims it. The projection resolves it in
			// SQL so the two statuses are compared where both rows are joined.
			item.LatestRunQueued = run.Queued
			if !run.CreatedAt.IsZero() {
				item.LatestRunAgeSeconds = int(time.Since(run.CreatedAt).Seconds())
			}
			if run.FailureClass != nil {
				item.LatestRunFailureClass = *run.FailureClass
			}
		}
		if block := blocks[o.CanonicalID]; block != nil {
			item.Blocked = true
			item.BlockReason = block.Reason
			if block.FailureClass != nil {
				item.BlockFailureClass = *block.FailureClass
			}
			item.BlockedAt = block.BlockedAt
		}
		if claim := claims[o.CanonicalID]; claim != nil {
			item.ClaimedByRunID = claim.RunID
			item.ClaimedByAgentName = claim.AgentName
			acquiredAt := claim.AcquiredAt
			expiresAt := claim.ExpiresAt
			item.ClaimedAt = &acquiredAt
			item.ClaimExpiresAt = &expiresAt
		}
		items = append(items, item)
	}
	return items, nil
}

// FindHeadObjectByTypeAndKey returns the HEAD graph object for a type/key,
// including properties. The source workflow dispatcher uses it to compare the
// stored head SHA before resetting a lane to ready.
func (s *Service) FindHeadObjectByTypeAndKey(ctx context.Context, projectID, objType, key string) (*GraphObject, error) {
	pid, err := uuid.Parse(projectID)
	if err != nil {
		return nil, err
	}
	return s.repo.FindHeadByTypeAndKey(ctx, s.repo.DB(), pid, nil, objType, key)
}

// FindHeadObjectByExternalRef returns the HEAD graph object for a source-scoped
// external coordinate, including properties. Source-synced objects (GitHub
// issues, pull requests, review lanes) have no key; their identity is the
// source registration plus the provider coordinate in properties.
func (s *Service) FindHeadObjectByExternalRef(ctx context.Context, projectID, objType string, ref ExternalRefIdentity) (*GraphObject, error) {
	pid, err := uuid.Parse(projectID)
	if err != nil {
		return nil, err
	}
	return s.repo.FindHeadByExternalRef(ctx, s.repo.DB(), pid, nil, objType, ref)
}
