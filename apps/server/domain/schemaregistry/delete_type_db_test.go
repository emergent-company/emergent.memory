package schemaregistry_test

// Task 3.6: the registry delete path refuses a type that still has live
// children, and deleting a leaf takes its version history with it. The child set
// is resolved by name through schemas.ResolveTypeName, not by comparing
// parent_type text, so a child stored under another case is a child of the row it
// resolves to (design D8) and an unparented legacy row is a child of the reserved
// root rather than of any deletable type (design D3).
//
// A leaf can also be retired in place (retire.go), which is the path for a type
// whose definition history must survive: the row keeps its id, so the version
// rows keyed by it stay. These tests cover the delete path at that boundary — a
// row retired by the migration or by RetireType is not a child, and the delete
// endpoint cannot remove one without cascading away the history the retirement
// preserves — plus the two branches the #1312 review left unproven: a refusal
// that has to count more children than it names, and `superseded_by`'s
// ON DELETE SET NULL behaviour when the row a retirement pointed at is deleted.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

func registryRowID(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) string {
	t.Helper()
	var id string
	require.NoError(t, db.NewRaw(`
		SELECT id::text
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ? AND superseded_at IS NULL
	`, projectID, typeName).Scan(ctx, &id))
	return id
}

func versionRowCount(t *testing.T, ctx context.Context, db bun.IDB, registryID string) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`
		SELECT count(*)
		FROM kb.project_object_schema_registry_versions
		WHERE registry_id = ?::uuid
	`, registryID).Scan(ctx, &n))
	return n
}

