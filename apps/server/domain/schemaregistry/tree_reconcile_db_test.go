package schemaregistry_test

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/pipeline"
	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

func requireReconcileDatabase(t *testing.T) (bun.IDB, context.Context) {
	t.Helper()
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "treereconcile")
	t.Cleanup(testDB.Close)
	return testDB.GetDB(), ctx
}

func createReconcileProject(t *testing.T, ctx context.Context, db bun.IDB, name string) string {
	t.Helper()
	orgID := uuid.NewString()
	require.NoError(t, testutil.CreateTestOrganization(ctx, db, orgID, name+" Org"))
	projectID := uuid.NewString()
	require.NoError(t, testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  name + " Project",
	}, testutil.AdminUser.ID))
	return projectID
}

func seedRegistryRow(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string, parent any, schema string) {
	t.Helper()
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, enabled)
		VALUES (?, ?, 'custom', 1, ?::jsonb, ?, true)
	`, projectID, typeName, schema, parent).Exec(ctx)
	require.NoError(t, err, "seed type %q", typeName)
}

func parentOfType(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) string {
	t.Helper()
	var parent *string
	require.NoError(t, db.NewRaw(`
		SELECT parent_type
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ? AND superseded_at IS NULL
	`, projectID, typeName).Scan(ctx, &parent))
	if parent == nil {
		return ""
	}
	return *parent
}

func liveSchemaVersions(t *testing.T, ctx context.Context, db bun.IDB, projectID string) map[string]int {
	t.Helper()
	var rows []struct {
		TypeName string `bun:"type_name"`
		Version  int    `bun:"schema_version"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT type_name, schema_version
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
	`, projectID).Scan(ctx, &rows))
	out := make(map[string]int, len(rows))
	for _, row := range rows {
		out[row.TypeName] = row.Version
	}
	return out
}

// TestTreeReconcilerBackfillsAndIsIdempotent is task 2.5's verification: a
// catalogue-named row takes the catalogue parent and its missing ancestors are
// projected with source='catalog' and projected=true, a Thing row keeps a null
// parent and adopts the catalogue Thing definition, every other row is adopted by
// Thing, an already-set parent is untouched, and a second run changes nothing.
func TestTreeReconcilerBackfillsAndIsIdempotent(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Backfill")

	seedRegistryRow(t, ctx, db, projectID, "Movie", nil, `{"type":"object","properties":{"name":{"type":"string"}}}`)
	// Spelled in the project's own case, so the only Person this project has is
	// `person`; the reconcile must parent through the catalogue's Person metadata
	// without projecting a second, case-colliding `Person` row.
	seedRegistryRow(t, ctx, db, projectID, "person", nil, `{"type":"object","properties":{"name":{"type":"string"}}}`)
	seedRegistryRow(t, ctx, db, projectID, "Actor", "Person", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Loner", nil, `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Thing", nil, `{"type":"object","properties":{"name":{"type":"string"}}}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	first, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.True(t, first.Changed(), "the first run must write the backfill")

	require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Movie"))
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "person"))
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "Loner"))
	require.Empty(t, parentOfType(t, ctx, db, projectID, "Thing"), "the root keeps a null parent")
	require.Equal(t, "Person", parentOfType(t, ctx, db, projectID, "Actor"),
		"an already-set parent is untouched, even when its spelling is not the live one")

	require.Equal(t, []string{"CreativeWork"}, first.Projected,
		"Movie's missing ancestor is projected; Thing is implicit and gets no row")

	var projected bool
	var source string
	require.NoError(t, db.NewRaw(`
		SELECT projected, source
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = 'creativework' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &projected, &source))
	require.True(t, projected)
	require.Equal(t, "catalog", source)

	// The catalogue Thing definition is merged into the project's root row
	// additively: `name` was already there, the remaining catalogue properties
	// (description, url, same_as) are added.
	var rootSchema string
	require.NoError(t, db.NewRaw(`
		SELECT json_schema::text
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Thing'
	`, projectID).Scan(ctx, &rootSchema))
	require.Contains(t, rootSchema, `"name"`)
	require.Contains(t, rootSchema, `"description"`)
	require.Contains(t, rootSchema, `"url"`)
	require.Contains(t, rootSchema, `"same_as"`)

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations, "the reconciliation must prove the tree it wrote")

	versionsBefore := liveSchemaVersions(t, ctx, db, projectID)
	var snapshotsBefore int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry_versions WHERE project_id = ?
	`, projectID).Scan(ctx, &snapshotsBefore))

	second, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.False(t, second.Changed(), "a second run must change zero rows")
	require.Zero(t, second.ParentsSet)
	require.Empty(t, second.Projected)
	require.Empty(t, second.DefinitionsMerged)
	require.Equal(t, versionsBefore, liveSchemaVersions(t, ctx, db, projectID),
		"an idempotent run must not advance a schema version")

	var snapshotsAfter int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry_versions WHERE project_id = ?
	`, projectID).Scan(ctx, &snapshotsAfter))
	require.Equal(t, snapshotsBefore, snapshotsAfter,
		"an idempotent run must not manufacture version snapshots")
}

// TestTreeReconcilerRunsDoNotInterleave is task 2.5's concurrency verification:
// two reconcilers starting together serialise on pg_advisory_xact_lock, so the
// projection is inserted once and the second run sees nothing left to do.
func TestTreeReconcilerRunsDoNotInterleave(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Concurrency")

	seedRegistryRow(t, ctx, db, projectID, "Movie", nil, `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Loner", nil, `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	var (
		wg   sync.WaitGroup
		errs [2]error
	)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = reconciler.ReconcileProject(ctx, projectID)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		require.NoError(t, err, "reconciler %d", i)
	}

	var projectedRows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*)
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = 'creativework' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &projectedRows))
	require.Equal(t, 1, projectedRows, "the ancestor is projected exactly once")

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)
}

