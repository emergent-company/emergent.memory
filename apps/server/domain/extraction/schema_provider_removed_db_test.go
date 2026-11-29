package extraction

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

// TestMemorySchemaProviderIgnoresSupersededAssignments is the extraction half of
// #1246: installing a newer version of a pack retires the older assignment by
// setting removed_at only, and GetProjectSchemas must not keep merging the
// retired pack's object types on top of the new version's. The disabled pack
// pins the other half of the contract: a live assignment an operator disabled
// through UpdateAssignment (active = false, removed_at NULL) must stay excluded.
func TestMemorySchemaProviderIgnoresSupersededAssignments(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "extraction_schema_liveness")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?::uuid, 'Schema Liveness Org', NOW(), NOW())
	`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?::uuid, 'Schema Liveness Project', ?::uuid, NOW(), NOW())
	`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	// seedPack inserts one pack and its project assignment.
	// removedAt and active are independent inputs so each row can model a
	// different lifecycle state.
	seedPack := func(name string, objectTypes string, active bool, removedAt any) string {
		t.Helper()
		schemaID := uuid.NewString()
		_, err := db.NewRaw(`
			INSERT INTO kb.graph_schemas
				(id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
			VALUES (?::uuid, ?, '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
		`, schemaID, name, objectTypes).Exec(ctx)
		require.NoError(t, err)
		_, err = db.NewRaw(`
			INSERT INTO kb.project_schemas
				(id, project_id, schema_id, active, installed_at, removed_at, created_at, updated_at)
			VALUES (?::uuid, ?::uuid, ?::uuid, ?, NOW(), ?::timestamptz, NOW(), NOW())
		`, uuid.NewString(), projectID, schemaID, active, removedAt).Exec(ctx)
		require.NoError(t, err)
		return schemaID
	}

	removedAt := "2026-01-01T00:00:00Z"
	seedPack("old-version", `{"SupersededType":{"description":"retired pack"}}`, true, removedAt)
	seedPack("new-version", `{"LiveType":{"description":"current pack"}}`, true, nil)
	seedPack("disabled-version", `{"DisabledType":{"description":"operator disabled"}}`, false, nil)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider := NewMemorySchemaProvider(db, log)

	schemas, err := provider.GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)

	assert.Contains(t, schemas.ObjectSchemas, "LiveType",
		"the live assignment's type must be extracted")
	assert.NotContains(t, schemas.ObjectSchemas, "SupersededType",
		"a superseded (removed_at set) assignment must not feed extraction")
	assert.NotContains(t, schemas.ObjectSchemas, "DisabledType",
		"an operator-disabled assignment must not feed extraction")

	summaries, err := provider.GetInstalledSchemaSummaries(ctx, projectID)
	require.NoError(t, err)
	names := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		names = append(names, summary.Name)
	}
	assert.Contains(t, names, "new-version")
	assert.NotContains(t, names, "old-version")
	assert.NotContains(t, names, "disabled-version")
}
