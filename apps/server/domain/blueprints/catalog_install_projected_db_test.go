package blueprints

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
)

// packTypeNames reads the object-type names a stored pack declares.
func packTypeNames(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var defs []struct {
		Name string `json:"name"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))
	names := make([]string, 0, len(defs))
	for _, d := range defs {
		names = append(names, d.Name)
	}
	return names
}

// requireNoOverlap asserts the invariant a reader checks first: the same name
// cannot be reported as both removed and projected. Under replace the two lists
// come from different derivations (planCatalogUnion's drop set vs the closure),
// so a missing installed subtraction shows up here as well as in the values.
func requireNoOverlap(t *testing.T, removed, projected []string) {
	t.Helper()
	for _, name := range projected {
		require.NotContains(t, removed, name,
			"%q is reported as both removed and projected", name)
	}
}

// liveRowIdentity reads a type's live registry row so a test can prove the
// install did not re-materialise it: the same row id and created_at mean the
// declaration was left alone.
type liveRowIdentity struct {
	ID        string    `bun:"id"`
	CreatedAt time.Time `bun:"created_at"`
}

func requireLiveRowIdentity(t *testing.T, ctx context.Context, db *bun.DB, projectID, name string) liveRowIdentity {
	t.Helper()
	var row liveRowIdentity
	require.NoError(t, db.NewRaw(`
		SELECT id, created_at FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
	`, projectID, name).Scan(ctx, &row), "%q has no live registry row", name)
	return row
}

// requireOwnedRows is the load-bearing assertion for both reported slices: a
// name is reported only when this install left a live registry row for it, owned
// by the installed pack. A report that names a type with no row (round one's
// skipped ancestor, round two's implicit root) fails here in one probe. It
// cannot prove "newly written" — a pre-existing row satisfies it — which is what
// the replace tests' id/created_at snapshot is for.
func requireOwnedRows(t *testing.T, ctx context.Context, db *bun.DB, projectID, packName string, names []string) {
	t.Helper()
	for _, name := range names {
		var owner string
		require.NoError(t, db.NewRaw(`
			SELECT COALESCE(gs.name, '') FROM kb.project_object_schema_registry por
			LEFT JOIN kb.graph_schemas gs ON gs.id = por.schema_id
			WHERE por.project_id = ? AND lower(por.type_name) = lower(?)
			  AND por.superseded_at IS NULL
		`, projectID, name).Scan(ctx, &owner),
			"%q is reported but has no live registry row", name)
		require.Equal(t, packName, owner,
			"%q is reported but its live row is not owned by %q", name, packName)
	}
}

// TestInstallCatalogReportsProjectedAncestors is the end-to-end seam the
// ancestor closure (#1433) and the reserved root (#1515) moved: the pack
// declares the requested type and its ancestors below the root, so the install
// reports Movie as requested and CreativeWork as the one ancestor it newly
// materialised. The root has no row, so it appears in neither list, and every
// reported name has a live row owned by the catalog pack.
func TestInstallCatalogReportsProjectedAncestors(t *testing.T) {
	db := connectTestDB(t)
	svc, _, schemasRepo := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)

	require.Equal(t, []string{"Movie"}, res.Types,
		"the caller asked for Movie; its ancestors are not requested types")
	require.Equal(t, []string{"CreativeWork"}, res.ProjectedTypes,
		"the one ancestor below the reserved root that this install materialised")

	// The load-bearing invariant: every reported name has a live row owned by
	// the installed pack. This is the probe that caught #1515 (types named a
	// root with no row) and round one's skipped ancestor.
	requireOwnedRows(t, ctx, db, projectID, "schemaorg-catalog", res.Types)
	requireOwnedRows(t, ctx, db, projectID, "schemaorg-catalog", res.ProjectedTypes)

	// The pack really declares the type and its ancestors, minus the root, so
	// the reported projected type is what the install wrote, not a report-only
	// claim.
	pack, err := schemasRepo.GetProjectPackByNameVersion(ctx, projectID, "schemaorg-catalog", "1.0.0")
	require.NoError(t, err)
	require.ElementsMatch(t,
		[]string{"CreativeWork", "Movie"},
		packTypeNames(t, pack.ObjectTypeSchemas),
		"the pack declares the requested type and its ancestor below the reserved root")

	// The reserved root is implicit: no row, hence nothing to report.
	var rootRows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
	`, projectID, catalog.RootTypeName).Scan(ctx, &rootRows))
	require.Zero(t, rootRows, "no reported name may be a row-less reserved root")

	// The endpoint gate did not widen: the deferred set is the projection's,
	// unchanged by projecting the ancestors.
	cat, err := catalog.Load()
	require.NoError(t, err)
	require.Len(t, res.Deferred, len(catalog.Project(cat, []string{"Movie"}).Deferred))
	require.NotEmpty(t, res.Deferred)
}

