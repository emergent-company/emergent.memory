package schemaregistry_test

// Task 3.2: the registry create/update path accepts a parent, enforces the
// object-type tree, projects a catalogue parent's chain, and maps a name
// collision to a conflict. These tests drive the repository directly (the
// database is the assertion surface) and, for the HTTP status mappings, the
// handler with an in-process echo context.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

func stringPtr(s string) *string { return &s }

func emptyTypeSchema() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{}}`)
}

func liveTypeCount(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`
		SELECT count(*)
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ? AND superseded_at IS NULL
	`, projectID, typeName).Scan(ctx, &n))
	return n
}

func projectedFlag(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) bool {
	t.Helper()
	var projected bool
	require.NoError(t, db.NewRaw(`
		SELECT projected
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ? AND superseded_at IS NULL
	`, projectID, typeName).Scan(ctx, &projected))
	return projected
}

// TestCreateTypeChildOfInstalledType is the ordinary case: a parent the project
// already holds is stored as its live spelling and needs no projection.
func TestCreateTypeChildOfInstalledType(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Installed Parent")
	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Movie",
		Parent:     stringPtr("CreativeWork"),
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	require.NotNil(t, entry.ParentType)
	require.Equal(t, "CreativeWork", *entry.ParentType)
	require.Empty(t, entry.ProjectedAncestors, "an installed parent needs no projection")
	require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Movie"))
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "Movie"), "the create inserted exactly one Movie row")
}

// TestCreateTypeProjectsCatalogueParent is the documented scenario from design
// D5: create Movie under CreativeWork in an empty project. CreativeWork is not
// installed, so it is projected — with its own catalogue parent — and reported,
// and the row the resolver walks is the catalogue's spelling.
func TestCreateTypeProjectsCatalogueParent(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Projected Parent")

	repo := newRegistryRepository(t, db)
	entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Movie",
		Parent:     stringPtr("CreativeWork"),
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	require.NotNil(t, entry.ParentType)
	require.Equal(t, "CreativeWork", *entry.ParentType)
	require.Equal(t, []string{"CreativeWork"}, entry.ProjectedAncestors,
		"the projected ancestor is reported to the caller")

	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"))
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "CreativeWork"),
		"the projected ancestor carries its catalogue parent")
	require.True(t, projectedFlag(t, ctx, db, projectID, "CreativeWork"),
		"a projected ancestor is marked as such so extraction does not offer it")
	require.False(t, projectedFlag(t, ctx, db, projectID, "Movie"),
		"the type actually requested is not projected")

	// The reserved root is implicit: the projection stops there and writes no
	// root row (design D3).
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Thing"))
}

// TestCreateTypeProjectsAWholeCatalogueChain pins the multi-ancestor case: a
// parent whose own catalogue parent is not the reserved root projects both, in
// chain order, so the stored edge is resolvable all the way to the root.
func TestCreateTypeProjectsAWholeCatalogueChain(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Projected Chain")

	repo := newRegistryRepository(t, db)
	entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Feature",
		Parent:     stringPtr("Article"),
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	require.NotNil(t, entry.ParentType)
	require.Equal(t, "Article", *entry.ParentType)
	require.Equal(t, []string{"CreativeWork", "Article"}, entry.ProjectedAncestors,
		"the chain is projected deepest-ancestor first, so the caller can read it as a chain")

	require.Equal(t, "Article", parentOfType(t, ctx, db, projectID, "Feature"))
	require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Article"))
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "CreativeWork"))
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "Article"))
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Thing"))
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

// TestCreateTypeDefaultsParentToRoot covers task 3.2's create default and both of
// issue #1268's request-shape hazards: an omitted parent, an empty one, a
// whitespace-only one, and a case variant of the reserved root all become the
// reserved root — and none projects a root row.
func TestCreateTypeDefaultsParentToRoot(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Root Default")
	repo := newRegistryRepository(t, db)

	cases := []struct {
		name   string
		parent *string
	}{
		{name: "Omitted", parent: nil},
		{name: "Empty", parent: stringPtr("")},
		{name: "Whitespace", parent: stringPtr("   ")},
		{name: "RootCaseVariant", parent: stringPtr("THING")},
		{name: "RootPadded", parent: stringPtr("  Thing ")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			typeName := "Defaulted" + tc.name
			entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
				TypeName:   typeName,
				Parent:     tc.parent,
				JSONSchema: emptyTypeSchema(),
			})
			require.NoError(t, err)
			require.NotNil(t, entry.ParentType)
			require.Equal(t, "Thing", *entry.ParentType)
			require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, typeName))
			require.Empty(t, entry.ProjectedAncestors, "the reserved root is implicit and is never projected")
			require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Thing"),
				"a case variant of the root must not project a self-parented root row (#1268)")
		})
	}
}

// TestUpdateTypePreservesStoredParent covers task 3.2's update default: an update
// that names no parent (omitted, empty or whitespace-only) keeps the stored edge
// and writes no new version, so an older client cannot clear a tree it never knew
// about.
func TestUpdateTypePreservesStoredParent(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Update Default")
	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", "CreativeWork", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	cases := []struct {
		name   string
		parent *string
	}{
		{name: "Omitted", parent: nil},
		{name: "Empty", parent: stringPtr("")},
		{name: "Whitespace", parent: stringPtr("   ")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			description := "updated with parent " + tc.name
			entry, err := repo.UpdateType(ctx, projectID, "Movie", &schemaregistry.UpdateTypeRequest{
				Description: &description,
				Parent:      tc.parent,
			})
			require.NoError(t, err)
			require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Movie"))
			require.NotNil(t, entry.ParentType)
			require.Equal(t, "CreativeWork", *entry.ParentType)
		})
	}
	require.Equal(t, map[string]int{"CreativeWork": 1, "Movie": 1}, liveSchemaVersions(t, ctx, db, projectID),
		"an update that names no parent writes no new version")
}

// TestUpdateTypeLeavesAnUnparentedRowAlone pins the no-regression half of the
// stored-parent rule. A row inserted without a parent — which is what the pack
// install path still does until the install half of the tree lands — is repaired
// by the reconciliation at startup, not by an unrelated update: editing its
// description must keep working, and must not invent an edge.
func TestUpdateTypeLeavesAnUnparentedRowAlone(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Unparented Row")
	seedRegistryRow(t, ctx, db, projectID, "Article", nil, `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	description := "still editable"
	entry, err := repo.UpdateType(ctx, projectID, "Article", &schemaregistry.UpdateTypeRequest{
		Description: &description,
	})
	require.NoError(t, err)
	require.Nil(t, entry.ParentType, "the update must not invent a parent for a row that has none")
	require.Equal(t, "", parentOfType(t, ctx, db, projectID, "Article"))
	require.Equal(t, 1, entry.SchemaVersion, "no edge changed, so no new version")
}

