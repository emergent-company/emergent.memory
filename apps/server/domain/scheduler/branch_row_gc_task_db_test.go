package scheduler

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/branches"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// branchRowGCFixture opens a throwaway DB, seeds an org+project, and returns a
// graph service wired with a real branch store (so objects are created on a
// real extraction branch), the repository (to create branches), the raw *bun.DB
// handle, and the project ID. It seeds org/project with raw SQL rather than
// testutil, whose import path would cycle back into the scheduler package.
func branchRowGCFixture(t *testing.T, suffix string) (*bun.DB, *graph.Repository, *graph.Service, uuid.UUID) {
	t.Helper()
	if testing.Short() {
		testdb.SkipOrFatal(t, "integration test requires database")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, suffix)
	t.Cleanup(tdb.Close)
	db, ok := tdb.GetDB().(*bun.DB)
	require.True(t, ok, "test database handle must be a *bun.DB")

	orgID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?, 'GC Org', now(), now())`, orgID).Exec(ctx)
	require.NoError(t, err)
	projectID := uuid.NewString()
	_, err = db.NewRaw(`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?, 'GC Project', ?, now(), now())`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{}
	cfg.Graph.MaxListLimit = 100_000
	repo := graph.NewRepository(db, log, cfg)
	svc := graph.NewService(repo, log, nil, nil, nil, nil, nil, graph.NoopEventSink{}, branches.NewStore(db), nil)

	return db, repo, svc, uuid.MustParse(projectID)
}

// createGCExtractionBranch creates an extraction branch at the given age and
// returns its ID.
func createGCExtractionBranch(t *testing.T, ctx context.Context, repo *graph.Repository, pid uuid.UUID, name string, createdAt time.Time) uuid.UUID {
	t.Helper()
	branch := &graph.Branch{
		ID:        uuid.New(),
		ProjectID: pid,
		Name:      name,
		Origin:    "extraction",
		CreatedAt: createdAt,
	}
	require.NoError(t, repo.CreateBranch(ctx, branch))
	return branch.ID
}

// createGCObject creates an object on a branch (or main when branchID is nil)
// and returns its physical row ID and canonical ID.
func createGCObject(t *testing.T, ctx context.Context, svc *graph.Service, pid uuid.UUID, branchID *uuid.UUID, key string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	k := key
	obj, err := svc.Create(ctx, pid, &graph.CreateGraphObjectRequest{Type: "Entity", Key: &k, BranchID: branchID}, nil)
	require.NoError(t, err)
	return obj.ID, obj.CanonicalID
}

// createGCRelationship inserts a relationship between two objects' canonical
// IDs on a branch (or main when branchID is nil).
func createGCRelationship(t *testing.T, ctx context.Context, db *bun.DB, pid uuid.UUID, branchID *uuid.UUID, srcCanonical, dstCanonical uuid.UUID) uuid.UUID {
	t.Helper()
	relID := uuid.New()
	_, err := db.NewRaw(
		`INSERT INTO kb.graph_relationships (id, project_id, branch_id, canonical_id, version, type, src_id, dst_id)
		 VALUES (?, ?, ?, ?, 1, 'RELATES', ?, ?)`,
		relID, pid, branchID, uuid.New(), srcCanonical, dstCanonical,
	).Exec(ctx)
	require.NoError(t, err)
	return relID
}

// stampGCMerged closes a branch: stamps merged_at and sets merged_to_canonical_id
// on the given object row ids (a nil id is left unmerged).
func stampGCMerged(t *testing.T, ctx context.Context, db *bun.DB, branchID uuid.UUID, mergedAt time.Time, objectIDs []uuid.UUID) {
	t.Helper()
	_, err := db.NewRaw(`UPDATE kb.branches SET merged_at = ? WHERE id = ?`, mergedAt, branchID).Exec(ctx)
	require.NoError(t, err)
	for _, id := range objectIDs {
		_, err := db.NewRaw(`UPDATE kb.graph_objects SET merged_to_canonical_id = ? WHERE id = ?`, uuid.New(), id).Exec(ctx)
		require.NoError(t, err)
	}
}

// setGCRetentionDays writes a full resolved policy with the given
// merge.branch_retention_days onto the project.
func setGCRetentionDays(t *testing.T, ctx context.Context, db *bun.DB, pid uuid.UUID, days int) {
	t.Helper()
	pol := pipeline.DefaultPolicy("suggest")
	pol.Merge.BranchRetentionDays = days
	raw, err := json.Marshal(pol)
	require.NoError(t, err)
	_, err = db.NewRaw(`UPDATE kb.projects SET pipeline_mode = 'suggest', pipeline_policy = ?::jsonb WHERE id = ?`, string(raw), pid).Exec(ctx)
	require.NoError(t, err)
}

func branchExists(t *testing.T, ctx context.Context, db *bun.DB, branchID uuid.UUID) bool {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`SELECT COUNT(*) FROM kb.branches WHERE id = ?`, branchID).Scan(ctx, &n))
	return n > 0
}

func branchObjectCount(t *testing.T, ctx context.Context, db *bun.DB, branchID uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`SELECT COUNT(*) FROM kb.graph_objects WHERE branch_id = ?`, branchID).Scan(ctx, &n))
	return n
}

func branchRelationshipCount(t *testing.T, ctx context.Context, db *bun.DB, branchID uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`SELECT COUNT(*) FROM kb.graph_relationships WHERE branch_id = ?`, branchID).Scan(ctx, &n))
	return n
}

func lineageCount(t *testing.T, ctx context.Context, db *bun.DB, branchID uuid.UUID) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`SELECT COUNT(*) FROM kb.branch_lineage WHERE branch_id = ? OR ancestor_branch_id = ?`, branchID, branchID).Scan(ctx, &n))
	return n
}

// TestBranchRowGCDeletesFullyMergedBranch is the core regression: a closed
// extraction branch whose merged_at is past retention and whose every live head
// row is merged must have its objects, relationships, lineage and branch row
// removed, while the main graph is untouched.
func TestBranchRowGCDeletesFullyMergedBranch(t *testing.T) {
	ctx := context.Background()
	db, repo, svc, pid := branchRowGCFixture(t, "sched_gc_merged")

	branchID := createGCExtractionBranch(t, ctx, repo, pid, "extraction/doc/gc", time.Now().Add(-40*24*time.Hour))
	aID, aCanonical := createGCObject(t, ctx, svc, pid, &branchID, "gc-a")
	bID, bCanonical := createGCObject(t, ctx, svc, pid, &branchID, "gc-b")
	createGCRelationship(t, ctx, db, pid, &branchID, aCanonical, bCanonical)
	_, err := db.NewRaw(`INSERT INTO kb.branch_lineage (branch_id, ancestor_branch_id, depth) VALUES (?, ?, 0)`, branchID, branchID).Exec(ctx)
	require.NoError(t, err)

	// Main object that must survive.
	mainID, _ := createGCObject(t, ctx, svc, pid, nil, "gc-main")

	stampGCMerged(t, ctx, db, branchID, time.Now().Add(-40*24*time.Hour), []uuid.UUID{aID, bID})

	task := NewBranchRowGCTask(db, slog.New(slog.NewTextHandler(io.Discard, nil)), 100)
	require.NoError(t, task.Run(ctx))

	require.False(t, branchExists(t, ctx, db, branchID), "closed branch must be removed")
	require.Equal(t, 0, branchObjectCount(t, ctx, db, branchID), "branch objects must be removed")
	require.Equal(t, 0, branchRelationshipCount(t, ctx, db, branchID), "branch relationships must be removed")
	require.Equal(t, 0, lineageCount(t, ctx, db, branchID), "branch lineage must be removed")

	// The main graph is untouched.
	var mainStill int
	require.NoError(t, db.NewRaw(`SELECT COUNT(*) FROM kb.graph_objects WHERE id = ?`, mainID).Scan(ctx, &mainStill))
	require.Equal(t, 1, mainStill, "main object must survive the gc")
}

// TestBranchRowGCSkipsRecentMerge pins the retention boundary: a merged branch
// younger than the project's retention is left entirely intact.
func TestBranchRowGCSkipsRecentMerge(t *testing.T) {
	ctx := context.Background()
	db, repo, svc, pid := branchRowGCFixture(t, "sched_gc_recent")

	branchID := createGCExtractionBranch(t, ctx, repo, pid, "extraction/doc/recent", time.Now().Add(-2*time.Hour))
	aID, aCanonical := createGCObject(t, ctx, svc, pid, &branchID, "recent-a")
	bID, bCanonical := createGCObject(t, ctx, svc, pid, &branchID, "recent-b")
	createGCRelationship(t, ctx, db, pid, &branchID, aCanonical, bCanonical)
	stampGCMerged(t, ctx, db, branchID, time.Now().Add(-1*24*time.Hour), []uuid.UUID{aID, bID})

	task := NewBranchRowGCTask(db, slog.New(slog.NewTextHandler(io.Discard, nil)), 100)
	require.NoError(t, task.Run(ctx))

	require.True(t, branchExists(t, ctx, db, branchID), "a recent merged branch must be kept")
	require.Equal(t, 2, branchObjectCount(t, ctx, db, branchID), "recent branch objects must be kept")
	require.Equal(t, 1, branchRelationshipCount(t, ctx, db, branchID), "recent branch relationships must be kept")
}

// TestBranchRowGCSkipsUnmergedResidue pins the conservative precondition: if
// any live head row has merged_to_canonical_id NULL, the whole branch is kept —
// even when the branch is closed and past retention.
func TestBranchRowGCSkipsUnmergedResidue(t *testing.T) {
	ctx := context.Background()
	db, repo, svc, pid := branchRowGCFixture(t, "sched_gc_residue")

	branchID := createGCExtractionBranch(t, ctx, repo, pid, "extraction/doc/residue", time.Now().Add(-40*24*time.Hour))
	aID, aCanonical := createGCObject(t, ctx, svc, pid, &branchID, "residue-a")
	_, bCanonical := createGCObject(t, ctx, svc, pid, &branchID, "residue-b")
	createGCRelationship(t, ctx, db, pid, &branchID, aCanonical, bCanonical)
	// Only object a is merged; b is unmerged residue.
	stampGCMerged(t, ctx, db, branchID, time.Now().Add(-40*24*time.Hour), []uuid.UUID{aID})

	task := NewBranchRowGCTask(db, slog.New(slog.NewTextHandler(io.Discard, nil)), 100)
	require.NoError(t, task.Run(ctx))

	require.True(t, branchExists(t, ctx, db, branchID), "a branch with unmerged residue must be kept")
	require.Equal(t, 2, branchObjectCount(t, ctx, db, branchID), "residue branch objects must be kept")
	require.Equal(t, 1, branchRelationshipCount(t, ctx, db, branchID), "residue branch relationships must be kept")
}

// TestBranchRowGCSkipsUnmergedBranch pins that an open (unmerged) extraction
// branch is never touched, regardless of age.
func TestBranchRowGCSkipsUnmergedBranch(t *testing.T) {
	ctx := context.Background()
	db, repo, svc, pid := branchRowGCFixture(t, "sched_gc_unmerged")

	branchID := createGCExtractionBranch(t, ctx, repo, pid, "extraction/doc/open", time.Now().Add(-40*24*time.Hour))
	aID, aCanonical := createGCObject(t, ctx, svc, pid, &branchID, "open-a")
	createGCObject(t, ctx, svc, pid, &branchID, "open-b")
	_ = aID
	_ = aCanonical

	task := NewBranchRowGCTask(db, slog.New(slog.NewTextHandler(io.Discard, nil)), 100)
	require.NoError(t, task.Run(ctx))

	require.True(t, branchExists(t, ctx, db, branchID), "an unmerged branch must be kept")
	require.Equal(t, 2, branchObjectCount(t, ctx, db, branchID), "unmerged branch objects must be kept")
}

// TestBranchRowGCConsumesPolicyRetention pins that merge.branch_retention_days
// is the actual gate: a branch past the default (7 days) but inside a custom
// longer retention is kept, while a branch past a custom shorter retention is
// removed.
func TestBranchRowGCConsumesPolicyRetention(t *testing.T) {
	ctx := context.Background()
	db, repo, svc, pid := branchRowGCFixture(t, "sched_gc_retention")

	// 30-day retention: a branch merged 10 days ago is still inside retention.
	longBranch := createGCExtractionBranch(t, ctx, repo, pid, "extraction/doc/long", time.Now().Add(-10*24*time.Hour))
	longA, _ := createGCObject(t, ctx, svc, pid, &longBranch, "long-a")
	setGCRetentionDays(t, ctx, db, pid, 30)
	stampGCMerged(t, ctx, db, longBranch, time.Now().Add(-10*24*time.Hour), []uuid.UUID{longA})

	task := NewBranchRowGCTask(db, slog.New(slog.NewTextHandler(io.Discard, nil)), 100)
	require.NoError(t, task.Run(ctx))
	require.True(t, branchExists(t, ctx, db, longBranch), "a branch inside a custom retention must be kept")

	// 1-day retention: a branch merged 5 days ago is past retention.
	setGCRetentionDays(t, ctx, db, pid, 1)
	shortBranch := createGCExtractionBranch(t, ctx, repo, pid, "extraction/doc/short", time.Now().Add(-5*24*time.Hour))
	shortA, _ := createGCObject(t, ctx, svc, pid, &shortBranch, "short-a")
	stampGCMerged(t, ctx, db, shortBranch, time.Now().Add(-5*24*time.Hour), []uuid.UUID{shortA})

	require.NoError(t, task.Run(ctx))
	require.False(t, branchExists(t, ctx, db, shortBranch), "a branch past a custom retention must be removed")
}

// insertGCRawObject inserts an object row directly (bypassing the service so a
// canonical id can be shared across branches, as a fork would carry it) and
// returns the row id.
func insertGCRawObject(t *testing.T, ctx context.Context, db *bun.DB, pid, branchID, canonicalID uuid.UUID, key string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := db.NewRaw(
		`INSERT INTO kb.graph_objects (id, project_id, branch_id, canonical_id, type, key, properties, version)
		 VALUES (?, ?, ?, ?, 'Entity', ?, '{}'::jsonb, 1)`,
		id, pid, branchID, canonicalID, key,
	).Exec(ctx)
	require.NoError(t, err)
	return id
}

// TestBranchRowGCLeavesSharedCanonicalOnLiveBranch pins the relationship-scoping
// hazard: a canonical id that a merged branch shares with a still-live branch
// (as a fork would carry it) must not be treated as branch-only. GC-ing the
// merged branch must not delete the live branch's object or its relationship.
func TestBranchRowGCLeavesSharedCanonicalOnLiveBranch(t *testing.T) {
	ctx := context.Background()
	db, repo, svc, pid := branchRowGCFixture(t, "sched_gc_shared_canonical")

	mergedBranch := createGCExtractionBranch(t, ctx, repo, pid, "extraction/doc/shared-merged", time.Now().Add(-40*24*time.Hour))
	mergedID, sharedCanonical := createGCObject(t, ctx, svc, pid, &mergedBranch, "shared-merged")
	mergedSiblingID, siblingCanonical := createGCObject(t, ctx, svc, pid, &mergedBranch, "shared-merged-sibling")
	stampGCMerged(t, ctx, db, mergedBranch, time.Now().Add(-40*24*time.Hour), []uuid.UUID{mergedID, mergedSiblingID})

	// A live branch carries the same canonical ids (a fork), with its own rows
	// and an edge between them.
	liveBranch := createGCExtractionBranch(t, ctx, repo, pid, "fork/shared-live", time.Now().Add(-40*24*time.Hour))
	liveID := insertGCRawObject(t, ctx, db, pid, liveBranch, sharedCanonical, "shared-live")
	insertGCRawObject(t, ctx, db, pid, liveBranch, siblingCanonical, "shared-live-sibling")
	liveRel := createGCRelationship(t, ctx, db, pid, &liveBranch, sharedCanonical, siblingCanonical)

	task := NewBranchRowGCTask(db, slog.New(slog.NewTextHandler(io.Discard, nil)), 100)
	require.NoError(t, task.Run(ctx))

	require.False(t, branchExists(t, ctx, db, mergedBranch), "the merged branch must be removed")
	require.True(t, branchExists(t, ctx, db, liveBranch), "the live branch must survive")
	require.Equal(t, 2, branchObjectCount(t, ctx, db, liveBranch), "the live branch objects must survive")
	var liveStill int
	require.NoError(t, db.NewRaw(`SELECT COUNT(*) FROM kb.graph_objects WHERE id = ?`, liveID).Scan(ctx, &liveStill))
	require.Equal(t, 1, liveStill, "the live branch object sharing the canonical id must survive")
	var relStill int
	require.NoError(t, db.NewRaw(`SELECT COUNT(*) FROM kb.graph_relationships WHERE id = ?`, liveRel).Scan(ctx, &relStill))
	require.Equal(t, 1, relStill, "the live branch relationship pointing at the shared canonical must survive")
}

// createGCProject inserts a second project in the fixture's organisation and
// returns its ID.
func createGCProject(t *testing.T, ctx context.Context, db *bun.DB, name string, sameOrgAs uuid.UUID) uuid.UUID {
	t.Helper()
	projectID := uuid.New()
	_, err := db.NewRaw(`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		SELECT ?, ?, organization_id, now(), now() FROM kb.projects WHERE id = ?`,
		projectID, name, sameOrgAs).Exec(ctx)
	require.NoError(t, err)
	return projectID
}

// TestBranchRowGCRetentionFilterDoesNotStarveTheBatch pins that the per-project
// retention window is applied during selection, not after it. Both branches
// below are eligible for GC; only batchSize=1 is considered. The older branch
// belongs to a project with a 365-day retention and is therefore NOT eligible;
// if selection did not filter by retention the sweep would pick it, skip it, and
// never reach the younger eligible branch.
func TestBranchRowGCRetentionFilterDoesNotStarveTheBatch(t *testing.T) {
	ctx := context.Background()
	db, repo, svc, longPID := branchRowGCFixture(t, "sched_gc_starve")

	// project A: 365-day retention, merged 40 days ago → not eligible.
	setGCRetentionDays(t, ctx, db, longPID, 365)
	longBranch := createGCExtractionBranch(t, ctx, repo, longPID, "extraction/doc/starve-long", time.Now().Add(-40*24*time.Hour))
	longA, _ := createGCObject(t, ctx, svc, longPID, &longBranch, "starve-long-a")
	stampGCMerged(t, ctx, db, longBranch, time.Now().Add(-40*24*time.Hour), []uuid.UUID{longA})

	// project B: 1-day retention, merged 5 days ago → eligible, but younger.
	shortPID := createGCProject(t, ctx, db, "GC Project Short", longPID)
	setGCRetentionDays(t, ctx, db, shortPID, 1)
	shortBranch := createGCExtractionBranch(t, ctx, repo, shortPID, "extraction/doc/starve-short", time.Now().Add(-5*24*time.Hour))
	shortA, _ := createGCObject(t, ctx, svc, shortPID, &shortBranch, "starve-short-a")
	stampGCMerged(t, ctx, db, shortBranch, time.Now().Add(-5*24*time.Hour), []uuid.UUID{shortA})

	task := NewBranchRowGCTask(db, slog.New(slog.NewTextHandler(io.Discard, nil)), 1)
	require.NoError(t, task.Run(ctx))

	require.False(t, branchExists(t, ctx, db, shortBranch), "the eligible branch must be selected and removed even with batchSize=1")
	require.True(t, branchExists(t, ctx, db, longBranch), "the branch inside its project's retention must be kept")
}

// TestNewBranchRowGCTask_Defaults pins the constructor contract: a non-positive
// batch size falls back to the default.
func TestNewBranchRowGCTask_Defaults(t *testing.T) {
	task := NewBranchRowGCTask(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), -1)
	require.Equal(t, defaultBranchRowGCBatchSize, task.batchSize)
}

// TestBranchRowGCRetentionDefault pins the unset-retention fallback.
func TestBranchRowGCRetentionDefault(t *testing.T) {
	require.Equal(t, 7, defaultBranchRowGCRetentionDays)
}

// TestBranchRowGCResolvesBranchNotifications pins that removing a closed branch
// also clears the action-required rows still naming it. Merge resolves them at
// merge time, so this is the backstop for a row re-raised afterwards or left by
// an older release — the shape that left 405 rows pointing at branches that no
// longer existed.
func TestBranchRowGCResolvesBranchNotifications(t *testing.T) {
	ctx := context.Background()
	db, repo, svc, pid := branchRowGCFixture(t, "sched_gc_notify")

	branchID := createGCExtractionBranch(t, ctx, repo, pid, "extraction/doc/gc-notify", time.Now().Add(-40*24*time.Hour))
	aID, aCanonical := createGCObject(t, ctx, svc, pid, &branchID, "gc-notify-a")
	bID, bCanonical := createGCObject(t, ctx, svc, pid, &branchID, "gc-notify-b")
	createGCRelationship(t, ctx, db, pid, &branchID, aCanonical, bCanonical)
	stampGCMerged(t, ctx, db, branchID, time.Now().Add(-40*24*time.Hour), []uuid.UUID{aID, bID})

	userID := uuid.NewString()
	_, err := db.NewRaw(`INSERT INTO core.user_profiles (id, zitadel_user_id, display_name, created_at, updated_at)
		VALUES (?, ?, 'Ada', now(), now())`, userID, "zitadel-"+userID).Exec(ctx)
	require.NoError(t, err)
	notificationID := uuid.NewString()
	_, err = db.NewRaw(`INSERT INTO kb.notifications
		(id, project_id, user_id, title, message, requires_action, related_resource_type, related_resource_id, event_key)
		VALUES (?, ?, ?, 'Review extraction results', 'review', true, 'graph_branch', ?, 'extraction.review_ready')`,
		notificationID, pid, userID, branchID).Exec(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	task := NewBranchRowGCTask(db, log, 100)
	task.notifications = notifications.NewService(notifications.NewRepository(db, log), nil, log)
	require.NoError(t, task.Run(ctx))

	require.False(t, branchExists(t, ctx, db, branchID))
	var status *string
	require.NoError(t, db.NewRaw(`SELECT action_status FROM kb.notifications WHERE id = ?`, notificationID).Scan(ctx, &status))
	require.NotNil(t, status, "a removed branch must not leave its review-ready row unresolved")
	require.Equal(t, "resolved", *status)
}
