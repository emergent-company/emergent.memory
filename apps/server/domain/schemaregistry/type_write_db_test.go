package schemaregistry_test

// Task 3.2: the registry create/update path accepts a parent, enforces the
// object-type tree, projects a catalogue parent's chain, and maps a name
// collision to a conflict. These tests drive the repository directly — the
// database is the assertion surface. The HTTP status mappings live with the
// other handler tests in handler_create_type_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/fx"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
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

func enabledFlag(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) bool {
	t.Helper()
	var enabled bool
	require.NoError(t, db.NewRaw(`
		SELECT enabled
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ? AND superseded_at IS NULL
	`, projectID, typeName).Scan(ctx, &enabled))
	return enabled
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
		"a projected ancestor is marked as such so the compiled view serves it as a projection")
	require.False(t, projectedFlag(t, ctx, db, projectID, "Movie"),
		"the type actually requested is not projected")

	// The reserved root is implicit: the projection stops there and writes no
	// root row (design D3).
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Thing"))
}

// TestReadsReportTheStoredParent covers the read side of the same field. A
// create/update response returns the entity, which already carries parentType;
// the list and get reads return SchemaRegistryEntryDTO, and these two reads used
// to select neither parent_type nor projected, so an API or SDK caller could
// write a hierarchy and then not read it back.
func TestReadsReportTheStoredParent(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Read Parent")
	repo := newRegistryRepository(t, db)

	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Movie",
		Parent:     stringPtr("CreativeWork"),
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)

	entry, err := repo.GetTypeByName(ctx, projectID, "Movie")
	require.NoError(t, err)
	require.NotNil(t, entry.ParentType)
	require.Equal(t, "CreativeWork", *entry.ParentType)
	require.False(t, entry.Projected)

	list, err := repo.GetProjectTypes(ctx, projectID, schemaregistry.ListTypesQuery{})
	require.NoError(t, err)
	byType := make(map[string]schemaregistry.SchemaRegistryEntryDTO, len(list))
	for _, e := range list {
		byType[e.Type] = e
	}
	require.Len(t, byType, 2, "the requested type and the projected ancestor")
	require.Equal(t, "CreativeWork", *byType["Movie"].ParentType)
	require.False(t, byType["Movie"].Projected)
	require.Equal(t, "Thing", *byType["CreativeWork"].ParentType)
	require.True(t, byType["CreativeWork"].Projected,
		"a projected ancestor is reported as projected by the list read too")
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

// TestCreateTypeRefusesAPaddedName is the defect 3.2's review found: " Gadget"
// was created, and a child declared under "Gadget" then failed with
// `type tree: unknown type` — a non-apperror, so the handler answered 500 for a
// request the caller could have fixed. Two rows differing only in padding could
// also coexist, because uniqueness folds case and not whitespace.
//
// The repository enforces the name rule itself rather than trusting the handler,
// so an internal caller cannot store a spelling the resolver will not match.
func TestCreateTypeRefusesAPaddedName(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Padded Name")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   " Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.Error(t, err)
	// A direct assertion, not errors.As: the repository returns the apperror
	// unwrapped, and the lint ratchet counts errors.As call sites.
	appErr, ok := err.(*apperror.Error)
	require.True(t, ok, "want an apperror so every caller answers 400, got %T: %v", err, err)
	require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)

	var rows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND btrim(type_name) = 'Gadget'
	`, projectID).Scan(ctx, &rows))
	require.Zero(t, rows, "a refused name writes no row")

	// The unpadded name is still accepted, so the rule refuses the spelling and
	// not the type.
	entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	require.Equal(t, "Gadget", entry.TypeName)
}

// TestCreateTypeRefusesReservedRootAtTheRepository is #1555's second layer. The
// handler refuses a root create before the repository is reached, so the
// repository has to refuse on its own: an internal path, a test or a future MCP
// write calling it directly must not store the root row that tree_delete.go
// refuses to remove and that the compiled types would present as installed. The
// exemption #1528 keeps — a project that already holds a pre-#1515 root row still
// re-installs — belongs to the pack install, not to a create: a create names it
// and would materialise it again.
func TestCreateTypeRefusesReservedRootAtTheRepository(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Reserved Root")
	repo := newRegistryRepository(t, db)

	for _, name := range []string{"Thing", "thing", "THING"} {
		_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
			TypeName:   name,
			JSONSchema: emptyTypeSchema(),
		})
		require.Error(t, err, "create %q must be refused", name)
		appErr, ok := errors.AsType[*apperror.Error](err)
		require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
		require.Equal(t, http.StatusBadRequest, appErr.HTTPStatus)
		require.Contains(t, appErr.Message, "reserved root")
		require.Contains(t, appErr.Message, "implicit")
		require.Contains(t, appErr.Message, "cannot be created")
	}
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Thing"),
		"no refused create may write a root row")

	// A normal create whose parent is the root is the supported shape: the root
	// resolves as a parent without a row of its own (design D3).
	entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Movie",
		Parent:     stringPtr(schemas.RootTypeName),
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	require.NotNil(t, entry.ParentType)
	require.Equal(t, schemas.RootTypeName, *entry.ParentType)
	require.Equal(t, schemas.RootTypeName, parentOfType(t, ctx, db, projectID, "Movie"))
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Thing"),
		"the accepted child must not project a root row")
}

// TestCreateTypeStoresADisabledTypeAsDisabled is #1650: `enabled: false` on a
// create is a documented request field, but the insert sent no `enabled` column
// (bun drops a zero value that carries a `default` tag), so the column default
// `true` applied and a type the operator created switched off was immediately
// offered by the registry reads and compiled into type pickers. This create is
// the fixture the compiled view's disabled-authored-type test builds.
func TestCreateTypeStoresADisabledTypeAsDisabled(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Write Disabled Create")
	repo := newRegistryRepository(t, db)

	disabled := false
	entry, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "SwitchedOff",
		JSONSchema: emptyTypeSchema(),
		Enabled:    &disabled,
	})
	require.NoError(t, err)
	require.False(t, entry.Enabled, "the create response reports the requested state")
	require.False(t, enabledFlag(t, ctx, db, projectID, "SwitchedOff"),
		"a create with enabled:false must store the row disabled, not fall back to the column default")

	// An omitted enabled still takes the documented default: true.
	entry, err = repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "SwitchedOn",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	require.True(t, entry.Enabled)
	require.True(t, enabledFlag(t, ctx, db, projectID, "SwitchedOn"))
}
