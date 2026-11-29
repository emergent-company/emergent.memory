package graph_test

import (
	"testing"

	"github.com/google/uuid"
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
	sourceID := uuid.New()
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
