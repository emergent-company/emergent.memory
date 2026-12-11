package graph

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/internal/database"
)

// foldDeleteReason is the delete_reason stamped on the tombstone a fold writes
// over the retired duplicate. It makes the one-shot repair identifiable in the
// relationship history (§2038).
const foldDeleteReason = "duplicate relationship head folded by repair-relationship-endpoints (#2038)"

// RepairEndpointsReport summarises one RepairRelationshipEndpoints run.
type RepairEndpointsReport struct {
	// Scanned counts the live main-branch relationship heads the run examined.
	Scanned int64
	// Repointed counts rows whose src_id/dst_id were rewritten to the canonical
	// that is actually live on main and whose destination key was free.
	Repointed int64
	// Folded counts duplicate heads that were folded: a dangling head whose
	// repoint would land on a key another live head already holds. The head on
	// the destination key is retired with a tombstone version and the dangling
	// row is repointed onto it, so the pair becomes one live edge. A dry run
	// counts exactly the same folds.
	Folded int64
	// Unresolved counts rows touching an endpoint that has no live head and no
	// merge-ledger target, so it cannot be repaired from the ledger at all.
	Unresolved int64
	// DryRun reports whether anything was written.
	DryRun bool
}

// RepairRelationshipEndpoints repoints live main-branch relationship heads whose
// src_id/dst_id name a canonical that a merge absorbed into another canonical, so
// the edge points at the entity that is actually live.
//
// It repairs the rows a pre-fix merge left behind: applyMerge cloned a
// relationship from a branch whose endpoint object a prior merge pass had already
// absorbed, so the clone carried the branch-local canonical that main cannot
// read (the wiki rendered those edges as a bare "#id" with no type or name).
// ResolveCanonicalIDsOnBranch is the same ledger walk the merge now performs, so
// the repair and the write path agree on what "live" means.
//
// Rows are examined in id order in batches of batchSize, live heads only: a
// tombstoned head is not an edge the repair has to move, and since 00354 it is
// exempt from the head uniqueness indexes.
//
// A row whose resolved endpoints collide with an existing live head for the same
// (project, type, src, dst) is a duplicate of that edge. It is folded rather than
// skipped: the head that currently holds the destination key is retired with a
// tombstone version (its chain, properties and contributions stay queryable by
// canonical id), and the dangling row is repointed onto the now tombstone-only
// key. The repointed row survives because it is the edge the dangling version
// chain represents — the branch history the merge actually wrote — and retiring
// it instead would silently drop that history while leaving the incumbent's
// version untouched. The successor is deterministic (the row being repaired
// wins), auditable (the tombstone carries foldDeleteReason), and the fold is
// exactly the shape 00354's tombstone exemption exists for: one tombstoned HEAD
// and one live HEAD share the destination key while no two live heads ever do.
//
// A dry run performs every read and the same collision bookkeeping, and writes
// nothing, so its counts match a real run.
//
// The rewrite is a bare in-place UPDATE of src_id/dst_id: kb.graph_relationships
// has no updated_at column and no version is minted for the repointed row, so it
// keeps its identity (id, canonical_id) and its journal history is not extended.
// That is deliberate — this is maintenance over rows a merge already wrote, not a
// user edit, and minting ~141k versions plus a journal entry each on the largest
// project would bury the real history and change every row's version for a
// pointer fix. Nothing is lost: the values being replaced are exactly the ones
// the ledger this run follows records, so the pre-repair state is reproducible
// from kb.graph_objects.merged_to_canonical_id, and the per-batch log line plus
// the returned counts make a run auditable. The retired duplicate is the one row
// that does get a new version, because a tombstone is how a head is retired.
func (r *Repository) RepairRelationshipEndpoints(ctx context.Context, projectID uuid.UUID, dryRun bool, batchSize int) (*RepairEndpointsReport, error) {
	if batchSize <= 0 {
		batchSize = 500
	}
	report := &RepairEndpointsReport{DryRun: dryRun}

	// Every live main-branch key, so a repoint cannot land on a key another live
	// head already holds — or on one this run has already claimed. A project's
	// main heads are the bound: ~186k keys on the largest production project.
	type relKey struct {
		typ      string
		src, dst uuid.UUID
	}
	var existing []struct {
		Type string    `bun:"type"`
		Src  uuid.UUID `bun:"src_id"`
		Dst  uuid.UUID `bun:"dst_id"`
	}
	if err := r.db.NewRaw(`
		SELECT type, src_id, dst_id FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL
		  AND deleted_at IS NULL`,
		projectID).Scan(ctx, &existing); err != nil {
		return nil, fmt.Errorf("load live relationship keys: %w", err)
	}
	taken := make(map[relKey]struct{}, len(existing))
	for _, row := range existing {
		taken[relKey{typ: row.Type, src: row.Src, dst: row.Dst}] = struct{}{}
	}

	type relRow struct {
		ID   uuid.UUID `bun:"id"`
		Type string    `bun:"type"`
		Src  uuid.UUID `bun:"src_id"`
		Dst  uuid.UUID `bun:"dst_id"`
	}

	cursor := uuid.Nil
	for {
		var rows []relRow
		if err := r.db.NewRaw(`
			SELECT id, type, src_id, dst_id FROM kb.graph_relationships
			WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL
			  AND deleted_at IS NULL AND id > ?
			ORDER BY id LIMIT ?`,
			projectID, cursor, batchSize).Scan(ctx, &rows); err != nil {
			return nil, fmt.Errorf("load relationship batch after %s: %w", cursor, err)
		}
		if len(rows) == 0 {
			break
		}
		cursor = rows[len(rows)-1].ID
		report.Scanned += int64(len(rows))

		endpointSet := make(map[uuid.UUID]struct{}, 2*len(rows))
		for _, row := range rows {
			endpointSet[row.Src] = struct{}{}
			endpointSet[row.Dst] = struct{}{}
		}
		endpoints := make([]uuid.UUID, 0, len(endpointSet))
		for id := range endpointSet {
			endpoints = append(endpoints, id)
		}
		resolved, err := r.ResolveCanonicalIDsOnBranch(ctx, r.db, projectID, nil, endpoints)
		if err != nil {
			return nil, fmt.Errorf("resolve endpoints after %s: %w", cursor, err)
		}

		for _, row := range rows {
			nsrc, srcLive := resolved[row.Src]
			if !srcLive {
				nsrc = row.Src
			}
			ndst, dstLive := resolved[row.Dst]
			if !dstLive {
				ndst = row.Dst
			}
			// An endpoint with no live head and no ledger target cannot be
			// repaired from the ledger, whether or not the other endpoint moved:
			// count the row so a run never reports an all-clear over it.
			if !srcLive || !dstLive {
				report.Unresolved++
			}
			if nsrc == row.Src && ndst == row.Dst {
				continue
			}
			oldKey := relKey{typ: row.Type, src: row.Src, dst: row.Dst}
			newKey := relKey{typ: row.Type, src: nsrc, dst: ndst}
			if _, clash := taken[newKey]; clash {
				// A live head already holds the destination key: fold the pair.
				if !dryRun {
					if err := r.foldRelationshipDuplicate(ctx, projectID, row.Type, nsrc, ndst, row.ID); err != nil {
						return nil, fmt.Errorf("fold duplicate relationship %s: %w", row.ID, err)
					}
				}
				delete(taken, oldKey)
				taken[newKey] = struct{}{}
				report.Folded++
				continue
			}
			if !dryRun {
				if _, err := r.db.NewRaw(`
					UPDATE kb.graph_relationships SET src_id = ?, dst_id = ?
					WHERE id = ?`,
					nsrc, ndst, row.ID).Exec(ctx); err != nil {
					return nil, fmt.Errorf("repoint relationship %s: %w", row.ID, err)
				}
			}
			// The old key is free once the row moves; the new one is claimed.
			delete(taken, oldKey)
			taken[newKey] = struct{}{}
			report.Repointed++
		}

		r.log.Info("relationship endpoint repair progress",
			slog.String("project_id", projectID.String()),
			slog.Int64("scanned", report.Scanned),
			slog.Int64("repointed", report.Repointed),
			slog.Int64("folded", report.Folded),
			slog.Int64("unresolved", report.Unresolved),
			slog.Bool("dry_run", dryRun))
	}
	return report, nil
}

