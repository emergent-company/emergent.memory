package schemaregistry_test

// The retire-instead path (design D14, plan task 3.6, issue #1314): a leaf whose
// definition history must survive is retired in place — the row keeps its id and
// every snapshot keyed by it, loses its live spelling for an archived one, and is
// marked superseded and disabled — instead of being deleted.
//
// The archived spelling is the migration's format (`00330` step 3), and these
// tests pin that: the first eight hex characters of the row's id, lengthened by
// four when that collides, and only after the full id a nonce. A row retired here
// and a row retired by the migration must be indistinguishable.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// seedRegistryRowWithID seeds a live row under a chosen id, so a test can predict
// the archived spelling the probe will build from it.
func seedRegistryRowWithID(t *testing.T, ctx context.Context, db bun.IDB, id, projectID, typeName string, parent any) {
	t.Helper()
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(id, project_id, type_name, source, schema_version, json_schema, parent_type, enabled)
		VALUES (?::uuid, ?, ?, 'custom', 1, '{"type":"object"}'::jsonb, ?, true)
	`, id, projectID, typeName, parent).Exec(ctx)
	require.NoError(t, err, "seed type %q with id %s", typeName, id)
}

// seedProjectedRegistryRow seeds the row a write path projects for a catalogue
// ancestor: `projected` is true and it exists only to make a descendant's chain
// resolvable.
func seedProjectedRegistryRow(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName, parent string) {
	t.Helper()
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?, ?, 'template', 1, '{"type":"object"}'::jsonb, ?, true, true)
	`, projectID, typeName, parent).Exec(ctx)
	require.NoError(t, err, "seed projected type %q", typeName)
}

func typeNamesOf(rows []schemaregistry.SchemaRegistryEntryDTO) []string {
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Type)
	}
	return names
}

// TestRetireTypeLeavesTheLiveSetAndKeepsHistory is the core of the third clause:
// the type stops being offered — the list and the by-name resolver no longer see
// it — while the row and every snapshot survive, and the retirement itself writes
// no version.
func TestRetireTypeLeavesTheLiveSetAndKeepsHistory(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Live Set")
	repo := newRegistryRepository(t, db)

	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	entry, err := repo.UpdateType(ctx, projectID, "Gadget", &schemaregistry.UpdateTypeRequest{
		JSONSchema: jsonSchemaWithProperty(),
	})
	require.NoError(t, err)
	require.Equal(t, 2, entry.SchemaVersion, "the fixture is a type with real history")

	gadgetID := registryRowID(t, ctx, db, projectID, "Gadget")
	require.Equal(t, 2, versionRowCount(t, ctx, db, gadgetID))

	// A sibling must be untouched by the retirement.
	_, err = repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Keep",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)

	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	// The archived spelling is the migration's format, exactly: the first eight
	// hex characters of the row's id, with `~` — the marker a declared name may
	// not contain — separating it from the name.
	flat := strings.ReplaceAll(gadgetID, "-", "")
	require.Equal(t, "Gadget"+schemas.TypeNameArchiveMarker+"superseded-"+flat[:8], retired.TypeName,
		"a row retired here must be indistinguishable from one retired by 00330")

	require.Equal(t, gadgetID, retired.ID, "retirement keeps the row, and the history keyed by its id")
	require.NotNil(t, retired.SupersededAt, "the row is stamped retired")
	require.NotNil(t, retired.SupersededBy, "a retired row names what superseded it")
	require.Equal(t, gadgetID, *retired.SupersededBy,
		"a retirement with no replacement is superseded by its own live self, not by NULL (which ON DELETE SET NULL also produces)")
	require.False(t, retired.Enabled, "a retired type is no longer offered to extraction")
	require.Equal(t, 2, retired.SchemaVersion, "retirement is not a definition change, so it does not bump the version")
	require.Equal(t, 2, versionRowCount(t, ctx, db, gadgetID), "every snapshot survives the retirement")

	// A snapshot keeps the spelling in force when it was written, so the history
	// still reads as the type an operator retired.
	var spellings []string
	require.NoError(t, db.NewRaw(`
		SELECT DISTINCT type_name
		FROM kb.project_object_schema_registry_versions
		WHERE registry_id = ?::uuid
	`, gadgetID).Scan(ctx, &spellings))
	require.Equal(t, []string{"Gadget"}, spellings)

	// Out of the live set: the list and the by-name resolver no longer offer it.
	rows, err := repo.GetProjectTypes(ctx, projectID, schemaregistry.ListTypesQuery{})
	require.NoError(t, err)
	require.Equal(t, []string{"Keep"}, typeNamesOf(rows), "the retired row is listed under neither spelling")

	_, err = repo.GetTypeByName(ctx, projectID, "Gadget")
	require.ErrorContains(t, err, "type not found")
	_, err = repo.GetTypeByName(ctx, projectID, retired.TypeName)
	require.ErrorContains(t, err, "type not found", "the archived spelling is not a live type either")

	// Its own version history stays readable in the table (the API's history read
	// addresses live types; see the PR note), and the row is exactly the one the
	// retirement returned.
	require.Equal(t, 2, versionRowCount(t, ctx, db, retired.ID))
}

