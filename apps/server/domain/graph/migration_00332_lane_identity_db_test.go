package graph_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/migrations"
)

// migration00332Up returns the shipped Up SQL with goose annotations stripped,
// so these tests exercise the exact migration rather than a paraphrase.
func migration00332Up(t *testing.T) string {
	t.Helper()
	b, err := migrations.FS.ReadFile("00332_github_review_lane_identity_repair.sql")
	require.NoError(t, err)
	up := strings.SplitN(string(b), "-- +goose Down", 2)[0]
	up = strings.ReplaceAll(up, "-- +goose StatementBegin", "")
	up = strings.ReplaceAll(up, "-- +goose StatementEnd", "")
	up = strings.ReplaceAll(up, "-- +goose Up", "")
	return up
}

type externalRefRow struct {
	ID          uuid.UUID
	CanonicalID uuid.UUID
}

func insertGitHubObject(t *testing.T, ctx context.Context, db bun.IDB, projectID uuid.UUID, objType string, props map[string]any, status string, version int, updatedAt time.Time) externalRefRow {
	t.Helper()
	id, canonicalID := uuid.New(), uuid.New()
	raw, err := json.Marshal(props)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO kb.graph_objects
			(id, project_id, type, status, version, canonical_id, properties, labels, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?::jsonb, '{}'::text[], ?, ?)
	`, id, projectID, objType, status, version, canonicalID, string(raw), updatedAt, updatedAt)
	require.NoError(t, err)
	return externalRefRow{ID: id, CanonicalID: canonicalID}
}

// allowDuplicateHeads drops the unique index migration 00333 builds. These
// tests seed the duplicate HEAD rows that migration has to repair, and the
// index refuses exactly that shape by design. Each test runs on its own
// database, so dropping it here cannot affect another test.
func allowDuplicateHeads(t *testing.T, db bun.IDB) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), `DROP INDEX IF EXISTS kb.idx_graph_objects_external_ref`)
	require.NoError(t, err)
}

// githubRefProps builds the property shape the dispatcher writes for a GitHub
// pull request or review lane. lane/state are optional.
func githubRefProps(sourceID uuid.UUID, externalID, lane, headSHA, state, status string) map[string]any {
	props := map[string]any{
		"source_id":   sourceID.String(),
		"external_id": externalID,
		"repo":        "acme/repo",
		"pr_number":   7,
		"head_sha":    headSHA,
		"status":      status,
	}
	if lane != "" {
		props["lane"] = lane
	}
	if state != "" {
		props["state"] = state
	}
	return props
}

func laneHeadCount(t *testing.T, ctx context.Context, db bun.IDB, projectID uuid.UUID, sourceID uuid.UUID, externalID string) int {
	t.Helper()
	var heads int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		 WHERE project_id = ?
		   AND type = 'GitHubReviewLane'
		   AND branch_id IS NULL
		   AND supersedes_id IS NULL
		   AND properties->>'source_id' = ?
		   AND properties->>'external_id' = ?
	`, projectID, sourceID.String(), externalID).Scan(ctx, &heads))
	return heads
}

func laneRow(t *testing.T, ctx context.Context, db bun.IDB, id uuid.UUID) (supersedes *uuid.UUID, status string) {
	t.Helper()
	require.NoError(t, db.NewRaw(
		`SELECT supersedes_id, COALESCE(status, '') FROM kb.graph_objects WHERE id = ?`, id,
	).Scan(ctx, &supersedes, &status))
	return supersedes, status
}

// TestMigration00332_RetiresStaleLaneAndKeepsLive is the regression test for
// defect 1: 00331 cancelled the stale-head lane but left it in the HEAD set, so
// FindHeadByExternalRef (ORDER BY version DESC) returned the cancelled row while
// the ready lane stayed behind. The repaired migration must tie the loser out of
// the HEAD set with supersedes_id so the finder returns the ready lane.
func TestMigration00332_RetiresStaleLaneAndKeepsLive(t *testing.T) {
	ctx, db, repo, _, projectID := setupProvenanceTest(t)
	allowDuplicateHeads(t, db)
	sourceID := uuid.New()
	const externalID = "acme/repo#7"
	now := time.Now().UTC().Truncate(time.Second)

	insertGitHubObject(t, ctx, db, projectID, "GitHubPullRequest",
		githubRefProps(sourceID, externalID, "", "head2", "open", "open"), "open", 1, now)

	// The legacy shape: the stale lane was cancelled through an upsert (so it is
	// version 2) and touched later than the live lane (which is version 1).
	stale := insertGitHubObject(t, ctx, db, projectID, "GitHubReviewLane",
		githubRefProps(sourceID, externalID, "security", "head1", "", "cancelled"), "cancelled", 2, now)
	live := insertGitHubObject(t, ctx, db, projectID, "GitHubReviewLane",
		githubRefProps(sourceID, externalID, "security", "head2", "", "ready"), "ready", 1, now.Add(-time.Hour))

	up := migration00332Up(t)
	_, err := db.ExecContext(ctx, up)
	require.NoError(t, err)
	// Rerun: idempotent; the repair must not move again.
	_, err = db.ExecContext(ctx, up)
	require.NoError(t, err)

	ref := graph.NewExternalRef(sourceID, externalID, "security")
	found, err := repo.FindHeadByExternalRef(ctx, db, projectID, nil, "GitHubReviewLane", ref)
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, live.ID, found.ID, "the finder returned the cancelled stale lane")
	assert.Equal(t, live.CanonicalID, found.CanonicalID)
	require.NotNil(t, found.Status)
	assert.Equal(t, "ready", *found.Status)

	supersedes, status := laneRow(t, ctx, db, stale.ID)
	require.NotNil(t, supersedes, "the stale lane stayed in the HEAD set")
	assert.Equal(t, live.ID, *supersedes)
	assert.Equal(t, "cancelled", status)
	assert.Equal(t, 1, laneHeadCount(t, ctx, db, projectID, sourceID, externalID),
		"the identity must match exactly one HEAD row")
}

