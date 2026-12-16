package graph_test

import (
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// reclassifySchemaProvider installs exactly the target type the reclassify
// tests expect to be available. The reserved root is deliberately absent from
// the installed map: explicit Thing writes validate against the catalogue root
// definition, and the `thing` fallback validates leniently against it.
type reclassifySchemaProvider struct {
	schemas *graph.ExtractionSchemas
}

func (p reclassifySchemaProvider) GetProjectSchemas(context.Context, string) (*graph.ExtractionSchemas, error) {
	return p.schemas, nil
}

func (p reclassifySchemaProvider) InvalidateProjectCache(string) {}

func reclassifySchemas() *graph.ExtractionSchemas {
	return &graph.ExtractionSchemas{ObjectSchemas: map[string]agents.ObjectSchema{
		"Personage": {
			Name:     "Personage",
			Required: []string{"name"},
			Properties: map[string]agents.PropertyDef{
				"name": {Type: "string"},
				"role": {Type: "string"},
				"url":  {Type: "url"},
			},
		},
	}}
}

func setupReclassifyTest(t *testing.T) (context.Context, *graph.Service, *graph.Repository, bun.IDB, uuid.UUID) {
	t.Helper()
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "reclassify")
	t.Cleanup(testDB.Close)

	db := testDB.GetDB()
	orgID := uuid.NewString()
	require.NoError(t, testutil.CreateTestOrganization(ctx, db, orgID, "Reclassify Org"))
	projectID := uuid.NewString()
	require.NoError(t, testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Reclassify Project",
	}, testutil.AdminUser.ID))

	cfg := *testDB.Config
	repo := graph.NewRepository(db, slog.Default(), &cfg)
	svc := graph.NewService(repo, slog.Default(), reclassifySchemaProvider{schemas: reclassifySchemas()},
		nil, nil, nil, nil, graph.NoopEventSink{}, nil, nil)
	return ctx, svc, repo, db, uuid.MustParse(projectID)
}

// unclassifiedProps is what the `thing` fallback stores: the root-declared
// content at the top level plus the marker carrying the proposal.
func unclassifiedProps(name, proposedType string, proposed map[string]any) map[string]any {
	return map[string]any{
		"name":               name,
		"url":                "https://example.com/" + strings.ToLower(name),
		"_extraction_job_id": "job-1",
		graph.UnclassifiedMarkerKey: map[string]any{
			graph.UnclassifiedProposedTypeKey:       proposedType,
			"reason":                                "unknown_type",
			graph.UnclassifiedProposedPropertiesKey: proposed,
		},
	}
}

// createUnclassified writes a `thing`-fallback object. A nil branchID writes to
// main; a branch writes an isolated staging copy, which is where a default
// extraction lands.
func createUnclassified(t *testing.T, ctx context.Context, svc *graph.Service, projectID uuid.UUID, branchID *uuid.UUID, name, proposedType string) *graph.GraphObjectResponse {
	t.Helper()
	key := name + " [" + proposedType + "]"
	obj, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       catalog.RootTypeName,
		Key:        &key,
		Name:       &name,
		BranchID:   branchID,
		Properties: unclassifiedProps(name, proposedType, map[string]any{"role": "analyst"}),
	}, nil)
	require.NoError(t, err)
	return obj
}

func headType(t *testing.T, db bun.IDB, projectID, canonicalID uuid.UUID) (string, *string, map[string]any) {
	t.Helper()
	var typ string
	var key *string
	var props map[string]any
	err := db.NewRaw(`SELECT type, key, properties FROM kb.graph_objects
		 WHERE project_id = ? AND canonical_id = ? AND supersedes_id IS NULL`,
		projectID, canonicalID).Scan(context.Background(), &typ, &key, &props)
	require.NoError(t, err)
	return typ, key, props
}

