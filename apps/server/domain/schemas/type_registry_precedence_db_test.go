package schemas_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// setupTypeRegistryTest wires a live-database repository plus a fresh project.
func setupTypeRegistryTest(t *testing.T) (context.Context, *schemas.Repository, bun.IDB, string) {
	t.Helper()
	ctx, repo, db, _, projectID := setupTypeRegistryTestDB(t)
	return ctx, repo, db, projectID
}

// setupTypeRegistryTestDB is setupTypeRegistryTest with the pool exposed, for a
// test that needs a second connection (holding an advisory lock, inserting a row
// directly through the transaction rather than the repository).
func setupTypeRegistryTestDB(t *testing.T) (context.Context, *schemas.Repository, bun.IDB, *testutil.TestDB, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping database integration test in short mode")
	}
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "typeregistry")
	t.Cleanup(testDB.Close)

	db := testDB.GetDB()
	orgID := uuid.NewString()
	require.NoError(t, testutil.CreateTestOrganization(ctx, db, orgID, "Type Registry Org"))
	projectID := uuid.NewString()
	require.NoError(t, testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Type Registry Project " + projectID,
	}, testutil.AdminUser.ID))
	return ctx, schemas.NewRepository(db, slog.Default()), db, testDB, projectID
}

// registryRowAndOwner returns the registered JSON schema and owning pack name for a type.
func registryRowAndOwner(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) (string, map[string]any) {
	t.Helper()
	var row struct {
		JSONSchema json.RawMessage `bun:"json_schema"`
		PackName   *string         `bun:"pack_name"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT por.json_schema, gs.name AS pack_name
		FROM kb.project_object_schema_registry por
		LEFT JOIN kb.graph_schemas gs ON gs.id = por.schema_id
		WHERE por.project_id = ? AND por.type_name = ?
		LIMIT 1
	`, projectID, typeName).Scan(ctx, &row))

	var out map[string]any
	require.NoError(t, json.Unmarshal(row.JSONSchema, &out))
	owner := ""
	if row.PackName != nil {
		owner = *row.PackName
	}
	return owner, out
}

func propsOf(t *testing.T, schema map[string]any) map[string]any {
	t.Helper()
	props, ok := schema["properties"].(map[string]any)
	require.True(t, ok, "schema has no properties: %v", schema)
	return props
}

// TestAssignPackInPlaceUpgradeReplacesOwnTypes is the #294 regression: the CLI
// `--upgrade` path updates the pack row in place and then re-assigns it. That
// re-assign must refresh the registry for the pack's own types, with or without
// a merge confirmation, because no other pack's definition is involved.
func TestAssignPackInPlaceUpgradeReplacesOwnTypes(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	pack, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name:    "ot-core",
		Version: "0.1.0",
		ObjectTypeSchemasSnake: json.RawMessage(
			`[{"name":"Person","properties":{"name":{"type":"string"},"legacy":{"type":"string"}}}]`),
	})
	require.NoError(t, err)
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	require.NoError(t, err)

	// In-place content update (same pack row) — exactly what `blueprints
	// install --upgrade` does via UpdatePack.
	newVersion := "0.2.0"
	_, err = repo.UpdatePack(ctx, pack.ID, projectID, &schemas.UpdatePackRequest{
		Version: &newVersion,
		ObjectTypeSchemas: json.RawMessage(
			`[{"name":"Person","properties":{"name":{"type":"string"},"email":{"type":"string"}}}]`),
	})
	require.NoError(t, err)

	// Merge=false: refreshing this pack's own types is not a cross-pack merge.
	result, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	require.NoError(t, err)
	assert.Equal(t, []string{"Person"}, result.ReplacedTypes)
	assert.Empty(t, result.Conflicts)

	owner, got := registryRowAndOwner(t, ctx, db, projectID, "Person")
	assert.Equal(t, "ot-core", owner)
	props := propsOf(t, got)
	assert.Contains(t, props, "email", "upgraded property must reach the registry")
	assert.NotContains(t, props, "legacy", "a removed property must be removed on upgrade")
}

