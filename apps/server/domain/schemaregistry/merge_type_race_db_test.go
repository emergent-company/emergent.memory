package schemaregistry_test

// A new object must not be stranded under a spelling a merge or retirement has
// just taken out of the registry (issue #2086).
//
// The merge's final count only covers rows that already existed when it ran, and
// a plain retirement has no pass at all, so both left the same window: an object
// created after the retirement read its registry row but committed before the
// retirement did is not retyped and is recorded nowhere. Migration 00358 closes
// it by making object creation and type retirement serialise on the source
// registry row: the kb.graph_objects insert trigger takes FOR SHARE on it, and
// MergeType/RetireType take FOR UPDATE before they retype or archive.
//
// These tests pin both halves of that handshake against a real database:
//
//   - a create of a spelling the project has retired is refused, and the
//     spelling is writable again once it is re-declared;
//   - a create that reaches the row while a retirement is open waits for it and
//     is then refused, leaving no object behind (the window itself);
//   - a create that commits first makes the merge wait, and the merge then
//     retypes the new object instead of stranding it.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// insertNewMergeObject is a version-1 object create that returns the database
// error instead of failing the test, so a test can assert on the refusal.
func insertNewMergeObject(ctx context.Context, db bun.IDB, projectID, objectType string) error {
	id := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_objects
			(id, project_id, canonical_id, type, properties, version, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, '{}'::jsonb, 1, now(), now())
	`, id, projectID, id, objectType).Exec(ctx)
	return err
}

// TestNewObjectUnderARetiredTypeIsRefused pins the guard on the common, settled
// case: once the spelling is archived, creating an object under it is a
// conflict, and re-declaring the freed spelling makes it writable again.
func TestNewObjectUnderARetiredTypeIsRefused(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retired Create Guard")
	repo := newRegistryRepository(t, db)

	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	_, err = repo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)

	err = insertNewMergeObject(ctx, db, projectID, "Gadget")
	require.Error(t, err, "a retired spelling must not accept a new object")
	require.Contains(t, err.Error(), "retired")

	var objects int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects WHERE project_id = ?::uuid
	`, projectID).Scan(ctx, &objects))
	require.Zero(t, objects, "the refused create writes nothing")

	// Retirement frees the spelling, and a new declaration owns it again: the
	// guard must key on the retirement record, not on an archived spelling ever
	// having existed.
	_, err = repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	require.NoError(t, insertNewMergeObject(ctx, db, projectID, "Gadget"))
}

// TestACreateRacingARetirementIsRefusedNotStranded is the window itself, with
// two connections: the retirement archives the registry row and holds it open,
// the create arrives and must wait rather than write an object under the
// spelling that is about to disappear, and once the retirement commits the
// create is refused.
func TestACreateRacingARetirementIsRefusedNotStranded(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Retirement Race")
	repo := newRegistryRepository(t, db)

	_, err := repo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	require.NoError(t, err)
	sourceID := mergeRegistryRowID(t, ctx, db, projectID, "Gadget")

	// The retirement half, held open before commit exactly as MergeType and
	// RetireType hold it. `superseded_by` names the row itself, like RetireType.
	retireTx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	retirementCommitted := false
	defer func() {
		if !retirementCommitted {
			_ = retireTx.Rollback()
		}
	}()
	_, err = retireTx.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET type_name = 'Gadget~superseded-deadbeef',
		    superseded_by = id,
		    superseded_at = now(),
		    enabled = false,
		    updated_at = now()
		WHERE project_id = ? AND id = ?::uuid AND superseded_at IS NULL
	`, projectID, sourceID).Exec(ctx)
	require.NoError(t, err)

	insertErr := make(chan error, 1)
	go func() {
		insertErr <- insertNewMergeObject(ctx, db, projectID, "Gadget")
	}()

	select {
	case err := <-insertErr:
		t.Fatalf("a create under a type being retired must wait for the retirement, got %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	require.NoError(t, retireTx.Commit())
	retirementCommitted = true

	select {
	case err := <-insertErr:
		require.Error(t, err, "the create must be refused once the retirement committed")
		require.Contains(t, err.Error(), "retired")
	case <-time.After(10 * time.Second):
		t.Fatal("the create did not resolve after the retirement committed")
	}

	var objects int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects WHERE project_id = ?::uuid
	`, projectID).Scan(ctx, &objects))
	require.Zero(t, objects, "no object may be left under the retired spelling")
}

// TestAMergeWaitsForAConcurrentCreateAndRetypesIt is the other ordering: the
// create reaches the registry row first and is still open, the merge must wait
// for it instead of retyping a snapshot that does not contain it, and after the
// create commits the merge's pass carries the new object to the target.
func TestAMergeWaitsForAConcurrentCreateAndRetypesIt(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Create Race")
	seedMergeTypes(t, ctx, db, projectID)
	repo := mergeRepository(t, db)

	createTx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	createCommitted := false
	defer func() {
		if !createCommitted {
			_ = createTx.Rollback()
		}
	}()
	objectID := uuid.NewString()
	_, err = createTx.NewRaw(`
		INSERT INTO kb.graph_objects
			(id, project_id, canonical_id, type, properties, version, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, 'Company', '{"name":"Acme","vat":"VAT-1"}'::jsonb, 1, now(), now())
	`, objectID, projectID, objectID).Exec(ctx)
	require.NoError(t, err, "the create takes FOR SHARE on the source registry row")

	type mergeOutcome struct {
		result *schemaregistry.MergeTypeResult
		err    error
	}
	done := make(chan mergeOutcome, 1)
	go func() {
		result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
			Target:     "Organization",
			Properties: companyMapping(),
		})
		done <- mergeOutcome{result: result, err: err}
	}()

	select {
	case outcome := <-done:
		t.Fatalf("the merge must wait for the uncommitted create, returned err=%v", outcome.err)
	case <-time.After(300 * time.Millisecond):
	}

	require.NoError(t, createTx.Commit())
	createCommitted = true

	select {
	case outcome := <-done:
		require.NoError(t, outcome.err)
		require.Equal(t, 1, outcome.result.ObjectCount,
			"the create that committed before the merge read its rows is part of the conversion")
		require.Equal(t, "Organization", readMergeObject(t, ctx, db, objectID).Type,
			"the create must be retyped, not stranded under the archived spelling")
	case <-time.After(10 * time.Second):
		t.Fatal("the merge did not resolve after the create committed")
	}
}
