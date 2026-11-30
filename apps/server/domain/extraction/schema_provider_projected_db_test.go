package extraction

// The offered set is the assigned packs' pack declarations plus the project's own
// authored registry rows (GetProjectSchemas, #1588). This file pins the pack half:
// a projected registry row alone is not offered — it exists only so a descendant's
// ancestor chain resolves (design D5, task 6.2) — and the same name is offered
// once the pack that declares it is assigned. The project-authored half lives in
// schema_provider_authored_db_test.go: a source-custom, schema_id-NULL row has no
// pack to declare it, so it is offered from the registry directly.

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestExtractionOfferComesFromThePackDeclarationNotTheProjectedFlag proves both
// sides of the bound in one run: a projected registry row alone is not offered,
// and the same name is offered once the pack that declares it is assigned — the
// state the install that adopts the row leaves behind.
func TestExtractionOfferComesFromThePackDeclarationNotTheProjectedFlag(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "integration test requires database")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "extraction_projected_offer")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?::uuid, 'Projected Offer Org', NOW(), NOW())
	`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?::uuid, 'Projected Offer Project', ?::uuid, NOW(), NOW())
	`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	// The descendant's projection: a registry row and nothing else.
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?::uuid, 'CreativeWork', 'catalog', 1,
		        '{"type":"object","properties":{"name":{"type":"string"}}}'::jsonb,
		        'Thing', true, true)
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider := NewMemorySchemaProvider(db, log)

	schemas, err := provider.GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)
	require.NotContains(t, schemas.ObjectSchemas, "CreativeWork",
		"a projected registry row is not a pack declaration, so it is not offered")

	// The install that adopts the row also assigns the pack declaring it, and
	// that declaration is what the offered set reads.
	packID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.graph_schemas
			(id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'projected-offer-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, packID, `{
		"CreativeWork": {"type":"object","properties":{"name":{"type":"string"},"headline":{"type":"string"}}}
	}`).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas
			(id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, uuid.NewString(), projectID, packID).Exec(ctx)
	require.NoError(t, err)

	schemas, err = provider.GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)
	require.Contains(t, schemas.ObjectSchemas, "CreativeWork",
		"the assigned pack's declaration is what offers the type")
}

// TestProjectAuthoredTypeIsOfferedBesideItsProjectedSibling pins the split for the
// state a registry create leaves behind: a live row with no pack (schema_id NULL,
// source custom, projected false) is offered even when the project's only other
// registry row is a projection, which is not (#1588).
func TestProjectAuthoredTypeIsOfferedBesideItsProjectedSibling(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "integration test requires database")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "extraction_project_authored")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?::uuid, 'Authored Type Org', NOW(), NOW())
	`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?::uuid, 'Authored Type Project', ?::uuid, NOW(), NOW())
	`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	// What CreateType writes: the project's own declaration, no pack, unprojected.
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?::uuid, 'Lighthouse', 'custom', 1,
		        '{"type":"object","properties":{"height":{"type":"number"}}}'::jsonb,
		        'Thing', false, true)
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	// An unrelated active pack, so the read is proved to be working rather than
	// merely returning nothing.
	packID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.graph_schemas
			(id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'unrelated-pack', '1.0.0',
		        '{"Movie":{"type":"object","properties":{}}}'::jsonb, '{}'::jsonb, NOW(), NOW())
	`, packID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas
			(id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, uuid.NewString(), projectID, packID).Exec(ctx)
	require.NoError(t, err)

	// A projected row beside it, to prove the split is the `projected` flag and
	// not "any registry row".
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?::uuid, 'CreativeWork', 'catalog', 1,
		        '{"type":"object","properties":{"headline":{"type":"string"}}}'::jsonb,
		        'Thing', true, true)
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider := NewMemorySchemaProvider(db, log)
	schemas, err := provider.GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)
	require.Contains(t, schemas.ObjectSchemas, "Movie", "the assigned pack's declaration is offered")

	lighthouse, ok := schemas.ObjectSchemas["Lighthouse"]
	require.True(t, ok, "a project-authored type is offered to extraction")
	if _, ok := lighthouse.Properties["height"]; !ok {
		t.Fatalf("Lighthouse properties = %v, want the registry row's height", lighthouse.Properties)
	}
	if lighthouse.Parent != "Thing" {
		t.Errorf("Lighthouse parent = %q, want the registry row's parent Thing", lighthouse.Parent)
	}
	require.NotContains(t, schemas.ObjectSchemas, "CreativeWork",
		"a projected row is not a declaration and must not be offered")
}

// TestProjectedAncestorContributesToAChildsEffectiveSchema is the task 6.2 gap:
// a pack that declares only Movie{parent: CreativeWork} leaves CreativeWork as a
// projected registry row. Before the fix extraction resolved Movie to the bare
// ancestor name and inherited nothing, while the compiled read resolved the same
// row as a node and inherited its properties. Both reads must now report the
// same parent, ancestors and effective property set.
func TestProjectedAncestorContributesToAChildsEffectiveSchema(t *testing.T) {
	ctx, db, log := paritySetup(t, "extraction_projected_ancestor")
	orgID := parityOrg(t, ctx, db)
	projectID := parityProject(t, ctx, db, orgID, "Projected Ancestor")

	// The install shape: the pack declares the child only, so the ancestor is
	// materialised as a projection of the shipped catalogue entry (design D5).
	paritySeed(t, ctx, db, projectID, parityFixturePack{
		Name: "media",
		ObjectTypes: `{"Movie":{"parent":"CreativeWork","description":"a film",` +
			`"properties":{"duration":{"type":"integer"}},"required":["name"]}}`,
		Active:      true,
		InstalledAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	})
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?::uuid, 'CreativeWork', 'catalog', 1,
		        '{"type":"object","properties":{"headline":{"type":"string"},"name":{"type":"string"}}}'::jsonb,
		        'Thing', true, true)
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	ext := parityExtraction(t, ctx, db, log, projectID)
	comp := parityCompiled(t, ctx, db, log, projectID)

	// The projected ancestor is not offered by either read (it is not a
	// declaration), and the child is offered by both with the same tree.
	parityAssertSameOfferedSet(t, ext, comp)
	parityAssertSameTree(t, ext, comp)
	parityAssertAbsent(t, ext, comp, "CreativeWork")

	movie, ok := ext.properties["Movie"]
	require.True(t, ok, "the pack's Movie must be offered")
	if _, ok := movie["duration"]; !ok {
		t.Errorf("Movie properties = %v, want its own duration", paritySortedKeys(movie))
	}
	if _, ok := movie["headline"]; !ok {
		t.Errorf("Movie properties = %v, want the projected ancestor's inherited headline", paritySortedKeys(movie))
	}
	require.Equal(t, []string{"CreativeWork", "Thing"}, ext.ancestors["Movie"],
		"Movie's ancestors must walk through the projected-only ancestor to the reserved root")

	// The compiled read serves Movie too; parityAssertSameTree compared the two
	// effective sets, so naming the inherited key here documents the fix.
	if _, ok := comp.properties["Movie"]["headline"]; !ok {
		t.Errorf("compiled Movie properties = %v, want the projected ancestor's headline", paritySortedKeys(comp.properties["Movie"]))
	}
}
