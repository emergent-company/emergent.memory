package schemaregistry_test

// Task 4.8, registry half: a create or update that names a type the project
// holds only as a structural projection (design D5) takes the row over — it
// writes the requested definition and clears the flag — instead of refusing the
// create with "type already exists" or editing a row that is not a declaration.
//
// The projection insert is the ordinary create path, so the test drives the two
// writes a client would: Movie under an uninstalled CreativeWork (which projects
// CreativeWork), then CreativeWork itself.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

func jsonRaw(s string) json.RawMessage { return json.RawMessage(s) }

// versionRowCountForType counts one type's definition-history rows.
func versionRowCountForType(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`
		SELECT count(*)
		FROM kb.project_object_schema_registry_versions v
		JOIN kb.project_object_schema_registry r ON r.id = v.registry_id
		WHERE r.project_id = ? AND r.type_name = ?
	`, projectID, typeName).Scan(ctx, &n))
	return n
}

// liveDefinition returns the live row's json_schema as text.
func liveDefinition(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) string {
	t.Helper()
	var def string
	require.NoError(t, db.NewRaw(`
		SELECT json_schema::text
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ? AND superseded_at IS NULL
	`, projectID, typeName).Scan(ctx, &def))
	return def
}

// projectACreatesAProjection creates Movie under an uninstalled CreativeWork and
// returns the repository, asserting the ancestor really was projected.
func projectACreatesAProjection(t *testing.T, ctx context.Context, db bun.IDB, projectID string) *schemaregistry.Repository {
	t.Helper()
	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Movie",
		Parent:     stringPtr("CreativeWork"),
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	require.True(t, projectedFlag(t, ctx, db, projectID, "CreativeWork"),
		"the fixture must hold CreativeWork as a projection")
	return repo
}

// TestCreateTypeAdoptsAHeldProjection is the create half: naming a projected type
// writes the request over the row, keeps the row's stored spelling, and does not
// disturb the descendant whose chain needed the projection.
func TestCreateTypeAdoptsAHeldProjection(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Adopt Projection")
	repo := projectACreatesAProjection(t, ctx, db, projectID)

	// A case variant folds onto the stored row, the way the uniqueness it
	// mirrors does: the row keeps CreativeWork, so Movie's stored edge still
	// names a live row.
	entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:    "creativework",
		Parent:      stringPtr("Thing"),
		JSONSchema:  jsonRaw(`{"type":"object","properties":{"headline":{"type":"string"}}}`),
		Description: stringPtr("adopted by an explicit create"),
	})
	require.NoError(t, err)

	require.Equal(t, "CreativeWork", entry.TypeName, "the adopted row keeps its stored spelling")
	require.False(t, entry.Projected, "the requested type stops being projected")
	require.Equal(t, "custom", entry.Source, "the row is the project's own declaration")
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"),
		"adoption updates the projection rather than inserting a second row")
	require.False(t, projectedFlag(t, ctx, db, projectID, "CreativeWork"))
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "CreativeWork"))
	require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Movie"),
		"the descendant's edge is untouched")
	require.Contains(t, liveDefinition(t, ctx, db, projectID, "CreativeWork"), `"headline"`,
		"the requested definition is what the row stores")
	require.NotNil(t, entry.Description)
	require.Equal(t, "adopted by an explicit create", *entry.Description)

	// The read the list/get paths use agrees with the write.
	listed, err := repo.GetTypeByName(ctx, projectID, "CreativeWork")
	require.NoError(t, err)
	require.False(t, listed.Projected, "the read path reports the adopted type as unprojected")

	// The write is recorded at the projected row's own version: the trigger
	// upserts the v1 snapshot in place rather than manufacturing v2, because
	// schema_version is not bumped by an adoption.
	require.Equal(t, 1, versionRowCountForType(t, ctx, db, projectID, "CreativeWork"))
	require.Equal(t, 1, entry.SchemaVersion, "an adoption keeps the row's version")
}

// TestUpdateTypeClearsProjectedWhenItNamesAHeldProjection is the update half and
// task 4.8's no-version-row proof: an update is an explicit request for the name,
// so it clears the flag; a description-only update writes nothing the snapshot
// trigger watches, so it records no version row.
func TestUpdateTypeClearsProjectedWhenItNamesAHeldProjection(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Update Projection")
	repo := projectACreatesAProjection(t, ctx, db, projectID)

	before := liveDefinition(t, ctx, db, projectID, "CreativeWork")
	require.Equal(t, 1, versionRowCountForType(t, ctx, db, projectID, "CreativeWork"),
		"the projection's insert is the row's only snapshot")

	description := "adopted by an update"
	entry, err := repo.UpdateType(ctx, projectID, "CreativeWork", &schemaregistry.UpdateTypeRequest{
		Description: &description,
	})
	require.NoError(t, err)

	require.False(t, entry.Projected, "an update that names a projected type clears the flag")
	require.False(t, projectedFlag(t, ctx, db, projectID, "CreativeWork"))
	require.NotNil(t, entry.Description)
	require.Equal(t, description, *entry.Description)

	// Clearing alone writes no version row: description, projected and
	// updated_at are not in the snapshot trigger's condition, and the update
	// leaves json_schema, ui_config, extraction_config, parent_type and
	// schema_version alone.
	require.Equal(t, 1, versionRowCountForType(t, ctx, db, projectID, "CreativeWork"),
		"a description-only update of a projected row must record no version row")
	require.Equal(t, 1, entry.SchemaVersion)
	require.Equal(t, before, liveDefinition(t, ctx, db, projectID, "CreativeWork"),
		"the stored definition is untouched")
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "CreativeWork"),
		"the stored edge is untouched")
	require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Movie"))

	// A definition change on the same row is a real versioned write.
	entry, err = repo.UpdateType(ctx, projectID, "CreativeWork", &schemaregistry.UpdateTypeRequest{
		JSONSchema: jsonRaw(`{"type":"object","properties":{"headline":{"type":"string"}}}`),
	})
	require.NoError(t, err)
	require.False(t, entry.Projected)
	require.Equal(t, 2, entry.SchemaVersion, "a definition change bumps the version")
	require.Equal(t, 2, versionRowCountForType(t, ctx, db, projectID, "CreativeWork"),
		"the trigger records the new version's snapshot")
	require.Contains(t, liveDefinition(t, ctx, db, projectID, "CreativeWork"), `"headline"`)
}

// TestAnAdoptedTypeIsNotReprojected is the reverse direction on the registry
// path: after adoption, a create under the adopted type resolves it as a live
// declaration and projects nothing.
func TestAnAdoptedTypeIsNotReprojected(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write No Reprojection")
	repo := projectACreatesAProjection(t, ctx, db, projectID)

	description := "adopted"
	_, err := repo.UpdateType(ctx, projectID, "CreativeWork", &schemaregistry.UpdateTypeRequest{
		Description: &description,
	})
	require.NoError(t, err)

	entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Article",
		Parent:     stringPtr("CreativeWork"),
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	require.Empty(t, entry.ProjectedAncestors,
		"an adopted type is a declaration, so nothing above it is projected")
	require.False(t, projectedFlag(t, ctx, db, projectID, "CreativeWork"),
		"a later create must not turn the adopted type back into a projection")
	require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Article"))

	var projectedRows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*)
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND projected = true AND superseded_at IS NULL
	`, projectID).Scan(ctx, &projectedRows))
	require.Zero(t, projectedRows, "the project holds no projection after the adoption")
}
