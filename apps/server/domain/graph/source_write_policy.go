package graph

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// Source write policies (#1701). kb.sources.write_policy decides whether the
// objects a source owns are a mirror only that source may change.
const (
	// SourceWritePolicyShared keeps the pre-#1701 behaviour: any writer may
	// version a source-owned object and the new version inherits the owner
	// stamp. It is the column default, so no existing source changes behaviour
	// until it opts in.
	SourceWritePolicyShared = "shared"
	// SourceWritePolicyExclusive makes a source-owned object read-only to every
	// writer but the owning source and the principals listed in
	// kb.source_write_principals. A PATCH, upsert, tombstone, restore or branch
	// merge that would version one is refused with 409 source_owned.
	//
	// Work state is exempt: status and assignee are platform-owned on a work
	// object, so a board item stays claimable and completable while its mirrored
	// content is read-only (#1701/#1702).
	SourceWritePolicyExclusive = "exclusive"
)

// Source write principal kinds (kb.source_write_principals.principal_kind).
const (
	// SourcePrincipalUser is one project member.
	SourcePrincipalUser = "user"
	// SourcePrincipalAgent is one agent.
	SourcePrincipalAgent = "agent"
	// SourcePrincipalRole is every project member holding a role.
	SourcePrincipalRole = "role"
	// SourcePrincipalProject is every project member and agent — the explicit
	// "this source is collaborative" case under an otherwise exclusive policy.
	SourcePrincipalProject = "project"
)

// Source capability values. One capability today: content writes. Work state
// (status/assignee) is never gated, so it has no capability.
const SourceCapabilityWrite = "write"

// SourceWritePrincipal is one additional writer allowed on a source's objects
// under the exclusive policy. It is project-scoped data, not configuration, so
// revoking a permission is a DELETE and auditing it is a query.
type SourceWritePrincipal struct {
	bun.BaseModel `bun:"table:kb.source_write_principals,alias:swp"`

	ID          uuid.UUID  `bun:"id,pk,type:uuid" json:"id"`
	ProjectID   uuid.UUID  `bun:"project_id,type:uuid,notnull" json:"projectId"`
	SourceID    uuid.UUID  `bun:"source_id,type:uuid,notnull" json:"sourceId"`
	Kind        string     `bun:"principal_kind,notnull" json:"kind"`
	PrincipalID *uuid.UUID `bun:"principal_id,type:uuid" json:"principalId,omitempty"`
	Role        *string    `bun:"principal_role" json:"role,omitempty"`
	Capability  string     `bun:"capability,notnull,default:'write'" json:"capability"`
	CreatedAt   time.Time  `bun:"created_at,notnull,default:now()" json:"createdAt"`
}

// SourceWritePolicy returns the write policy of one source. A source row that
// no longer exists reads as shared: the default is the safe side, because
// treating a vanished owner as exclusive would lock its objects to every writer
// for good.
func (r *Repository) SourceWritePolicy(ctx context.Context, db bun.IDB, projectID, sourceID uuid.UUID) (string, error) {
	var policy string
	err := db.NewRaw(
		`SELECT write_policy FROM kb.sources WHERE id = ? AND project_id = ?`,
		sourceID, projectID,
	).Scan(ctx, &policy)
	if errors.Is(err, sql.ErrNoRows) {
		return SourceWritePolicyShared, nil
	}
	if err != nil {
		return "", apperror.NewDatabase("Database operation failed", err)
	}
	return policy, nil
}

// SourceWritePolicies returns the write policy of each requested source,
// omitting ids that have no row. Callers treat a missing entry as shared, the
// same rule SourceWritePolicy applies to a single id.
func (r *Repository) SourceWritePolicies(ctx context.Context, db bun.IDB, projectID uuid.UUID, sourceIDs []uuid.UUID) (map[uuid.UUID]string, error) {
	policies := make(map[uuid.UUID]string, len(sourceIDs))
	if len(sourceIDs) == 0 {
		return policies, nil
	}
	var rows []struct {
		ID          uuid.UUID `bun:"id"`
		WritePolicy string    `bun:"write_policy"`
	}
	err := db.NewRaw(
		`SELECT id, write_policy FROM kb.sources WHERE project_id = ? AND id IN (?)`,
		projectID, bun.In(sourceIDs),
	).Scan(ctx, &rows)
	if err != nil {
		return nil, apperror.NewDatabase("Database operation failed", err)
	}
	for _, row := range rows {
		policies[row.ID] = row.WritePolicy
	}
	return policies, nil
}