// TestAssignPackSameFamilyNewVersionReplaces covers the same-name same-scope
// version bump (#294): a new pack row with the same name and scope owns the
// same type, so it replaces without a merge gate (dropped properties are
// removed). No migration hints are required — name + scope is the lineage
// signal.
func TestAssignPackSameFamilyNewVersionReplaces(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	v1, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name: "ot-core", Version: "0.1.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"Person","properties":{"name":{"type":"string"}}}]`),
	})
	require.NoError(t, err)
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: v1.ID})
	require.NoError(t, err)

	v2, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name: "ot-core", Version: "0.2.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"Person","properties":{"name":{"type":"string"},"email":{"type":"string"}}}]`),
	})
	require.NoError(t, err)
	result, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: v2.ID})
	require.NoError(t, err)
	assert.Equal(t, []string{"Person"}, result.ReplacedTypes)
	assert.Empty(t, result.Conflicts)

	owner, got := registryRowAndOwner(t, ctx, db, projectID, "Person")
	assert.Equal(t, "ot-core", owner)
	assert.Contains(t, propsOf(t, got), "email")
}

// TestAssignPackCrossPackMergeMovesOwnership pins the precedence rule shared by
// every read path (issue #295): the newest install defines the type. A
// merge-confirmed install from another pack owns the type and merges additively;
// a later non-confirmed install of the older pack makes its declaration the
// newest one again, so the registry follows it too — naming the pack whose
// definition the reads resolve (#1589) while leaving the merged definition in
// place.
func TestAssignPackCrossPackMergeMovesOwnership(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	a, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name: "aa-core", Version: "0.1.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"Person","properties":{"name":{"type":"string"}}}]`),
	})
	require.NoError(t, err)
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: a.ID})
	require.NoError(t, err)

	b, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name: "bb-companies", Version: "0.1.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"Person","properties":{"legal_name":{"type":"string"}}}]`),
	})
	require.NoError(t, err)

	// Merge confirmed: additive merge, and the newest install owns the type.
	merged, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: b.ID, Merge: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"Person"}, merged.MergedTypes)
	assert.Empty(t, merged.ShadowedTypes, "a merge owns the type, so there is no registry/read-path divergence")

	owner, got := registryRowAndOwner(t, ctx, db, projectID, "Person")
	assert.Equal(t, "bb-companies", owner, "the newest install must define the type")
	props := propsOf(t, got)
	assert.Contains(t, props, "name")
	assert.Contains(t, props, "legal_name")

	// Re-installing the older pack without a merge skips the definition write,
	// but its declaration is the newest one the read paths resolve, so the
	// registry must name it instead of keeping bb-companies (#1589).
	skipped, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: a.ID})
	require.NoError(t, err)
	assert.Equal(t, []string{"Person"}, skipped.SkippedTypes)
	require.Len(t, skipped.ShadowedTypes, 1)
	assert.True(t, skipped.ShadowedTypes[0].RegistryOwnerMoved)

	owner, got = registryRowAndOwner(t, ctx, db, projectID, "Person")
	assert.Equal(t, "aa-core", owner, "the registry must name the pack whose declaration the reads resolve")
	props = propsOf(t, got)
	assert.Contains(t, props, "name")
	assert.Contains(t, props, "legal_name", "a skip must not rewrite the merged definition")

	compiled, err := repo.GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)
	var effective *schemas.ObjectTypeSchema
	for i := range compiled.ObjectTypes {
		if compiled.ObjectTypes[i].Name == "Person" && !compiled.ObjectTypes[i].Shadowed {
			effective = &compiled.ObjectTypes[i]
		}
	}
	require.NotNil(t, effective)
	assert.Equal(t, "aa-core", effective.SchemaName, "the compiled view and the registry must name the same pack")
}

