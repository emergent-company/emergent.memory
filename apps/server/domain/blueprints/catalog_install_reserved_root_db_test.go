package blueprints

// Task 4.9 of object-type-hierarchy: the reserved root is refused as a requested
// install name wherever it appears in the caller's set, not only when it is the
// only name, and the set the install derives is exempt (design D3).
//
// The rule is one sentence: refuse iff the caller's names contain the root,
// never because the projection or the project's installed set contains it. That
// is what makes all four cases in this file agree — {"Thing"} and
// {"Thing","Movie"} are the same refusal with the same explanation, a re-install
// on a project still carrying the pre-#1515 root row is not refused, and a
// client that echoes that installed set back as a replace request names the root
// itself and is refused like any caller. Converting the stale project is the
// reconciliation pass's backfill (object-type-hierarchy task 2.14), which removes
// both the row and the stored pack declaration; none of the install-path tests
// here run that pass, so they pin the install's behaviour on a project that still
// holds the stale state.

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemas"
)

// staleRootPackName is the pack name a catalogue install uses when the caller
// names none, so the pre-#1515 fixture is the pack the install itself would
// reconcile.
const staleRootPackName = "schemaorg-catalog"

// seedPreReservedRootCatalogueProject writes the shape a catalogue install
// produced between #1433 and #1515 for {"Movie"}: a stored catalogue pack whose
// JSON declares the root beside the types below it, plus the root registry row
// the install materialised, owned by that pack. Both places are written because
// the install reads the pack (the compiled view) and the row outlives the pack
// on the registry-backed reads; the reconciliation pass's backfill removes both
// (task 2.14).
//
// The pack is inserted directly: CreatePack refuses a pack that declares the
// root (schemas/reserved_root_declaration.go), which is the write guard #1528
// added, and this fixture predates it by construction.
func seedPreReservedRootCatalogueProject(t *testing.T, ctx context.Context, db *bun.DB, projectID string) *schemas.GraphMemorySchema {
	t.Helper()
	now := time.Now()
	pack := &schemas.GraphMemorySchema{
		ID:        uuid.NewString(),
		Name:      staleRootPackName,
		Version:   "1.0.0",
		ProjectID: &projectID,
		ObjectTypeSchemas: json.RawMessage(`[
			{"name":"Thing","properties":{}},
			{"name":"CreativeWork","parent":"Thing","properties":{}},
			{"name":"Movie","parent":"CreativeWork","properties":{}}
		]`),
		RelationshipTypeSchemas: json.RawMessage(`[]`),
		UIConfigs:               json.RawMessage(`{}`),
		ExtractionPrompts:       json.RawMessage(`{}`),
		PublishedAt:             &now,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	_, err := db.NewInsert().Model(pack).Exec(ctx)
	require.NoError(t, err, "seed the pre-#1515 catalogue pack")
	_, err = db.NewInsert().Model(&schemas.ProjectMemorySchema{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		SchemaID:    pack.ID,
		Active:      true,
		InstalledAt: now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}).Exec(ctx)
	require.NoError(t, err, "assign the pre-#1515 catalogue pack")
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, schema_id, json_schema,
			 parent_type, projected, enabled)
		VALUES (?, ?, 'template', 1, ?, ?, NULL, false, true)
	`, projectID, catalog.RootTypeName, pack.ID, `{"type":"object","properties":{}}`).Exec(ctx)
	require.NoError(t, err, "seed the pre-#1515 root registry row")
	return pack
}

// liveRegistryTypeNames reads the project's live registry rows, ordered.
func liveRegistryTypeNames(t *testing.T, ctx context.Context, db *bun.DB, projectID string) []string {
	t.Helper()
	var names []string
	require.NoError(t, db.NewRaw(`
		SELECT type_name FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
		ORDER BY type_name
	`, projectID).Scan(ctx, &names))
	return names
}

// countProjectPacks counts the project-scoped packs a refused install must not
// create.
func countProjectPacks(t *testing.T, ctx context.Context, db *bun.DB, projectID string) int {
	t.Helper()
	var n int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_schemas WHERE project_id = ?
	`, projectID).Scan(ctx, &n))
	return n
}

// TestInstallCatalogRefusesTheReservedRootWhereverItAppears is the task's first
// clause. {"Thing"} and {"Thing","Movie"} are one refusal with one explanation —
// the messages are compared byte for byte, not by a substring — and the request
// that names the root beside a real type installs nothing, so Movie is not
// silently dropped from `types`: there is no successful response to drop it
// from. The third shape (root beside an unknown name) is the same refusal, which
// shows the check is about the caller's names and not about what the catalog
// knows.
func TestInstallCatalogRefusesTheReservedRootWhereverItAppears(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	requests := [][]string{
		{catalog.RootTypeName},
		{catalog.RootTypeName, "Movie"},
		{"Movie", catalog.RootTypeName},
		{catalog.RootTypeName, "NotACatalogType"},
	}

	var first string
	for _, requested := range requests {
		_, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), requested, CatalogPackOptions{}, false, nil)
		require.Error(t, err, "request %v must be refused", requested)
		assertAppErrorCode(t, err, "bad_request")

		msg := err.Error()
		for _, want := range []string{
			"requested types name the reserved root",
			`"Thing"`,
			"implicit",
			"cannot be installed",
			"refused as a whole",
		} {
			require.Contains(t, msg, want, "refusal for %v", requested)
		}
		if first == "" {
			first = msg
			continue
		}
		require.Equal(t, first, msg,
			"every request that names the root gets one explanation; %v differed", requested)
	}

	// Nothing was written: no registry row (so Movie was not installed behind a
	// successful-looking report) and no pack.
	require.Empty(t, liveRegistryTypeNames(t, ctx, db, projectID),
		"a refused request installs no type")
	require.Zero(t, countProjectPacks(t, ctx, db, projectID),
		"a refused request creates no catalogue pack")
}

