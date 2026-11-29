package extraction

// The classifier prompt and the extraction schema loader both read a pack's
// object_type_schemas JSON at face value. A retired type is still declared there
// — retirement archives the registry row and leaves the pack alone — so those
// readers must filter the declaration against the project's retirement record or
// the model keeps being offered (and keeps emitting) a type the project stopped
// offering (#1327). A name the project has declared live again is not filtered.

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

func TestMemorySchemaProviderDropsRetiredPackTypes(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "integration test requires database")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "extraction_schema_retired")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?::uuid, 'Retired Type Org', NOW(), NOW())
	`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?::uuid, 'Retired Type Project', ?::uuid, NOW(), NOW())
	`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	packID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.graph_schemas
			(id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'retired-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, packID, `{
		"RetiredType": {"description": "an operator retired this type"},
		"LiveType": {"description": "still offered"}
	}`).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas
			(id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, uuid.NewString(), projectID, packID).Exec(ctx)
	require.NoError(t, err)

	// The retirement the pack has not caught up with: the registry row is
	// archived and stamped, the pack still declares the type.
	archived := "RetiredType~superseded-deadbeef"
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled, superseded_at)
		VALUES (?::uuid, ?, 'template', 1, '{"type":"object"}'::jsonb, false, NOW())
	`, projectID, archived).Exec(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider := NewMemorySchemaProvider(db, log)

	schemas, err := provider.GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)
	assert.Contains(t, schemas.ObjectSchemas, "LiveType")
	assert.NotContains(t, schemas.ObjectSchemas, "RetiredType",
		"a retired pack type must not feed extraction or validation")

	summaries, err := provider.GetInstalledSchemaSummaries(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, summaries, 1)
	assert.Contains(t, summaries[0].TypeNames, "LiveType")
	assert.NotContains(t, summaries[0].TypeNames, "RetiredType",
		"the classifier prompt must not list a retired pack type")
	for _, keyword := range summaries[0].Keywords {
		assert.NotEqual(t, "retiredtype", keyword,
			"a retired type must not keep pulling documents toward the pack")
	}

	// Retirement frees the spelling for a new declaration: once the project
	// declares the name live again, the pack's declaration is no longer hidden.
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled)
		VALUES (?::uuid, 'RetiredType', 'custom', 1, '{"type":"object"}'::jsonb, true)
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	schemas, err = provider.GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)
	assert.Contains(t, schemas.ObjectSchemas, "RetiredType",
		"a live declaration of the same name is the current one")

	summaries, err = provider.GetInstalledSchemaSummaries(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, summaries, 1)
	assert.Contains(t, summaries[0].TypeNames, "RetiredType")
}