// ListSourceWritePrincipals returns the additional writers of each requested
// source, grouped by source. A source with no rows is absent from the map, which
// reads as "owner only" under the exclusive policy.
func ListSourceWritePrincipals(ctx context.Context, db bun.IDB, projectID uuid.UUID, sourceIDs []uuid.UUID) (map[uuid.UUID][]SourceWritePrincipal, error) {
	principals := make(map[uuid.UUID][]SourceWritePrincipal, len(sourceIDs))
	if len(sourceIDs) == 0 {
		return principals, nil
	}
	var rows []SourceWritePrincipal
	err := db.NewSelect().
		Model(&rows).
		Where("project_id = ?", projectID).
		Where("source_id IN (?)", bun.In(sourceIDs)).
		Scan(ctx)
	if err != nil {
		return nil, apperror.NewDatabase("Database operation failed", err)
	}
	for _, row := range rows {
		principals[row.SourceID] = append(principals[row.SourceID], row)
	}
	return principals, nil
}

// ReplaceSourceWritePrincipals replaces a source's principal list. A nil slice
// clears the list. Replace semantics keep the API contract simple ("this is the
// list") and make removal a DELETE rather than a diff the caller has to compute.
// It runs on the caller's connection, so a caller inside a transaction gets
// atomicity with the rest of its write.
func ReplaceSourceWritePrincipals(ctx context.Context, db bun.IDB, projectID, sourceID uuid.UUID, principals []SourceWritePrincipal) error {
	if _, err := db.NewDelete().
		Model((*SourceWritePrincipal)(nil)).
		Where("project_id = ?", projectID).
		Where("source_id = ?", sourceID).
		Exec(ctx); err != nil {
		return apperror.NewDatabase("failed to clear source write principals", err)
	}
	if len(principals) == 0 {
		return nil
	}
	rows := make([]SourceWritePrincipal, 0, len(principals))
	for _, p := range principals {
		p.ID = uuid.New()
		p.ProjectID = projectID
		p.SourceID = sourceID
		if p.Capability == "" {
			p.Capability = SourceCapabilityWrite
		}
		p.CreatedAt = time.Now()
		rows = append(rows, p)
	}
	if _, err := db.NewInsert().Model(&rows).Exec(ctx); err != nil {
		return apperror.NewDatabase("failed to store source write principals", err)
	}
	return nil
}

// sourceWriteActor is the resolved principal of one write. Role is filled only
// for a user actor; it is the project role that a 'role' principal matches.
type sourceWriteActor struct {
	Type string
	ID   *uuid.UUID
	Role string
}

// isOwner reports whether the actor is the source that owns the object. The
// owner writes its own mirror through its changeset or its external-ref upsert;
// that is the source writing its own record, not a third party.
func (a sourceWriteActor) isOwner(owner uuid.UUID) bool {
	return a.Type == ActorSource && a.ID != nil && *a.ID == owner
}

// sourceWritePermitted is the pure authorization decision: may this actor write
// content of an object owned by owner under the exclusive policy? The owner
// source always may; otherwise the actor must match a listed principal.
//
// It is pure so the decision is testable without a database and so the merge
// path and the single-object path cannot disagree.
func sourceWritePermitted(owner uuid.UUID, principals []SourceWritePrincipal, actor sourceWriteActor) bool {
	if actor.isOwner(owner) {
		return true
	}
	for _, p := range principals {
		if p.Capability != "" && p.Capability != SourceCapabilityWrite {
			continue
		}
		switch p.Kind {
		case SourcePrincipalUser:
			if actor.Type == ActorUser && actor.ID != nil && p.PrincipalID != nil && *actor.ID == *p.PrincipalID {
				return true
			}
		case SourcePrincipalAgent:
			if actor.Type == ActorAgent && actor.ID != nil && p.PrincipalID != nil && *actor.ID == *p.PrincipalID {
				return true
			}
		case SourcePrincipalRole:
			if actor.Type == ActorUser && actor.Role != "" && p.Role != nil && *p.Role == actor.Role {
				return true
			}
		case SourcePrincipalProject:
			// The explicit collaborative case: every writer the project already
			// admits may edit this source's objects. The actor is identified by
			// the authenticated request (or the agent run stamp) and reached this
			// guard only after project access was decided, so "attributed" is the
			// whole test — an unidentified writer (system, background job with no
			// user or agent) still is not a project member.
			if (actor.Type == ActorUser || actor.Type == ActorAgent) && actor.ID != nil {
				return true
			}
		}
	}
	return false
}

