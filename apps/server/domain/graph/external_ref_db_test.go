package graph_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

func extRefPtr(s string) *string { return &s }

func cloneProps(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// TestUpsertByExternalRefIsKeylessAndClaimable pins the two properties a
// source-synced object needs: its identity is the source-scoped external
// reference (no `key` is ever written), and a keyless board item can still be
// claimed and transitioned — the canonical ID is the only handle it needs.
func TestUpsertByExternalRefIsKeylessAndClaimable(t *testing.T) {
	ctx, svc, db, _, projectID := setupInitialStatusTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "external mirror")
	ref := graph.NewExternalRef(sourceID, "acme/repo#7", "")

	firstProps := map[string]any{
		"repo": "acme/repo", "pr_number": 7, "head_sha": "aaa",
		"title": "Fix the thing", "status": "pending",
	}

	resp, created, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "TaskFallback", Name: extRefPtr("Fix the thing"), Status: extRefPtr("pending"),
		Properties: cloneProps(firstProps),
	}, nil, ref)
	require.NoError(t, err)
	require.True(t, created, "first upsert must create")
	require.Nil(t, resp.Key, "a source-synced object carries no key")
	require.Equal(t, "acme/repo#7", resp.Properties["external_id"])
	require.Equal(t, sourceID.String(), resp.Properties["source_id"])

	// Same reference, new head: one object, updated in place.
	secondProps := cloneProps(firstProps)
	secondProps["head_sha"] = "bbb"
	resp2, created2, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "TaskFallback", Name: extRefPtr("Fix the thing"), Status: extRefPtr("pending"),
		Properties: secondProps,
	}, nil, ref)
	require.NoError(t, err)
	require.False(t, created2, "the same external reference must update, not create")
	require.Equal(t, resp.CanonicalID, resp2.CanonicalID)
	require.Equal(t, "bbb", resp2.Properties["head_sha"])

	// The identity is readable by the keyless finder.
	found, err := svc.FindHeadObjectByExternalRef(ctx, projectID.String(), "TaskFallback", ref)
	require.NoError(t, err)
	require.NotNil(t, found)
	require.Equal(t, resp.CanonicalID.String(), found.CanonicalID.String())

	// A lane is a distinct object under the same pull request.
	laneRef := graph.NewExternalRef(sourceID, "acme/repo#7", "security")
	laneResp, laneCreated, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "TaskFallback", Name: extRefPtr("Fix the thing · security"), Status: extRefPtr("pending"),
		Properties: cloneProps(firstProps),
	}, nil, laneRef)
	require.NoError(t, err)
	require.True(t, laneCreated)
	require.NotEqual(t, resp.CanonicalID, laneResp.CanonicalID)

	// A keyless board item is claimable: the transition locks on the external
	// reference and re-reads by canonical ID instead of requiring a key.
	claimed, err := svc.ClaimWorkObject(ctx, projectID.String(), resp.CanonicalID.String(), "pending", "in_progress")
	require.NoError(t, err)
	require.True(t, claimed, "a keyless board item must be claimable")

	var status *string
	var key *string
	require.NoError(t, db.NewRaw(`
		SELECT status, key FROM kb.graph_objects
		 WHERE project_id = ? AND canonical_id = ? AND supersedes_id IS NULL`,
		projectID, resp.CanonicalID).Scan(ctx, &status, &key))
	require.NotNil(t, status)
	require.Equal(t, "in_progress", *status)
	require.Nil(t, key, "the transition must not mint a key")

	// A second claim on the moved item loses the race and claims nothing.
	claimed, err = svc.ClaimWorkObject(ctx, projectID.String(), resp.CanonicalID.String(), "pending", "in_progress")
	require.NoError(t, err)
	require.False(t, claimed)
}