// TestAssignPackCrossPackSkipMovesRegistryOwnership is the #1589 regression. A
// non-merge install of a pack that declares a type owned by another pack in the
// same scope skips the definition write, but assigning the pack still makes it
// the newest assignment, so the last-wins read paths resolve the type from the
// incoming declaration. The registry must therefore name the incoming pack, not
// the one whose definition it superseded: the install re-points schema_id and
// records the handover in the type's version history.
func TestAssignPackCrossPackSkipMovesRegistryOwnership(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	a, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name: "aa-core", Version: "0.1.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"Person","properties":{"name":{"type":"string"}}}]`),
	})
	require.NoError(t, err)
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: a.ID})
	require.NoError(t, err)

	b, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name: "bb-companies", Version: "0.1.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"Person","properties":{"legal_name":{"type":"string"}}}]`),
	})
	require.NoError(t, err)

	// The dry run predicts the handover without touching the database.
	preview, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: b.ID, DryRun: true})
	require.NoError(t, err)
	require.Len(t, preview.ShadowedTypes, 1)
	assert.True(t, preview.ShadowedTypes[0].RegistryOwnerMoved)
	owner, _ := registryRowAndOwner(t, ctx, db, projectID, "Person")
	assert.Equal(t, "aa-core", owner, "a dry run must not move the registry row")

	skipped, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: b.ID})
	require.NoError(t, err)
	assert.Equal(t, []string{"Person"}, skipped.SkippedTypes)
	require.Len(t, skipped.ShadowedTypes, 1, "a cross-pack skip must name the shadowed type")

	shadowed := skipped.ShadowedTypes[0]
	assert.Equal(t, "Person", shadowed.TypeName)
	assert.Equal(t, "aa-core", shadowed.RegistryOwnerPack)
	assert.Equal(t, a.ID, shadowed.RegistryOwnerSchemaID)
	assert.Equal(t, "bb-companies", shadowed.ShadowingPack)
	assert.Equal(t, b.ID, shadowed.ShadowingSchemaID)
	assert.True(t, shadowed.RegistryOwnerMoved)

	// The registry now names the pack whose declaration the read paths resolve...
	owner, got := registryRowAndOwner(t, ctx, db, projectID, "Person")
	assert.Equal(t, "bb-companies", owner, "the registry must name the owner of the definition in force")

	// ...the definition write is still skipped (no merge was requested)...
	props := propsOf(t, got)
	assert.Contains(t, props, "name", "the skipped definition stays as the previous owner wrote it")
	assert.NotContains(t, props, "legal_name", "a skip must not write the incoming definition")

	// ...and the handover is recorded in the type's version history: the earlier
	// version still names the pack that wrote the definition in force before it.
	type versionRow struct {
		SchemaVersion int     `bun:"schema_version"`
		SchemaID      *string `bun:"schema_id"`
	}
	var versions []versionRow
	require.NoError(t, db.NewRaw(`
		SELECT v.schema_version, v.schema_id
		FROM kb.project_object_schema_registry_versions v
		JOIN kb.project_object_schema_registry r ON r.id = v.registry_id
		WHERE r.project_id = ? AND lower(r.type_name) = 'person'
		ORDER BY v.schema_version
	`, projectID).Scan(ctx, &versions))
	require.GreaterOrEqual(t, len(versions), 2, "the handover must add a version row")
	require.NotNil(t, versions[0].SchemaID)
	assert.Equal(t, a.ID, *versions[0].SchemaID, "the previous version keeps the previous owner")
	require.NotNil(t, versions[len(versions)-1].SchemaID)
	assert.Equal(t, b.ID, *versions[len(versions)-1].SchemaID, "the newest version names the new owner")

	// The compiled read resolves Person from the same pack the registry names.
	compiled, err := repo.GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)
	var effective *schemas.ObjectTypeSchema
	for i := range compiled.ObjectTypes {
		if compiled.ObjectTypes[i].Name == "Person" && !compiled.ObjectTypes[i].Shadowed {
			effective = &compiled.ObjectTypes[i]
		}
	}
	require.NotNil(t, effective)
	assert.Equal(t, "bb-companies", effective.SchemaName, "the compiled view and the registry must name the same pack")
}

