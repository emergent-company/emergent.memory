package schemaregistry_test

// The schema-registry handler tests live here: the offline validation cases run
// against a nil repository, and the status-mapping cases run against a real one,
// because the mapping they pin (a refused tree as 400, a case-insensitive
// duplicate as 409) is produced by the repository's transaction and not by the
// handler alone.

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// TestCreateTypeRefusesArchiveMarker is task 2.3's validation half: a declared
// object-type name may not contain the marker the hierarchy migration appends to
// a retired spelling, and the create path reports that as a bad request rather
// than letting the database constraint surface as a server error. The handler is
// built with a nil repository on purpose: the check must run before anything
// reaches the database.
func TestCreateTypeRefusesArchiveMarker(t *testing.T) {
	handler := schemaregistry.NewHandler(nil)

	body, err := json.Marshal(schemaregistry.CreateTypeRequest{
		TypeName:   "Person~superseded-aaaaaaaa",
		JSONSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	})
	require.NoError(t, err)

	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/api/schema-registry/projects/p/types", bytes.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPathValues(echo.PathValues{{Name: "projectId", Value: "11111111-1111-4111-8111-111111111111"}})
	c.Set(string(auth.UserContextKey), &auth.AuthUser{ID: "22222222-2222-4222-8222-222222222222"})

	createErr := handler.CreateType(c)
	require.Error(t, createErr, "a create with the archive marker must be refused")

	apErr, ok := errors.AsType[*apperror.Error](createErr)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", createErr, createErr)
	assert.Equal(t, http.StatusBadRequest, apErr.HTTPStatus)
	assert.Contains(t, apErr.Message, "reserved")
}

// TestCreateTypeRefusesPaddedName is the endpoint half of the padding rule: a
// name that differs from its trimmed spelling is a client-fixable bad request,
// not the 500 a stored-but-unresolvable spelling used to produce downstream. The
// nil repository is deliberate — the refusal happens before any database read.
func TestCreateTypeRefusesPaddedName(t *testing.T) {
	handler := schemaregistry.NewHandler(nil)

	body, err := json.Marshal(schemaregistry.CreateTypeRequest{
		TypeName:   " Gadget",
		JSONSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	})
	require.NoError(t, err)

	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/api/schema-registry/projects/p/types", bytes.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPathValues(echo.PathValues{{Name: "projectId", Value: "11111111-1111-4111-8111-111111111111"}})
	c.Set(string(auth.UserContextKey), &auth.AuthUser{ID: "22222222-2222-4222-8222-222222222222"})

	createErr := handler.CreateType(c)
	require.Error(t, createErr, "a create with a padded name must be refused")

	apErr, ok := errors.AsType[*apperror.Error](createErr)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", createErr, createErr)
	assert.Equal(t, http.StatusBadRequest, apErr.HTTPStatus)
	assert.Contains(t, apErr.Message, `"Gadget"`, "the refusal names the spelling to use")
}

// TestCreateTypeUnresolvedParent is task 3.2's "an unresolved parent" case: a 400
// that names both the type and the parent, not a 500 and not a stored edge. It
// goes through the handler because the 400 is the endpoint's documented status;
// the shared validator reports 422 and the handler maps it (see handler.go).
func TestCreateTypeUnresolvedParent(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Unresolved Parent")

	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))
	body, err := json.Marshal(schemaregistry.CreateTypeRequest{
		TypeName:   "Movie",
		Parent:     stringPtr("Nonsense"),
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)

	createErr := handler.CreateType(newSchemaRegistryContext(t, http.MethodPost, body, projectID, ""))
	require.Error(t, createErr)

	appErr, ok := errors.AsType[*apperror.Error](createErr)
	require.True(t, ok, "expected *apperror.Error, got %T", createErr)
	require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, `"Movie"`)
	require.Contains(t, appErr.Message, `"Nonsense"`)
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Movie"), "a refused create writes nothing")
}

// TestHandlerCreateTypeMapsCaseDuplicateTo409 is the duplicate-name verification:
// a create whose name differs from a live type only in case is a conflict, and the
// handler returns 409 rather than a 500. The unique index is the guarantee; the
// pre-check is the friendlier early error.
func TestHandlerCreateTypeMapsCaseDuplicateTo409(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Case Duplicate")
	seedRegistryRow(t, ctx, db, projectID, "Person", "Thing", `{"type":"object"}`)

	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))
	body, err := json.Marshal(schemaregistry.CreateTypeRequest{
		TypeName:   "person",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)

	createErr := handler.CreateType(newSchemaRegistryContext(t, http.MethodPost, body, projectID, ""))
	require.Error(t, createErr)

	appErr, ok := errors.AsType[*apperror.Error](createErr)
	require.True(t, ok, "expected *apperror.Error, got %T", createErr)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
}

// newSchemaRegistryContext builds the echo context a schema-registry handler test
// needs: the path params, the JSON content type, and the authenticated user.
func newSchemaRegistryContext(t *testing.T, method string, body []byte, projectID, typeName string) *echo.Context {
	t.Helper()
	e := echo.New()
	req := httptest.NewRequest(method, "/api/schema-registry/projects/"+projectID+"/types", bytes.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	c := e.NewContext(req, httptest.NewRecorder())
	if typeName == "" {
		c.SetPathValues(echo.PathValues{{Name: "projectId", Value: projectID}})
	} else {
		c.SetPathValues(echo.PathValues{{Name: "projectId", Value: projectID}, {Name: "typeName", Value: typeName}})
	}
	c.Set(string(auth.UserContextKey), &auth.AuthUser{ID: testutil.AdminUser.ID})
	return c
}