// TestReclassifyUnclassifiedObject is the issue's reported case: a `thing`
// object whose proposed type is now installed becomes that type, as a normal
// new version, with the proposed content recovered and the bookkeeping marker
// gone.
func TestReclassifyUnclassifiedObject(t *testing.T) {
	ctx, svc, _, db, projectID := setupReclassifyTest(t)

	obj := createUnclassified(t, ctx, svc, projectID, nil, "Ada", "Personage")

	got, err := svc.ReclassifyObject(ctx, projectID, obj.ID, nil)
	require.NoError(t, err)
	require.Equal(t, "Personage", got.Type)
	require.NotNil(t, got.Key)
	require.Equal(t, "Ada", *got.Key, "the proposed-type key suffix is rebased away")
	require.Equal(t, "analyst", got.Properties["role"], "the proposed property is lifted")
	require.Equal(t, "https://example.com/ada", got.Properties["url"], "root content is preserved")
	require.NotContains(t, got.Properties, graph.UnclassifiedMarkerKey)
	require.Equal(t, "job-1", got.Properties["_extraction_job_id"])

	updated, ok := got.ChangeSummary["updated"].(map[string]any)
	require.True(t, ok, "change summary = %+v", got.ChangeSummary)
	require.Contains(t, updated, "/type")

	typ, key, props := headType(t, db, projectID, obj.CanonicalID)
	require.Equal(t, "Personage", typ)
	require.NotNil(t, key)
	require.Equal(t, "Ada", *key)
	require.NotContains(t, props, graph.UnclassifiedMarkerKey)
	require.Equal(t, 2, patchVersionCount(t, db, projectID, obj.CanonicalID),
		"the retype must append exactly one version")

	// A second attempt has nothing to reclassify and must not write.
	_, err = svc.ReclassifyObject(ctx, projectID, obj.ID, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "no complete _unclassified marker")
}

// TestReclassifyRefusesUninstalledType keeps the precondition honest: the
// action is for a proposed type the project has since installed.
func TestReclassifyRefusesUninstalledType(t *testing.T) {
	ctx, svc, _, db, projectID := setupReclassifyTest(t)

	obj := createUnclassified(t, ctx, svc, projectID, nil, "Grace", "Ghost")

	_, err := svc.ReclassifyObject(ctx, projectID, obj.ID, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "is not installed")

	typ, _, _ := headType(t, db, projectID, obj.CanonicalID)
	require.Equal(t, catalog.RootTypeName, typ, "a refused reclassify writes nothing")
	require.Equal(t, 1, patchVersionCount(t, db, projectID, obj.CanonicalID))
}

// TestReclassifyRefusesExistingIdentity refuses the duplicate the quarantine
// path also refuses: retyping into a key that already exists would leave two
// objects claiming the same identity.
func TestReclassifyRefusesExistingIdentity(t *testing.T) {
	ctx, svc, _, db, projectID := setupReclassifyTest(t)

	existingKey := "Grace"
	existingName := "Grace Hopper"
	_, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       "Personage",
		Key:        &existingKey,
		Name:       &existingName,
		Properties: map[string]any{"name": existingName},
	}, nil)
	require.NoError(t, err)

	obj := createUnclassified(t, ctx, svc, projectID, nil, "Grace", "Personage")

	_, err = svc.ReclassifyObject(ctx, projectID, obj.ID, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already exists")

	typ, _, _ := headType(t, db, projectID, obj.CanonicalID)
	require.Equal(t, catalog.RootTypeName, typ)
}

// TestReclassifyFollowsMergePointer covers the default staging-branch path:
// object_id points at the source row, but the merge published the content under
// a new canonical. The action must retype the live published object, not the
// stale source row.
func TestReclassifyFollowsMergePointer(t *testing.T) {
	ctx, svc, repo, db, projectID := setupReclassifyTest(t)

	// Default extraction writes its fallback object on a staging branch, and a
	// merge publishes the content under a new main-branch canonical. The two
	// rows legitimately share type+key because they live in different branch
	// scopes; writing both on main would collide with
	// IDX_graph_objects_upsert_main for no reason the scenario needs.
	branch := &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "extraction/ada/1", Origin: "extraction"}
	require.NoError(t, repo.CreateBranch(ctx, branch))

	source := createUnclassified(t, ctx, svc, projectID, &branch.ID, "Ada", "Personage")
	target := createUnclassified(t, ctx, svc, projectID, nil, "Ada", "Personage")

	// Simulate applyMerge's ledger stamp: the source row now points at the
	// target-branch canonical that carries the merged content.
	_, err := db.NewRaw(`UPDATE kb.graph_objects SET merged_to_canonical_id = ? WHERE id = ?`,
		target.CanonicalID, source.ID).Exec(ctx)
	require.NoError(t, err)

	got, err := svc.ReclassifyObject(ctx, projectID, source.ID, nil)
	require.NoError(t, err)
	require.Equal(t, target.CanonicalID, got.CanonicalID,
		"the merge target is retyped, not the stale source row")

	typ, _, _ := headType(t, db, projectID, target.CanonicalID)
	require.Equal(t, "Personage", typ)

	sourceType, _, sourceProps := headType(t, db, projectID, source.CanonicalID)
	require.Equal(t, catalog.RootTypeName, sourceType)
	require.Contains(t, sourceProps, graph.UnclassifiedMarkerKey,
		"the source ledger row is left for the merge record")
}