// sourceOwnedWriteRefusal builds the 409 every refused write returns. The details
// carry the owning source so a client can name it (and offer to change the
// policy) without parsing the message.
func sourceOwnedWriteRefusal(owner uuid.UUID) *apperror.Error {
	return apperror.New(409, "source_owned",
		fmt.Sprintf("object is owned by source %s, whose write policy excludes this writer", owner),
	).WithDetails(map[string]any{"source_id": owner.String()})
}

// sourceWriteActorFromContext resolves the acting principal of a graph write.
// The actor follows the same precedence as attribution: a WithActor-stamped
// actor wins, otherwise the caller's authenticated user id is the actor. The
// fallback matters: an ordinary HTTP request carries no actor stamp, and using
// nil there would make a listed user principal unmatchable — the guard would
// refuse the very people the source invited.
func sourceWriteActorFromContext(ctx context.Context, fallbackActorID *uuid.UUID) sourceWriteActor {
	actorType, actorID := actorFromContext(ctx, fallbackActorID)
	return sourceWriteActor{Type: actorType, ID: actorID}
}

// projectRole reads a user's role in the project, or "" when the user is not a
// member. A non-member cannot match a role principal.
func (r *Repository) projectRole(ctx context.Context, db bun.IDB, projectID, userID uuid.UUID) (string, error) {
	var role string
	err := db.NewRaw(
		`SELECT role FROM kb.project_memberships WHERE project_id = ? AND user_id = ?`,
		projectID, userID,
	).Scan(ctx, &role)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", apperror.NewDatabase("Database operation failed", err)
	}
	return role, nil
}

// applySourceOwnership stamps an object written through a source identity as
// owned by that source (#1701). The identity an external-ref upsert carries is
// the source registration the record belongs to, so the mirror is source
// content, not synthesis.
func applySourceOwnership(obj *GraphObject, writerSourceID *string) {
	if obj == nil || writerSourceID == nil || *writerSourceID == "" {
		return
	}
	id, err := uuid.Parse(*writerSourceID)
	if err != nil {
		return
	}
	obj.DataClass = DataClassSource
	obj.OwnerSourceID = &id
}

// applySourceOwnershipIfUnowned stamps ownership on an update only when the HEAD
// has no owner. A source-owned row keeps its owner: promotion of a synthesized
// row is intended (that is how a mirror written before ownership stamping
// converges), but ownership must never migrate from one source to another just
// because a different source wrote the same reference under a shared policy.
func applySourceOwnershipIfUnowned(obj, head *GraphObject, writerSourceID *string) {
	if head != nil && sourceOwnedClass(head.DataClass) && head.OwnerSourceID != nil {
		return
	}
	applySourceOwnership(obj, writerSourceID)
}

// sourceWorkLocalPatch reports whether a PATCH touches only platform-owned work
// state — status and assignee — and therefore never changes source content. Such
// a patch is always allowed on a source-owned object, whatever the policy: an
// exclusive mirror must not make its board item unusable (#1701).
func sourceWorkLocalPatch(req *PatchGraphObjectRequest) bool {
	if req == nil {
		return false
	}
	if req.Name != nil || req.Key != nil || req.BranchID != nil || req.ReplaceLabels || len(req.Labels) > 0 {
		return false
	}
	// Status and Assignee are the platform-owned work fields. A patch may carry
	// them as dedicated fields or as the properties mirror the board writes, so
	// both spellings are work state and neither counts as content.
	for key := range req.Properties {
		switch key {
		case "status", "assignee":
		default:
			return false
		}
	}
	return true
}

