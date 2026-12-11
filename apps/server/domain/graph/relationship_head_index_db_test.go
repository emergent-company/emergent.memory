package graph_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// TestRelationshipHeadIndexExemptsTombstones pins migration 00354 and the
// app-side contract that goes with it.
//
// Before 00354 uq_graph_relationships_head_main covered tombstoned HEADs, so a
// duplicate relationship head could not be retired: the tombstone (or the live
// row a fold repoints onto the key) became the second row on the key and the
// index rejected it. The repair therefore had to skip every colliding duplicate.
// The migration exempts deleted rows, which leaves exactly one new state — one
// tombstoned HEAD beside one live HEAD on the same key — and these assertions
// hold its boundaries:
//
//   - a tombstone no longer blocks a live HEAD on its key;
//   - two live HEADs on one key still collide;
//   - GetRelationshipHead returns the live row when a tombstone shares the key;
//   - CreateRelationship still treats a tombstone as occupying the key (one
//     version chain per key), so the caller restores the tombstone instead of
//     starting a second chain beside it.
func TestRelationshipHeadIndexExemptsTombstones(t *testing.T) {
	ctx, db, repo, svc, projectID := setupProvenanceTest(t)

	subject := seedObject(t, ctx, svc, projectID, "Product", "head-index-subject", "Subject", nil)
	sharedDst := seedObject(t, ctx, svc, projectID, "Organization", "head-index-shared", "Shared", nil)

	const relType = "made_by"
	deletedEdge := uuid.New()
	deletedCanon := uuid.New()
	seedRelHead(t, ctx, db, projectID, deletedEdge, deletedCanon, subject, sharedDst,
		nil, relType, `{}`, []byte("head-index-deleted"))

	// Soft-delete through the versioning path: the tombstone becomes the HEAD of
	// the original chain, which is the shape the old index treated as occupying
	// the key.
	tx, err := repo.BeginTx(ctx)
	require.NoError(t, err)
	head, err := repo.GetRelationshipHead(ctx, tx.Tx, projectID, nil, relType, subject, sharedDst)
	require.NoError(t, err)
	require.NotNil(t, head)
	require.Equal(t, deletedEdge, head.ID)
	require.NoError(t, repo.SoftDeleteRelationship(ctx, tx.Tx, head, graph.ActorSystem, nil, nil))
	require.NoError(t, tx.Commit())

	tombstone, err := repo.GetRelationshipHead(ctx, db, projectID, nil, relType, subject, sharedDst)
	require.NoError(t, err)
	require.NotNil(t, tombstone)
	require.NotNil(t, tombstone.DeletedAt, "the tombstone must be the chain's HEAD")
	assert.Equal(t, deletedCanon, tombstone.CanonicalID)

	// 00354: the tombstoned HEAD is exempt, so a live HEAD can share the key — the
	// state a fold leaves behind.
	liveEdge := uuid.New()
	seedRelHead(t, ctx, db, projectID, liveEdge, uuid.New(), subject, sharedDst,
		nil, relType, `{}`, []byte("head-index-live"))

	preferred, err := repo.GetRelationshipHead(ctx, db, projectID, nil, relType, subject, sharedDst)
	require.NoError(t, err)
	require.NotNil(t, preferred)
	assert.Equal(t, liveEdge, preferred.ID, "GetRelationshipHead must prefer the live HEAD")
	assert.Nil(t, preferred.DeletedAt)

	// The exemption is only for tombstones: two live HEADs on one key still collide.
	_, err = db.ExecContext(ctx, `
		INSERT INTO kb.graph_relationships
			(id, project_id, branch_id, canonical_id, supersedes_id, version, type, src_id, dst_id,
			 properties, content_hash, created_at)
		VALUES (?, ?, NULL, ?, NULL, 1, ?, ?, ?, '{}'::jsonb, ?, NOW())`,
		uuid.New(), projectID, uuid.New(), relType, subject, sharedDst, []byte("head-index-duplicate"))
	var pgErr *pgconn.PgError
	require.Error(t, err, "the unique head index must still reject a second live HEAD")
	require.ErrorAs(t, err, &pgErr, "expected a PostgreSQL unique violation")
	assert.Equal(t, "23505", pgErr.Code)

	// A create over a soft-deleted edge must keep the pre-00354 contract: the
	// tombstone owns the key, the caller re-fetches and versions it, and no second
	// chain appears beside it.
	onlyTombstoneDst := seedObject(t, ctx, svc, projectID, "Organization", "head-index-tombstone", "Tombstone", nil)
	tombID := uuid.New()
	seedRelHead(t, ctx, db, projectID, tombID, uuid.New(), subject, onlyTombstoneDst,
		nil, relType, `{}`, []byte("head-index-only-tombstone"))

	tx2, err := repo.BeginTx(ctx)
	require.NoError(t, err)
	head2, err := repo.GetRelationshipHead(ctx, tx2.Tx, projectID, nil, relType, subject, onlyTombstoneDst)
	require.NoError(t, err)
	require.NotNil(t, head2)
	require.NoError(t, repo.SoftDeleteRelationship(ctx, tx2.Tx, head2, graph.ActorSystem, nil, nil))
	require.NoError(t, tx2.Commit())

	createTx, err := repo.BeginTx(ctx)
	require.NoError(t, err)
	created, err := repo.CreateRelationship(ctx, createTx.Tx, &graph.GraphRelationship{
		ProjectID: projectID,
		Type:      relType,
		SrcID:     subject,
		DstID:     onlyTombstoneDst,
	})
	require.NoError(t, err)
	assert.False(t, created, "a tombstoned HEAD owns the key; the caller restores it instead")
	require.NoError(t, createTx.Rollback())

	var liveHeads int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships
		WHERE project_id = ? AND branch_id IS NULL AND type = ?
		  AND src_id = ? AND dst_id = ? AND supersedes_id IS NULL AND deleted_at IS NULL`,
		projectID, relType, subject, onlyTombstoneDst).Scan(ctx, &liveHeads))
	assert.Zero(t, liveHeads, "a create must not start a second chain beside a tombstone")
}