// seedRetiredRow inserts a row the way the hierarchy migration retires a duplicate
// in place: the name carries the archive marker `~superseded-`, the row is stamped
// superseded, and its version snapshot is written (the insert trigger does that).
func seedRetiredRow(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string, parent any) string {
	t.Helper()
	var id string
	require.NoError(t, db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, enabled,
			 superseded_at)
		VALUES (?, ?, 'custom', 1, '{"type":"object"}'::jsonb, ?, true, now())
		RETURNING id::text
	`, projectID, typeName, parent).Scan(ctx, &id))
	return id
}

// TestDeleteTypeRefusesATypeWithLiveChildren is the refusal: a type whose children
// are live is a state conflict naming every child, and nothing is removed.
func TestDeleteTypeRefusesATypeWithLiveChildren(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Delete Live Children")

	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Song", "CreativeWork", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", "CreativeWork", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Novel", "CreativeWork", `{"type":"object"}`)

	err := newRegistryRepository(t, db).DeleteType(ctx, projectID, "CreativeWork")
	require.Error(t, err, "a type with live children must not be deletable")

	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus,
		"a well-formed delete the registry state refuses is a conflict, not a bad request")
	require.Contains(t, appErr.Message, `"CreativeWork"`, "the refusal names the type it refuses")
	require.Contains(t, appErr.Message, "3 live child types", "every child is counted")
	require.Contains(t, appErr.Message, `"Movie", "Novel", "Song"`,
		"the children are named in a deterministic order")

	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"), "a refused delete removes nothing")
	for _, child := range []string{"Movie", "Novel", "Song"} {
		require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, child), "the child %q is untouched", child)
		require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, child))
	}

	// A delete that does not happen must leave the tree the assertion accepts.
	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)
	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)

	// The parent becomes deletable once the children are gone, which is what makes
	// the refusal a state conflict rather than a permanent lock.
	repo := newRegistryRepository(t, db)
	for _, child := range []string{"Movie", "Novel", "Song"} {
		require.NoError(t, repo.DeleteType(ctx, projectID, child))
	}
	require.NoError(t, repo.DeleteType(ctx, projectID, "CreativeWork"))
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "CreativeWork"))
}

// TestDeleteTypeRefusesACaseVariantChild is the reason the child query is not
// `parent_type = type_name`: a stored edge is a spelling, and a child written
// under another case resolves to the live row it names. The counter-case pins the
// other half — an edge that resolves to a different live type is that type's
// child, not this one's.
func TestDeleteTypeRefusesACaseVariantChild(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Delete Case Variant Child")

	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	// The spelling the write path no longer stores, and an older row can still
	// carry: schemas.ResolveTypeName folds it onto the live "CreativeWork".
	seedRegistryRow(t, ctx, db, projectID, "Movie", "creativework", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	err := repo.DeleteType(ctx, projectID, "CreativeWork")
	require.Error(t, err, "a child stored under another case still blocks the delete")
	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T", err)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, `"Movie"`)

	// Person and PersonalNote are two live types; Note's edge names PersonalNote.
	// Deleting Person must not be blocked by it, so the rule is resolution and not
	// a prefix or folded-substring match.
	seedRegistryRow(t, ctx, db, projectID, "Person", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "PersonalNote", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Note", "personalnote", `{"type":"object"}`)

	require.NoError(t, repo.DeleteType(ctx, projectID, "Person"))
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Person"))
	require.Equal(t, "personalnote", parentOfType(t, ctx, db, projectID, "Note"),
		"the unrelated child keeps its edge")

	// A case variant of a name that is not live is not a row to delete either: the
	// delete addresses the stored spelling.
	err = repo.DeleteType(ctx, projectID, "PERSON")
	require.Error(t, err)
	require.Contains(t, err.Error(), "type not found")
}

// TestDeleteTypeCascadesVersionHistory is task 3.6's second clause: deleting a
// leaf removes the row, and its snapshots cascade with it (00149's foreign key).
// The assertion is the version count, not the schema's intent.
func TestDeleteTypeCascadesVersionHistory(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Delete Cascade")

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
	require.Equal(t, 2, entry.SchemaVersion, "the definition update wrote a second version")

	// A second type's history must survive its neighbour's delete.
	_, err = repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Keep",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)

	gadgetID := registryRowID(t, ctx, db, projectID, "Gadget")
	keepID := registryRowID(t, ctx, db, projectID, "Keep")
	require.Equal(t, 2, versionRowCount(t, ctx, db, gadgetID))
	require.Equal(t, 1, versionRowCount(t, ctx, db, keepID))

	require.NoError(t, repo.DeleteType(ctx, projectID, "Gadget"))

	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Gadget"), "the leaf row is gone")
	require.Equal(t, 0, versionRowCount(t, ctx, db, gadgetID),
		"every snapshot follows the row it belongs to")
	require.Equal(t, 1, versionRowCount(t, ctx, db, keepID), "another type's history is untouched")
}

// TestDeleteTypeAllowsARetiredOrUnresolvedChild covers the boundary the guard must
// not overreach: a retired row is not a live child (design D3/D8 and the
// superseded_at predicate), a legacy row that declares no parent reads as a child
// of the implicit root and not of any deletable type, and an edge that resolves
// nowhere is already the reconciliation's finding rather than a reason to keep the
// row it names.
func TestDeleteTypeAllowsARetiredOrUnresolvedChild(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Delete Retired Child")

	seedRegistryRow(t, ctx, db, projectID, "RetiredParent", "Thing", `{"type":"object"}`)
	retiredID := seedRetiredRow(t, ctx, db, projectID, "OldChild~superseded-deadbeef", "RetiredParent")
	// A legacy row from before the hierarchy: parent_type NULL, which the resolver
	// reads as a child of the reserved root.
	seedRegistryRow(t, ctx, db, projectID, "Legacy", nil, `{"type":"object"}`)
	// A live row whose parent no longer exists.
	seedRegistryRow(t, ctx, db, projectID, "Orphan", "Vanished", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	require.NoError(t, repo.DeleteType(ctx, projectID, "RetiredParent"),
		"a retired row is not a live child")
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "RetiredParent"))

	// The retired row and the history it was kept for are still there.
	var retiredRows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE id = ?::uuid AND superseded_at IS NOT NULL
	`, retiredID).Scan(ctx, &retiredRows))
	require.Equal(t, 1, retiredRows)
	require.Equal(t, 1, versionRowCount(t, ctx, db, retiredID))

	// The delete endpoint cannot remove a retired row: doing so would cascade away
	// exactly the history the retirement preserved.
	err := repo.DeleteType(ctx, projectID, "OldChild~superseded-deadbeef")
	require.Error(t, err)
	require.Contains(t, err.Error(), "type not found")
	require.Equal(t, 1, versionRowCount(t, ctx, db, retiredID))

	// The root is implicit when the project holds no row for it: there is nothing
	// named Thing to delete.
	err = repo.DeleteType(ctx, projectID, "Thing")
	require.Error(t, err)
	require.Contains(t, err.Error(), "type not found")
}