// TestInstallCatalogRefusesACaseVariantOfTheReservedRoot pins the refusal as a
// folded match, not a spelling match. Every gate that refuses the root in a type
// declaration folds — a create (schemas.ValidateCreateTypeName, since #1558), a
// pack declaration (reservedRootDeclarationProblems) and a pack install
// (refuseReservedRootInstall) — so this path agrees with them rather than being
// wider. Two matchers stay exact on purpose, and neither is a type-declaration
// gate: the reconciler matches a stored row's spelling, so a pre-#1558 row spelled
// `THING` is an ordinary type; and an agent's `objectTypes` allowlist accepts a
// case variant, because there it may name a live project type adopted by the
// root.
//
// On the install path a case variant can only mean the root (which must be
// refused) or a name the catalogue does not declare (which the projection would
// report under `unknown` and install nothing for), so refusing it loses nothing
// installable — and it is better than answering a caller who meant the root with
// "unknown type". This is an install-path decision only; how the registry spells
// the root is unchanged.
func TestInstallCatalogRefusesACaseVariantOfTheReservedRoot(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	for _, requested := range [][]string{
		{"THING"},
		{"thing", "Movie"},
		{" Thing "},
	} {
		_, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), requested, CatalogPackOptions{}, false, nil)
		require.Error(t, err, "request %v names the root", requested)
		require.Contains(t, err.Error(), "reserved root")
	}
	require.Empty(t, liveRegistryTypeNames(t, ctx, db, projectID))
}

// TestInstallCatalogReinstallsOnAStaleRootProject is the exemption the task
// requires: the refusal reads the caller's names, not the set the install
// derives, so a project that still carries the pre-#1515 root row and the root
// declaration in its stored pack re-installs normally.
//
// The fixture matters. An additive install passes installed ∪ requested to the
// projection, so the derived set contains Thing — a check that read the union
// instead of the request would refuse this install. The install must also leave
// the stale row alone while refreshing the stored declaration it rewrites: the
// row's convergence belongs to the reconciliation pass's backfill (task 2.14),
// which this test does not run.
func TestInstallCatalogReinstallsOnAStaleRootProject(t *testing.T) {
	db := connectTestDB(t)
	svc, _, schemasRepo := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)
	seedPreReservedRootCatalogueProject(t, ctx, db, projectID)

	require.Contains(t, liveRegistryTypeNames(t, ctx, db, projectID), catalog.RootTypeName,
		"the fixture copies the stale row the exemption is about")

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err, "a re-install on a stale-root project must not be refused")

	require.ElementsMatch(t, []string{"CreativeWork", "Movie"}, res.Types,
		"the root is derived here, not requested, so it is reported under neither list")
	require.NotContains(t, res.Types, catalog.RootTypeName)
	require.Empty(t, res.ProjectedTypes, "both types were already held")

	// The stored pack no longer declares the root: the install rewrote it from a
	// projection that never declares the root. This is the half a normal
	// re-install fixes on its own.
	pack, err := schemasRepo.GetProjectPackByNameVersion(ctx, projectID, staleRootPackName, "1.0.0")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"CreativeWork", "Movie"}, packTypeNames(t, pack.ObjectTypeSchemas),
		"the re-install refreshes the stored declaration and drops the stale root")

	// The stale row is not this path's to remove (the reconciliation pass's
	// backfill is, task 2.14), and a caller that names the root is still refused
	// even though the project holds it.
	require.Contains(t, liveRegistryTypeNames(t, ctx, db, projectID), catalog.RootTypeName,
		"an install converges the stored declaration, not the registry row")
	_, err = svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{catalog.RootTypeName, "Movie"}, CatalogPackOptions{}, false, nil)
	require.Error(t, err, "the exemption is the derived set, never a name the caller supplied")
	require.Contains(t, err.Error(), "reserved root")
}

