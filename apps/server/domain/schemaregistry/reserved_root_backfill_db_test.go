package schemaregistry_test

// Tests for the task 2.14 backfill: a project a catalogue install touched
// between #1433 and #1515 keeps two halves of one state — the stored pack still
// declares the reserved root, and the install materialised a registry row from
// that declaration. Both must go, through the ordinary pack update, and the ids
// must be reported. The shape seeded here is the one
// blueprints.seedPreReservedRootCatalogueProject writes and the one
// schemas.planTypeActions leaves behind (`source = 'template'`,
// `projected = false`, no parent, owned by the pack).

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/discoveryjobs"
	"github.com/emergent-company/emergent.memory/domain/extraction"
	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/domain/schemas"
)

const legacyCatalogueRootPackName = "schemaorg-catalog"

// seedLegacyCatalogueRootInstall seeds the pre-#1515 install shape — the pack with
// the reserved root declared beside two catalogue types, assigned to the
// project, and one registry row per declaration — and returns the pack id.
func seedLegacyCatalogueRootInstall(t *testing.T, ctx context.Context, db bun.IDB, projectID string) string {
	t.Helper()
	now := time.Now().Add(-time.Hour)
	pack := &schemas.GraphMemorySchema{
		ID:        uuid.NewString(),
		Name:      legacyCatalogueRootPackName,
		Version:   "1.0.0",
		ProjectID: &projectID,
		ObjectTypeSchemas: json.RawMessage(`[
			{"name":"Thing","properties":{}},
			{"name":"CreativeWork","parent":"Thing","properties":{}},
			{"name":"Movie","parent":"CreativeWork","properties":{}}
		]`),
		RelationshipTypeSchemas: json.RawMessage(`[]`),
		UIConfigs:               json.RawMessage(`{"Movie":{"icon":"film"}}`),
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

	// The root row exactly as the install writer leaves it, then the two
	// catalogue types it wrote beside it.
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, schema_id, json_schema,
			 parent_type, projected, enabled)
		VALUES (?, ?, 'template', 1, ?, ?, NULL, false, true)
	`, projectID, catalog.RootTypeName, pack.ID, `{"type":"object","properties":{}}`).Exec(ctx)
	require.NoError(t, err, "seed the pre-#1515 root registry row")

	for name, parent := range map[string]any{"CreativeWork": catalog.RootTypeName, "Movie": "CreativeWork"} {
		_, err = db.NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_version, schema_id, json_schema,
				 parent_type, projected, enabled)
			VALUES (?, ?, 'template', 1, ?, ?, ?, false, true)
		`, projectID, name, pack.ID, `{"type":"object"}`, parent).Exec(ctx)
		require.NoError(t, err, "seed installed type %q", name)
	}
	return pack.ID
}

// liveRegistryRowIDs reads the project's live registry ids keyed by type name.
func liveRegistryRowIDs(t *testing.T, ctx context.Context, db bun.IDB, projectID string) map[string]string {
	t.Helper()
	var rows []struct {
		ID       string `bun:"id"`
		TypeName string `bun:"type_name"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT id, type_name
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
	`, projectID).Scan(ctx, &rows))
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.TypeName] = row.ID
	}
	return out
}

type storedPack struct {
	Description             *string         `bun:"description"`
	ObjectTypeSchemas       json.RawMessage `bun:"object_type_schemas"`
	RelationshipTypeSchemas json.RawMessage `bun:"relationship_type_schemas"`
	UIConfigs               json.RawMessage `bun:"ui_configs"`
	Checksum                *string         `bun:"checksum"`
	UpdatedAt               time.Time       `bun:"updated_at"`
}

func readStoredPack(t *testing.T, ctx context.Context, db bun.IDB, packID string) storedPack {
	t.Helper()
	var pack storedPack
	require.NoError(t, db.NewRaw(`
		SELECT description, object_type_schemas, relationship_type_schemas, ui_configs, checksum, updated_at
		FROM kb.graph_schemas
		WHERE id = ?
	`, packID).Scan(ctx, &pack))
	return pack
}

