package discoveryjobs_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/discoveryjobs"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TestRegisteredTypesOffersOnlyInstalledPackRows is issue #1792's discovery
// half: the existing-types prompt must name the types the project actually has.
// A registry row whose schema_id names a pack with no live assignment is residue
// of an uninstalled (or discarded) pack — the 139-type pack in the report lived on
// as live types and steered the next run into reusing them. A project-authored row
// (schema_id NULL) is always offered because no pack owns it.
func TestRegisteredTypesOffersOnlyInstalledPackRows(t *testing.T) {
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "discoveryjobs_registered_live_pack")
	t.Cleanup(testDB.Close)
	require.NoError(t, testutil.TruncateTables(ctx, testDB.DB))
	require.NoError(t, testutil.SetupTestFixtures(ctx, testDB.DB))

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	require.NoError(t, testutil.SetupFullTestProject(ctx, testDB.DB, orgID, projectID))
	projectUUID := uuid.MustParse(projectID)

	seedPack := func(name, typeName string, active bool, removedAt string) {
		t.Helper()
		packID := uuid.NewString()
		_, err := testDB.DB.NewRaw(`
			INSERT INTO kb.graph_schemas
				(id, project_id, name, version, object_type_schemas, created_at, updated_at)
			VALUES (?::uuid, ?::uuid, ?, '1.0.0', '{}'::jsonb, NOW(), NOW())
		`, packID, projectID, name).Exec(ctx)
		require.NoError(t, err)

		_, err = testDB.DB.NewRaw(`
			INSERT INTO kb.project_schemas
				(id, project_id, schema_id, active, installed_at, removed_at, created_at, updated_at)
			VALUES (?::uuid, ?::uuid, ?::uuid, ?, NOW(), `+removedAt+`, NOW(), NOW())
		`, uuid.NewString(), projectID, packID, active).Exec(ctx)
		require.NoError(t, err)

		_, err = testDB.DB.NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_id, schema_version, json_schema, enabled)
			VALUES (?::uuid, ?, 'template', ?::uuid, 1, '{}'::jsonb, true)
		`, projectID, typeName, packID).Exec(ctx)
		require.NoError(t, err)
	}

	// Installed: offered. Uninstalled: residue, not offered. An assignment an
	// operator merely disabled is not installed either, so its rows are not
	// offered — the liveness invariant is active AND removed_at IS NULL.
	seedPack("installed-pack", "ProjectType", true, "NULL")
	seedPack("uninstalled-pack", "GhostType", false, "NOW()")
	seedPack("disabled-pack", "DisabledType", false, "NULL")

	_, err := testDB.DB.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled)
		VALUES (?::uuid, 'AuthoredType', 'custom', 1, '{}'::jsonb, true)
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	repo := discoveryjobs.NewRepository(testDB.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	types, err := repo.RegisteredTypes(ctx, projectUUID)
	require.NoError(t, err)
	names := make([]string, 0, len(types))
	for _, ty := range types {
		names = append(names, ty.Name)
	}
	require.Equal(t, []string{"AuthoredType", "ProjectType"}, names,
		"only an installed pack's rows and project-authored rows are live types the prompt may offer")
}
