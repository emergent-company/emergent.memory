package schemaregistry_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// TestCreateTypeReportsACaseFoldedDuplicateAs409 is #1259's coverage for the
// create path: the folded pre-check goes through the HTTP handler, so a
// duplicate name is a 409 and never a 500.
//
// Its second arm asserts the uniqueness predicate 00352 (#1974) established.
// The type-name index is live-rows-only, so a retired row that kept its declared
// spelling is history, not a claim on it: re-creating the type writes a fresh
// live row beside the archived one instead of failing with the whole-table
// index's 23505 (#1803). The mapping that turns a real index conflict into a
// 409 stays unit-covered by TestIsDuplicateTypeName; with the pre-check and the
// index now reading the same live rows, a create that holds the tree lock no
// longer reaches it, and the window left is a writer that does not take the lock.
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
		c.SetPathValues(echo.PathValues{{Name: "projectId", Value: projectID}})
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

	// A retired spelling is history, not a claim on it (00352 / #1974). A row
	// that was soft-deleted while keeping its declared spelling is invisible to
	// the live-row pre-check *and* to the live-rows-only unique index, so the
	// create recovers: it writes a fresh live row beside the archived one. Under
	// the whole-table index this replaced, the same INSERT reached the index and
	// answered 23505 (#1803).
	if _, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled, superseded_at)
		VALUES (?, 'Widget', 'custom', 1, '{"type":"object"}'::jsonb, true, NOW())
	`, projectID).Exec(ctx); err != nil {
		t.Fatalf("seed retired row: %v", err)
	}
	if err := create("widget"); err != nil {
		t.Fatalf("re-creating a retired spelling must recover, got %v", err)
	}
	countRows := func(live bool) int {
		predicate := "superseded_at IS NULL"
		if !live {
			predicate = "superseded_at IS NOT NULL"
		}
		var n int
		if err := db.NewRaw(`
			SELECT count(*)
			FROM kb.project_object_schema_registry
			WHERE project_id = ? AND lower(type_name) = lower('widget') AND `+predicate,
			projectID).Scan(ctx, &n); err != nil {
			t.Fatalf("count registry rows: %v", err)
		}
		return n
	}
	if live := countRows(true); live != 1 {
		t.Fatalf("live rows for widget after recovery = %d, want 1", live)
	}
	if retired := countRows(false); retired != 1 {
		t.Fatalf("retired rows for widget after recovery = %d, want 1 (the archived spelling must stay)", retired)
	}
}

// TestCreateTypeRefusesReservedRoot is #1555 at the endpoint: POST /types accepted
// `type_name: "Thing"` with no parent and wrote a live root row with parent_type
// NULL — the exact state #1510/#1515 removed from the catalogue path and #1528
// removed from the pack path. The create now answers 400 with one refusal naming
// the root rule, alone and beside another type, and writes nothing. The root as a
// parent stays accepted: only a declaration is refused.
func TestCreateTypeRefusesReservedRoot(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "schemaregistry_create_type_root")
	t.Cleanup(testDB.Close)
	db := testDB.DB

	orgID := uuid.NewString()
	if err := testutil.CreateTestOrganization(ctx, db, orgID, "Reserved Root Org"); err != nil {
		t.Fatalf("create org: %v", err)
	}
	projectID := uuid.NewString()
	if err := testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Reserved Root Project",
	}, testutil.AdminUser.ID); err != nil {
		t.Fatalf("create project: %v", err)
	}

	repo := newRegistryRepository(t, db)
	handler := schemaregistry.NewHandler(repo)

	create := func(req schemaregistry.CreateTypeRequest) error {
		body, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		return handler.CreateType(newSchemaRegistryContext(t, http.MethodPost, body, projectID, ""))
	}
	liveThingRows := func() int {
		var n int
		if err := db.NewRaw(`
			SELECT count(*)
			FROM kb.project_object_schema_registry
			WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
		`, projectID, schemas.RootTypeName).Scan(ctx, &n); err != nil {
			t.Fatalf("count root rows: %v", err)
		}
		return n
	}
	refused := func(typeName string) {
		t.Helper()
		err := create(schemaregistry.CreateTypeRequest{
			TypeName:   typeName,
			JSONSchema: emptyTypeSchema(),
		})
		if err == nil {
			t.Fatalf("create %q was accepted; the reserved root must be refused", typeName)
		}
		apErr, ok := errors.AsType[*apperror.Error](err)
		if !ok {
			t.Fatalf("expected *apperror.Error from the %q create, got %T: %v", typeName, err, err)
		}
		if apErr.HTTPStatus != http.StatusBadRequest {
			t.Fatalf("%q create status = %d, want %d: %s", typeName, apErr.HTTPStatus, http.StatusBadRequest, apErr.Message)
		}
		for _, want := range []string{"reserved root", "implicit", "cannot be created"} {
			if !strings.Contains(apErr.Message, want) {
				t.Fatalf("%q refusal %q does not mention %q", typeName, apErr.Message, want)
			}
		}
		if got := liveThingRows(); got != 0 {
			t.Fatalf("%q create wrote %d live root rows; a refused create writes nothing", typeName, got)
		}
	}

	// Alone, in a project that holds no types at all.
	refused("Thing")

	// Beside another type: the refusal does not depend on the project being empty.
	if err := create(schemaregistry.CreateTypeRequest{
		TypeName:   "Person",
		JSONSchema: emptyTypeSchema(),
	}); err != nil {
		t.Fatalf("create Person: %v", err)
	}
	refused("Thing")
	refused("thing")

	// Referencing the root as a parent is expected and stays accepted.
	err := create(schemaregistry.CreateTypeRequest{
		TypeName:   "Movie",
		Parent:     stringPtr(schemas.RootTypeName),
		JSONSchema: emptyTypeSchema(),
	})
	if err != nil {
		t.Fatalf("create Movie under the reserved root was refused: %v", err)
	}
	if got := parentOfType(t, ctx, db, projectID, "Movie"); got != schemas.RootTypeName {
		t.Fatalf("Movie parent = %q, want %q", got, schemas.RootTypeName)
	}
	if got := liveThingRows(); got != 0 {
		t.Fatalf("the accepted child wrote %d live root rows", got)
	}
}
