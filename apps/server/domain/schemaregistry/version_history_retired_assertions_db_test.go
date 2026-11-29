package schemaregistry_test

// Regression coverage #1319's merged fix (#1329) does not assert.
//
// #1329 landed the read itself — GetTypeVersionHistory resolves a retired row by
// its archived spelling — with a repository-flow test for the archived spelling,
// a stored original spelling that stays a 404, sqlmock tests for the retired
// lookup, and a handler test for 200-on-history / 404-on-definition. An
// independent implementation of the same issue also covered three boundaries
// whose own tests did not, and those are the ones kept here:
//
//  1. the archived spelling is scoped to its project, so it addresses nothing
//     in another project;
//  2. the collision forms 00330 and RetireType can produce (a lengthened id
//     prefix, a nonce suffix) resolve, not only the plain 8-hex suffix;
//  3. reading a retired type's history does not leak the row into the reads
//     that must keep treating it as absent (list, stats, definition).
//
// One more case lives here because the merged suite stops at the retirement:
// once the freed name is declared again, that name reads the new row's history
// and the archived spelling still reads the retired row's, with separate
// registry ids. Together these are the guard rails on the addressing decision —
// the archived spelling is the address, and only for the history read.

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TestArchivedSpellingOfAnotherProjectDoesNotResolveHistory is the scoping rule:
// the retired lookup matches the archived spelling together with the project, so
// the spelling addresses nothing outside the project that holds the row.
func TestArchivedSpellingOfAnotherProjectDoesNotResolveHistory(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	owner := createReconcileProject(t, ctx, db, "Retired History Owner")
	other := createReconcileProject(t, ctx, db, "Retired History Other")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, owner, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	retired, err := repo.RetireType(ctx, owner, "Gadget")
	require.NoError(t, err)

	_, err = repo.GetTypeVersionHistory(ctx, other, retired.ArchivedTypeName)
	require.Error(t, err, "another project's archived spelling must not resolve")
	require.Contains(t, err.Error(), "type not found")

	// The owner still resolves it, so the refusal above is the project scope and
	// not a broken spelling.
	history, err := repo.GetTypeVersionHistory(ctx, owner, retired.ArchivedTypeName)
	require.NoError(t, err)
	require.Equal(t, retired.ArchivedTypeName, history.TypeName)
	require.Len(t, history.Versions, 1)
}

// TestRetiredHistoryResolvesTheArchivedSpellingsRealWritersProduce covers the
// collision forms: the suffix is the first 8 hex of the row id, lengthened by
// four hex characters and finally nonce-suffixed when a candidate is taken
// (00330 and RetireType share the probe). The read matches the stored spelling,
// so no suffix shape needs parsing — these rows must resolve as they are.
func TestRetiredHistoryResolvesTheArchivedSpellingsRealWritersProduce(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired History Suffix Forms")

	repo := newRegistryRepository(t, db)
	for _, spelling := range []string{
		"Gadget~superseded-4e392b3f",
		"Gadget~superseded-4e392b3f0a1c",
		"Gadget~superseded-4e392b3f0a1c2d3e4f5a6b7c8d9e0f12-1",
	} {
		registryID := uuid.NewString()
		_, err := db.NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(id, project_id, type_name, source, schema_version, json_schema, enabled,
				 created_at, updated_at, superseded_by, superseded_at)
			VALUES (?::uuid, ?::uuid, ?, 'custom', 3, '{"type":"object"}'::jsonb, false,
				NOW(), NOW(), ?::uuid, NOW())
		`, registryID, projectID, spelling, registryID).Exec(ctx)
		require.NoError(t, err, "seed retired row %q", spelling)

		for _, version := range []int{1, 2} {
			_, err = db.NewRaw(`
				INSERT INTO kb.project_object_schema_registry_versions
					(registry_id, project_id, type_name, schema_version, source, json_schema, enabled, created_at)
				VALUES (?::uuid, ?::uuid, 'Gadget', ?, 'custom', '{"type":"object"}'::jsonb, true, NOW())
			`, registryID, projectID, version).Exec(ctx)
			require.NoError(t, err)
		}

		history, err := repo.GetTypeVersionHistory(ctx, projectID, spelling)
		require.NoError(t, err, "the archived spelling %q resolves", spelling)
		require.Equal(t, spelling, history.TypeName)
		require.Equal(t, 3, history.CurrentVersion)
		require.Len(t, history.Versions, 3, "the trigger snapshot plus the two seeded versions")
	}
}

// TestRetiredTypeStaysOutOfLiveReadsAfterItsHistoryIsRead guards the bound on
// the one read a retired row answers: having read its history, the row is still
// absent from the list, the stats and the definition read. The retirement tests
// assert the same exclusions for the retirement itself; this pins that the
// history read does not widen them.
func TestRetiredTypeStaysOutOfLiveReadsAfterItsHistoryIsRead(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired History Not Listed")

	repo := newRegistryRepository(t, db)
	for _, name := range []string{"Gadget", "Keep"} {
		_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
			TypeName:   name,
			JSONSchema: emptyTypeSchema(),
		})
		require.NoError(t, err)
	}
	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	_, err = repo.GetTypeVersionHistory(ctx, projectID, retired.ArchivedTypeName)
	require.NoError(t, err)

	rows, err := repo.GetProjectTypes(ctx, projectID, schemaregistry.ListTypesQuery{EnabledOnly: true})
	require.NoError(t, err)
	listed := make([]string, len(rows))
	for i := range rows {
		listed[i] = rows[i].Type
	}
	require.Equal(t, []string{"Keep"}, listed, "the retired row stays out of the live list")

	stats, err := repo.GetTypeStats(ctx, projectID)
	require.NoError(t, err)
	require.Equal(t, 1, stats.TotalTypes, "the retired row is not a registered type")

	_, err = repo.GetTypeByName(ctx, projectID, retired.ArchivedTypeName)
	require.Error(t, err, "the archived spelling is still not a live type definition")
	require.Contains(t, err.Error(), "type not found")
}

// TestRedeclaredNameReadsTheNewHistoryNotTheRetiredRow is the other half of the
// addressing decision, past where the merged suite stops: retirement frees the
// original spelling, and a new declaration under it owns that spelling's
// history. The retired row is reachable only under its archived spelling, and
// the two history sets never mix.
func TestRedeclaredNameReadsTheNewHistoryNotTheRetiredRow(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired History Redeclared")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	redeclared, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err, "the freed spelling is declarable again")
	require.NotEqual(t, retired.ArchivedTypeName, redeclared.TypeName)

	liveHistory, err := repo.GetTypeVersionHistory(ctx, projectID, "Gadget")
	require.NoError(t, err)
	require.Equal(t, 1, liveHistory.CurrentVersion)
	require.Len(t, liveHistory.Versions, 1, "the live history holds only the new row's snapshot")

	retiredHistory, err := repo.GetTypeVersionHistory(ctx, projectID, retired.ArchivedTypeName)
	require.NoError(t, err)
	require.Len(t, retiredHistory.Versions, 1)

	require.NotEqual(t, liveHistory.Versions[0].RegistryID, retiredHistory.Versions[0].RegistryID,
		"the freed name and the archived spelling address two different rows' histories")
}