// TestTreeReconcilerRefusesACycleAndRollsBack is task 2.6's verification: the
// assertion runs inside the project's transaction, so a tree it cannot prove
// commits nothing and names the offenders.
func TestTreeReconcilerRefusesACycleAndRollsBack(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Cycle")

	seedRegistryRow(t, ctx, db, projectID, "A", "B", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "B", "A", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Unparented", nil, `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	_, err = reconciler.ReconcileProject(ctx, projectID)
	require.Error(t, err)
	var integrity *schemaregistry.TreeIntegrityError
	require.ErrorAs(t, err, &integrity)
	require.Equal(t, projectID, integrity.ProjectID)
	require.NotEmpty(t, integrity.Violations)
	require.Contains(t, err.Error(), projectID)
	require.Contains(t, err.Error(), "cycle")

	// The unparented row would have been adopted by Thing before the assertion;
	// the refusal rolls that write back with the rest of the transaction.
	require.Empty(t, parentOfType(t, ctx, db, projectID, "Unparented"),
		"a refused reconciliation commits no part of its backfill")
	require.Equal(t, "B", parentOfType(t, ctx, db, projectID, "A"))
	require.Equal(t, "A", parentOfType(t, ctx, db, projectID, "B"))

	var projectedRows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND projected
	`, projectID).Scan(ctx, &projectedRows))
	require.Zero(t, projectedRows)
}

// TestTreeReconcilerLiftsOnlyTheOldMaxTotalTypes is task 2.7's verification: a
// stored 40 is the old default and becomes 200 (so the auto-apply gate reads the
// raised value), while any other stored value is a deliberate setting.
func TestTreeReconcilerLiftsOnlyTheOldMaxTotalTypes(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	liftedProject := createReconcileProject(t, ctx, db, "Tree Policy Default")
	keptProject := createReconcileProject(t, ctx, db, "Tree Policy Custom")

	store := func(projectID string, maxTotalTypes int) {
		policy := pipeline.DefaultPolicy(pipeline.ModeSuggest)
		policy.Discovery.MaxTotalTypes = maxTotalTypes
		_, err := db.NewRaw(`
			UPDATE kb.projects SET pipeline_mode = ?, pipeline_policy = ? WHERE id = ?
		`, pipeline.ModeSuggest, string(policy.Marshal()), projectID).Exec(ctx)
		require.NoError(t, err)
	}
	store(liftedProject, 40)
	store(keptProject, 60)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	lifted, err := reconciler.ReconcileProject(ctx, liftedProject)
	require.NoError(t, err)
	require.True(t, lifted.PolicyLifted)

	kept, err := reconciler.ReconcileProject(ctx, keptProject)
	require.NoError(t, err)
	require.False(t, kept.PolicyLifted)

	effective := func(projectID string) pipeline.Policy {
		var row struct {
			Mode   string `bun:"pipeline_mode"`
			Policy []byte `bun:"pipeline_policy"`
		}
		require.NoError(t, db.NewRaw(`
			SELECT pipeline_mode, pipeline_policy FROM kb.projects WHERE id = ?
		`, projectID).Scan(ctx, &row))
		policy, err := pipeline.Resolve(row.Mode, row.Policy)
		require.NoError(t, err)
		return policy
	}
	require.Equal(t, 200, effective(liftedProject).Discovery.MaxTotalTypes,
		"the gate must read the lifted value")
	require.Equal(t, 60, effective(keptProject).Discovery.MaxTotalTypes,
		"a deliberate value is left alone")
}

// TestRegisterTreeReconcileRefusesABrokenTreeAtStartup pins the startup half of
// task 2.6: the pass runs during fx construction and returns the integrity error,
// so the app is never built (and no listener exists) over a tree it cannot prove.
func TestRegisterTreeReconcileRefusesABrokenTreeAtStartup(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Startup")

	seedRegistryRow(t, ctx, db, projectID, "A", "B", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "B", "A", `{"type":"object"}`)

	err := schemaregistry.RegisterTreeReconcile(db, shippedCatalogue(t), slog.Default())
	require.Error(t, err)
	require.Contains(t, err.Error(), projectID)
	require.Contains(t, err.Error(), "cycle")
}

// TestTreeReconcilerTreatsACaseVariantRootAsAChild pins design D8's rule that a
// row spelled in another case than the reserved root is a project type adopted by
// the root, not a second root: the pass gives it the root as its parent and the
// assertion accepts that, where a case-folded root check refused the tree it had
// just written (and refused it again on every boot).
func TestTreeReconcilerTreatsACaseVariantRootAsAChild(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Case Variant Root")

	seedRegistryRow(t, ctx, db, projectID, "thing", nil, `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", nil, `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	result, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)

	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "thing"),
		"a case variant of the root is adopted by the reserved root")
	require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Movie"))
	require.NotContains(t, result.Projected, "Thing",
		"the root stays implicit; only a catalogue ancestor below it is projected")

	var rootRows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = 'thing' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &rootRows))
	require.Equal(t, 1, rootRows, "no second root row is invented")

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations, "the tree the pass wrote must be the tree the assertion accepts")

	second, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.False(t, second.Changed())
}

