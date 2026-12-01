package graph

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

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
	// writer but the owning source's changeset. A PATCH, upsert, tombstone,
	// status change or branch merge that would version one is refused with 409
	// source_owned.
	SourceWritePolicyExclusive = "exclusive"
)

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

// sourceOwnedWriteRefusal decides whether a non-changeset write against head
// must be refused. It is pure so the decision is testable without a database:
// the caller has already loaded head and its owner's policy.
//
// Only a HEAD that is actually owned by a source under the exclusive policy is
// refused. synthesized/adopted rows and shared-policy sources are untouched, and
// an empty policy is treated as shared.
func sourceOwnedWriteRefusal(head *GraphObject, policy string) *apperror.Error {
	if head == nil || head.DataClass != DataClassSource || head.OwnerSourceID == nil {
		return nil
	}
	if policy != SourceWritePolicyExclusive {
		return nil
	}
	owner := *head.OwnerSourceID
	return apperror.New(409, "source_owned",
		fmt.Sprintf("object is owned by source %s, which accepts writes only through its own changeset", owner),
	).WithDetails(map[string]any{"source_id": owner.String()})
}

// GuardSourceOwnedWrite refuses a write that would version a source-owned object
// whose owner opted into exclusive writes (#1701). It is the check every
// non-changeset write path runs against the HEAD it is about to supersede; the
// changeset path is the owner's own write path and does not call it.
//
// The lookup is skipped for every row that is not source-owned, so an ordinary
// object costs no extra query.
func (r *Repository) GuardSourceOwnedWrite(ctx context.Context, db bun.IDB, projectID uuid.UUID, head *GraphObject) error {
	if head == nil || head.DataClass != DataClassSource || head.OwnerSourceID == nil {
		return nil
	}
	policy, err := r.SourceWritePolicy(ctx, db, projectID, *head.OwnerSourceID)
	if err != nil {
		return err
	}
	return sourceOwnedWriteRefusal(head, policy)
}

// GuardSourceOwnedWriteForSource is GuardSourceOwnedWrite with the writer's own
// source identity. A write by the source that owns the HEAD is allowed: a typed
// connector syncs its own objects through an upsert, and that is the owner
// writing its own record, not a third party (#1701). A nil writer source — a
// key-based upsert or any other non-source path — is checked exactly like
// GuardSourceOwnedWrite.
func (r *Repository) GuardSourceOwnedWriteForSource(ctx context.Context, db bun.IDB, projectID uuid.UUID, head *GraphObject, writerSourceID *string) error {
	if head != nil && head.OwnerSourceID != nil && writerSourceID != nil && *writerSourceID != "" {
		if owner, err := uuid.Parse(*writerSourceID); err == nil && owner == *head.OwnerSourceID {
			return nil
		}
	}
	return r.GuardSourceOwnedWrite(ctx, db, projectID, head)
}

// SourceOwnedExclusiveIDs returns the subset of ids (physical ids or canonical
// ids) whose HEAD is source-owned by a source under the exclusive write policy.
// A batch writer uses it to refuse a whole request's source-owned targets in one
// query instead of one round trip per object.
func (r *Repository) SourceOwnedExclusiveIDs(ctx context.Context, projectID uuid.UUID, ids []uuid.UUID) (map[uuid.UUID]bool, error) {
	blocked := make(map[uuid.UUID]bool, len(ids))
	if len(ids) == 0 {
		return blocked, nil
	}
	var rows []struct {
		ID          uuid.UUID `bun:"id"`
		CanonicalID uuid.UUID `bun:"canonical_id"`
	}
	err := r.db.NewRaw(`
		SELECT go.id, go.canonical_id
		FROM kb.graph_objects go
		JOIN kb.sources s ON s.id = go.owner_source_id AND s.project_id = go.project_id
		WHERE go.project_id = ?
		  AND go.supersedes_id IS NULL
		  AND go.deleted_at IS NULL
		  AND go.data_class = ?
		  AND s.write_policy = ?
		  AND (go.id IN (?) OR go.canonical_id IN (?))`,
		projectID, DataClassSource, SourceWritePolicyExclusive,
		bun.In(ids), bun.In(ids),
	).Scan(ctx, &rows)
	if err != nil {
		return nil, apperror.NewDatabase("Database operation failed", err)
	}
	for _, row := range rows {
		blocked[row.ID] = true
		blocked[row.CanonicalID] = true
	}
	return blocked, nil
}

// RefuseMergeOverExclusiveSourceObjects refuses a merge that would version a
// target object owned by an exclusive source (#1701). A merge is one user
// action, not a per-item batch, so the refusal is the whole merge: applying it
// partially would leave the branch half-merged with no source able to finish the
// source-owned half.
//
// Only summaries that actually write are considered — an unchanged object, an
// already-merged ledger row, or an addition with no target head cannot change a
// target object. The owner policies are read in one query.
func (s *Service) RefuseMergeOverExclusiveSourceObjects(
	ctx context.Context,
	projectID uuid.UUID,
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
		switch sum.Status {
		case "unchanged", "merged":
			continue
		}
		var head *BranchObjectHead
		if targetObjects[sum.CanonicalID] != nil {
			head = targetObjects[sum.CanonicalID]
		} else if sum.TargetHeadID != nil {
			head = byID[*sum.TargetHeadID]
		}
		if head == nil || head.DataClass != DataClassSource || head.OwnerSourceID == nil {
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
	for _, head := range heads {
		policy := policies[*head.OwnerSourceID]
		if policy == "" {
			policy = SourceWritePolicyShared
		}
		row := &GraphObject{
			DataClass:     head.DataClass,
			OwnerSourceID: head.OwnerSourceID,
		}
		if err := sourceOwnedWriteRefusal(row, policy); err != nil {
			return err
		}
	}
	return nil
}
