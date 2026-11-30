package discoveryjobs

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/blueprints"
	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// treeHarness is the fixture every tree test in this file needs: a project, a
// repository, and an auto-mode service whose generation bumps are observable.
type treeHarness struct {
	ctx       context.Context
	db        *bun.DB
	repo      *Repository
	reader    *fakePolicyReader
	svc       *Service
	orgID     string
	projectID uuid.UUID
}

func newTreeHarness(t *testing.T, suffix string) *treeHarness {
	t.Helper()
	ctx := context.Background()
	testDB := testdb.SetupTestDBOrFail(t, ctx, suffix)
	t.Cleanup(testDB.Close)

	h := &treeHarness{
		ctx:       ctx,
		db:        testDB.DB,
		orgID:     uuid.NewString(),
		projectID: uuid.New(),
	}

	_, err := h.db.NewRaw(`INSERT INTO kb.orgs (id, name, created_at, updated_at) VALUES (?, 'T', now(), now())`, h.orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = h.db.NewRaw(`INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at) VALUES (?, 'T', ?, now(), now())`, h.projectID, h.orgID).Exec(ctx)
	require.NoError(t, err)

	h.repo = NewRepository(h.db, quietLogger())
	h.reader = &fakePolicyReader{pol: pipeline.DefaultPolicy(pipeline.ModeAuto)}
	h.svc = &Service{repo: h.repo, log: quietLogger(), policyReader: h.reader}

	// The auto-apply gate budgets max_total_types against the accepted types the
	// shipped catalogue does not declare, and a service with no catalogue falls
	// back to counting every accepted type (the pre-#1548 behaviour). Production
	// wires the catalogue in wireTaxonomy, so wire it here too: a test must run the
	// gate that runs in production, not its fallback.
	cat, err := catalog.Load()
	require.NoError(t, err)
	h.svc.catalog = cat
	return h
}

// pendingPack creates a discovered pack in review whose object definitions are
// the ones the test names, and returns its id.
func (h *treeHarness) pendingPack(t *testing.T, objectSchemas JSONMap) uuid.UUID {
	t.Helper()
	packID, _, err := h.repo.UpsertDiscoveredMemorySchema(h.ctx, CreateMemorySchemaParams{
		Name:              "Discovered Types - t",
		Version:           "1.0.0",
		Description:       "test",
		Author:            "t",
		ObjectTypeSchemas: objectSchemas,
		UIConfigs:         JSONMap{},
		Source:            "discovered",
		PendingReview:     true,
		ProjectID:         &h.projectID,
	})
	require.NoError(t, err)
	return packID
}

// apply runs maybeAutoApply for every named type at a confidence the default
// policy accepts.
func (h *treeHarness) apply(t *testing.T, packID uuid.UUID, typeNames ...string) {
	t.Helper()
	job := &DiscoveryJob{
		ID:             uuid.New(),
		OrganizationID: uuid.MustParse(h.orgID),
		ProjectID:      h.projectID,
		Status:         StatusCompleted,
	}
	require.NoError(t, h.repo.Create(h.ctx, job))

	refined := make([]DiscoveredType, 0, len(typeNames))
	for _, n := range typeNames {
		refined = append(refined, DiscoveredType{TypeName: n, Confidence: 0.9, Frequency: 2})
	}
	h.svc.maybeAutoApply(h.ctx, h.projectID, job.ID, packID, refined, nil)
}

// registryRow is the slice of a registry row the tree tests assert on.
type registryRow struct {
	TypeName   string  `bun:"type_name"`
	ParentType *string `bun:"parent_type"`
	Source     string  `bun:"source"`
	Projected  bool    `bun:"projected"`
}

func (h *treeHarness) registryRows(t *testing.T) map[string]registryRow {
	t.Helper()
	var rows []registryRow
	require.NoError(t, h.db.NewRaw(`
		SELECT type_name, parent_type, source, projected
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
	`, h.projectID).Scan(h.ctx, &rows))
	out := make(map[string]registryRow, len(rows))
	for _, row := range rows {
		out[row.TypeName] = row
	}
	return out
}

func (h *treeHarness) assignmentCount(t *testing.T, packID uuid.UUID) int {
	t.Helper()
	var count int
	require.NoError(t, h.db.NewRaw(`
		SELECT count(*) FROM kb.project_schemas WHERE project_id = ? AND schema_id = ?
	`, h.projectID, packID).Scan(h.ctx, &count))
	return count
}

func (h *treeHarness) packPending(t *testing.T, packID uuid.UUID) bool {
	t.Helper()
	var pending bool
	require.NoError(t, h.db.NewRaw(`
		SELECT pending_review FROM kb.graph_schemas WHERE id = ?
	`, packID).Scan(h.ctx, &pending))
	return pending
}

func (h *treeHarness) jobReport(t *testing.T) (autoApplied bool, report JSONMap) {
	t.Helper()
	var row struct {
		AutoApplied bool    `bun:"auto_applied"`
		Report      JSONMap `bun:"applied_report,type:jsonb"`
	}
	require.NoError(t, h.db.NewRaw(`
		SELECT auto_applied, applied_report FROM kb.discovery_jobs
		WHERE project_id = ? ORDER BY created_at DESC LIMIT 1
	`, h.projectID).Scan(h.ctx, &row))
	return row.AutoApplied, row.Report
}

// TestMaybeAutoApplyRefusesAnUnresolvableParentAndInstallsNothing is plan task
// 3.5's first verification: a discovered type that declares a parent which is
// neither a live type nor a catalogue type refuses the apply, and the apply
// installs nothing — no assignment, no registry row (not even the sound types
// beside the offending one), no generation bump — while recording the reason so
// the pack is not retried silently.
func TestMaybeAutoApplyRefusesAnUnresolvableParentAndInstallsNothing(t *testing.T) {
	h := newTreeHarness(t, "autoapply_refuse_tree")

	packID := h.pendingPack(t, JSONMap{
		// Song is sound; Album's parent names nothing the project or the
		// catalogue defines, so the batch must be refused whole.
		"Song":  map[string]any{"type": "object", "properties": map[string]any{}},
		"Album": map[string]any{"type": "object", "parent": "NoSuchType", "properties": map[string]any{}},
	})
	h.apply(t, packID, "Song", "Album")

	require.Zero(t, h.reader.bumped, "a refused apply must not bump the schema generation")
	require.Equal(t, 0, h.assignmentCount(t, packID), "a refused apply must not install the pack")
	require.True(t, h.packPending(t, packID), "the refused pack must stay in review")

	rows := h.registryRows(t)
	require.Empty(t, rows, "a refused apply must write no registry row, not even for the sound types")

	autoApplied, report := h.jobReport(t)
	require.True(t, autoApplied, "the decision must be recorded so the apply is not retried forever")
	require.Equal(t, false, report["applied"])
	declined, _ := report["declined"].(string)
	require.Contains(t, declined, "type tree refused")
	require.Contains(t, declined, "NoSuchType", "the recorded reason must name the offending parent")
}

// TestMaybeAutoApplyProjectsAMissingAncestor is plan task 3.5's second
// verification: a pack type whose parent is a catalogue type the project does
// not hold is installable, the catalogue ancestor is materialised as a projected
// row, the child stores the catalogue spelling, and the apply reports what it
// projected.
func TestMaybeAutoApplyProjectsAMissingAncestor(t *testing.T) {
	h := newTreeHarness(t, "autoapply_project_tree")

	packID := h.pendingPack(t, JSONMap{
		"Movie": map[string]any{"type": "object", "parent": "CreativeWork", "properties": map[string]any{}},
	})
	h.apply(t, packID, "Movie")

	require.Equal(t, 1, h.reader.bumped, "an applied pack must bump the schema generation once")
	require.Equal(t, 1, h.assignmentCount(t, packID), "the pack must be installed")

	rows := h.registryRows(t)

	movie, ok := rows["Movie"]
	require.True(t, ok, "the accepted type must be registered")
	require.NotNil(t, movie.ParentType)
	require.Equal(t, "CreativeWork", *movie.ParentType, "the row must store the catalogue spelling of the parent")
	require.False(t, movie.Projected, "an accepted type is not a projected ancestor")
	require.Equal(t, "template", movie.Source)

	ancestor, ok := rows["CreativeWork"]
	require.True(t, ok, "the missing catalogue ancestor must be projected")
	require.True(t, ancestor.Projected, "a catalogue ancestor is projected, not installed")
	require.Equal(t, "catalog", ancestor.Source)
	require.NotNil(t, ancestor.ParentType)
	require.Equal(t, "Thing", *ancestor.ParentType, "the projected chain is itself a tree rooted at Thing")

	_, report := h.jobReport(t)
	projected, ok := report["projected_types"].([]any)
	require.True(t, ok, "the apply must report the ancestors it projected")
	require.Contains(t, projected, "CreativeWork")
}

// TestMaybeAutoApplyMaterialisesAcceptedTypes is the no-regression half: a plain
// discovery apply (no declared parents) still installs the pack and now writes
// one registry row per accepted type, parented to the reserved root.
func TestMaybeAutoApplyMaterialisesAcceptedTypes(t *testing.T) {
	h := newTreeHarness(t, "autoapply_materialise")

	packID := h.pendingPack(t, JSONMap{
		"Person": map[string]any{"type": "object", "properties": map[string]any{}},
		"Animal": map[string]any{"type": "object", "properties": map[string]any{}},
	})
	h.apply(t, packID, "Person", "Animal")

	require.Equal(t, 1, h.reader.bumped)
	require.Equal(t, 1, h.assignmentCount(t, packID))

	rows := h.registryRows(t)
	require.Len(t, rows, 2)
	for _, name := range []string{"Person", "Animal"} {
		row, ok := rows[name]
		require.True(t, ok, "%s must be materialised as a registry row", name)
		require.NotNil(t, row.ParentType)
		require.Equal(t, "Thing", *row.ParentType, "a type that declares no parent is a child of the reserved root")
		require.False(t, row.Projected)
	}
}

// TestMaybeAutoApplyResolvesACaseVariantParent proves the edge is stored the way
// the resolver walks it: a parent spelled in another case than the catalogue is
// promoted to the catalogue spelling, and a parent that names a project type in
// another case stores the project's live spelling.
func TestMaybeAutoApplyResolvesACaseVariantParent(t *testing.T) {
	h := newTreeHarness(t, "autoapply_case_parent")

	// The project already holds "person" (a project-authored type), so a pack
	// declaring "Person" as a parent must store the live spelling, not the pack's.
	_, err := h.db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, enabled)
		VALUES (?, 'person', 'custom', 1, '{"type":"object","properties":{}}', 'Thing', true)
	`, h.projectID).Exec(h.ctx)
	require.NoError(t, err)

	packID := h.pendingPack(t, JSONMap{
		"Movie": map[string]any{"type": "object", "parent": "creativework", "properties": map[string]any{}},
		"Note":  map[string]any{"type": "object", "parent": "Person", "properties": map[string]any{}},
	})
	h.apply(t, packID, "Movie", "Note")

	rows := h.registryRows(t)

	movie, ok := rows["Movie"]
	require.True(t, ok)
	require.NotNil(t, movie.ParentType)
	require.Equal(t, "CreativeWork", *movie.ParentType, "a case variant of a catalogue parent stores the catalogue spelling")
	require.Contains(t, rows, "CreativeWork", "the catalogue ancestor is projected under its own spelling")

	note, ok := rows["Note"]
	require.True(t, ok)
	require.NotNil(t, note.ParentType)
	require.Equal(t, "person", *note.ParentType, "a case variant of a live type stores the live spelling the resolver walks")

	person, ok := rows["person"]
	require.True(t, ok)
	require.False(t, person.Projected, "an existing project type is not turned into a projected ancestor")
}

// TestMaybeAutoApplyPlacesAnUnrelatedTypeUnderTheRoot is plan task 5.3's "a type
// with no relationship to anything" branch, asserted at the level discovery
// works at rather than at either end of it.
//
// The pre-write half was pinned only as "Parent stays empty" on a hand-built
// slice (catalog_shape_test.go:128, :152) and the install half only on a
// hand-built pack (TestMaybeAutoApplyMaterialisesAcceptedTypes). What neither
// covered is the joined chain: a name the shipped catalogue does not declare,
// discovered bare, written into the pack by the real reconcile, and installed by
// the real auto-apply — with no catalogued ancestor invented for it on the way.
func TestMaybeAutoApplyPlacesAnUnrelatedTypeUnderTheRoot(t *testing.T) {
	h := newTreeHarness(t, "autoapply_unrelated_root")

	// The reconcile stage runs against the taxonomy production ships, so "the
	// catalogue has no edge for this name" is proved against the real vocabulary
	// rather than by an empty taxonomy turning the stage into a no-op.
	defs, err := blueprints.ListBuiltinObjectTypes()
	require.NoError(t, err)
	taxonomy := make([]ExistingType, 0, len(defs))
	for _, d := range defs {
		taxonomy = append(taxonomy, ExistingType{Name: d.Name, Parent: d.Parent, Tags: d.Labels})
	}
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy(taxonomy, nil)

	// A name no catalogue batch declares — asserted, not assumed: if a later batch
	// adds it, this test must fail here rather than silently start exercising the
	// catalogued-parent branch.
	const name = "Zorblax"
	for _, tx := range taxonomy {
		require.NotEqual(t, name, tx.Name, "the fixture name must not be a catalogue type")
	}

	built := svc.reconcileDiscoveredSchema(nil, nil, []DiscoveredType{{
		TypeName:   name,
		Properties: map[string]any{"mass": map[string]any{"type": "number"}},
	}}, nil)
	definition, ok := built.ObjectTypeSchemas[name].(map[string]any)
	require.True(t, ok, "the reconciled pack must hold the type: %+v", schemaKeys(built.ObjectTypeSchemas))
	require.NotContains(t, definition, "parent",
		"a type with no catalogue edge declares no parent, so install owes it the root default")

	// Install: the same auto-apply a completed discovery job runs.
	packID := h.pendingPack(t, built.ObjectTypeSchemas)
	h.apply(t, packID, name)

	require.Equal(t, 1, h.reader.bumped, "an applied pack must bump the schema generation once")
	require.Equal(t, 1, h.assignmentCount(t, packID), "the pack must be installed")

	rows := h.registryRows(t)
	require.Len(t, rows, 1, "a type with no catalogue parent must project no ancestor")
	row, ok := rows[name]
	require.True(t, ok, "the unrelated type must be materialised")
	require.NotNil(t, row.ParentType)
	require.Equal(t, "Thing", *row.ParentType,
		"a type with no relationship to anything is a child of the reserved root")
	require.False(t, row.Projected, "nothing was projected for it")
	require.Equal(t, "template", row.Source)
}