// TestTreeReconcilerRepairsADeletedParent is the repair half of the assertion: a
// parent row can be deleted out from under its children by a direct write (or by
// a server older than the delete guard, task 3.6), which leaves the children
// pointing at a name no live row holds. Adopting the orphan under the root is what
// keeps one tenant's delete from refusing every project's server at startup.
func TestTreeReconcilerRepairsADeletedParent(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Deleted Parent")

	seedRegistryRow(t, ctx, db, projectID, "Gone", nil, `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Child", "Gone", `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	_, err = reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.Equal(t, "Gone", parentOfType(t, ctx, db, projectID, "Child"))

	// The ordinary delete now refuses a type with live children (task 3.6), so the
	// state is created the way a direct writer — or a server older than that guard
	// — still can: by row, with no child check.
	_, err = db.NewRaw(`
		DELETE FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ?
	`, projectID, "Gone").Exec(ctx)
	require.NoError(t, err)

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, violations, 1)
	require.Equal(t, schemaregistry.TreeViolationDanglingParent, violations[0].Kind)
	require.Equal(t, "Gone", violations[0].Parent)

	repaired, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.True(t, repaired.Changed())
	require.Equal(t, 1, repaired.ParentsRepaired)
	require.Len(t, repaired.RepairedParents, 1)
	require.Contains(t, repaired.RepairedParents[0], "Gone")
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "Child"),
		"the orphan is adopted by the reserved root")

	violations, err = reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)

	// Startup must no longer refuse over the state the delete created.
	require.NoError(t, schemaregistry.RegisterTreeReconcile(db, shippedCatalogue(t), slog.Default()))

	second, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.False(t, second.Changed(), "a repaired tree is idempotent")
	require.Zero(t, second.ParentsRepaired)
}