// foldRelationshipDuplicate collapses a dangling relationship head and the live
// head that already occupies its resolved key into one live edge.
//
// It retires the incumbent with a tombstone version, then repoints the dangling
// row onto the freed key. Order matters: the incumbent's tombstone is inserted
// while it is still the only head on the key (allowed by any index), and the
// repoint lands a live head beside that tombstone — the one state the pre-00354
// index rejected, the reason the repair had to skip these rows.
//
// The key is re-read inside the transaction instead of trusting the batch map: if
// the incumbent moved away since the batch load the key is free and the row is
// simply repointed. Both changes commit together, so a crash cannot leave the key
// tombstone-only with the dangling row still un-repointed.
func (r *Repository) foldRelationshipDuplicate(ctx context.Context, projectID uuid.UUID, relType string, srcID, dstID, duplicateID uuid.UUID) error {
	tx, err := r.BeginTx(ctx)
	if err != nil {
		return err
	}
	defer database.RollbackTx(r.log, tx)

	// Serialise with the versioned write path on the destination key, so a
	// concurrent delete/update cannot move the head between this read and the
	// tombstone insert.
	if err := r.AcquireRelationshipLock(ctx, tx.Tx, projectID, relType, srcID, dstID); err != nil {
		return err
	}

	var incumbent GraphRelationship
	err = tx.NewSelect().
		Model(&incumbent).
		Where("project_id = ?", projectID).
		Where("branch_id IS NULL").
		Where("type = ?", relType).
		Where("src_id = ?", srcID).
		Where("dst_id = ?", dstID).
		Where("supersedes_id IS NULL").
		Where("deleted_at IS NULL").
		OrderExpr("id ASC").
		Limit(1).
		Scan(ctx)
	if err != nil && err != sql.ErrNoRows {
		return fmt.Errorf("load destination head: %w", err)
	}

	if err == nil {
		now := time.Now()
		reason := foldDeleteReason
		actor := ActorSystem
		tombstone := &GraphRelationship{
			Properties:   incumbent.Properties,
			Weight:       incumbent.Weight,
			DeletedAt:    &now,
			DeleteReason: &reason,
			ActorType:    &actor,
		}
		if err := r.CreateRelationshipVersion(ctx, tx.Tx, &incumbent, tombstone); err != nil {
			return fmt.Errorf("retire destination head %s: %w", incumbent.ID, err)
		}
	}

	if _, err := tx.NewRaw(`
		UPDATE kb.graph_relationships SET src_id = ?, dst_id = ?
		WHERE id = ? AND supersedes_id IS NULL`,
		srcID, dstID, duplicateID).Exec(ctx); err != nil {
		return fmt.Errorf("repoint duplicate: %w", err)
	}

	return tx.Commit()
}