func projectSchemaGeneration(t *testing.T, ctx context.Context, db bun.IDB, projectID string) int {
	t.Helper()
	var generation int
	require.NoError(t, db.NewRaw(`
		SELECT schema_generation FROM kb.projects WHERE id = ?
	`, projectID).Scan(ctx, &generation))
	return generation
}

// declaredTypeNames decodes a stored object-type payload in either shape and
// returns its declaration names.
func declaredTypeNames(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	trimmed := string(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var entries map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &entries))
		names := make([]string, 0, len(entries))
		for name := range entries {
			names = append(names, name)
		}
		return names
	}
	var entries []struct {
		Name string `json:"name"`
	}
	require.NoError(t, json.Unmarshal(raw, &entries))
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	return names
}

// TestTreeReconcileConvergesThePreReservedRootInstallArtifact is the task's
// verification: over the exact row+pack shape a #1433–#1515 install produced,
// one reconcile run removes the row, refreshes the stored declaration through
// the ordinary pack update, bumps the generation and removes the root from every
// read — and a second run changes nothing.
func TestTreeReconcileConvergesThePreReservedRootInstallArtifact(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Legacy Catalogue Root")
	packID := seedLegacyCatalogueRootInstall(t, ctx, db, projectID)

	before := readStoredPack(t, ctx, db, packID)
	require.Nil(t, before.Checksum, "the fixture starts with no checksum, so a refresh must compute one")
	beforeGeneration := projectSchemaGeneration(t, ctx, db, projectID)
	beforeRows := liveRegistryRowIDs(t, ctx, db, projectID)
	require.Contains(t, beforeRows, catalog.RootTypeName, "the fixture seeds the synthetic root row")
	rootRowID := beforeRows[catalog.RootTypeName]

	// The compiled read already hides the root (#1571), so this is the state
	// before the backfill: it is asserted after, not relied on before.
	beforeCompiled, err := schemas.NewRepository(db, slog.Default()).GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	result, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)

	// 1. The rows it changed are reported, by id — not a class of project.
	require.Equal(t, []string{rootRowID}, result.ReservedRootRowsRemoved)
	require.Equal(t, []string{packID}, result.ReservedRootPacksRefreshed)
	require.True(t, result.Changed())
	require.Zero(t, result.ParentsRepaired, "the install shape has no parent edge to repair")

	// 2. The row is gone; every other installed type survives untouched.
	afterRows := liveRegistryRowIDs(t, ctx, db, projectID)
	require.NotContains(t, afterRows, catalog.RootTypeName)
	require.Equal(t, beforeRows["CreativeWork"], afterRows["CreativeWork"])
	require.Equal(t, beforeRows["Movie"], afterRows["Movie"])

	// 3. The pack no longer declares the root, and every other declaration is
	// byte-identical: the refresh removed one element and rewrote nothing else.
	after := readStoredPack(t, ctx, db, packID)
	require.NotContains(t, declaredTypeNames(t, after.ObjectTypeSchemas), catalog.RootTypeName)
	require.Equal(t, []string{"CreativeWork", "Movie"}, declaredTypeNames(t, after.ObjectTypeSchemas))
	require.Equal(t, keptDeclarationBytes(t, before.ObjectTypeSchemas),
		keptDeclarationBytes(t, after.ObjectTypeSchemas),
		"the surviving declarations must be written back unchanged")

	// 4. It went through the ordinary UpdatePack path: checksum computed,
	// updated_at moved, and the columns the request carries preserved.
	require.NotNil(t, after.Checksum)
	require.True(t, after.UpdatedAt.After(before.UpdatedAt), "a pack update moves updated_at")
	require.Equal(t, before.Description, after.Description)
	require.JSONEq(t, string(before.RelationshipTypeSchemas), string(after.RelationshipTypeSchemas))
	require.JSONEq(t, string(before.UIConfigs), string(after.UIConfigs))

	// 5. The generation advanced exactly once, so the resolver and compiled
	// caches invalidate.
	require.Equal(t, beforeGeneration+1, projectSchemaGeneration(t, ctx, db, projectID))

	// 6. Every read no longer lists the root: compiled view, registry list and
	// get, extraction allowlist, discovery's existing types.
	compiled, err := schemas.NewRepository(db, slog.Default()).GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)
	require.NotContains(t, objectTypeNames(compiled), catalog.RootTypeName)
	require.NotContains(t, objectTypeNames(beforeCompiled), catalog.RootTypeName,
		"the compiled read already hides the root (#1571); removing it from the registry-backed reads is what this backfill adds")

	registryRepo := schemaregistry.NewRepository(db, shippedCatalogue(t))
	listed, err := registryRepo.GetProjectTypes(ctx, projectID, schemaregistry.ListTypesQuery{Source: "all"})
	require.NoError(t, err)
	for _, entry := range listed {
		require.NotEqual(t, catalog.RootTypeName, entry.Type, "the registry list must not offer the root")
	}
	_, err = registryRepo.GetTypeByName(ctx, projectID, catalog.RootTypeName)
	require.Error(t, err, "the registry get must not resolve the root")

	extractionSchemas, err := extraction.NewMemorySchemaProvider(db, slog.Default()).GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)
	require.NotContains(t, extractionSchemas.ObjectSchemas, catalog.RootTypeName,
		"the extraction allowlist takes pack JSON at face value, so the stored declaration must be gone too")
	require.Contains(t, extractionSchemas.ObjectSchemas, "Movie")

	registered, err := discoveryjobs.NewRepository(db, slog.Default()).RegisteredTypes(ctx, uuid.MustParse(projectID))
	require.NoError(t, err)
	for _, ty := range registered {
		require.NotEqual(t, catalog.RootTypeName, ty.Name, "discovery's existing types must not name the root")
	}

	// 7. A second run is a no-op.
	second, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)
	require.False(t, second.Changed(), "a converged project is idempotent")
	require.Empty(t, second.ReservedRootRowsRemoved)
	require.Empty(t, second.ReservedRootPacksRefreshed)
	require.Equal(t, beforeGeneration+1, projectSchemaGeneration(t, ctx, db, projectID))
	require.Equal(t, after, readStoredPack(t, ctx, db, packID))
}