// TestTreeReconcilerClearsAParentOnTheReservedRoot pins the other repair: the root
// may not declare a parent, and clearing it (to NULL, which is what the read path
// expects) leaves a tree the assertion accepts.
func TestTreeReconcilerClearsAParentOnTheReservedRoot(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Root Parent")

	seedRegistryRow(t, ctx, db, projectID, "Thing", "SomethingElse", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Child", nil, `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	result, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.Equal(t, 1, result.ParentsRepaired)

	var nullParent bool
	require.NoError(t, db.NewRaw(`
		SELECT parent_type IS NULL
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Thing'
	`, projectID).Scan(ctx, &nullParent))
	require.True(t, nullParent, "the root's parent is cleared to NULL, not an empty string")

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)
}

// TestTreeReconcilerReportsARootDefinitionConflictWithoutRefusing is the other
// half of the availability fix: a project whose root row declares an incompatible
// property used to abort startup through mergeDefinitions, which one tenant can
// trigger by creating a type named after the reserved root. The merge is now
// reported and skipped, and the report names it so it is not invisible.
func TestTreeReconcilerReportsARootDefinitionConflictWithoutRefusing(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Root Conflict")

	// The catalogue's root declares name as a string.
	conflicting := `{"type":"object","properties":{"name":{"type":"integer"}}}`
	seedRegistryRow(t, ctx, db, projectID, "Thing", nil, conflicting)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	result, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err, "one project's definition must not refuse the pass")
	require.NotEmpty(t, result.RootMergeError)
	require.Empty(t, result.DefinitionsMerged)

	var stored string
	require.NoError(t, db.NewRaw(`
		SELECT json_schema::text
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Thing'
	`, projectID).Scan(ctx, &stored))
	require.Contains(t, stored, `"integer"`, "a conflicting definition is left exactly as it was")

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, violations, 1)
	require.Equal(t, schemaregistry.TreeViolationRootDefinition, violations[0].Kind)

	// The startup pass logs the skip and serves.
	require.NoError(t, schemaregistry.RegisterTreeReconcile(db, shippedCatalogue(t), slog.Default()))
}

// TestTreeReconcilerReprojectsADeletedCatalogueAncestor is the regression test for
// #1263: a catalogue ancestor that a tenant deleted through the ordinary API is
// re-projected from the shipped catalogue, not flattened to the root. Flattening
// is permanent and changes the child's effective property set (design D5, D6).
func TestTreeReconcilerReprojectsADeletedCatalogueAncestor(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Reproject Ancestor")

	seedRegistryRow(t, ctx, db, projectID, "Movie", nil, `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	// The first pass projects CreativeWork, because the catalogue says Movie's
	// parent is CreativeWork.
	first, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.Equal(t, []string{"CreativeWork"}, first.Projected)
	require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Movie"))

	// The state #1263 came from — an ancestor deleted from under a child — is no
	// longer reachable through the API (task 3.6 refuses a type with live
	// children), so it is created the way a direct write still can.
	_, err = db.NewRaw(`
		DELETE FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ?
	`, projectID, "CreativeWork").Exec(ctx)
	require.NoError(t, err)

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, violations, 1)
	require.Equal(t, schemaregistry.TreeViolationDanglingParent, violations[0].Kind)

	repaired, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.True(t, repaired.Changed())
	require.Equal(t, 1, repaired.ParentsRepaired)
	require.Len(t, repaired.RepairedParents, 1)
	require.Contains(t, repaired.RepairedParents[0], "re-projected from the catalogue")
	require.Equal(t, "CreativeWork", parentOfType(t, ctx, db, projectID, "Movie"),
		"the catalogue ancestor is restored, not flattened to the root")
	require.Equal(t, []string{"CreativeWork"}, repaired.Projected,
		"the re-projected ancestor is inserted again")

	// The restored row is a projection with its own catalogue parent, so the chain
	// above the child is whole again, not just the direct edge.
	var projected bool
	var source, parent string
	require.NoError(t, db.NewRaw(`
		SELECT projected, source, parent_type
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = 'creativework' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &projected, &source, &parent))
	require.True(t, projected)
	require.Equal(t, "catalog", source)
	require.Equal(t, "Thing", parent)

	violations, err = reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)

	second, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.False(t, second.Changed(), "a re-projected tree is idempotent")
}

