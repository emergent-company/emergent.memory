package graph

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
)

// RepairEndpointsReport summarises one RepairRelationshipEndpoints run.
type RepairEndpointsReport struct {
	// Scanned counts the live main-branch relationship heads the run examined.
	Scanned int64
	// Repointed counts rows whose src_id/dst_id were rewritten to the canonical
	// that is actually live on main.
	Repointed int64
	// Collisions counts rows that would have been repointed onto a key
	// (type, src, dst) that already has a live head — a duplicate the unique
	// index keeps from being retired by versioning a tombstone.
	Collisions int64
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
// Rows are examined in id order in batches of batchSize. A row whose resolved
// endpoints collide with an existing live head for the same
// (project, type, src, dst) is not touched: uq_graph_relationships_head_main
// does not exempt deleted rows, so the duplicate cannot be retired by writing a
// tombstone (the tombstone would be the second head on that key), and a forced
// update would abort on the unique index. Those rows are counted and left for a
// follow-up that has to decide how to fold them (#2038); the read side resolves
// them through the ledger in the meantime.
//
// A dry run performs every read and the same collision bookkeeping, and writes
// nothing, so its counts match a real run.
//
// The rewrite is a bare in-place UPDATE of src_id/dst_id: kb.graph_relationships
// has no updated_at column and no version is minted, so a row keeps its identity
// (id, canonical_id) and its journal history is not extended. That is deliberate
// — this is maintenance over rows a merge already wrote, not a user edit, and
// minting ~141k versions plus a journal entry each on the largest project would
// bury the real history and change every row's version for a pointer fix. Nothing
// is lost: the values being replaced are exactly the ones the ledger this run
// follows records, so the pre-repair state is reproducible from
// kb.graph_objects.merged_to_canonical_id, and the per-batch log line plus the
// returned counts make a run auditable.
func (r *Repository) RepairRelationshipEndpoints(ctx context.Context, projectID uuid.UUID, dryRun bool, batchSize int) (*RepairEndpointsReport, error) {
	if batchSize <= 0 {
		batchSize = 500
	}
	report := &RepairEndpointsReport{DryRun: dryRun}

	// Every live main-branch key, so a repoint cannot land on a key another head
	// already holds — or on one this run has already claimed. A project's main
	// heads are the bound: ~186k keys on the largest production project.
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
		WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL`,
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
			WHERE project_id = ? AND branch_id IS NULL AND supersedes_id IS NULL AND id > ?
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
			newKey := relKey{typ: row.Type, src: nsrc, dst: ndst}
			if _, clash := taken[newKey]; clash {
				report.Collisions++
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
			delete(taken, relKey{typ: row.Type, src: row.Src, dst: row.Dst})
			taken[newKey] = struct{}{}
			report.Repointed++
		}

		r.log.Info("relationship endpoint repair progress",
			slog.String("project_id", projectID.String()),
			slog.Int64("scanned", report.Scanned),
			slog.Int64("repointed", report.Repointed),
			slog.Int64("collisions", report.Collisions),
			slog.Int64("unresolved", report.Unresolved),
			slog.Bool("dry_run", dryRun))
	}
	return report, nil
}