// keptDeclarationBytes returns the stored bytes of every object-type
// declaration except the reserved root, so a test can compare the declarations a
// refresh had to keep without depending on how the root was removed.
func keptDeclarationBytes(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var entries []json.RawMessage
	require.NoError(t, json.Unmarshal(raw, &entries))
	kept := make([]string, 0, len(entries))
	for _, entry := range entries {
		var declared struct {
			Name string `json:"name"`
		}
		require.NoError(t, json.Unmarshal(entry, &declared))
		if declared.Name == catalog.RootTypeName {
			continue
		}
		kept = append(kept, string(entry))
	}
	return kept
}

func objectTypeNames(compiled *schemas.CompiledTypesResponse) []string {
	names := make([]string, 0, len(compiled.ObjectTypes))
	for _, ty := range compiled.ObjectTypes {
		names = append(names, ty.Name)
	}
	return names
}

// TestTreeReconcileLeavesARootRowThatDidNotComeFromAnInstall pins the predicate
// to the shape, not to the spelling alone: a root row an operator or an older
// write path created is a type the project owns, and a case variant is a
// different type (design D8). Neither is deleted.
func TestTreeReconcileLeavesARootRowThatDidNotComeFromAnInstall(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	customProject := createReconcileProject(t, ctx, db, "Custom Root Row")
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?, ?, 'custom', 1, ?, NULL, false, true)
	`, customProject, catalog.RootTypeName, `{"type":"object","properties":{}}`).Exec(ctx)
	require.NoError(t, err)
	customGeneration := projectSchemaGeneration(t, ctx, db, customProject)

	caseProject := createReconcileProject(t, ctx, db, "Case Variant Root Row")
	seedRegistryRow(t, ctx, db, caseProject, "thing", nil, `{"type":"object"}`)

	for _, projectID := range []string{customProject, caseProject} {
		result, err := reconciler.ReconcileProject(ctx, projectID)
		require.NoError(t, err)
		require.Empty(t, result.ReservedRootRowsRemoved, "a root row that did not come from an install is not this shape")
		require.Empty(t, result.ReservedRootPacksRefreshed)
	}
	require.Contains(t, liveRegistryRowIDs(t, ctx, db, customProject), catalog.RootTypeName,
		"a source='custom' root row belongs to the project")
	require.Contains(t, liveRegistryRowIDs(t, ctx, db, caseProject), "thing",
		"a case variant of the root is a project type, not the synthetic row")
	require.Equal(t, customGeneration, projectSchemaGeneration(t, ctx, db, customProject),
		"no backfill ran, so no generation was bumped")
}

// TestTreeReconcileRemovesTheRowWhenThePackIsAlreadyClean covers the partial run:
// the durable marker is the row (it is written last), so a run that refreshed the
// pack and then died must still remove the row on the next pass, and must not
// rewrite the pack a second time.
func TestTreeReconcileRemovesTheRowWhenThePackIsAlreadyClean(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Half Converged Catalogue Root")

	now := time.Now().Add(-time.Hour)
	pack := &schemas.GraphMemorySchema{
		ID:                      uuid.NewString(),
		Name:                    legacyCatalogueRootPackName,
		Version:                 "1.0.1",
		ProjectID:               &projectID,
		ObjectTypeSchemas:       json.RawMessage(`[{"name":"Movie","properties":{}}]`),
		RelationshipTypeSchemas: json.RawMessage(`[]`),
		UIConfigs:               json.RawMessage(`{}`),
		ExtractionPrompts:       json.RawMessage(`{}`),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	_, err := db.NewInsert().Model(pack).Exec(ctx)
	require.NoError(t, err)
	rowID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(id, project_id, type_name, source, schema_version, schema_id, json_schema,
			 parent_type, projected, enabled)
		VALUES (?, ?, ?, 'template', 1, ?, ?, NULL, false, true)
	`, rowID, projectID, catalog.RootTypeName, pack.ID, `{"type":"object","properties":{}}`).Exec(ctx)
	require.NoError(t, err)
	beforePack := readStoredPack(t, ctx, db, pack.ID)

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)
	result, err := reconciler.ReconcileProject(ctx, projectID)
	require.NoError(t, err)

	require.Equal(t, []string{rowID}, result.ReservedRootRowsRemoved)
	require.Empty(t, result.ReservedRootPacksRefreshed, "a pack that no longer declares the root is not rewritten")
	require.NotContains(t, liveRegistryRowIDs(t, ctx, db, projectID), catalog.RootTypeName)
	require.Equal(t, beforePack, readStoredPack(t, ctx, db, pack.ID),
		"the pack's updated_at and checksum must not move when nothing was written")
}

