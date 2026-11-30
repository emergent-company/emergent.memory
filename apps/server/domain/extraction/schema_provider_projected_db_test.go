package extraction

// Task 4.8's extraction half, pinned honestly: the offered set is built from the
// active assignments' pack declarations (see GetProjectSchemas). This read never
// consults kb.project_object_schema_registry and has no `projected` predicate, so
// clearing the flag on a registry row does not, on its own, make extraction offer
// the type — the pack declaration an install assigns is what does. The two binding
// halves are recorded in the PR: extraction-side exclusion is task 6.2, and a
// project-authored type (schema_id NULL) has no pack to offer it (follow-up 8).

import (
	"context"
	"io"
	"log/slog"
	"testing"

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

// TestProjectAuthoredTypeIsNotOfferedToExtraction pins today's behaviour for the
// state a registry create leaves behind: a live row with no pack (schema_id NULL,
// source custom, projected false) is not offered. Clearing `projected` therefore
// does not by itself make a project-authored type extractable — follow-up 8 owns
// that half.
func TestProjectAuthoredTypeIsNotOfferedToExtraction(t *testing.T) {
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

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider := NewMemorySchemaProvider(db, log)
	schemas, err := provider.GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)
	require.Contains(t, schemas.ObjectSchemas, "Movie")
	require.NotContains(t, schemas.ObjectSchemas, "Lighthouse",
		"a project-authored type has no pack declaration, so extraction is not offered it")
}
