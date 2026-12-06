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

// TestDeleteAssignmentKeepsARegistryRowASecondPackStillDeclares is issue #2020:
// two installed packs can share a type name, and the registry row records one
// owner. Uninstalling that owner must not withdraw a type the other installed
// pack still declares — the row must survive, keep resolving in the registry,
// while the types only the uninstalled pack contributed still go (#1792).
func TestDeleteAssignmentKeepsARegistryRowASecondPackStillDeclares(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	createPack := func(name, version string, typeNames ...string) *schemas.GraphMemorySchema {
		t.Helper()
		definitions := make([]map[string]any, 0, len(typeNames))
		for _, typeName := range typeNames {
			definitions = append(definitions, map[string]any{
				"name":       typeName,
				"properties": map[string]any{"name": map[string]any{"type": "string"}},
			})
		}
		raw, err := json.Marshal(definitions)
		require.NoError(t, err)
		pack, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
			Name: name, Version: version,
			ObjectTypeSchemasSnake: raw,
		})
		require.NoError(t, err)
		return pack
	}

	registryRowCount := func(typeName string) int {
		t.Helper()
		var count int
		require.NoError(t, db.NewRaw(`
			SELECT COUNT(*) FROM kb.project_object_schema_registry
			WHERE project_id = ?::uuid AND lower(type_name) = lower(?) AND superseded_at IS NULL
		`, projectID, typeName).Scan(ctx, &count))
		return count
	}

	registryOwner := func(typeName string) string {
		t.Helper()
		var owner string
		require.NoError(t, db.NewRaw(`
			SELECT schema_id::text FROM kb.project_object_schema_registry
			WHERE project_id = ?::uuid AND lower(type_name) = lower(?) AND superseded_at IS NULL
		`, projectID, typeName).Scan(ctx, &owner))
		return owner
	}

	// The first pack owns Person, a type the second pack also declares.
	ownerPack := createPack("shared-owner", "1.0.0", "Person", "OwnerOnly")
	first, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: ownerPack.ID})
	require.NoError(t, err)
	require.NotEmpty(t, first.AssignmentID)

	sharingPack := createPack("shared-declarer", "1.0.0", "Person", "DeclarerOnly")
	second, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: sharingPack.ID})
	require.NoError(t, err)
	require.NotEmpty(t, second.AssignmentID)

	// Cross-pack sharing leaves one row for Person, owned by the newest
	// same-scope declaration. That is the state the uninstall below must not
	// mistake for "only this pack provides Person".
	require.Equal(t, 1, registryRowCount("Person"))
	require.Equal(t, sharingPack.ID, registryOwner("Person"),
		"the newest declaration owns the shared registry row")

	require.NoError(t, repo.DeleteAssignment(ctx, projectID, second.AssignmentID))

	require.Equal(t, 1, registryRowCount("Person"),
		"another installed pack still declares Person, so its registry row must survive the owner's uninstall")
	require.Equal(t, 1, registryRowCount("OwnerOnly"),
		"the remaining pack's own type is untouched")
	require.Zero(t, registryRowCount("DeclarerOnly"),
		"a type only the uninstalled pack contributed is still removed (#1792)")

	// The row is not merely present: the registry read graph validation and
	// discovery use still resolves the type.
	entry, err := newPackRetirer(t, db).GetTypeByName(ctx, projectID, "Person")
	require.NoError(t, err, "the remaining pack's declaration must keep resolving")
	require.Equal(t, "Person", entry.Type)

	// Re-installing the uninstalled pack must not collide with the surviving row.
	again, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: sharingPack.ID})
	require.NoError(t, err)
	require.NotEmpty(t, again.AssignmentID)
	require.Equal(t, 1, registryRowCount("Person"))
	require.Equal(t, 1, registryRowCount("DeclarerOnly"))
}