// sourceOwnedClass reports whether a data class means a source owns the row.
// 'adopted' is a source that took a synthesized object into its own write path
// (changeset.go), and it carries an owner too — so it is owned by the same rule,
// and a merge that turns a source row into an adopted one does not escape the
// policy.
func sourceOwnedClass(class string) bool {
	return class == DataClassSource || class == DataClassAdopted
}

// sourceOwned reports whether head is a row a live source owns.
func sourceOwned(head *GraphObject) bool {
	return head != nil && sourceOwnedClass(head.DataClass) && head.OwnerSourceID != nil
}

// GuardSourceOwnedWrite refuses a write that would version a source-owned object
// whose owner opted into exclusive writes and whose principal list does not
// include the writer (#1701). It is the check every non-changeset content write
// path runs against the HEAD it is about to supersede; the changeset path is the
// owner's own write path and does not call it.
//
// The lookup is skipped for every row that is not source-owned, so an ordinary
// object costs no extra query. Work-state writes (status/assignee) never call
// this function: they are platform-owned, not source content.
func (r *Repository) GuardSourceOwnedWrite(ctx context.Context, db bun.IDB, projectID uuid.UUID, head *GraphObject, actorID *uuid.UUID) error {
	if !sourceOwned(head) {
		return nil
	}
	owner := *head.OwnerSourceID
	policy, err := r.SourceWritePolicy(ctx, db, projectID, owner)
	if err != nil {
		return err
	}
	if policy != SourceWritePolicyExclusive {
		return nil
	}
	actor := sourceWriteActorFromContext(ctx, actorID)
	if actor.isOwner(owner) {
		return nil
	}
	principals, err := ListSourceWritePrincipals(ctx, db, projectID, []uuid.UUID{owner})
	if err != nil {
		return err
	}
	if actor.Type == ActorUser && actor.ID != nil {
		role, err := r.projectRole(ctx, db, projectID, *actor.ID)
		if err != nil {
			return err
		}
		actor.Role = role
	}
	if sourceWritePermitted(owner, principals[owner], actor) {
		return nil
	}
	return sourceOwnedWriteRefusal(owner)
}

// GuardSourceOwnedWriteForSource is GuardSourceOwnedWrite with the writer's own
// source identity. A write by the source that owns the HEAD is allowed: a typed
// connector syncs its own objects through an upsert, and that is the owner
// writing its own record, not a third party (#1701). A nil writer source — a
// key-based upsert or any other non-source path — is checked exactly like
// GuardSourceOwnedWrite.
func (r *Repository) GuardSourceOwnedWriteForSource(ctx context.Context, db bun.IDB, projectID uuid.UUID, head *GraphObject, writerSourceID *string, actorID *uuid.UUID) error {
	if head != nil && head.OwnerSourceID != nil && writerSourceID != nil && *writerSourceID != "" {
		if owner, err := uuid.Parse(*writerSourceID); err == nil && owner == *head.OwnerSourceID {
			return nil
		}
	}
	return r.GuardSourceOwnedWrite(ctx, db, projectID, head, actorID)
}

