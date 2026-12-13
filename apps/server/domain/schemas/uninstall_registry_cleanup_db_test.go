package schemas_test

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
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

// TestDeleteAssignmentIfOwnedRemovesThePacksRegistryRows is #2021's blueprint
// half: blueprint unapply retires the assignment through
// DeleteAssignmentIfOwned, and before #2021 that path left the pack's live
// registry rows behind. The rows kept the type name claimed by
// uq_object_schema_registry_project_type_lower (so a later install of a pack
// declaring the same name collided) and stayed visible to registry reads. Both
// retirement paths now share the same cleanup helper.
func TestDeleteAssignmentIfOwnedRemovesThePacksRegistryRows(t *testing.T) {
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

	// The pack is installed by a blueprint, which is what makes the assignment
	// owned by that blueprint and eligible for DeleteAssignmentIfOwned.
	blueprintID := uuid.NewString()
	packA := createPack("blueprint-pack-a", "Person")
	assignedA, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: packA.ID, SourceBlueprintID: &blueprintID})
	require.NoError(t, err)
	require.NotEmpty(t, assignedA.AssignmentID)

	// A manually installed pack and a project-authored type must both survive
	// the blueprint uninstall, the same way they survive the manual DELETE path.
	packB := createPack("pack-b", "Organization")
	assignedB, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: packB.ID})
	require.NoError(t, err)
	require.NotEmpty(t, assignedB.AssignmentID)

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

	removed, err := repo.DeleteAssignmentIfOwned(ctx, projectID, packA.ID, blueprintID)
	require.NoError(t, err)
	require.True(t, removed, "the blueprint owns the assignment and no other blueprint claims it")

	require.Zero(t, registryRowCount("Person"),
		"a blueprint-retired pack's live registry row must be removed, not left behind")
	require.Equal(t, 1, registryRowCount("Organization"),
		"another installed pack's row must survive")
	require.Equal(t, 1, registryRowCount("Note"),
		"a project-authored row is not pack-owned and must survive")

	// The recovery path an operator has is a re-install: with the stale row
	// gone it must succeed instead of colliding on the type name.
	again, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: packA.ID, SourceBlueprintID: &blueprintID})
	require.NoError(t, err, "re-installing a blueprint-retired pack must not collide with a stale registry row")
	require.NotEmpty(t, again.AssignmentID)
	require.Equal(t, 1, registryRowCount("Person"))
}

// TestDeleteAssignmentIfOwnedLeavesUnclaimedRegistryRows pins the other half of
// the ownership guard: a manual assignment (no source blueprint) and an
// assignment whose blueprint is no longer the effective owner are skipped, and
// their registry rows stay live. Only a retirement that actually happens may
// drop the pack's types.
func TestDeleteAssignmentIfOwnedLeavesUnclaimedRegistryRows(t *testing.T) {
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

	manualPack := createPack("manual-pack", "Person")
	_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: manualPack.ID})
	require.NoError(t, err)

	ownerBlueprint := uuid.NewString()
	foreignBlueprint := uuid.NewString()
	// Both blueprints must exist and be applied: an unapplied source blueprint
	// is deliberately retired by any caller (orphan cleanup), which is not the
	// case this test pins.
	for _, bp := range []string{ownerBlueprint, foreignBlueprint} {
		_, err = db.NewRaw(`
			INSERT INTO kb.blueprints (id, name, version) VALUES (?, ?, '1.0.0')
		`, bp, "unclaimed-registry-"+bp).Exec(ctx)
		require.NoError(t, err)
		_, err = db.NewRaw(`
			INSERT INTO kb.blueprint_applications
				(blueprint_id, project_id, version, status, applied_at, created_at, updated_at)
			VALUES (?, ?, '1.0.0', 'applied', now(), now(), now())
		`, bp, projectID).Exec(ctx)
		require.NoError(t, err)
	}
	ownedPack := createPack("owned-pack", "Organization")
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: ownedPack.ID, SourceBlueprintID: &ownerBlueprint})
	require.NoError(t, err)

	// The foreign blueprint neither stamped the assignment nor is the retired
	// owner, so it must leave both assignments and their rows in place.
	removed, err := repo.DeleteAssignmentIfOwned(ctx, projectID, manualPack.ID, foreignBlueprint)
	require.NoError(t, err)
	require.False(t, removed, "a manual assignment has no owning blueprint")

	removed, err = repo.DeleteAssignmentIfOwned(ctx, projectID, ownedPack.ID, foreignBlueprint)
	require.NoError(t, err)
	require.False(t, removed, "another blueprint does not own the assignment")

	var live int
	require.NoError(t, db.NewRaw(`
		SELECT COUNT(*) FROM kb.project_object_schema_registry
		WHERE project_id = ?::uuid AND superseded_at IS NULL AND type_name IN ('Person', 'Organization')
	`, projectID).Scan(ctx, &live))
	require.Equal(t, 2, live, "a skipped retirement must not drop any registry row")

	// The owning blueprint's retirement still removes only its own pack's row.
	removed, err = repo.DeleteAssignmentIfOwned(ctx, projectID, ownedPack.ID, ownerBlueprint)
	require.NoError(t, err)
	require.True(t, removed)
	require.NoError(t, db.NewRaw(`
		SELECT COUNT(*) FROM kb.project_object_schema_registry
		WHERE project_id = ?::uuid AND superseded_at IS NULL AND type_name = 'Person'
	`, projectID).Scan(ctx, &live))
	require.Equal(t, 1, live)
	require.NoError(t, db.NewRaw(`
		SELECT COUNT(*) FROM kb.project_object_schema_registry
		WHERE project_id = ?::uuid AND superseded_at IS NULL AND type_name = 'Organization'
	`, projectID).Scan(ctx, &live))
	require.Zero(t, live)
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