// TestRetireTypeRefusesATypeWithLiveChildren is the shared rule from #1312: the
// children keep a parent edge naming this type, so retiring it strands them just
// as deleting it would. The refusal is the delete path's 409 in the retire path's
// verb, and nothing changes.
func TestRetireTypeRefusesATypeWithLiveChildren(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Live Children")

	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Song", "CreativeWork", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", "creativeWork", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	_, err := repo.RetireType(ctx, projectID, "CreativeWork")
	require.Error(t, err, "a type with live children must not be retirable either")

	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus,
		"the same state conflict the delete path returns, not a bad request")
	require.Contains(t, appErr.Message, "cannot retire type", "the refusal names the operation that was refused")
	require.Contains(t, appErr.Message, `"CreativeWork"`)
	require.Contains(t, appErr.Message, "2 live child types")
	require.Contains(t, appErr.Message, `"Movie", "Song"`,
		"the children are named, including the one whose edge is spelled in another case")

	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"), "a refused retire changes nothing")
	require.Equal(t, "creativeWork", parentOfType(t, ctx, db, projectID, "Movie"), "the child's edge is untouched")
}

// TestRetireTypeRefusesAProjectedAncestorOfALiveType covers the shape a projected
// row can have: it is not offered to extraction and was not declared by anyone,
// but it is still the resolved parent of a live type — retiring it is the same
// harm as retiring a declared one, so the same refusal applies.
func TestRetireTypeRefusesAProjectedAncestorOfALiveType(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Projected Ancestor")

	seedProjectedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing")
	seedRegistryRow(t, ctx, db, projectID, "Movie", "CreativeWork", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	_, err := repo.RetireType(ctx, projectID, "CreativeWork")
	require.Error(t, err)

	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, `"Movie"`)

	// Once the child is gone the projected row has nothing to keep alive and is
	// retirable like any other leaf.
	_, err = repo.RetireType(ctx, projectID, "Movie")
	require.NoError(t, err)
	_, err = repo.RetireType(ctx, projectID, "CreativeWork")
	require.NoError(t, err, "a projected row is retired by the same path; only the live-child rule delays it")
}

