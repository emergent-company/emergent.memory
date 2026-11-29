package schemaregistry_test

// The read half of retirement (#1319): retirement keeps a type's definition
// history (design D14), and the history read is the one operation that must be
// able to show it.
//
// The addressing decision these tests pin: a retired row answers under the
// archived spelling RetireType returned for it, and under nothing else. The
// freed original name is not an address for the retired row — it may belong to
// a new declaration with its own history — and a truly unknown name stays a
// 404. A retired type remains absent from every live read (list, count, resolve).

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// TestRetiredTypeHistoryIsReadableUnderItsArchivedSpelling is the core contract:
// after a retirement the snapshots are still there, addressed by the spelling the
// retirement returned, with the archived row's current version and each stored
// version's own fields intact.
func TestRetiredTypeHistoryIsReadableUnderItsArchivedSpelling(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired History")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	_, err = repo.UpdateType(ctx, projectID, "Gadget", &schemaregistry.UpdateTypeRequest{
		JSONSchema: jsonSchemaWithProperty(),
	})
	require.NoError(t, err)

	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	history, err := repo.GetTypeVersionHistory(ctx, projectID, retired.ArchivedTypeName)
	require.NoError(t, err, "the archived spelling is the retired row's address for its history")
	require.NotNil(t, history)

	require.Equal(t, projectID, history.ProjectID)
	require.Equal(t, retired.ArchivedTypeName, history.TypeName, "the response names the row's stored spelling")
	require.Equal(t, 2, history.CurrentVersion, "the version current when the type was retired")
	require.Len(t, history.Versions, 2, "every snapshot the retirement preserved")

	require.Equal(t, 2, history.Versions[0].SchemaVersion)
	require.True(t, history.Versions[0].Active, "the snapshot matching the row's schema_version is the current one")
	require.True(t, history.Versions[0].Enabled, "a version row keeps the state it was written with")

	require.Equal(t, 1, history.Versions[1].SchemaVersion)
	require.False(t, history.Versions[1].Active)

	// A version row keeps the spelling in force when it was written: retirement
	// renames the registry row, not its history (#1236's rule).
	for _, version := range history.Versions {
		require.Equal(t, "Gadget", version.TypeName)
	}

	var stored map[string]any
	require.NoError(t, json.Unmarshal(history.Versions[0].JSONSchema, &stored))
	require.Contains(t, stored, "properties", "the current snapshot holds the updated definition")
}

// TestRetiredTypeHistoryIsNotReadableUnderTheFreedName pins the other half of
// the decision: the original name is not an address for the retired row. Before
// a new declaration it is simply absent; after one it means the new type.
func TestRetiredTypeHistoryIsNotReadableUnderTheFreedName(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired History Freed Name")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	// Freed and not yet redeclared: no row is spelled "Gadget", so the read is a
	// 404 rather than a silent answer from the retired row.
	_, err = repo.GetTypeVersionHistory(ctx, projectID, "Gadget")
	require.Error(t, err, "the freed original name does not address the retired row")
	require.Contains(t, err.Error(), "type not found")

	// Redeclared: the name addresses the new live type, with its own history.
	newType, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)

	liveHistory, err := repo.GetTypeVersionHistory(ctx, projectID, "Gadget")
	require.NoError(t, err)
	require.Equal(t, 1, liveHistory.CurrentVersion)
	require.Len(t, liveHistory.Versions, 1, "the live history holds only the new row's snapshot")
	require.Equal(t, newType.ID, liveHistory.Versions[0].RegistryID)

	retiredHistory, err := repo.GetTypeVersionHistory(ctx, projectID, retired.ArchivedTypeName)
	require.NoError(t, err)
	require.Len(t, retiredHistory.Versions, 1)
	require.NotEqual(t, liveHistory.Versions[0].RegistryID, retiredHistory.Versions[0].RegistryID,
		"the two rows keep separate histories")
}

// TestRetiredHistoryResolvesTheArchivedSpellingsRealWritersProduce covers the
// collision forms: the suffix is the first 8 hex of the row id, lengthened by
// four hex characters and finally nonce-suffixed when a candidate is taken
// (00330 and RetireType share the probe). The read matches the stored spelling,
// so no suffix shape needs parsing — these rows must resolve as they are.
func TestRetiredHistoryResolvesTheArchivedSpellingsRealWritersProduce(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired History Suffix Forms")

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

		history, err := newRegistryRepository(t, db).GetTypeVersionHistory(ctx, projectID, spelling)
		require.NoError(t, err, "the archived spelling %q resolves", spelling)
		require.Equal(t, spelling, history.TypeName)
		require.Equal(t, 3, history.CurrentVersion)
		require.Len(t, history.Versions, 3, "the trigger snapshot plus the two seeded versions")
	}
}

// TestAnotherProjectCannotReadARetiredHistory is the scoping rule: the archived
// spelling is matched together with the project, so it addresses nothing outside
// the project that holds the row.
func TestAnotherProjectCannotReadARetiredHistory(t *testing.T) {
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
	_, err = repo.GetTypeVersionHistory(ctx, owner, retired.ArchivedTypeName)
	require.NoError(t, err)
}

// TestRetiredTypeStaysOutOfLiveReadsAfterItsHistoryIsReadable guards the bound:
// making the history readable must not leak the retired row into the places a
// type is offered.
func TestRetiredTypeStaysOutOfLiveReadsAfterItsHistoryIsReadable(t *testing.T) {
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

	_, err = repo.GetTypeByName(ctx, projectID, retired.ArchivedTypeName)
	require.Error(t, err, "the archived spelling is still not a live type definition")
	require.Contains(t, err.Error(), "type not found")

	stats, err := repo.GetTypeStats(ctx, projectID)
	require.NoError(t, err)
	require.Equal(t, 1, stats.TotalTypes, "the retired row is not a registered type")
}

// TestHandlerVersionHistoryAnswersForARetiredType pins the status codes: the
// archived spelling is a 200, a truly unknown name is a 404, and so is the
// freed original name of a retired type.
func TestHandlerVersionHistoryAnswersForARetiredType(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired History Handler")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	handler := schemaregistry.NewHandler(repo)

	c := newSchemaRegistryContext(t, http.MethodGet, nil, projectID, retired.ArchivedTypeName)
	require.NoError(t, handler.GetTypeVersionHistory(c))
	rec, ok := c.Response().Writer.(*httptest.ResponseRecorder)
	require.True(t, ok, "the test context owns the recorder")
	require.Equal(t, http.StatusOK, rec.Code)

	var body schemaregistry.ObjectTypeHistoryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, retired.ArchivedTypeName, body.TypeName)
	require.Len(t, body.Versions, 1)

	for _, name := range []string{"Gadget", "Nope"} {
		historyErr := handler.GetTypeVersionHistory(newSchemaRegistryContext(t, http.MethodGet, nil, projectID, name))
		require.Error(t, historyErr, "%q must not answer with a history", name)
		appErr, ok := errors.AsType[*apperror.Error](historyErr)
		require.True(t, ok, "expected *apperror.Error, got %T: %v", historyErr, historyErr)
		require.Equal(t, http.StatusNotFound, appErr.HTTPStatus,
			"%q is not an address for the retired row and must stay a 404", name)
	}
}
