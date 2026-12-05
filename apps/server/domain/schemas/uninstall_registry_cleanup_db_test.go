package schemas_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TestDeleteAssignmentRemovesThePacksRegistryRows is issue #1792's uninstall
// half: retiring the assignment alone left the pack's types registered, so an
// uninstalled pack kept feeding every registry read (discovery's existing-types
// prompt in particular). The uninstall now removes the rows the pack
// contributed, leaves another pack's rows and project-authored rows alone, and a
// later re-install starts from a clean registry instead of colliding with the
// stale rows.
func TestDeleteAssignmentRemovesThePacksRegistryRows(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	createPack := func(name string, typeName string) *schemas.GraphMemorySchema {
		t.Helper()
		pack, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
			Name: name, Version: "1.0.0",
			ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"` + typeName + `","properties":{"name":{"type":"string"}}}]`),
		})
		require.NoError(t, err)
		return pack
	}

	packA := createPack("pack-a", "Person")
	assignedA, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: packA.ID})
	require.NoError(t, err)
	require.NotEmpty(t, assignedA.AssignmentID)

	packB := createPack("pack-b", "Organization")
	assignedB, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: packB.ID})
	require.NoError(t, err)
	require.NotEmpty(t, assignedB.AssignmentID)

	// A project-authored type is not pack-owned: uninstalling a pack must not
	// touch it.
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled)
		VALUES (?::uuid, 'Note', 'custom', 1, '{"type":"object"}'::jsonb, true)
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	registryRowCount := func(typeName string) int {
		t.Helper()
		var count int
		require.NoError(t, db.NewRaw(`
			SELECT COUNT(*) FROM kb.project_object_schema_registry
			WHERE project_id = ?::uuid AND type_name = ? AND superseded_at IS NULL
		`, projectID, typeName).Scan(ctx, &count))
		return count
	}

	require.Equal(t, 1, registryRowCount("Person"))
	require.Equal(t, 1, registryRowCount("Organization"))

	require.NoError(t, repo.DeleteAssignment(ctx, projectID, assignedA.AssignmentID))

	require.Zero(t, registryRowCount("Person"),
		"an uninstalled pack's live registry row must be removed, not left behind")
	require.Equal(t, 1, registryRowCount("Organization"),
		"another installed pack's row must survive")
	require.Equal(t, 1, registryRowCount("Note"),
		"a project-authored row is not pack-owned and must survive")

	// The re-install is the recovery path the operator has: with the stale row
	// gone it must succeed and restore the type, not collide with it.
	again, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: packA.ID})
	require.NoError(t, err, "re-installing an uninstalled pack must not collide with a stale registry row")
	require.NotEmpty(t, again.AssignmentID)
	require.Equal(t, 1, registryRowCount("Person"))

	// The re-install revives the retired assignment row in place (one row per
	// project+schema), so the id from the first install is live again.
	require.Equal(t, assignedA.AssignmentID, again.AssignmentID,
		"re-installing a pack revives its retired assignment row")

	// Retirement is terminal for an assignment id that is not revived: uninstall
	// B, whose id stays retired, and deleting it again must not report success.
	require.NoError(t, repo.DeleteAssignment(ctx, projectID, assignedB.AssignmentID))
	require.Error(t, repo.DeleteAssignment(ctx, projectID, assignedB.AssignmentID),
		"deleting an already-retired assignment must not report success")
}