// TestExternalRefIdentityIsUniquePerHead pins the invariant migration 00334
// builds: at most one HEAD row per (project, type, source, external coordinate,
// lane). Without it a second row can be inserted for the same reference, the
// finder has to pick one by version, and a webhook can update the wrong row —
// leaving two claimable lanes for one reviewer.
func TestExternalRefIdentityIsUniquePerHead(t *testing.T) {
	ctx, svc, db, _, projectID := setupInitialStatusTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "external mirror")
	ref := graph.NewExternalRef(sourceID, "acme/repo#7", "security")

	resp, created, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "TaskFallback", Name: extRefPtr("Review acme/repo#7"),
		Properties: map[string]any{"head_sha": "aaa"},
	}, nil, ref)
	require.NoError(t, err)
	require.True(t, created)

	// A second HEAD row for the same identity is refused by the partial unique
	// index, not merely avoided by the writer.
	_, err = db.NewRaw(`
		INSERT INTO kb.graph_objects (project_id, type, name, status, version, properties)
		VALUES (?, 'TaskFallback', 'duplicate', 'pending', 1, ?)`,
		projectID,
		map[string]any{
			"source_id":   sourceID.String(),
			"external_id": "acme/repo#7",
			"lane":        "security",
			"head_sha":    "bbb",
		}).Exec(ctx)
	require.Error(t, err, "a second HEAD for the same external identity must be rejected")

	// A different lane is a different identity and is allowed.
	otherLane := graph.NewExternalRef(sourceID, "acme/repo#7", "perf")
	_, createdOther, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "TaskFallback", Name: extRefPtr("Review acme/repo#7 · perf"),
	}, nil, otherLane)
	require.NoError(t, err)
	require.True(t, createdOther)

	// The surviving row is the one the finder resolves.
	found, err := svc.FindHeadObjectByExternalRef(ctx, projectID.String(), "TaskFallback", ref)
	require.NoError(t, err)
	require.NotNil(t, found)
	require.Equal(t, resp.CanonicalID.String(), found.CanonicalID.String())
}

// TestExternalRefRestoresATombstonedHead covers the branch the identity slot
// makes subtle: a deleted source object still owns its reference, so a re-sync
// must restore it (superseding the tombstone) rather than create a second object
// beside it.
func TestExternalRefRestoresATombstonedHead(t *testing.T) {
	ctx, svc, db, _, projectID := setupInitialStatusTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "external mirror")
	ref := graph.NewExternalRef(sourceID, "acme/repo#8", "")

	first, created, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "TaskFallback", Name: extRefPtr("Issue 8"),
		Properties: map[string]any{"head_sha": "aaa"},
	}, nil, ref)
	require.NoError(t, err)
	require.True(t, created)

	// Tombstone the HEAD the way a delete does: same row, still HEAD.
	_, err = db.NewRaw(`
		UPDATE kb.graph_objects SET deleted_at = now()
		 WHERE project_id = ? AND canonical_id = ? AND supersedes_id IS NULL`,
		projectID, first.CanonicalID).Exec(ctx)
	require.NoError(t, err)

	restored, createdAgain, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "TaskFallback", Name: extRefPtr("Issue 8"),
		Properties: map[string]any{"head_sha": "bbb"},
	}, nil, ref)
	require.NoError(t, err)
	require.False(t, createdAgain, "a re-sync of a deleted object restores it")
	require.Equal(t, first.CanonicalID, restored.CanonicalID)

	var heads int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		 WHERE project_id = ? AND canonical_id = ? AND supersedes_id IS NULL`,
		projectID, first.CanonicalID).Scan(ctx, &heads))
	require.Equal(t, 1, heads, "the restore supersedes the tombstone, leaving one HEAD")

	var deletedAt any
	require.NoError(t, db.NewRaw(`
		SELECT deleted_at FROM kb.graph_objects
		 WHERE project_id = ? AND canonical_id = ? AND supersedes_id IS NULL`,
		projectID, first.CanonicalID).Scan(ctx, &deletedAt))
	require.Nil(t, deletedAt, "the restored HEAD is live")
}