// TestReclassifyResolvesMergeChain covers the ledger a convergence pass leaves
// behind: the staging source was merged into a main-graph object, and that
// survivor was later absorbed into another. Following one hop from the source
// lands on the intermediate tombstone, so the retype must resolve the chain to
// the live end before it reads a head.
func TestReclassifyResolvesMergeChain(t *testing.T) {
	ctx, svc, repo, db, projectID := setupReclassifyTest(t)

	branch := &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "extraction/ada/1", Origin: "extraction"}
	require.NoError(t, repo.CreateBranch(ctx, branch))

	// A→B→C: the source is a staging row, the intermediate is the object its
	// merge published, and the survivor is what the intermediate was absorbed
	// into later. The two main-graph objects use different keys so they are
	// distinct identities, not a uniqueness collision.
	source := createUnclassified(t, ctx, svc, projectID, &branch.ID, "Ada", "Personage")
	intermediate := createUnclassified(t, ctx, svc, projectID, nil, "Ada", "Personage")
	survivor := createUnclassified(t, ctx, svc, projectID, nil, "Ada Prime", "Personage")

	// The staging merge stamps the source row's ledger pointer at the published
	// canonical; the source row itself is not deleted, it is the merge record.
	_, err := db.NewRaw(`UPDATE kb.graph_objects SET merged_to_canonical_id = ? WHERE id = ?`,
		intermediate.CanonicalID, source.ID).Exec(ctx)
	require.NoError(t, err)

	// The later consolidation merge tombstones the intermediate head with the
	// next ledger hop on it.
	_, err = db.NewRaw(`UPDATE kb.graph_objects
		SET deleted_at = now(), merged_to_canonical_id = ?
		WHERE id = ?`, survivor.CanonicalID, intermediate.ID).Exec(ctx)
	require.NoError(t, err)

	// The exit condition: resolving from the first hop reaches the survivor,
	// and a canonical with no pointer resolves to itself.
	resolved, err := repo.ResolveMergeTarget(ctx, db, projectID, intermediate.CanonicalID)
	require.NoError(t, err)
	require.Equal(t, survivor.CanonicalID, resolved)

	resolved, err = repo.ResolveMergeTarget(ctx, db, projectID, survivor.CanonicalID)
	require.NoError(t, err)
	require.Equal(t, survivor.CanonicalID, resolved)

	got, err := svc.ReclassifyObject(ctx, projectID, source.ID, nil)
	require.NoError(t, err)
	require.Equal(t, survivor.CanonicalID, got.CanonicalID,
		"the retype must reach the live end of the merge chain")

	typ, _, _ := headType(t, db, projectID, survivor.CanonicalID)
	require.Equal(t, "Personage", typ)

	// Both earlier hops stay exactly as the ledger recorded them.
	intermediateType, _, _ := headType(t, db, projectID, intermediate.CanonicalID)
	require.Equal(t, catalog.RootTypeName, intermediateType)
	sourceType, _, _ := headType(t, db, projectID, source.CanonicalID)
	require.Equal(t, catalog.RootTypeName, sourceType)
}

// TestResolveMergeTargetRejectsCycle keeps the hop guard honest: a ledger that
// loops must not spin and must not silently resolve to an arbitrary member.
func TestResolveMergeTargetRejectsCycle(t *testing.T) {
	ctx, svc, repo, db, projectID := setupReclassifyTest(t)

	first := createUnclassified(t, ctx, svc, projectID, nil, "Loop A", "Personage")
	second := createUnclassified(t, ctx, svc, projectID, nil, "Loop B", "Personage")

	_, err := db.NewRaw(`UPDATE kb.graph_objects SET merged_to_canonical_id = ? WHERE id = ?`,
		second.CanonicalID, first.ID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`UPDATE kb.graph_objects SET merged_to_canonical_id = ? WHERE id = ?`,
		first.CanonicalID, second.ID).Exec(ctx)
	require.NoError(t, err)

	_, err = repo.ResolveMergeTarget(ctx, db, projectID, first.CanonicalID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cycle")
}

// TestSpecialiseThingObjectTopLevelProperties pins general specialisation: a
// Thing object with no `_unclassified` marker but with arbitrary top-level
// free properties can become any installed concrete type, carrying all content
// and validating against the target schema.
func TestSpecialiseThingObjectTopLevelProperties(t *testing.T) {
	ctx, svc, _, db, projectID := setupReclassifyTest(t)

	key := "Ada"
	name := "Ada"
	obj, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: catalog.RootTypeName,
		Key:  &key,
		Name: &name,
		Properties: map[string]any{
			"name":        "Ada",
			"role":        "analyst",
			"description": "a free description",
			"employer":    "Babbage & Co",
		},
	}, nil)
	require.NoError(t, err)

	got, err := svc.SpecialiseObject(ctx, projectID, obj.ID, "Personage", nil)
	require.NoError(t, err)
	require.Equal(t, "Personage", got.Type)
	require.Equal(t, "Ada", *got.Key, "a natural key is kept")
	require.Equal(t, "analyst", got.Properties["role"])
	require.Equal(t, "a free description", got.Properties["description"])
	require.Equal(t, "Babbage & Co", got.Properties["employer"], "arbitrary free properties survive")
	require.NotContains(t, got.Properties, graph.UnclassifiedMarkerKey)

	typ, _, props := headType(t, db, projectID, obj.CanonicalID)
	require.Equal(t, "Personage", typ)
	require.Equal(t, "analyst", props["role"])
	require.Equal(t, 2, patchVersionCount(t, db, projectID, obj.CanonicalID))
}