// TestInstallCatalogReinstallProjectsNothing pins the other half of
// "projectedTypes are the types this install newly wrote a row for": a second
// additive install of the same type materialises nothing, so the field is empty
// even though the projection still names the ancestor.
func TestInstallCatalogReinstallProjectsNothing(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	_, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)

	require.Empty(t, res.ProjectedTypes,
		"CreativeWork was already held by the catalog pack, so this install wrote no ancestor row")
	require.Equal(t, []string{"CreativeWork", "Movie"}, res.Types,
		"requested ∪ already-held")
	requireOwnedRows(t, ctx, db, projectID, "schemaorg-catalog", res.Types)
}

// TestInstallCatalogReplaceDoesNotReportAHeldAncestor is the replace-mode half of
// "projectedTypes are the types this install newly wrote a row for". A replace
// union is the request alone, so the held ancestor CreativeWork enters the
// projection's added set; its registry row is untouched, so it was not
// materialised and must not be reported. The row's id and created_at prove it:
// same row before and after.
func TestInstallCatalogReplaceDoesNotReportAHeldAncestor(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	_, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)
	before := requireLiveRowIdentity(t, ctx, db, projectID, "CreativeWork")

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, true, nil)
	require.NoError(t, err)

	require.Equal(t, []string{"Movie"}, res.Types,
		"replace makes the request authoritative: the held ancestor is not a requested type")
	require.Empty(t, res.ProjectedTypes,
		"CreativeWork's row pre-existed, so this install materialised nothing")
	requireNoOverlap(t, res.Removed, res.ProjectedTypes)

	after := requireLiveRowIdentity(t, ctx, db, projectID, "CreativeWork")
	require.Equal(t, before.ID, after.ID,
		"the ancestor's row is the same row, not a re-materialised one")
	require.True(t, before.CreatedAt.Equal(after.CreatedAt),
		"the ancestor's row was not rewritten (created_at %v → %v)", before.CreatedAt, after.CreatedAt)

	requireOwnedRows(t, ctx, db, projectID, "schemaorg-catalog", res.Types)
}

// TestInstallCatalogReplaceProjectsNothingWhenAnAncestorIsDropped is the second
// measured replace case: install {"Movie","Person"}, then replace {"Movie"}. The
// closure still adds CreativeWork, whose row pre-existed, and Person is dropped;
// nothing is newly materialised, and no name is both removed and projected.
func TestInstallCatalogReplaceProjectsNothingWhenAnAncestorIsDropped(t *testing.T) {
	db := connectTestDB(t)
	svc, _, schemasRepo := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	_, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie", "Person"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)
	before := requireLiveRowIdentity(t, ctx, db, projectID, "CreativeWork")

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, true, nil)
	require.NoError(t, err)

	require.Equal(t, []string{"Movie"}, res.Types)
	require.Empty(t, res.ProjectedTypes,
		"the ancestor was already held; dropping Person materialised nothing")
	requireNoOverlap(t, res.Removed, res.ProjectedTypes)
	require.ElementsMatch(t, []string{"Person"}, res.Removed,
		"only Person is genuinely dropped; CreativeWork survives as Movie's ancestor")
	require.NotContains(t, res.Removed, "CreativeWork",
		"the new pack still declares CreativeWork for Movie, so it is not removed")

	after := requireLiveRowIdentity(t, ctx, db, projectID, "CreativeWork")
	require.Equal(t, before.ID, after.ID)
	require.True(t, before.CreatedAt.Equal(after.CreatedAt))

	// The two lists agree: the pack really declares CreativeWork, which is why
	// it cannot honestly be reported as removed. Asserting the declaration keeps
	// this from passing on a string that merely happens to be absent.
	pack, err := schemasRepo.GetProjectPackByNameVersion(ctx, projectID, "schemaorg-catalog", "1.0.0")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"CreativeWork", "Movie"}, packTypeNames(t, pack.ObjectTypeSchemas))
	require.NotContains(t, res.Removed, "Movie", "Movie is still requested and declared")
}