// TestInstallCatalogRefusesAnEchoedInstalledSetWithTheReservedRoot is the echo
// case the task calls out. A client that reads its installed set (which on a
// stale-root project contains Thing) and sends it back as a replace request
// names the root itself, so it is refused like any caller. That is deliberate:
// the reconciliation pass's backfill (task 2.14) is what makes the echo stoppable
// without lying, because it clears both the row and the stored declaration the
// client is echoing — but it runs on the project's next reconciliation, not in
// this install path.
//
// The echoed set is read from a registry-backed list, not from the compiled
// view: #1571 (fixing #1570) filters the reserved root out of
// GetCompiledTypesByProject, so the compiled view no longer offers it at all.
// The stale row is still visible wherever the registry is enumerated —
// schemaregistry list/get, discovery's existing-type list, the MCP type lists —
// and that is where a client assembles an "installed set" from today. Those are
// the surfaces the backfill converges, so this fixture only holds while the pass
// has not run: the day the project is reconciled, liveRegistryTypeNames stops
// naming the root and this test's fixture assertion fails loudly.
func TestInstallCatalogRefusesAnEchoedInstalledSetWithTheReservedRoot(t *testing.T) {
	db := connectTestDB(t)
	svc, _, schemasRepo := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)
	seedPreReservedRootCatalogueProject(t, ctx, db, projectID)

	echoed := liveRegistryTypeNames(t, ctx, db, projectID)
	require.Contains(t, echoed, catalog.RootTypeName,
		"the stale project's registry lists the root, which is what a client echoes back")

	_, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), echoed, CatalogPackOptions{}, true, nil)
	require.Error(t, err, "an echoed installed set names the root and is refused")
	require.Contains(t, err.Error(), "reserved root")

	// Same explanation as a plain request: the message is about the caller's
	// names, not about the project's state.
	_, plainErr := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{catalog.RootTypeName, "Movie"}, CatalogPackOptions{}, true, nil)
	require.Error(t, plainErr)
	require.Equal(t, plainErr.Error(), err.Error())

	// Nothing was written: the pack still declares the root and the row is
	// still there, so the echoed name is visible until the project reaches the
	// reconciliation pass that converges it.
	pack, packErr := schemasRepo.GetProjectPackByNameVersion(ctx, projectID, staleRootPackName, "1.0.0")
	require.NoError(t, packErr)
	require.Contains(t, packTypeNames(t, pack.ObjectTypeSchemas), catalog.RootTypeName,
		"a refused replace rewrites no pack declaration")
	require.Contains(t, liveRegistryTypeNames(t, ctx, db, projectID), catalog.RootTypeName,
		"a refused replace removes no registry row")
}

// TestInstallCatalogInstallsAPositiveRequest pins that the refusal changed
// nothing for a caller that does not name the root: {"Movie"} still installs
// Movie and projects its ancestor below the root.
func TestInstallCatalogInstallsAPositiveRequest(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"Movie"}, res.Types)
	require.Equal(t, []string{"CreativeWork"}, res.ProjectedTypes)
	require.ElementsMatch(t, []string{"CreativeWork", "Movie"}, liveRegistryTypeNames(t, ctx, db, projectID))
}

// TestInstallCatalogStillReportsAnUnknownName pins the reporting path the
// reserved-root refusal sits beside: a requested name the catalog does not know
// is reported under Unknown rather than dropped, and the known names still
// install. So a refused mixed request names what to remove instead of silently
// dropping it, and the pre-existing unknown report is unchanged.
//
// This is not a general "no requested name is ever dropped": a requested name
// the project has RETIRED is subtracted from Types and reported under Refused
// (#1559), not under Unknown, so the two refusals stay distinguishable. Task 4.9
// guarantees the reserved root, not every name.
func TestInstallCatalogStillReportsAnUnknownName(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	res, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(),
		[]string{"Movie", "NotACatalogType"}, CatalogPackOptions{}, false, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"Movie"}, res.Types)
	require.Equal(t, []string{"NotACatalogType"}, res.Unknown,
		"an unknown requested name is reported, never silently dropped")
	require.True(t, slices.Contains(liveRegistryTypeNames(t, ctx, db, projectID), "Movie"))
}

// TestInstallCatalogReservedRootInExtend pins the extend decision: naming the
// root in extend is already covered, by two different refusals and no third
// mechanism. Alone, extend may only name a requested type, so the root is
// refused by catalogExtendUnknown ("extend names types that were not
// requested"). Beside the root in the request it is the request's own refusal,
// which runs first.
func TestInstallCatalogReservedRootInExtend(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	_, err := svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{"Movie"},
		CatalogPackOptions{}, false, []string{catalog.RootTypeName})
	require.Error(t, err, "extend naming the root alone is refused")
	require.Contains(t, err.Error(), "extend names types that were not requested")
	require.Contains(t, err.Error(), catalog.RootTypeName)
	require.Empty(t, liveRegistryTypeNames(t, ctx, db, projectID),
		"the refused request wrote nothing")

	_, err = svc.InstallCatalog(ctx, projectID, uuid.NewString(), []string{catalog.RootTypeName, "Movie"},
		CatalogPackOptions{}, false, []string{catalog.RootTypeName})
	require.Error(t, err)
	require.Contains(t, err.Error(), "requested types name the reserved root",
		"the requested-name refusal runs before the extend checks")
	require.Empty(t, liveRegistryTypeNames(t, ctx, db, projectID))
}