// RefuseMergeOverExclusiveSourceObjects refuses a merge that would version a
// target object owned by a source whose policy excludes the caller (#1701). A
// merge is one user action, not a per-item batch, so the refusal is the whole
// merge: applying it partially would leave the branch half-merged with no source
// able to finish the source-owned half.
//
// Only summaries that actually write are considered — an unchanged object, an
// already-merged ledger row, a pair parked for review, or a merge a conflict
// strategy refuses as a whole cannot change a target object. A similarity
// absorption writes the target head it absorbs into, which it names through
// SimilarTargetID rather than CanonicalID, so the head lookup follows that too.
// The owner policies and principal lists are read in one query each.
func (s *Service) RefuseMergeOverExclusiveSourceObjects(
	ctx context.Context,
	projectID uuid.UUID,
	conflictStrategy string,
	similarityAction string,
	summaries []*BranchMergeObjectSummary,
	targetObjects map[uuid.UUID]*BranchObjectHead,
) error {
	byID := make(map[uuid.UUID]*BranchObjectHead, len(targetObjects))
	for _, head := range targetObjects {
		byID[head.ID] = head
	}

	owners := make(map[uuid.UUID]bool)
	heads := make(map[uuid.UUID]*BranchObjectHead)
	for _, sum := range summaries {
		if !mergeSummaryWrites(sum, conflictStrategy, similarityAction) {
			continue
		}
		head := mergeSummaryTargetHead(sum, targetObjects, byID)
		if head == nil || !sourceOwnedClass(head.DataClass) || head.OwnerSourceID == nil {
			continue
		}
		owners[*head.OwnerSourceID] = true
		heads[head.ID] = head
	}
	if len(owners) == 0 {
		return nil
	}

	sourceIDs := make([]uuid.UUID, 0, len(owners))
	for id := range owners {
		sourceIDs = append(sourceIDs, id)
	}
	policies, err := s.repo.SourceWritePolicies(ctx, s.repo.DB(), projectID, sourceIDs)
	if err != nil {
		return err
	}
	principals, err := ListSourceWritePrincipals(ctx, s.repo.DB(), projectID, sourceIDs)
	if err != nil {
		return err
	}
	// A merge has no actor argument: the identity comes from the context. The
	// HTTP merge handler and the MCP merge tool stamp the authenticated user, and
	// a per-agent MCP endpoint stamps the agent. An internal or extraction merge
	// carries neither, which matches only a project or agent principal — the safe
	// side.
	actor := sourceWriteActorFromContext(ctx, nil)
	if actor.Type == ActorUser && actor.ID != nil {
		role, err := s.repo.projectRole(ctx, s.repo.DB(), projectID, *actor.ID)
		if err != nil {
			return err
		}
		actor.Role = role
	}
	for _, head := range heads {
		owner := *head.OwnerSourceID
		if policies[owner] != SourceWritePolicyExclusive {
			continue
		}
		if sourceWritePermitted(owner, principals[owner], actor) {
			continue
		}
		return sourceOwnedWriteRefusal(owner)
	}
	return nil
}

// mergeSummaryWrites reports whether applying one object summary versions a
// target object. It has to agree with applyMerge: a false answer would let a
// write through unchecked, so anything the status and policy cannot prove is a
// no-op counts as a write.
func mergeSummaryWrites(sum *BranchMergeObjectSummary, conflictStrategy, similarityAction string) bool {
	switch sum.Status {
	case "unchanged", "merged":
		return false
	case "conflict":
		// A conflict either blocks the whole merge (nothing is applied) or keeps
		// the target as it is; neither versions a target object.
		switch conflictStrategy {
		case "block", "preserve_target":
			return false
		}
		// Newest-wins with a tie (or an unresolvable reconcile) parks the pair
		// for review. The pre-compute pass records that as "skipped".
		return sum.Resolution != "skipped"
	case "similar":
		// applyMerge recomputes the action from the judge verdict and the preset;
		// "suggest" (and the empty action of the manual presets) writes nothing.
		action := similarityActionForSummary(sum, similarityAction)
		return action != "suggest" && action != ""
	}
	return true
}

// mergeSummaryTargetHead resolves the target-branch HEAD a summary would write.
// CanonicalID is the source object's canonical, which is not on the target for
// an addition or a similarity match, so the summary's own target pointers are
// checked as well.
func mergeSummaryTargetHead(
	sum *BranchMergeObjectSummary,
	targetObjects map[uuid.UUID]*BranchObjectHead,
	byID map[uuid.UUID]*BranchObjectHead,
) *BranchObjectHead {
	// SimilarTargetID and SameEntityTargetID are canonical ids; TargetHeadID is
	// the physical row. Try the canonical map first, then the physical index.
	for _, id := range []*uuid.UUID{sum.SimilarTargetID, sum.SameEntityTargetID, sum.TargetHeadID} {
		if id == nil {
			continue
		}
		if head := targetObjects[*id]; head != nil {
			return head
		}
		if head := byID[*id]; head != nil {
			return head
		}
	}
	return targetObjects[sum.CanonicalID]
}
