package schemaregistry_test

// The status-code half of retirement: a live child and an already-retired type
// are both state conflicts (409), an unknown type is a 404, and a successful
// retirement returns the archived spelling the row now holds.

import (
	"encoding/json"
	"errors"
	"github.com/emergent-company/emergent.memory/internal/echoresp"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

func TestHandlerRetireTypeReturnsTheArchivedSpelling(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Handler Leaf")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)

	handler := schemaregistry.NewHandler(repo)
	c := newSchemaRegistryContext(t, http.MethodPost, nil, projectID, "Gadget")
	require.NoError(t, handler.RetireType(c))

	rec, ok := echoresp.Of(c).ResponseWriter.(*httptest.ResponseRecorder)
	require.True(t, ok, "the test context owns the recorder")
	require.Equal(t, http.StatusOK, rec.Code)

	var retired schemaregistry.RetiredType
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &retired))
	require.Equal(t, "Gadget", retired.TypeName)
	require.Contains(t, retired.ArchivedTypeName, "Gadget~superseded-")
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Gadget"))
}

func TestHandlerRetireTypeMapsLiveChildrenTo409(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Handler Children")
	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", "CreativeWork", `{"type":"object"}`)

	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))

	retireErr := handler.RetireType(newSchemaRegistryContext(t, http.MethodPost, nil, projectID, "CreativeWork"))
	require.Error(t, retireErr)

	appErr, ok := errors.AsType[*apperror.Error](retireErr)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", retireErr, retireErr)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, `"Movie"`, "the conflict tells the caller which child blocks it")
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"),
		"the handler returns the refusal without retiring the row")
}

func TestHandlerRetireTypeMapsAlreadyRetiredTo409(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Handler Twice")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	_, err = repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	handler := schemaregistry.NewHandler(repo)
	retireErr := handler.RetireType(newSchemaRegistryContext(t, http.MethodPost, nil, projectID, "Gadget"))
	require.Error(t, retireErr)

	appErr, ok := errors.AsType[*apperror.Error](retireErr)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", retireErr, retireErr)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "already retired")
}

func TestHandlerRetireTypeMapsUnknownTypeTo404(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Handler Unknown")

	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))

	retireErr := handler.RetireType(newSchemaRegistryContext(t, http.MethodPost, nil, projectID, "Nope"))
	require.Error(t, retireErr)

	appErr, ok := errors.AsType[*apperror.Error](retireErr)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", retireErr, retireErr)
	require.Equal(t, http.StatusNotFound, appErr.HTTPStatus)
}

// TestHandlerGetTypeVersionHistoryAnswersForARetiredType is #1319's API
// contract: the definition read of the archived spelling stays a 404, while the
// version-history read under the same spelling answers 200 with the preserved
// snapshots.
func TestHandlerGetTypeVersionHistoryAnswersForARetiredType(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Handler History")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	handler := schemaregistry.NewHandler(repo)

	// The archived spelling is not a live type definition.
	defErr := handler.GetObjectType(newSchemaRegistryContext(t, http.MethodGet, nil, projectID, retired.ArchivedTypeName))
	require.Error(t, defErr)
	appErr, ok := errors.AsType[*apperror.Error](defErr)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", defErr, defErr)
	require.Equal(t, http.StatusNotFound, appErr.HTTPStatus)

	// Its preserved history is readable under that spelling.
	c := newSchemaRegistryContext(t, http.MethodGet, nil, projectID, retired.ArchivedTypeName)
	require.NoError(t, handler.GetTypeVersionHistory(c))

	rec, ok := echoresp.Of(c).ResponseWriter.(*httptest.ResponseRecorder)
	require.True(t, ok, "the test context owns the recorder")
	require.Equal(t, http.StatusOK, rec.Code)

	var history schemaregistry.ObjectTypeHistoryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &history))
	require.Equal(t, retired.ArchivedTypeName, history.TypeName)
	require.Equal(t, 1, history.CurrentVersion)
	require.Len(t, history.Versions, 1)
	require.True(t, history.Versions[0].Active)
}