func jsonSchemaWithProperty() json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`)
}

// TestDeleteTypeTreatsAnUnparentedRowAsAChildOfAMaterializedRoot pins the same
// resolver rule at the root: an unparented row is a child of `Thing`, so a project
// that materialized a root row cannot delete it while such a row exists. The root
// stays implicit when no row holds it (design D3), so once the root row is a leaf
// it can be deleted and the unparented rows resolve under the implicit root.
func TestDeleteTypeTreatsAnUnparentedRowAsAChildOfAMaterializedRoot(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Delete Materialized Root")

	seedRegistryRow(t, ctx, db, projectID, "Thing", nil, `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Legacy", nil, `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	err := repo.DeleteType(ctx, projectID, "Thing")
	require.Error(t, err, "an unparented row is a child of the root it declares no parent for")
	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T", err)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, `"Legacy"`)
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "Thing"))

	require.NoError(t, repo.DeleteType(ctx, projectID, "Legacy"))
	require.NoError(t, repo.DeleteType(ctx, projectID, "Thing"),
		"a root row with no children is a leaf; the root stays implicit without it")
	require.Equal(t, 0, liveTypeCount(t, ctx, db, projectID, "Thing"))
}

// TestDeleteTypeRefusalNamesTenChildrenAndCountsTheRest covers the branch the
// #1312 review recorded as unproven: a refusal spells out at most ten child names
// and counts the rest, so a project with dozens of children gets an actionable
// message rather than a body listing every one.
func TestDeleteTypeRefusalNamesTenChildrenAndCountsTheRest(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Delete Many Children")

	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	const children = 12
	for i := 1; i <= children; i++ {
		seedRegistryRow(t, ctx, db, projectID, fmt.Sprintf("Child%02d", i), "CreativeWork", `{"type":"object"}`)
	}

	err := newRegistryRepository(t, db).DeleteType(ctx, projectID, "CreativeWork")
	require.Error(t, err)

	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "expected *apperror.Error, got %T: %v", err, err)
	require.Equal(t, http.StatusConflict, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "12 live child types", "the whole set is counted")
	for i := 1; i <= 10; i++ {
		require.Contains(t, appErr.Message, fmt.Sprintf("%q", fmt.Sprintf("Child%02d", i)),
			"the first ten children are named")
	}
	require.NotContains(t, appErr.Message, `"Child11"`, "the eleventh is counted, not named")
	require.Contains(t, appErr.Message, "and 2 more")
	require.Equal(t, 1, liveTypeCount(t, ctx, db, projectID, "CreativeWork"))
}

// TestDeleteTypeNullsARetiredRowsReplacementPointer covers the other gap from the
// #1312 review: `superseded_by` is ON DELETE SET NULL (00330), so deleting a leaf
// that retired rows point at must succeed and leave those rows with a NULL
// pointer and their snapshot intact — the history a retirement preserved must not
// depend on the row that replaced it.
func TestDeleteTypeNullsARetiredRowsReplacementPointer(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Delete Replacement Pointer")

	// The shape 00330's duplicate collapse leaves behind: a live winner, and a
	// retired loser under the archived spelling pointing at it.
	seedRegistryRow(t, ctx, db, projectID, "Person", "Thing", `{"type":"object"}`)
	winnerID := registryRowID(t, ctx, db, projectID, "Person")
	loserID := seedRetiredRow(t, ctx, db, projectID, "Person~superseded-deadbeef", nil)
	_, err := db.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET superseded_by = ?::uuid
		WHERE id = ?::uuid
	`, winnerID, loserID).Exec(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, versionRowCount(t, ctx, db, loserID), "the retired row has a snapshot to keep")

	require.NoError(t, newRegistryRepository(t, db).DeleteType(ctx, projectID, "Person"),
		"the pointer must not block deleting the row it names")

	var pointer *string
	require.NoError(t, db.NewRaw(`
		SELECT superseded_by::text
		FROM kb.project_object_schema_registry
		WHERE id = ?::uuid
	`, loserID).Scan(ctx, &pointer))
	require.Nil(t, pointer, "ON DELETE SET NULL leaves the retired row pointing at nothing")
	require.Equal(t, 1, versionRowCount(t, ctx, db, loserID), "and its snapshot is untouched")

	var retiredSpelling string
	require.NoError(t, db.NewRaw(`
		SELECT type_name
		FROM kb.project_object_schema_registry
		WHERE id = ?::uuid AND superseded_at IS NOT NULL
	`, loserID).Scan(ctx, &retiredSpelling))
	require.Equal(t, "Person~superseded-deadbeef", retiredSpelling)
}