// reservedRootRowShape is one live root row's shape attribute by attribute, so a
// fixture can differ from the pre-#1515 install row in exactly one of them.
type reservedRootRowShape struct {
	Source      string
	Projected   bool
	Parent      any  // nil writes the install's NULL parent
	OwnedByPack bool // false writes schema_id NULL
}

// seedPredicateClauseProject seeds a project with one pack that declares the
// reserved root and one live root registry row with the given shape, and returns
// the pack id and the row id. The pack is deliberately named for a user-authored
// pack, not the shipped catalogue: the predicate does not check a pack name.
func seedPredicateClauseProject(
	t *testing.T, ctx context.Context, db bun.IDB, projectID string, shape reservedRootRowShape,
) (string, string) {
	t.Helper()
	now := time.Now().Add(-time.Hour)
	pack := &schemas.GraphMemorySchema{
		ID:        uuid.NewString(),
		Name:      "user-authored-pack",
		Version:   "1.0.0",
		ProjectID: &projectID,
		ObjectTypeSchemas: json.RawMessage(`[
			{"name":"Thing","properties":{}},
			{"name":"CreativeWork","parent":"Thing","properties":{}}
		]`),
		RelationshipTypeSchemas: json.RawMessage(`[]`),
		UIConfigs:               json.RawMessage(`{}`),
		ExtractionPrompts:       json.RawMessage(`{}`),
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	_, err := db.NewInsert().Model(pack).Exec(ctx)
	require.NoError(t, err, "seed the pack that declares the reserved root")

	var schemaID any
	if shape.OwnedByPack {
		schemaID = pack.ID
	}
	rowID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(id, project_id, type_name, source, schema_version, schema_id, json_schema,
			 parent_type, projected, enabled)
		VALUES (?, ?, ?, ?, 1, ?, ?, ?, ?, true)
	`, rowID, projectID, catalog.RootTypeName, shape.Source, schemaID,
		`{"type":"object","properties":{}}`, shape.Parent, shape.Projected).Exec(ctx)
	require.NoError(t, err, "seed the reserved root row")
	return pack.ID, rowID
}

// TestTreeReconcileLeavesRowsExcludedByEachPredicateClause pins each clause of
// legacyReservedRootRowSQL on its own. On real rows the clauses mask one
// another — a projected ancestor is `source = 'catalog'` *and* `projected =
// true`, and a project-authored root row is `custom` *with* `schema_id` NULL — so
// deleting one clause from the predicate leaves the rest of the suite green.
// Each case seeds one root row that is the install shape except for a single
// attribute, so the clause that excludes it has nothing to hide behind.
//
// Three of the four rows are deliberately artificial and must not be "corrected"
// into a realistic state: a realistic row matches two or more clauses and pins
// none of them. Each case's message says why it is not a shape a writer produces.
func TestTreeReconcileLeavesRowsExcludedByEachPredicateClause(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	require.NoError(t, err)

	cases := []struct {
		name            string
		why             string
		shape           reservedRootRowShape
		parentsRepaired int
	}{
		{
			name: "source_is_not_an_install",
			why: "excludes `source = 'template'`: everything else is the install shape. " +
				"Artificial — a `custom` row normally has schema_id NULL; it is set here " +
				"so `source` is the only clause that excludes the row.",
			shape: reservedRootRowShape{Source: "custom", OwnedByPack: true},
		},
		{
			name: "row_is_already_projected",
			why: "excludes `projected = false`. Artificial — the install writes " +
				"`projected = false` and a projected ancestor is `source = 'catalog'`, so " +
				"this pair never co-occurs; `source = 'template'` is kept so `projected` is " +
				"the only clause that excludes the row.",
			shape: reservedRootRowShape{Source: "template", Projected: true, OwnedByPack: true},
		},
		{
			name: "root_row_declares_a_parent",
			why: "excludes `parent_type IS NULL`: a root row that declares a parent is the " +
				"reconciler's repair case, which clears the edge in the same run and reports " +
				"it — the backfill must not delete the row instead.",
			shape:           reservedRootRowShape{Source: "template", Parent: "Movie", OwnedByPack: true},
			parentsRepaired: 1,
		},
		{
			name: "install_row_without_a_pack",
			why: "excludes `schema_id IS NOT NULL`. Artificial — the install always sets it; " +
				"a row without one has no pack declaration to rewrite.",
			shape: reservedRootRowShape{Source: "template"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projectID := createReconcileProject(t, ctx, db, "Predicate Clause "+tc.name)
			packID, rowID := seedPredicateClauseProject(t, ctx, db, projectID, tc.shape)
			beforePack := readStoredPack(t, ctx, db, packID)

			result, err := reconciler.ReconcileProject(ctx, projectID)
			require.NoError(t, err)

			require.Empty(t, result.ReservedRootRowsRemoved, tc.why)
			require.Empty(t, result.ReservedRootPacksRefreshed,
				"a row this clause excludes must not rewrite the pack it names")
			require.Equal(t, tc.parentsRepaired, result.ParentsRepaired,
				"only the documented parent repair may touch the row")

			live := liveRegistryRowIDs(t, ctx, db, projectID)
			require.Equal(t, rowID, live[catalog.RootTypeName], "the row survives as the same row")
			require.Equal(t, beforePack, readStoredPack(t, ctx, db, packID),
				"the pack's declarations, checksum and updated_at must not move")
		})
	}
}