// TestTreeReconcilerRepairsAParentStoredWithSurroundingSpace pins the guarded
// rewrite: the guard must match the value actually stored, or the repair writes
// zero rows and the dangling edge (and the refusal it causes) survives the pass.
func TestTreeReconcilerRepairsAParentStoredWithSurroundingSpace(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Padded Parent")

	seedRegistryRow(t, ctx, db, projectID, "Child", "Gone ", `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	result, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err, "the pass must repair an edge it can see, not refuse it")
	require.Equal(t, 1, result.ParentsRepaired)
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "Child"))

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)
}

// TestTreeReconcilerFoldsACaseVariantRootParent is the regression test for the
// first shape #1268 names: a parent value that is the reserved root in another
// case (`THING`) with no live row to resolve used to fall through into the
// catalogue and have a row spelled Thing projected with itself as its parent — a
// self-parented root the assertion refused, and that -apply could not clear
// because every run projected it again.
func TestTreeReconcilerFoldsACaseVariantRootParent(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Case Variant Parent")

	seedRegistryRow(t, ctx, db, projectID, "Child", "THING", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Other", " thing ", `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	result, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err, "the pass must fold a case variant of the root, not refuse it")
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "Child"))
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "Other"))
	require.Equal(t, 2, result.ParentsRepaired)
	require.Empty(t, result.Projected, "the reserved root is implicit and is never projected")
	for _, repair := range result.RepairedParents {
		require.Contains(t, repair, "reserved root in another case")
	}

	var rootRows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = 'thing' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &rootRows))
	require.Zero(t, rootRows, "no self-parented root row is invented")

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)

	require.NoError(t, schemaregistry.RegisterTreeReconcile(db, shippedCatalogue(t), slog.Default()))

	second, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.False(t, second.Changed(), "a folded edge is idempotent")
}

// TestTreeReconcilerRepairsASelfParentedCaseVariantRoot is #1268's own
// reproduction: a type spelled THING whose parent_type is THING. The stored edge
// folds to the row itself, so it is a cycle no other branch clears — the
// "already-set parent is untouched" rule would leave the assertion to refuse it on
// every boot, including after -apply.
func TestTreeReconcilerRepairsASelfParentedCaseVariantRoot(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Self Parented Root")

	seedRegistryRow(t, ctx, db, projectID, "THING", "THING", `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.NotEmpty(t, violations, "the seeded state is a cycle the check must report")

	result, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err, "-apply must clear the state, not refuse it")
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "THING"))
	require.Equal(t, 1, result.ParentsRepaired)
	require.Len(t, result.RepairedParents, 1)
	require.Contains(t, result.RepairedParents[0], "declared itself as its parent")

	violations, err = reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)
	require.NoError(t, schemaregistry.RegisterTreeReconcile(db, shippedCatalogue(t), slog.Default()))

	second, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.False(t, second.Changed(), "a repaired self edge is idempotent")
}

// TestTreeReconcilerRepairsAWhitespaceOnlyParent is the second shape #1268 names:
// parent_type = '   ' reads as "no parent" (parent() trims it), but does not match
// setParent's guard, so the fill-in wrote zero rows and reported success — and the
// assertion then refused the tree as a second root on every run. The state must be
// clearable by -apply, not only reported.
func TestTreeReconcilerRepairsAWhitespaceOnlyParent(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Whitespace Parent")

	seedRegistryRow(t, ctx, db, projectID, "Child", "   ", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Normal", nil, `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.NotEmpty(t, violations, "two unparented rows are a second root the check must report")

	result, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err, "-apply must clear the state, not refuse it")
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "Child"))
	require.Equal(t, "Thing", parentOfType(t, ctx, db, projectID, "Normal"))
	require.Equal(t, 1, result.ParentsRepaired)
	require.Equal(t, 1, result.ParentsSet)
	require.Len(t, result.RepairedParents, 1)
	require.Contains(t, result.RepairedParents[0], "only whitespace")

	violations, err = reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)
	require.NoError(t, schemaregistry.RegisterTreeReconcile(db, shippedCatalogue(t), slog.Default()))

	second, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.False(t, second.Changed(), "a normalised parent is idempotent")
	require.Zero(t, second.ParentsRepaired)
	require.Zero(t, second.ParentsSet)
}

