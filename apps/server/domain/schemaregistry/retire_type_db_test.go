package schemaregistry_test

// Retirement is the path that stops offering a type without destroying its
// definition history (design D14, issue #1314). Deleting a leaf cascades every
// version row with it (00149), so an operator who must keep the history has to
// retire instead.
//
// The assertions are the four the issue asks for: the retired row is excluded
// from every live read, its version history is intact, a live child refuses the
// retirement, and the archived spelling is neither resolvable as a parent nor
// declarable.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

func retiredRowCount(t *testing.T, ctx context.Context, db bun.IDB, projectID string) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`
		SELECT count(*)
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NOT NULL
	`, projectID).Scan(ctx, &n))
	return n
}

type retiredRegistryRow struct {
	TypeName     string     `bun:"type_name"`
	Enabled      bool       `bun:"enabled"`
	SupersededBy *string    `bun:"superseded_by"`
	SupersededAt *time.Time `bun:"superseded_at"`
}

func loadRetiredRegistryRow(t *testing.T, ctx context.Context, db bun.IDB, registryID string) retiredRegistryRow {
	t.Helper()
	var row retiredRegistryRow
	require.NoError(t, db.NewRaw(`
		SELECT type_name, enabled, superseded_by::text AS superseded_by, superseded_at
		FROM kb.project_object_schema_registry
		WHERE id = ?::uuid
	`, registryID).Scan(ctx, &row))
	return row
}

// TestRetireTypeKeepsTheDefinitionHistoryAndStopsOfferingTheType is the core
// contract: the row stops being a live type everywhere a live read looks, its
// versions survive, and the original spelling is free to be declared again.
func TestRetireTypeKeepsTheDefinitionHistoryAndStopsOfferingTheType(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Leaf")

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

	// A neighbour whose history must survive this retirement untouched.
	_, err = repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Keep",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)

	gadgetID := registryRowID(t, ctx, db, projectID, "Gadget")
	keepID := registryRowID(t, ctx, db, projectID, "Keep")
	require.Equal(t, 2, versionRowCount(t, ctx, db, gadgetID), "the definition update wrote a second version")
	require.Equal(t, 1, versionRowCount(t, ctx, db, keepID))

	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)
	require.NotNil(t, retired)
	require.Equal(t, "Gadget", retired.TypeName)
	require.True(t, strings.HasPrefix(retired.ArchivedTypeName, "Gadget~superseded-"),
		"the archived spelling uses the migration's marker, got %q", retired.ArchivedTypeName)
	require.NotEqual(t, "Gadget", retired.ArchivedTypeName)
	require.NotNil(t, retired.SupersededAt)

	// No live read sees the retired row, under either spelling.
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Gadget"))
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, retired.ArchivedTypeName))

	rows, err := repo.GetProjectTypes(ctx, projectID, schemaregistry.ListTypesQuery{EnabledOnly: true})
	require.NoError(t, err)
	listed := make([]string, len(rows))
	for i := range rows {
		listed[i] = rows[i].Type
	}
	require.Equal(t, []string{"Keep"}, listed, "the list must contain only the live type")

	stats, err := repo.GetTypeStats(ctx, projectID)
	require.NoError(t, err)
	require.Equal(t, 1, stats.TotalTypes, "a retired row must not be counted as a registered type")

	_, err = repo.GetTypeByName(ctx, projectID, "Gadget")
	require.Error(t, err, "the retired spelling is no longer a live type")
	require.ErrorContains(t, err, "type not found")
	_, err = repo.GetTypeByName(ctx, projectID, retired.ArchivedTypeName)
	require.Error(t, err, "the archived spelling is not resolvable as a live type either")

	// The row and every version snapshot survive under the archived spelling.
	row := loadRetiredRegistryRow(t, ctx, db, gadgetID)
	require.Equal(t, retired.ArchivedTypeName, row.TypeName)
	require.False(t, row.Enabled, "a retired type is disabled")
	require.NotNil(t, row.SupersededAt)
	require.NotNil(t, row.SupersededBy)
	require.Equal(t, gadgetID, *row.SupersededBy, "a retirement with no replacement points at the row itself")
	require.Equal(t, 2, versionRowCount(t, ctx, db, gadgetID), "every version row is kept")
	require.Equal(t, 1, versionRowCount(t, ctx, db, keepID), "another type's history is untouched")

	// The original spelling is free again: stopping the offer must not permanently
	// reserve the name.
	again, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err, "the retired spelling is freed for a new declaration")
	require.NotEqual(t, gadgetID, again.ID, "the new declaration is a new row with its own history")
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "Gadget"))
	require.Equal(t, 1, versionRowCount(t, ctx, db, again.ID))
	require.Equal(t, 2, versionRowCount(t, ctx, db, gadgetID), "the retired row's history is still intact")
}

