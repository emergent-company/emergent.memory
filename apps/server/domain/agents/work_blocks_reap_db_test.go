package agents

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// insertGraphObjectVersion records one version of a graph object. canonicalID is
// the stable identity shared by the chain; supersedesID is the version that
// supersedes this row (nil only for the HEAD); deletedAt nil means the row is
// live. branchID empty means the main graph.
func insertGraphObjectVersion(t *testing.T, ctx context.Context, tdb *testdb.TestDB, projectID, id, canonicalID string, version int, supersedesID *string, deletedAt *time.Time, branchID string) {
	t.Helper()
	var supersedesArg any
	if supersedesID != nil {
		supersedesArg = *supersedesID
	}
	var deletedArg any
	if deletedAt != nil {
		deletedArg = *deletedAt
	}
	var branchArg any
	if branchID != "" {
		branchArg = branchID
	}
	_, err := tdb.DB.ExecContext(ctx, `
		INSERT INTO kb.graph_objects
			(id, project_id, type, canonical_id, version, supersedes_id, deleted_at, branch_id)
		VALUES (?, ?, 'ResearchRequest', ?, ?, ?, ?, ?)`,
		id, projectID, canonicalID, version, supersedesArg, deletedArg, branchArg)
	require.NoError(t, err)
}

// remainingWorkBlockIDs returns the canonical ids that still have a block row.
func remainingWorkBlockIDs(t *testing.T, ctx context.Context, tdb *testdb.TestDB, projectID string) map[string]bool {
	t.Helper()
	var rows []struct {
		CanonicalID string `bun:"canonical_id"`
	}
	require.NoError(t, tdb.DB.NewRaw(
		`SELECT canonical_id::text AS canonical_id FROM kb.work_blocks WHERE project_id = ?::uuid`, projectID,
	).Scan(ctx, &rows))
	out := make(map[string]bool, len(rows))
	for _, row := range rows {
		out[row.CanonicalID] = true
	}
	return out
}

// TestReapOrphanedWorkBlocks_RemovesBlocksWithNoLiveHead pins the class prod
// #1253 found: a block keyed to a canonical identity with no live HEAD is
// unreachable — the reconciler lists only live HEADs — so nothing else can ever
// clear it. The sweep must remove exactly those rows and spare every identity
// that still has a live form.
func TestReapOrphanedWorkBlocks_RemovesBlocksWithNoLiveHead(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_work_block_reap")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	repo := NewRepository(tdb.DB)
	projectID, _ := seedReaperAgent(t, ctx, tdb, "work-block-reap")

	liveHead := uuid.NewString()
	insertGraphObjectVersion(t, ctx, tdb, projectID, liveHead, liveHead, 1, nil, nil, "")

	// A superseded chain whose newest version is a live HEAD (same canonical id).
	versioned := uuid.NewString()
	versionedHead := uuid.NewString()
	insertGraphObjectVersion(t, ctx, tdb, projectID, versioned, versioned, 1, &versionedHead, nil, "")
	insertGraphObjectVersion(t, ctx, tdb, projectID, versionedHead, versioned, 2, nil, nil, "")

	// A branch copy shares the canonical id and can merge back; the park stays.
	branchOnly := uuid.NewString()
	branchID := uuid.NewString()
	insertGraphObjectVersion(t, ctx, tdb, projectID, branchOnly, branchOnly, 1, nil, nil, branchID)

	// Superseded by a tombstone: no live HEAD remains.
	tombstoned := uuid.NewString()
	tombstoneHead := uuid.NewString()
	deletedAt := time.Now()
	insertGraphObjectVersion(t, ctx, tdb, projectID, tombstoned, tombstoned, 1, &tombstoneHead, nil, "")
	insertGraphObjectVersion(t, ctx, tdb, projectID, tombstoneHead, tombstoned, 2, nil, &deletedAt, "")

	// Superseded with no successor row at all — the exact prod #1253 shape.
	dangling := uuid.NewString()
	missingSuccessor := uuid.NewString()
	insertGraphObjectVersion(t, ctx, tdb, projectID, dangling, dangling, 1, &missingSuccessor, nil, "")

	// A block whose object row does not exist at all.
	neverExisted := uuid.NewString()

	survivors := []string{liveHead, versioned, branchOnly}
	orphans := []string{tombstoned, dangling, neverExisted}
	for _, id := range append(append([]string{}, survivors...), orphans...) {
		insertWorkBlock(t, ctx, tdb.DB, projectID, id, "blocked for test", "", "")
	}

	n, err := repo.ReapOrphanedWorkBlocks(ctx)
	require.NoError(t, err)
	require.Equal(t, len(orphans), n, "only identities with no live HEAD may be removed")

	got := remainingWorkBlockIDs(t, ctx, tdb, projectID)
	for _, id := range survivors {
		require.True(t, got[id], "a block with a live HEAD (or a branch copy) must survive: %s", id)
	}
	for _, id := range orphans {
		require.False(t, got[id], "a block with no live HEAD must be removed: %s", id)
	}

	// Idempotent: nothing left to reap.
	n, err = repo.ReapOrphanedWorkBlocks(ctx)
	require.NoError(t, err)
	require.Zero(t, n)

	// The sweep owns the janitor, not only the repository: a new orphan is
	// removed by the same stale-run reaper pass that retires dispatch jobs.
	sweepOrphan := uuid.NewString()
	insertWorkBlock(t, ctx, tdb.DB, projectID, sweepOrphan, "blocked for sweep test", "", "")
	NewStaleRunReaper(repo, testAgentLogger()).reap(ctx)
	require.False(t, remainingWorkBlockIDs(t, ctx, tdb, projectID)[sweepOrphan],
		"the reaper sweep must run the work-block janitor")
}