// TestAssignPackUpgradePreservesProjectTypeCustomisation pins the config-column
// rule for the "replace" action: a refresh rewrites the definition, but a
// ui_config the incoming pack does not declare keeps the value the project set
// (via the type-registry editor), instead of being reset to '{}'.
func TestAssignPackUpgradePreservesProjectTypeCustomisation(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	pack, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name: "ot-core", Version: "0.1.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"Person","properties":{"name":{"type":"string"}}}]`),
	})
	require.NoError(t, err)
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	require.NoError(t, err)

	// The project customises the type's appearance in the registry.
	_, err = db.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET ui_config = '{"icon":"project-icon"}', extraction_config = '{"enabled":false}'
		WHERE project_id = ? AND type_name = 'Person'
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	newVersion := "0.2.0"
	_, err = repo.UpdatePack(ctx, pack.ID, projectID, &schemas.UpdatePackRequest{
		Version: &newVersion,
		ObjectTypeSchemas: json.RawMessage(
			`[{"name":"Person","properties":{"name":{"type":"string"},"email":{"type":"string"}}}]`),
	})
	require.NoError(t, err)
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	require.NoError(t, err)

	var row struct {
		UIConfig         json.RawMessage `bun:"ui_config"`
		ExtractionConfig json.RawMessage `bun:"extraction_config"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT ui_config, extraction_config FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Person'
	`, projectID).Scan(ctx, &row))
	assert.JSONEq(t, `{"icon":"project-icon"}`, string(row.UIConfig),
		"an upgrade must not wipe a project's type appearance")
	assert.JSONEq(t, `{"enabled":false}`, string(row.ExtractionConfig),
		"an upgrade must not wipe a project's extraction config")
}

// TestAssignPackReassignReactivatesAssignment pins the companion of the
// in-place upgrade: re-assigning a pack whose assignment was deactivated must
// bring it back, or the registry refresh stays invisible to the compiled-types
// and validation reads that filter on active.
func TestAssignPackReassignReactivatesAssignment(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	pack, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name: "ot-core", Version: "0.1.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"Person","properties":{"name":{"type":"string"}}}]`),
	})
	require.NoError(t, err)
	first, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	require.NoError(t, err)
	require.NotEmpty(t, first.AssignmentID)

	inactive := false
	require.NoError(t, repo.UpdateAssignment(ctx, projectID, first.AssignmentID, &schemas.UpdateAssignmentRequest{Active: &inactive}))

	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	require.NoError(t, err)

	var active bool
	require.NoError(t, db.NewRaw(
		`SELECT active FROM kb.project_schemas WHERE id = ?`, first.AssignmentID,
	).Scan(ctx, &active))
	assert.True(t, active, "re-assigning a pack must reactivate its assignment")
}

// TestPreviewMergeDetectsSameRunCollision is the #293 regression: two packs in
// the same install declaring the same type must be reported before anything is
// materialized, even when the type is not registered yet.
func TestPreviewMergeDetectsSameRunCollision(t *testing.T) {
	ctx, repo, _, projectID := setupTypeRegistryTest(t)

	preview, err := repo.PreviewMerge(ctx, projectID, []schemas.MergePreviewPack{
		{Name: "aa-core", ObjectTypes: json.RawMessage(`[{"name":"Person","properties":{"name":{"type":"string"}}}]`)},
		{Name: "bb-companies", ObjectTypes: json.RawMessage(`[{"name":"Person","properties":{"legal_name":{"type":"string"}}}]`)},
	})
	require.NoError(t, err)
	require.True(t, preview.RequiresMerge)
	require.Len(t, preview.Conflicts, 1)
	c := preview.Conflicts[0]
	assert.Equal(t, "Person", c.TypeName)
	assert.Equal(t, "bb-companies", c.IncomingPackName)
	assert.Equal(t, "aa-core", c.ExistingSchemaName)
	assert.Equal(t, []string{"legal_name"}, c.AddedProperties)
}

