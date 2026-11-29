package graph_test

// The graph schema provider feeds runtime object/edge validation. It merges the
// active packs' object_type_schemas JSON, which still declares a type the
// project retired (retirement archives the registry row and leaves the pack
// alone), so it filters the declaration against the retirement record (#1327).

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

func TestSchemaProviderDropsARetiredPackType(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "integration test requires database")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "graph_retired_schema")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID := uuid.NewString()
	require.NoError(t, testutil.CreateTestOrganization(ctx, db, orgID, "Retired Schema Org"))
	projectID := uuid.NewString()
	require.NoError(t, testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Retired Schema Project",
	}, testutil.AdminUser.ID))

	packID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas
			(id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'retired-graph-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, packID, `{"RetiredType":{"description":"retired"},"LiveType":{"description":"live"}}`).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas
			(id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, uuid.NewString(), projectID, packID).Exec(ctx)
	require.NoError(t, err)

	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, enabled, superseded_at)
		VALUES (?::uuid, 'RetiredType~superseded-deadbeef', 'template', 1, '{"type":"object"}'::jsonb, false, NOW())
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider := graph.ProvideSchemaProvider(db, log)
	schemas, err := provider.GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)

	assert.Contains(t, schemas.ObjectSchemas, "LiveType")
	assert.NotContains(t, schemas.ObjectSchemas, "RetiredType",
		"validation must not keep accepting a type the project retired")
}