// TestRetireTypeSecondRetireOfTheNameIsNotFound pins the decision on a repeated
// retire, and why it is not an idempotent 200: the live spelling is freed by a
// retirement, so the same name can later be declared — and retired — again. A
// second retire of a name therefore has no single row to report, and nothing to
// do; the caller who wants the state reads the live type list, which already
// excludes every retired row.
func TestRetireTypeSecondRetireOfTheNameIsNotFound(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Twice")
	repo := newRegistryRepository(t, db)

	seedRegistryRow(t, ctx, db, projectID, "Gadget", "Thing", `{"type":"object"}`)
	first, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	_, err = repo.RetireType(ctx, projectID, "Gadget")
	require.Error(t, err, "no live row holds that name any more")
	require.Contains(t, err.Error(), "type not found",
		"only a live row is addressed by its live spelling — the handler maps this to the same 404 a delete of a retired row returns")
	require.NotContains(t, err.Error(), "already",
		"a second retire reports the name as absent, not as an error the caller can act on")

	_, err = repo.RetireType(ctx, projectID, first.TypeName)
	require.Error(t, err, "the archived spelling is not a live type either")
	require.Contains(t, err.Error(), "type not found")

	// The live spelling is free again, which is what makes "already retired" a
	// statement about a name that has no single answer.
	second, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err, "a retirement frees the live spelling for a new type")
	require.NotEqual(t, first.ID, second.ID, "the new type is a new row, with its own history")

	secondRetired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)
	require.NotEqual(t, first.TypeName, secondRetired.TypeName,
		"two rows of the same name archive to two distinct spellings")
	require.Equal(t, 1, versionRowCount(t, ctx, db, first.ID), "the first retirement's history is untouched")
	require.Equal(t, 1, versionRowCount(t, ctx, db, secondRetired.ID))
}

// TestRetireTypeArchivedSpellingIsNotAParent proves the spelling cannot be
// resolved as a parent and cannot be declared: `~` is reserved, so the archived
// name is unreachable as an input, and a row that somehow carries it as a parent
// is a dangling edge the reconciliation reports.
func TestRetireTypeArchivedSpellingIsNotAParent(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Archived Spelling")
	repo := newRegistryRepository(t, db)

	seedRegistryRow(t, ctx, db, projectID, "Gadget", "Thing", `{"type":"object"}`)
	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	// A stored edge that names the archived spelling resolves nowhere: it is not a
	// live type, and the resolver has no row to fold it onto.
	seedRegistryRow(t, ctx, db, projectID, "Gizmo", retired.TypeName, `{"type":"object"}`)
	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)
	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, violations, 1, "the edge to an archived spelling is a dangling parent and nothing else")
	require.Equal(t, schemaregistry.TreeViolationDanglingParent, violations[0].Kind)
	require.Equal(t, "Gizmo", violations[0].Type)
	require.Equal(t, retired.TypeName, violations[0].Parent)

	// And the spelling cannot be declared at all, which is what keeps a retirement
	// from being mimicked by a user.
	_, err = repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   retired.TypeName,
		JSONSchema: emptyTypeSchema(),
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "reserved")
}

// TestRetireTypeArchivedSpellingCollisionLengthensTheIdSuffix is the other copy
// of the probe: a row already holding the natural archived spelling makes the
// retirement take four more hex characters, and once the whole id is in use it
// starts appending a nonce — the same order 00330 uses, so the two producers can
// never disagree about a spelling they had to lengthen.
func TestRetireTypeArchivedSpellingCollisionLengthensTheIdSuffix(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Spelling Collision")
	repo := newRegistryRepository(t, db)

	const gadgetID = "aaaaaaaa-1111-4111-8111-222222222222"
	gadgetFlat := strings.ReplaceAll(gadgetID, "-", "")
	seedRegistryRowWithID(t, ctx, db, gadgetID, projectID, "Gadget", "Thing")
	// A retired row from an earlier duplicate collapse already holds the natural
	// spelling for this id.
	seedRetiredRow(t, ctx, db, projectID, "Gadget~superseded-"+gadgetFlat[:8], nil)

	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)
	require.Equal(t, "Gadget~superseded-"+gadgetFlat[:12], retired.TypeName,
		"the natural spelling is taken, so the probe lengthens the id suffix by four")

	// Every length taken: the nonce takes over where the id runs out.
	const widgetID = "bbbbbbbb-1111-4111-8111-333333333333"
	widgetFlat := strings.ReplaceAll(widgetID, "-", "")
	seedRegistryRowWithID(t, ctx, db, widgetID, projectID, "Widget", "Thing")
	for _, hexLen := range []int{8, 12, 16, 20, 24, 28, 32} {
		seedRetiredRow(t, ctx, db, projectID, "Widget~superseded-"+widgetFlat[:hexLen], nil)
	}

	widget, err := repo.RetireType(ctx, projectID, "Widget")
	require.NoError(t, err)
	require.Equal(t, "Widget~superseded-"+widgetFlat+"-1", widget.TypeName,
		"with the whole id in use the probe appends a nonce, as 00330 does")
}