// TestRetireTypeRefusesATypeWithLiveChildren is the same refusal the delete path
// makes: retiring a parent would leave its children's parent edges naming an
// archived spelling that no live type resolves, so the next reconciliation would
// silently re-project or adopt them.
func TestRetireTypeRefusesATypeWithLiveChildren(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Live Children")

	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Song", "CreativeWork", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", "CreativeWork", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	_, err := repo.RetireType(ctx, projectID, "CreativeWork")
	require.Error(t, err, "a type with live children must not be retirable")

	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, `cannot retire type "CreativeWork"`)
	require.Contains(t, appErr.Message, "2 live child types")
	require.Contains(t, appErr.Message, `"Movie", "Song"`, "the children are named in a deterministic order")

	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"), "a refused retire changes nothing")
	require.Equal(t, 0, retiredRowCount(t, ctx, db, projectID))
}

// TestRetireTypeReportsAnAlreadyRetiredType makes the operation idempotent-safe:
// a second retry must report the state it is already in (naming the archived
// spelling) rather than 404 as an unknown type or create a second archive.
func TestRetireTypeReportsAnAlreadyRetiredType(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Twice")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)

	first, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	_, err = repo.RetireType(ctx, projectID, "Gadget")
	require.Error(t, err)
	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, `"Gadget"`)
	require.Contains(t, appErr.Message, "already retired")
	require.Contains(t, appErr.Message, first.ArchivedTypeName,
		"the conflict reports the spelling the row now holds")

	require.Equal(t, 1, retiredRowCount(t, ctx, db, projectID), "a retried retire must not archive twice")
	require.Equal(t, 1, versionRowCount(t, ctx, db, registryRowIDOfRetired(t, ctx, db, projectID, first.ArchivedTypeName)))

	// Addressing the archived spelling directly is also "already retired", not
	// "unknown type": a client that read the archived name back can retry safely.
	_, err = repo.RetireType(ctx, projectID, first.ArchivedTypeName)
	require.Error(t, err)
	appErr, ok = errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "already retired")
}

// registryRowIDOfRetired resolves a retired row's id by its archived spelling.
func registryRowIDOfRetired(t *testing.T, ctx context.Context, db bun.IDB, projectID, archivedTypeName string) string {
	t.Helper()
	var id string
	require.NoError(t, db.NewRaw(`
		SELECT id::text
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ? AND superseded_at IS NOT NULL
	`, projectID, archivedTypeName).Scan(ctx, &id))
	return id
}

// TestRetireTypeUnknownTypeIsNotFound pins the boundary: the already-retired
// detection must not turn an unknown name into a conflict, and the endpoint
// addresses the stored spelling (a case variant of a live type is not it).
func TestRetireTypeUnknownTypeIsNotFound(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Unknown")

	seedRegistryRow(t, ctx, db, projectID, "Gadget", "Thing", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	_, err := repo.RetireType(ctx, projectID, "Nope")
	require.Error(t, err)
	require.ErrorContains(t, err, "type not found")

	_, err = repo.RetireType(ctx, projectID, "GADGET")
	require.Error(t, err)
	require.ErrorContains(t, err, "type not found", "retirement addresses the stored spelling, not a folded one")

	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "Gadget"))
	require.Equal(t, 0, retiredRowCount(t, ctx, db, projectID))
}

// TestRetiredSpellingCannotBeADeclaredTypeOrParent is the archived spelling's
// boundary: `~` is reserved, so a client cannot declare it, and the resolver
// walks past it, so a child cannot name it as a parent.
func TestRetiredSpellingCannotBeADeclaredTypeOrParent(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retire Spelling Boundary")

	repo := newRegistryRepository(t, db)
	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	retired, err := repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	// The archived spelling cannot be declared.
	_, err = repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   retired.ArchivedTypeName,
		JSONSchema: emptyTypeSchema(),
	})
	require.Error(t, err, "the archive marker is reserved from declared names")

	// Nor resolved as a parent.
	_, err = repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Child",
		Parent:     stringPtr(retired.ArchivedTypeName),
		JSONSchema: emptyTypeSchema(),
	})
	require.Error(t, err, "the archived spelling is not a parent the tree can resolve")
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Child"), "a refused create writes nothing")
}