// TestUpdateTypeReparentsAndVersionsTheEdge covers design D14: a re-parent is a
// versioned write. It persists the new edge, bumps schema_version, and the
// trigger's snapshot records the new parent at the new version while the previous
// row keeps the old one.
func TestUpdateTypeReparentsAndVersionsTheEdge(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Reparent")
	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Person", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", "CreativeWork", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	entry, err := repo.UpdateType(ctx, projectID, "Movie", &schemaregistry.UpdateTypeRequest{
		Parent: stringPtr("Person"),
	})
	require.NoError(t, err)
	require.NotNil(t, entry.ParentType)
	require.Equal(t, "Person", *entry.ParentType)
	require.Equal(t, "Person", parentOfType(t, ctx, db, projectID, "Movie"))
	require.Equal(t, 2, entry.SchemaVersion, "a re-parent bumps schema_version")

	var versions []struct {
		SchemaVersion int     `bun:"schema_version"`
		ParentType    *string `bun:"parent_type"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT v.schema_version, v.parent_type
		FROM kb.project_object_schema_registry_versions v
		JOIN kb.project_object_schema_registry r ON r.id = v.registry_id
		WHERE r.project_id = ? AND r.type_name = 'Movie'
		ORDER BY v.schema_version
	`, projectID).Scan(ctx, &versions))
	require.Len(t, versions, 2)
	require.NotNil(t, versions[0].ParentType)
	require.Equal(t, "CreativeWork", *versions[0].ParentType, "the previous version keeps the old parent")
	require.NotNil(t, versions[1].ParentType)
	require.Equal(t, "Person", *versions[1].ParentType, "the new version records the new parent")
}

