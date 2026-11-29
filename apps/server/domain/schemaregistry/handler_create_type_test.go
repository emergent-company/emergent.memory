package schemaregistry

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	handler := NewHandler(nil)

	body, err := json.Marshal(CreateTypeRequest{
		TypeName:   "Person~superseded-aaaaaaaa",
		JSONSchema: json.RawMessage(`{"type":"object","properties":{}}`),
	})
	require.NoError(t, err)

	e := echo.New()
	req := httptest.NewRequest(http.MethodPost, "/api/schema-registry/projects/p/types", bytes.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetParamNames("projectId")
	c.SetParamValues("11111111-1111-4111-8111-111111111111")
	c.Set(string(auth.UserContextKey), &auth.AuthUser{ID: "22222222-2222-4222-8222-222222222222"})

	createErr := handler.CreateType(c)
	require.Error(t, createErr, "a create with the archive marker must be refused")

	apErr, ok := errors.AsType[*apperror.Error](createErr)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", createErr, createErr)
	assert.Equal(t, http.StatusBadRequest, apErr.HTTPStatus)
	assert.Contains(t, apErr.Message, "reserved")
}
