package schemaregistry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// TestCreateTypeReportsACaseFoldedDuplicateAs409 is #1259's coverage for the
// create path. The 409 was pinned at the helper (`isDuplicateTypeName`) only;
// nothing drove CreateType's own folded pre-check, and nothing provoked the
// real 23505 the mapping exists for. Both now go through the HTTP handler, so a
// duplicate name is a 409 and never a 500.
func TestCreateTypeReportsACaseFoldedDuplicateAs409(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "schemaregistry_create_type_409")
	t.Cleanup(testDB.Close)
	db := testDB.DB

	orgID := uuid.NewString()
	if err := testutil.CreateTestOrganization(ctx, db, orgID, "Create Type Org"); err != nil {
		t.Fatalf("create org: %v", err)
	}
	projectID := uuid.NewString()
	if err := testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Create Type Project",
	}, testutil.AdminUser.ID); err != nil {
		t.Fatalf("create project: %v", err)
	}

	repo := newRegistryRepository(t, db)
	handler := schemaregistry.NewHandler(repo)

	create := func(typeName string) error {
		body, err := json.Marshal(schemaregistry.CreateTypeRequest{
			TypeName:   typeName,
			JSONSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`),
		})
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		e := echo.New()
		req := httptest.NewRequest(http.MethodPost, "/api/schema-registry/projects/"+projectID+"/types", bytes.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetParamNames("projectId")
		c.SetParamValues(projectID)
		c.Set(string(auth.UserContextKey), &auth.AuthUser{ID: testutil.AdminUser.ID})
		return handler.CreateType(c)
	}

	if err := create("Person"); err != nil {
		t.Fatalf("first create must succeed: %v", err)
	}

	// The folded pre-check: the project holds `Person`, so `person` is the same
	// type to the registry's case-insensitive uniqueness.
	preCheckErr := create("person")
	apErr, ok := errors.AsType[*apperror.Error](preCheckErr)
	if !ok {
		t.Fatalf("expected *apperror.Error from the duplicate create, got %T: %v", preCheckErr, preCheckErr)
	}
	if apErr.HTTPStatus != http.StatusConflict {
		t.Fatalf("folded pre-check status = %d, want %d: %s", apErr.HTTPStatus, http.StatusConflict, apErr.Message)
	}

	// The real 23505: a retired row that (unlike a normally retired row) still
	// holds the spelling. The live-row pre-check cannot see it, so the insert
	// reaches the unique index; the handler must still answer 409, not 500.
	if _, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled, superseded_at)
		VALUES (?, 'Widget', 'custom', 1, '{"type":"object"}'::jsonb, true, NOW())
	`, projectID).Exec(ctx); err != nil {
		t.Fatalf("seed retired row: %v", err)
	}
	raceErr := create("widget")
	apErr, ok = errors.AsType[*apperror.Error](raceErr)
	if !ok {
		t.Fatalf("expected *apperror.Error from the index conflict, got %T: %v", raceErr, raceErr)
	}
	if apErr.HTTPStatus != http.StatusConflict {
		t.Fatalf("index-conflict status = %d, want %d: %s", apErr.HTTPStatus, http.StatusConflict, apErr.Message)
	}
}