// TestRetireTypeKeepsTheProjectTreeValid is the boundary the guard must not
// overreach: retiring a leaf leaves a tree the reconciler accepts, and the
// surviving children of a sibling are untouched.
func TestRetireTypeKeepsTheProjectTreeValid(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Tree Valid")

	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Song", "CreativeWork", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	song, err := repo.RetireType(ctx, projectID, "Song")
	require.NoError(t, err)

	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Song"))
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"))

	// The retired row keeps its own parent edge: parentOfType reads live rows only,
	// so this reads the row under the spelling the retirement chose.
	var parent *string
	require.NoError(t, db.NewRaw(`
		SELECT parent_type
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ?
	`, projectID, song.TypeName).Scan(ctx, &parent))
	require.NotNil(t, parent)
	require.Equal(t, "CreativeWork", *parent)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)
	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations, "a retirement is not a tree break: %v", violations)
}

// TestHandlerRetireTypeReturnsTheArchivedSpelling is the status-code half: a
// retirement answers 200 with the row, because the archived spelling is chosen by
// the server and the caller cannot address the retired row without it.
func TestHandlerRetireTypeReturnsTheArchivedSpelling(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Handler")
	seedRegistryRow(t, ctx, db, projectID, "Gadget", "Thing", `{"type":"object"}`)

	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))
	c := newSchemaRegistryContext(t, http.MethodPost, nil, projectID, "Gadget")

	require.NoError(t, handler.RetireType(c))
	require.Equal(t, http.StatusOK, c.Response().Status)

	rec, ok := c.Response().Writer.(*httptest.ResponseRecorder)
	require.True(t, ok, "the handler writes through the recorder the context was built with")

	var body schemaregistry.ProjectObjectSchemaRegistry
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.True(t, strings.HasPrefix(body.TypeName, "Gadget"+schemas.TypeNameArchiveMarker),
		"the response carries the archived spelling, which is the only way the caller can address the retired row again")
	require.NotNil(t, body.SupersededAt)
	require.False(t, body.Enabled)
}

// TestHandlerRetireTypeMapsLiveChildrenTo409 keeps the endpoint contract honest:
// the conflict #1312 added to the delete endpoint is the one the retire endpoint
// returns too.
func TestHandlerRetireTypeMapsLiveChildrenTo409(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Handler Children")
	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", "CreativeWork", `{"type":"object"}`)

	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))
	err := handler.RetireType(newSchemaRegistryContext(t, http.MethodPost, nil, projectID, "CreativeWork"))
	require.Error(t, err)

	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, `"Movie"`)
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"))
}

// TestHandlerRetireTypeMapsAnUnknownNameTo404 pins the other mapping, so the new
// error path cannot quietly turn a 404 into a 409.
func TestHandlerRetireTypeMapsAnUnknownNameTo404(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Handler Unknown")

	handler := schemaregistry.NewHandler(newRegistryRepository(t, db))
	err := handler.RetireType(newSchemaRegistryContext(t, http.MethodPost, nil, projectID, "Nope"))
	require.Error(t, err)

	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusNotFound, appErr.HTTPStatus)
}