// TestInstallCatalogReplaceKeepsAProjectedAncestorOutOfRemoved is the defect
// object-type-hierarchy task 4.4 names, measured directly: install {"Movie"},
// then a replace install of {"Movie","Person"}. planCatalogUnion's raw drop set
// is [CreativeWork] (it was installed and is not in the request), but the new
// pack declares CreativeWork for Movie, so the install removes nothing at all.
// The pack assertion is what makes that a proof rather than an absent string.
func TestInstallCatalogReplaceKeepsAProjectedAncestorOutOfRemoved(t *testing.T) {
	db := connectTestDB(t)
	svc, _, schemasRepo := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	_, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie", "Person"}, CatalogPackOptions{}, true, nil)
	require.NoError(t, err)

	require.Empty(t, res.Removed,
		"nothing installed was dropped: Movie and Person are requested, CreativeWork is re-declared for Movie")
	require.ElementsMatch(t, []string{"Movie", "Person"}, res.Types)
	require.Empty(t, res.ProjectedTypes,
		"both ancestors were already held; the replace materialised nothing")

	pack, err := schemasRepo.GetProjectPackByNameVersion(ctx, projectID, "schemaorg-catalog", "1.0.0")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"CreativeWork", "Movie", "Person"}, packTypeNames(t, pack.ObjectTypeSchemas),
		"the pack still declares CreativeWork, so reporting it as removed would be false")
	requireOwnedRows(t, ctx, db, projectID, "schemaorg-catalog", res.Types)
}

// TestInstallCatalogReplaceReportsAGenuinelyDroppedAncestor is the other side of
// the subtraction: dropping the only requested type below an ancestor really
// does remove that ancestor, so it must still be reported. Install
// {"Movie","Person"} then replace {"Person"}: Movie is dropped, and CreativeWork
// — which only Movie needed — goes with it. A fix that subtracts everything in
// the projection would silently lose CreativeWork here.
func TestInstallCatalogReplaceReportsAGenuinelyDroppedAncestor(t *testing.T) {
	db := connectTestDB(t)
	svc, _, schemasRepo := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	_, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie", "Person"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Person"}, CatalogPackOptions{}, true, nil)
	require.NoError(t, err)

	require.Equal(t, []string{"Person"}, res.Types)
	require.ElementsMatch(t, []string{"Movie", "CreativeWork"}, res.Removed,
		"Movie is dropped and CreativeWork was only there for it, so both stop being declared")
	require.Empty(t, res.ProjectedTypes,
		"Person's only ancestor is the reserved root, and Person was already held; nothing was materialised")
	requireNoOverlap(t, res.Removed, res.ProjectedTypes)

	pack, err := schemasRepo.GetProjectPackByNameVersion(ctx, projectID, "schemaorg-catalog", "1.0.0")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"Person"}, packTypeNames(t, pack.ObjectTypeSchemas),
		"the new pack declares Person alone, so exactly Movie and CreativeWork were removed")
	requireOwnedRows(t, ctx, db, projectID, "schemaorg-catalog", res.Types)
}