// TestSpecialiseThingObjectMergesLegacyMarker pins compatibility with objects
// written by the old fallback: proposed_properties in the `_unclassified`
// marker are folded back into content, with top-level keys winning.
func TestSpecialiseThingObjectMergesLegacyMarker(t *testing.T) {
	ctx, svc, _, db, projectID := setupReclassifyTest(t)

	obj := createUnclassified(t, ctx, svc, projectID, nil, "Ada", "Personage")
	// A reviewed top-level property wins over the older marker proposal.
	got, err := svc.SpecialiseObject(ctx, projectID, obj.ID, "Personage", nil)
	require.NoError(t, err)
	require.Equal(t, "Personage", got.Type)
	require.Equal(t, "Ada", *got.Key, "the fallback's proposed-type suffix is rebased away")
	require.Equal(t, "analyst", got.Properties["role"])
	require.NotContains(t, got.Properties, graph.UnclassifiedMarkerKey)

	typ, _, props := headType(t, db, projectID, obj.CanonicalID)
	require.Equal(t, "Personage", typ)
	require.NotContains(t, props, graph.UnclassifiedMarkerKey)
	require.NotContains(t, props, graph.SchemaViolationsProperty, "internal validation metadata is dropped on specialisation")
}

// TestSpecialiseRefusesNonThingObject keeps specialisation to the general
// object: an already concrete type is not retyped by this action.
func TestSpecialiseRefusesNonThingObject(t *testing.T) {
	ctx, svc, _, db, projectID := setupReclassifyTest(t)

	key := "Ada"
	name := "Ada"
	obj, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       "Personage",
		Key:        &key,
		Name:       &name,
		Properties: map[string]any{"name": "Ada"},
	}, nil)
	require.NoError(t, err)

	_, err = svc.SpecialiseObject(ctx, projectID, obj.ID, "Personage", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "only Thing objects can be specialised")

	typ, _, _ := headType(t, db, projectID, obj.CanonicalID)
	require.Equal(t, "Personage", typ)
	require.Equal(t, 1, patchVersionCount(t, db, projectID, obj.CanonicalID))
}

// TestSpecialiseRefusesUninstalledAndRootTargets covers the precondition
// checks shared with reclassify.
func TestSpecialiseRefusesUninstalledAndRootTargets(t *testing.T) {
	ctx, svc, _, db, projectID := setupReclassifyTest(t)

	obj := createUnclassified(t, ctx, svc, projectID, nil, "Ada", "Personage")

	_, err := svc.SpecialiseObject(ctx, projectID, obj.ID, "Ghost", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "is not installed")

	_, err = svc.SpecialiseObject(ctx, projectID, obj.ID, catalog.RootTypeName, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "reserved root")

	_, err = svc.SpecialiseObject(ctx, projectID, obj.ID, "  ", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "target type is required")

	typ, _, _ := headType(t, db, projectID, obj.CanonicalID)
	require.Equal(t, catalog.RootTypeName, typ)
	require.Equal(t, 1, patchVersionCount(t, db, projectID, obj.CanonicalID))
}

// TestSpecialiseRefusesExistingIdentity refuses the duplicate identity the
// reclassify path also refuses.
func TestSpecialiseRefusesExistingIdentity(t *testing.T) {
	ctx, svc, _, db, projectID := setupReclassifyTest(t)

	existingKey := "Grace"
	existingName := "Grace Hopper"
	_, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       "Personage",
		Key:        &existingKey,
		Name:       &existingName,
		Properties: map[string]any{"name": existingName},
	}, nil)
	require.NoError(t, err)

	obj := createUnclassified(t, ctx, svc, projectID, nil, "Grace", "Personage")
	_, err = svc.SpecialiseObject(ctx, projectID, obj.ID, "Personage", nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "already exists")

	typ, _, _ := headType(t, db, projectID, obj.CanonicalID)
	require.Equal(t, catalog.RootTypeName, typ)
}
