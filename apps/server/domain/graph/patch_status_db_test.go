package graph_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// patchHeadStatus reads the HEAD row's status column and properties JSONB
// directly, so an assertion cannot be satisfied by the response alone.
func patchHeadStatus(t *testing.T, db bun.IDB, projectID, canonicalID uuid.UUID) (*string, map[string]any) {
	t.Helper()
	var status *string
	var props map[string]any
	err := db.NewRaw(`SELECT status, properties FROM kb.graph_objects
		 WHERE project_id = ? AND canonical_id = ? AND supersedes_id IS NULL`,
		projectID, canonicalID).Scan(context.Background(), &status, &props)
	require.NoError(t, err)
	return status, props
}

// patchVersionCount counts every version of an object, so a write can be shown
// to append exactly one version — or none.
func patchVersionCount(t *testing.T, db bun.IDB, projectID, canonicalID uuid.UUID) int {
	t.Helper()
	var n int
	err := db.NewRaw(`SELECT count(*) FROM kb.graph_objects
		 WHERE project_id = ? AND canonical_id = ?`,
		projectID, canonicalID).Scan(context.Background(), &n)
	require.NoError(t, err)
	return n
}

// TestPatchExplicitStatusOverridesSourceMirror is the #1506 regression: a
// source-synced work item is keyless and stores a properties["status"] mirror.
// Patching its status used to let that stored mirror override the explicit
// status, so the write answered success while the status never moved. An
// explicit status must win, the mirror must follow it, and asking for the
// status the object already carries must write no version at all.
func TestPatchExplicitStatusOverridesSourceMirror(t *testing.T) {
	ctx, svc, db, _, projectID := setupInitialStatusTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "external mirror")
	ref := graph.NewExternalRef(sourceID, "acme/repo#1506", "")

	pending := "pending"
	created, isNew, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       "TaskFallback",
		Status:     &pending,
		Properties: map[string]any{"status": "pending", "issue_number": 1506},
	}, nil, ref)
	require.NoError(t, err)
	require.True(t, isNew)
	require.Nil(t, created.Key, "a source-synced issue mirror is keyless")

	versions := patchVersionCount(t, db, projectID, created.CanonicalID)

	done := "done"
	patched, err := svc.Patch(ctx, projectID, created.ID, &graph.PatchGraphObjectRequest{Status: &done}, nil)
	require.NoError(t, err)
	require.NotNil(t, patched.Status)
	require.Equal(t, "done", *patched.Status)
	require.Equal(t, "done", patched.Properties["status"], "the mirror must follow the explicit status")

	// Both copies are what a reader sees, from the store rather than the response.
	status, props := patchHeadStatus(t, db, projectID, created.CanonicalID)
	require.NotNil(t, status)
	require.Equal(t, "done", *status)
	require.Equal(t, "done", props["status"])
	require.Equal(t, versions+1, patchVersionCount(t, db, projectID, created.CanonicalID))

	// The status move is recorded in the change summary, even though the request
	// delta named only the top-level field.
	updated, ok := patched.ChangeSummary["updated"].(map[string]any)
	require.True(t, ok, "change summary = %+v, want an updated set", patched.ChangeSummary)
	require.Contains(t, updated, "/status")

	// Choosing the effective status again is a no-op: no redundant version.
	again := "done"
	_, err = svc.Patch(ctx, projectID, created.CanonicalID, &graph.PatchGraphObjectRequest{Status: &again}, nil)
	require.NoError(t, err)
	require.Equal(t, versions+1, patchVersionCount(t, db, projectID, created.CanonicalID),
		"re-selecting the current status must not append a version")
}

// TestPatchPropertiesStatusStillWins pins the precedence the other way: when the
// patch itself writes properties["status"], that value remains authoritative
// over the top-level field (#2241).
func TestPatchPropertiesStatusStillWins(t *testing.T) {
	ctx, svc, db, _, projectID := setupInitialStatusTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "external mirror")
	ref := graph.NewExternalRef(sourceID, "acme/repo#1507", "")

	pending := "pending"
	created, _, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       "TaskFallback",
		Status:     &pending,
		Properties: map[string]any{"status": "pending"},
	}, nil, ref)
	require.NoError(t, err)

	inProgress := "in_progress"
	patched, err := svc.Patch(ctx, projectID, created.ID, &graph.PatchGraphObjectRequest{
		Status:     &inProgress,
		Properties: map[string]any{"status": "done"},
	}, nil)
	require.NoError(t, err)
	require.NotNil(t, patched.Status)
	require.Equal(t, "done", *patched.Status)

	status, props := patchHeadStatus(t, db, projectID, created.CanonicalID)
	require.NotNil(t, status)
	require.Equal(t, "done", *status)
	require.Equal(t, "done", props["status"])
}