// TestInstallCatalogReportsAnOwnedAncestorAsRefused covers the skipped refusal:
// when another pack already owns a name in the closure the registry skips the
// definition write, so this install writes no definition for it and it is
// reported under Refused, never under Types or ProjectedTypes. Here the project
// holds CreativeWork from a project-authored pack and installs Movie.
//
// The skip does move the registry row's owner, and that is intended (#1589,
// #1598): the catalog pack is the newest assignment, so the last-wins read paths
// resolve CreativeWork from the catalogue's declaration. The registry must name
// the pack whose declaration is in force, so a same-scope skip re-points
// schema_id at the incoming pack and records the handover in the type's version
// history. Only a cross-scope fork keeps its owner without an explicit merge
// (#338) — both packs here are project-scoped, so the handover applies. The
// ShadowedTypes[].RegistryOwnerMoved flag that this report does not carry is
// pinned in domain/schemas (type_registry_precedence_db_test.go); the
// assertions below prove the same handover at the registry row.
func TestInstallCatalogReportsAnOwnedAncestorAsRefused(t *testing.T) {
	db := connectTestDB(t)
	svc, schemasSvc, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	otherPack := seedRegisteredPack(t, ctx, schemasSvc, projectID, "other-pack", []map[string]any{{
		"name":       "CreativeWork",
		"properties": map[string]any{"name": map[string]any{"type": "string"}},
	}})

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)

	require.Equal(t, []string{"Movie"}, res.Types,
		"CreativeWork's definition write is skipped by the registry, so it is not an installed type")
	require.Empty(t, res.ProjectedTypes,
		"the skipped ancestor has no row from this install, so it was not materialised")
	require.Equal(t, []string{"CreativeWork"}, res.Refused,
		"the skipped ancestor is reported so the caller can see why it is absent from Types")

	requireOwnedRows(t, ctx, db, projectID, "schemaorg-catalog", res.Types)

	// The registry now names the owner of the definition in force: the catalogue
	// assigned last, so its CreativeWork declaration is what the read paths
	// resolve (#1589), not the pack whose definition it superseded.
	var row struct {
		SchemaID   *string         `bun:"schema_id"`
		JSONSchema json.RawMessage `bun:"json_schema"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT por.schema_id, por.json_schema
		FROM kb.project_object_schema_registry por
		WHERE por.project_id = ? AND lower(por.type_name) = lower('CreativeWork')
		  AND por.superseded_at IS NULL
	`, projectID).Scan(ctx, &row))
	require.NotNil(t, row.SchemaID)
	require.Equal(t, res.PackID, *row.SchemaID,
		"the registry must name the pack whose declaration the read paths resolve")

	// ... but the definition write was skipped: the row keeps other-pack's
	// declaration (only `name`), not the catalogue's (which also declares
	// headline, description and url).
	var stored map[string]any
	require.NoError(t, json.Unmarshal(row.JSONSchema, &stored))
	props, ok := stored["properties"].(map[string]any)
	require.True(t, ok, "stored definition has no properties: %v", stored)
	require.Contains(t, props, "name")
	require.NotContains(t, props, "headline",
		"a skip writes no definition: the row keeps the previous owner's declaration")

	// The handover is recorded in the type's version history, so the previous
	// owner is not lost: the older version keeps other-pack's schema_id and the
	// newest names the catalogue pack.
	var versions []struct {
		SchemaVersion int     `bun:"schema_version"`
		SchemaID      *string `bun:"schema_id"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT v.schema_version, v.schema_id
		FROM kb.project_object_schema_registry_versions v
		JOIN kb.project_object_schema_registry r ON r.id = v.registry_id
		WHERE r.project_id = ? AND lower(r.type_name) = 'creativework'
		ORDER BY v.schema_version
	`, projectID).Scan(ctx, &versions))
	require.GreaterOrEqual(t, len(versions), 2,
		"the same-scope handover must add a version row")
	require.NotNil(t, versions[0].SchemaID)
	require.Equal(t, otherPack.ID, *versions[0].SchemaID,
		"the previous version keeps the previous owner")
	require.NotNil(t, versions[len(versions)-1].SchemaID)
	require.Equal(t, res.PackID, *versions[len(versions)-1].SchemaID,
		"the newest version names the new owner")
}

// TestInstallCatalogReportsARetiredRequestedType covers the retired refusal: a
// declaration the project retired is left retired by the registry (no live row
// is written), so the install must not report it as installed even though the
// caller requested it and the pack still declares it. The rest of the request
// still installs, and the retired name is reported under Refused instead of
// being silently subtracted from Types — the reporting gap task 4.9 left on the
// retired path. CreativeWork was held from the earlier install, so it is
// reported as a type, not as projected; Person is newly requested.
func TestInstallCatalogReportsARetiredRequestedType(t *testing.T) {
	db := connectTestDB(t)
	svc, _, schemasRepo := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	_, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)

	catalogue, err := schemaregistry.NewShippedCatalogue()
	require.NoError(t, err)
	_, err = schemaregistry.NewRepository(db, catalogue).RetireType(ctx, projectID, "Movie")
	require.NoError(t, err)

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie", "Person"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"CreativeWork", "Person"}, res.Types,
		"the legitimate requested type still installs; the refused (retired) Movie is not reported as installed")
	require.NotContains(t, res.Types, "Movie")
	require.Contains(t, res.Refused, "Movie",
		"the retired requested name is reported so the caller can see why it is absent from Types")
	require.NotContains(t, res.Unknown, "Movie",
		"a catalogue type the project retired is not an unknown catalogue name")
	require.Empty(t, res.ProjectedTypes,
		"CreativeWork was already held, so this reconcile materialised nothing")

	requireOwnedRows(t, ctx, db, projectID, "schemaorg-catalog", res.Types)

	// The retirement survived the re-install: no live row for Movie.
	var live int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = lower('Movie') AND superseded_at IS NULL
	`, projectID).Scan(ctx, &live))
	require.Zero(t, live, "a re-install must not resurrect a retired type")

	// The pack still declares the chain (retirement is registry state, not a
	// pack edit), so the refusal is not hiding a silent pack change.
	pack, err := schemasRepo.GetProjectPackByNameVersion(ctx, projectID, "schemaorg-catalog", "1.0.0")
	require.NoError(t, err)
	require.ElementsMatch(t,
		[]string{"CreativeWork", "Movie", "Person"},
		packTypeNames(t, pack.ObjectTypeSchemas))
}