// TestAssignPackMergeTypesMergesOnlyNamedTypes pins MergeTypes as the per-type
// form of Merge: the caller that accepted one collision (catalog install's
// `extend`) merges exactly that type and every other collision still skips.
func TestAssignPackMergeTypesMergesOnlyNamedTypes(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	base, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name:    "ot-base",
		Version: "1.0.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[
			{"name":"Person","properties":{"name":{"type":"string"}}},
			{"name":"Event","properties":{"title":{"type":"string"}}}
		]`),
	})
	require.NoError(t, err)
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: base.ID})
	require.NoError(t, err)

	other, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name:    "ot-other",
		Version: "1.0.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[
			{"name":"Person","properties":{"legal_name":{"type":"string"}}},
			{"name":"Event","properties":{"starts_at":{"type":"string"}}}
		]`),
	})
	require.NoError(t, err)

	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{
		SchemaID:   other.ID,
		MergeTypes: []string{"Person"},
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"Person"}, res.MergedTypes)
	assert.ElementsMatch(t, []string{"Event"}, res.SkippedTypes)

	personOwner, person := registryRowAndOwner(t, ctx, db, projectID, "Person")
	assert.Contains(t, propsOf(t, person), "legal_name", "the named type merges additively")
	// Accepting a collision takes the name over: the compiled view resolves a
	// type from the newest assignment, so the incoming pack defines it and a
	// later replace of that pack owns the name. The docs say so; this pins it.
	assert.Equal(t, "ot-other", personOwner)

	eventOwner, event := registryRowAndOwner(t, ctx, db, projectID, "Event")
	assert.NotContains(t, propsOf(t, event), "starts_at", "an unnamed collision still skips the definition write")
	assert.Equal(t, "ot-other", eventOwner,
		"the registry follows the newest declaration in the same scope, so the skipped Event is owned by ot-other (#1589)")
	require.Len(t, res.ShadowedTypes, 1)
	assert.Equal(t, "Event", res.ShadowedTypes[0].TypeName)
	assert.True(t, res.ShadowedTypes[0].RegistryOwnerMoved)
}

// TestAssignPackCrossScopeSameNameForkRequiresMerge is the #338 regression: a
// project-scoped pack that reuses a builtin's name (a different lineage in a
// different registry scope) must not capture the type without Merge=true. A
// same-name same-scope pack is a version bump (#294) and replaces; a
// cross-scope reuse is the one fork case observable without a lineage column.
func TestAssignPackCrossScopeSameNameForkRequiresMerge(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	// A global builtin owns Person (project_id NULL, source 'builtin').
	builtinID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, source, project_id, object_type_schemas)
		VALUES (?, 'ot-core', '1.0.0', 'builtin', NULL,
		        '[{"name":"Person","properties":{"name":{"type":"string"}}}]'::jsonb)
	`, builtinID).Exec(ctx)
	require.NoError(t, err)
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: builtinID})
	require.NoError(t, err)

	// A project-scoped pack reuses the builtin's name in a different scope.
	fork, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name: "ot-core", Version: "0.1.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"Person","properties":{"name":{"type":"string"},"legal_name":{"type":"string"}}}]`),
	})
	require.NoError(t, err)

	// No merge: the cross-scope same-name fork must not capture the type.
	skipped, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: fork.ID})
	require.NoError(t, err)
	assert.Equal(t, []string{"Person"}, skipped.SkippedTypes)
	assert.Empty(t, skipped.ReplacedTypes, "a cross-scope name reuse is not a same-pack upgrade")
	require.Len(t, skipped.ShadowedTypes, 1)
	assert.Equal(t, "Person", skipped.ShadowedTypes[0].TypeName)
	assert.Equal(t, builtinID, skipped.ShadowedTypes[0].RegistryOwnerSchemaID)
	assert.Equal(t, fork.ID, skipped.ShadowedTypes[0].ShadowingSchemaID)
	assert.False(t, skipped.ShadowedTypes[0].RegistryOwnerMoved,
		"a cross-scope fork is not the registry's to re-point without a merge (#338)")

	// The builtin still owns the type in the registry.
	var ownerSchemaID string
	require.NoError(t, db.NewRaw(`
		SELECT schema_id FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Person'
	`, projectID).Scan(ctx, &ownerSchemaID))
	assert.Equal(t, builtinID, ownerSchemaID, "an unconfirmed cross-scope fork must not re-point the registry row")

	// Merge confirmed: the fork takes over additively.
	merged, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: fork.ID, Merge: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"Person"}, merged.MergedTypes)

	_, got := registryRowAndOwner(t, ctx, db, projectID, "Person")
	props := propsOf(t, got)
	assert.Contains(t, props, "name")
	assert.Contains(t, props, "legal_name")
}