// TestMigration00332_ReopensLaneCancelledByBadRanking is the regression test for
// defect 2: the cancelled sibling was touched later, so 00331 ranked it first
// and cancelled the live lane. The repaired migration must re-open the lane at
// the pull request's current head and supersede the stale sibling.
func TestMigration00332_ReopensLaneCancelledByBadRanking(t *testing.T) {
	ctx, db, repo, _, projectID := setupProvenanceTest(t)
	allowDuplicateHeads(t, db)
	sourceID := uuid.New()
	const externalID = "acme/repo#8"
	now := time.Now().UTC().Truncate(time.Second)

	insertGitHubObject(t, ctx, db, projectID, "GitHubPullRequest",
		githubRefProps(sourceID, externalID, "", "head2", "open", "open"), "open", 1, now)

	stale := insertGitHubObject(t, ctx, db, projectID, "GitHubReviewLane",
		githubRefProps(sourceID, externalID, "security", "head1", "", "cancelled"), "cancelled", 2, now)
	// The live lane was at the current head and 00331 cancelled it because the
	// stale sibling had the later updated_at.
	wronglyCancelled := insertGitHubObject(t, ctx, db, projectID, "GitHubReviewLane",
		githubRefProps(sourceID, externalID, "security", "head2", "", "cancelled"), "cancelled", 1, now.Add(-time.Hour))

	up := migration00332Up(t)
	_, err := db.ExecContext(ctx, up)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, up)
	require.NoError(t, err)

	ref := graph.NewExternalRef(sourceID, externalID, "security")
	found, err := repo.FindHeadByExternalRef(ctx, db, projectID, nil, "GitHubReviewLane", ref)
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, wronglyCancelled.ID, found.ID, "the lane at the current head was not re-opened")
	require.NotNil(t, found.Status)
	assert.Equal(t, "ready", *found.Status)

	supersedes, status := laneRow(t, ctx, db, stale.ID)
	require.NotNil(t, supersedes)
	assert.Equal(t, wronglyCancelled.ID, *supersedes)
	assert.Equal(t, "cancelled", status)
	assert.Equal(t, 1, laneHeadCount(t, ctx, db, projectID, sourceID, externalID))
}

// TestMigration00332_DoesNotReopenClosedPullRequestLanes guards the recovery
// step: a lane cancelled because the pull request is closed (or was converted
// to a draft, which dispatch records as parent status "closed") must stay
// cancelled rather than being resurrected as a second review.
func TestMigration00332_DoesNotReopenClosedPullRequestLanes(t *testing.T) {
	ctx, db, repo, _, projectID := setupProvenanceTest(t)
	allowDuplicateHeads(t, db)
	sourceID := uuid.New()
	const externalID = "acme/repo#9"
	now := time.Now().UTC().Truncate(time.Second)

	insertGitHubObject(t, ctx, db, projectID, "GitHubPullRequest",
		githubRefProps(sourceID, externalID, "", "head2", "closed", "closed"), "closed", 1, now)

	insertGitHubObject(t, ctx, db, projectID, "GitHubReviewLane",
		githubRefProps(sourceID, externalID, "security", "head1", "", "cancelled"), "cancelled", 2, now)
	insertGitHubObject(t, ctx, db, projectID, "GitHubReviewLane",
		githubRefProps(sourceID, externalID, "security", "head2", "", "cancelled"), "cancelled", 1, now.Add(-time.Hour))

	_, err := db.ExecContext(ctx, migration00332Up(t))
	require.NoError(t, err)

	ref := graph.NewExternalRef(sourceID, externalID, "security")
	found, err := repo.FindHeadByExternalRef(ctx, db, projectID, nil, "GitHubReviewLane", ref)
	require.NoError(t, err)
	require.NotNil(t, found)
	require.NotNil(t, found.Status)
	assert.Equal(t, "cancelled", *found.Status, "a closed pull request must not get a live review lane back")

	var live int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		 WHERE project_id = ?
		   AND type = 'GitHubReviewLane'
		   AND branch_id IS NULL
		   AND supersedes_id IS NULL
		   AND COALESCE(status, '') <> 'cancelled'
	`, projectID).Scan(ctx, &live))
	assert.Zero(t, live)
	assert.Equal(t, 1, laneHeadCount(t, ctx, db, projectID, sourceID, externalID))
}