// TestTreeReconcilerClearsWhitespaceFromTheReservedRoot pins the root half of the
// whitespace repair: the value is invisible to checkTree (parent() trims it) but
// it is still a parent the root must not hold, and leaving it means a later repair
// path or a reader sees storage the model says cannot exist.
func TestTreeReconcilerClearsWhitespaceFromTheReservedRoot(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Root Whitespace")

	seedRegistryRow(t, ctx, db, projectID, "Thing", "   ", `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	result, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.Equal(t, 1, result.ParentsRepaired)

	var nullParent bool
	require.NoError(t, db.NewRaw(`
		SELECT parent_type IS NULL
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Thing'
	`, projectID).Scan(ctx, &nullParent))
	require.True(t, nullParent, "the whitespace parent is cleared to NULL")

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.Empty(t, violations)

	second, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.False(t, second.Changed())
}

// TestTreeIntegrityCheckReportsEveryKindOfViolation is the read-only half of
// task 2.6 and the base of the recurring integrity report: each violation kind is
// named against the row it belongs to.
func TestTreeIntegrityCheckReportsEveryKindOfViolation(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Tree Check")

	seedRegistryRow(t, ctx, db, projectID, "Thing", "Foo", `{"type":"object"}`) // root declares a parent
	seedRegistryRow(t, ctx, db, projectID, "Foo", nil, `{"type":"object"}`)     // one root
	seedRegistryRow(t, ctx, db, projectID, "Bar", nil, `{"type":"object"}`)     // a second root
	seedRegistryRow(t, ctx, db, projectID, "Baz", "Nope", `{"type":"object"}`)  // dangling parent
	seedRegistryRow(t, ctx, db, projectID, "C", "D", `{"type":"object"}`)       // cycle
	seedRegistryRow(t, ctx, db, projectID, "D", "C", `{"type":"object"}`)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	violations, err := reconciler.CheckProject(ctx, projectID)
	require.NoError(t, err)
	require.NotEmpty(t, violations)

	byKind := make(map[string][]schemaregistry.TreeViolation, len(violations))
	for _, violation := range violations {
		byKind[violation.Kind] = append(byKind[violation.Kind], violation)
	}
	require.NotEmpty(t, byKind[schemaregistry.TreeViolationSecondRoot])
	require.NotEmpty(t, byKind[schemaregistry.TreeViolationRootParented])
	require.NotEmpty(t, byKind[schemaregistry.TreeViolationDanglingParent])
	require.NotEmpty(t, byKind[schemaregistry.TreeViolationCycle])

	for _, violation := range violations {
		require.False(t, strings.TrimSpace(violation.Detail) == "",
			"every violation carries a sentence naming the offender")
	}
	require.Equal(t, "Thing", byKind[schemaregistry.TreeViolationRootParented][0].Type)
	require.Equal(t, "Baz", byKind[schemaregistry.TreeViolationDanglingParent][0].Type)
	require.Equal(t, "Nope", byKind[schemaregistry.TreeViolationDanglingParent][0].Parent)

	// The check must not write: the rows are exactly as seeded.
	require.Equal(t, "Foo", parentOfType(t, ctx, db, projectID, "Thing"))
	require.Empty(t, parentOfType(t, ctx, db, projectID, "Foo"))
}
