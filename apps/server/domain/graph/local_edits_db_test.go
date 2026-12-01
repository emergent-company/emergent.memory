package graph_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// local_edits_db_test.go covers #1750 end to end: a person edits a mirrored
// object, the source syncs again, and the edit is still there. The pure overlay
// is covered by local_edits_test.go.

// readHeadProperties returns the live head's properties for a canonical object.
//
// The destination is a struct with a bun tag rather than a bare map: Bun keys a
// map destination by column name, so scanning into map[string]any yields
// {"properties": {...}} and every lookup of an actual property reads nil (#1761).
func readHeadProperties(t *testing.T, ctx context.Context, db bun.IDB, canonicalID uuid.UUID) map[string]any {
	t.Helper()
	var row struct {
		Properties map[string]any `bun:"properties"`
	}
	require.NoError(t, db.NewRaw(
		`SELECT properties FROM kb.graph_objects WHERE canonical_id = ? AND supersedes_id IS NULL`,
		canonicalID,
	).Scan(ctx, &row))
	return row.Properties
}

// localEditPinNames reads the sorted property names pinned on a head.
func localEditPinNames(t *testing.T, props map[string]any) []string {
	t.Helper()
	raw, ok := props["_local_edits"].(map[string]any)
	require.True(t, ok, "the head must carry a local-edit record, got %v", props["_local_edits"])
	var names []string
	switch list := raw["properties"].(type) {
	case []any:
		for _, item := range list {
			if s, ok := item.(string); ok {
				names = append(names, s)
			}
		}
	case []string:
		names = append(names, list...)
	}
	return names
}

// TestLocalEditSurvivesChangesetSync is the issue's headline case: an edit to a
// source-mirrored property is not overwritten by the next push, while the keys
// the person did not touch still take the source's values.
func TestLocalEditSurvivesChangesetSync(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "local-edit-sync")
	pushCtx := auth.ContextWithCredential(ctx, auth.CredentialAPIKey, ptrUUID(uuid.New()))

	first, err := svc.ApplyChangeset(pushCtx, projectID, &graph.ApplyChangesetRequest{
		SourceID: sourceID,
		Objects: []graph.ChangesetObjectItem{{
			Type:                "Person",
			Properties:          map[string]any{"name": "Ada", "body": "source body", "head_sha": "aaa"},
			ExternalID:          "local-edit-1",
			ExternalRevisionSeq: seq(1),
		}},
	}, nil)
	require.NoError(t, err)
	canonicalID := *first.Results[0].CanonicalID

	// A person edits the mirrored body.
	userCtx := auth.ContextWithCredential(ctx, auth.CredentialSession, nil)
	patched, err := svc.Patch(userCtx, projectID, canonicalID, &graph.PatchGraphObjectRequest{
		Properties: map[string]any{"body": "edited by a person"},
	}, nil)
	require.NoError(t, err)
	require.Equal(t, graph.DataClassSource, patched.DataClass, "a user edit must not change the data class")
	require.Equal(t, []string{"body"}, localEditPinNames(t, readHeadProperties(t, ctx, db, canonicalID)))

	// The source syncs again with a new body and a new head_sha.
	second, err := svc.ApplyChangeset(pushCtx, projectID, &graph.ApplyChangesetRequest{
		SourceID: sourceID,
		Objects: []graph.ChangesetObjectItem{{
			Type:                "Person",
			Properties:          map[string]any{"name": "Ada", "body": "source body 2", "head_sha": "bbb"},
			ExternalID:          "local-edit-1",
			ExternalRevisionSeq: seq(2),
		}},
	}, nil)
	require.NoError(t, err)
	require.Equal(t, graph.ChangesetOutcomeUpdated, second.Results[0].Outcome)

	props := readHeadProperties(t, ctx, db, canonicalID)
	assert.Equal(t, "edited by a person", props["body"], "the person's edit must survive the sync")
	assert.Equal(t, "bbb", props["head_sha"], "a key the person did not touch still takes the source's value")
	assert.Equal(t, []string{"body"}, localEditPinNames(t, props), "the pin record is carried forward")
}

// TestLocalEditTitleSurvivesChangesetSync: the title is a separate field from
// the property map, so a title edit needs its own pin.
func TestLocalEditTitleSurvivesChangesetSync(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "local-edit-title")
	pushCtx := auth.ContextWithCredential(ctx, auth.CredentialAPIKey, ptrUUID(uuid.New()))

	first, err := svc.ApplyChangeset(pushCtx, projectID, &graph.ApplyChangesetRequest{
		SourceID: sourceID,
		Objects: []graph.ChangesetObjectItem{{
			Type:                "Issue",
			Name:                strPtr("Source title"),
			ExternalID:          "local-title-1",
			ExternalRevisionSeq: seq(1),
		}},
	}, nil)
	require.NoError(t, err)
	canonicalID := *first.Results[0].CanonicalID

	userCtx := auth.ContextWithCredential(ctx, auth.CredentialSession, nil)
	_, err = svc.Patch(userCtx, projectID, canonicalID, &graph.PatchGraphObjectRequest{
		Name: strPtr("A person's title"),
	}, nil)
	require.NoError(t, err)

	_, err = svc.ApplyChangeset(pushCtx, projectID, &graph.ApplyChangesetRequest{
		SourceID: sourceID,
		Objects: []graph.ChangesetObjectItem{{
			Type:                "Issue",
			Name:                strPtr("Source title v2"),
			ExternalID:          "local-title-1",
			ExternalRevisionSeq: seq(2),
		}},
	}, nil)
	require.NoError(t, err)

	var name string
	require.NoError(t, db.NewRaw(
		`SELECT name FROM kb.graph_objects WHERE canonical_id = ? AND supersedes_id IS NULL`, canonicalID,
	).Scan(ctx, &name))
	assert.Equal(t, "A person's title", name, "a pinned title must survive the sync")
}

// TestLocalEditSurvivesExternalRefSync is the GitHub-mirror case: the sync is a
// plain CreateOrUpdateByExternalRef upsert, not a changeset push.
func TestLocalEditSurvivesExternalRefSync(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	// The external-ref upsert stamps source ownership, so the source must exist:
	// kb.graph_objects.owner_source_id references kb.sources (#1701).
	sourceID := createTestSource(t, ctx, db, projectID, "local-edit-external")
	ref := graph.NewExternalRef(sourceID, "acme/repo#7", "")
	props := map[string]any{"repo": "acme/repo", "pr_number": 7, "body": "source body"}

	first, _, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "GitHubIssue", Name: strPtr("Fix the thing"), Properties: cloneProps(props),
	}, nil, ref)
	require.NoError(t, err)

	userCtx := auth.ContextWithCredential(ctx, auth.CredentialSession, nil)
	_, err = svc.Patch(userCtx, projectID, first.CanonicalID, &graph.PatchGraphObjectRequest{
		Properties: map[string]any{"body": "edited by a person"},
	}, nil)
	require.NoError(t, err)

	synced, _, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "GitHubIssue", Name: strPtr("Fix the thing"),
		Properties: cloneProps(map[string]any{
			"repo": "acme/repo", "pr_number": 7, "body": "source body 2", "head_sha": "bbb",
		}),
	}, nil, ref)
	require.NoError(t, err)

	assert.Equal(t, "edited by a person", synced.Properties["body"], "the person's edit must survive the re-sync")
	assert.Equal(t, "bbb", synced.Properties["head_sha"], "an unpinned key still takes the source's value")
}

func ptrUUID(id uuid.UUID) *uuid.UUID { return &id }