// TestCreateTypePersistsCanonicalParentSpelling is the point of persisting the
// validator's returned set: the row carries the spelling the tree resolver walks,
// which is the catalogue's ("CreativeWork") for a declared "creativework", and the
// project's live spelling when it has one.
func TestCreateTypePersistsCanonicalParentSpelling(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Canonical Spelling")
	repo := newRegistryRepository(t, db)

	t.Run("catalogue spelling", func(t *testing.T) {
		entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
			TypeName:   "Movie",
			Parent:     stringPtr("creativework"),
			JSONSchema: emptyTypeSchema(),
		})
		require.NoError(t, err)
		require.NotNil(t, entry.ParentType)
		require.Equal(t, "CreativeWork", *entry.ParentType)
		require.Equal(t, []string{"CreativeWork"}, entry.ProjectedAncestors)
		require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"))
		require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "creativework"),
			"the case variant is not stored as a second type")
	})

	t.Run("live spelling wins over the catalogue", func(t *testing.T) {
		// The project spells Person in its own case; a declared "PERSON" must
		// resolve to that live spelling, not the catalogue's, or the stored edge
		// would not be the row the resolver walks.
		seedRegistryRow(t, ctx, db, projectID, "person", "Thing", `{"type":"object"}`)
		entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
			TypeName:   "Actor",
			Parent:     stringPtr("PERSON"),
			JSONSchema: emptyTypeSchema(),
		})
		require.NoError(t, err)
		require.NotNil(t, entry.ParentType)
		require.Equal(t, "person", *entry.ParentType)
		require.Empty(t, entry.ProjectedAncestors, "the live row is the parent; nothing is projected")
	})
}

// TestUpdateTypeReparentsToACatalogueTypeProjectsTheChain is the update-side
// counterpart of the projection: re-parenting to a type the project has not
// installed projects its chain in the same transaction, reports it, and stores
// the catalogue's spelling.
func TestUpdateTypeReparentsToACatalogueTypeProjectsTheChain(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Reparent Catalogue")
	seedRegistryRow(t, ctx, db, projectID, "Movie", "Thing", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	entry, err := repo.UpdateType(ctx, projectID, "Movie", &schemaregistry.UpdateTypeRequest{
		Parent: stringPtr("article"),
	})
	require.NoError(t, err)
	require.NotNil(t, entry.ParentType)
	require.Equal(t, "Article", *entry.ParentType, "the catalogue's spelling is stored, not the request's")
	require.Equal(t, []string{"CreativeWork", "Article"}, entry.ProjectedAncestors)
	require.Equal(t, "Article", parentOfType(t, ctx, db, projectID, "Movie"))
	require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Article"))
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "article"),
		"the request's spelling is not stored as a second type")
}

// TestTheWritePathIsReachableOnlyWhenTheStartupAssertionPasses is task 3.2's
// inheritance from 2.6: the deferred test was untestable while nothing enforced a
// parent, and it is testable now that this path does. The claim it pins is the
// sequencing one — fx runs RegisterTreeReconcile during construction, so an app
// over a tree the assertion refuses has no handler to serve a write at all.
func TestTheWritePathIsReachableOnlyWhenTheStartupAssertionPasses(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Reachability")
	catalogue := shippedCatalogue(t)

	build := func() error {
		app := fx.New(
			fx.NopLogger,
			fx.Provide(func() bun.IDB { return db }),
			fx.Supply(catalogue, slog.Default()),
			fx.Provide(schemaregistry.NewRepository, schemaregistry.NewHandler),
			fx.Invoke(schemaregistry.RegisterTreeReconcile),
		)
		err := app.Err()
		if err == nil {
			_ = app.Stop(ctx)
		}
		return err
	}

	require.NoError(t, build(), "a sound tree builds the module")

	seedRegistryRow(t, ctx, db, projectID, "CycleA", "CycleB", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "CycleB", "CycleA", `{"type":"object"}`)
	err := build()
	require.Error(t, err, "a refused tree must not build an app that can serve the write path")
	require.Contains(t, err.Error(), projectID)
	require.Contains(t, err.Error(), "cycle")
}

// newSchemaRegistryContext builds the echo context a schema-registry handler test
// needs: the path params, the JSON content type, and the authenticated user.
func newSchemaRegistryContext(t *testing.T, method string, body []byte, projectID, typeName string) echo.Context {
	t.Helper()
	e := echo.New()
	req := httptest.NewRequest(method, "/api/schema-registry/projects/"+projectID+"/types", bytes.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	c := e.NewContext(req, httptest.NewRecorder())
	if typeName == "" {
		c.SetParamNames("projectId")
		c.SetParamValues(projectID)
	} else {
		c.SetParamNames("projectId", "typeName")
		c.SetParamValues(projectID, typeName)
	}
	c.Set(string(auth.UserContextKey), &auth.AuthUser{ID: testutil.AdminUser.ID})
	return c
}
