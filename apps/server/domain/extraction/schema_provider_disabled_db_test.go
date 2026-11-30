package extraction

// The registry `enabled` flag gated only what the Schema page listed: the list
// defaults to enabled_only, so a disabled type disappeared there while
// extraction kept being offered it, because the offered set was built from the
// packs' declarations alone (#1586). This covers the read that makes the flag
// mean the same thing to extraction: a live registry row with enabled = false
// removes its declared name from the offered set, folded case like the
// registry's uniqueness index, while the definition universe is untouched so a
// disabled ancestor still contributes its properties to its children — the same
// rule customizations.disabledTypes keeps (design D10).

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

func TestMemorySchemaProviderHonoursRegistryEnabled(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "integration test requires database")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "extraction_schema_disabled")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?::uuid, 'Disabled Type Org', NOW(), NOW())
	`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?::uuid, 'Disabled Type Project', ?::uuid, NOW(), NOW())
	`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	packID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.graph_schemas
			(id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'disabled-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, packID, `{
		"Asset": {"description": "no registry row at all", "properties": {"assetTag": {"type": "string"}}},
		"Vehicle": {"parent": "Asset", "properties": {"vin": {"type": "string"}}},
		"Phantom": {"description": "a disabled ancestor", "properties": {"phantomCode": {"type": "string"}}},
		"Sprocket": {"parent": "Phantom", "properties": {"size": {"type": "integer"}}},
		"Ghost": {"description": "a disabled leaf"},
		"Widget": {"description": "disabled now, enabled later"}
	}`).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas
			(id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, uuid.NewString(), projectID, packID).Exec(ctx)
	require.NoError(t, err)

	// The registry rows the operator's toggle wrote. Ghost's row is spelled in
	// lower case on purpose: the registry's uniqueness index folds case
	// (uq_object_schema_registry_project_type_lower), so it is the same type as
	// the pack's `Ghost` declaration.
	seedRegistryRow := func(typeName string, enabled bool) {
		t.Helper()
		_, execErr := db.NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_version, json_schema, enabled)
			VALUES (?::uuid, ?, 'template', 1, '{"type":"object"}'::jsonb, ?)
		`, projectID, typeName, enabled).Exec(ctx)
		require.NoError(t, execErr)
	}
	seedRegistryRow("Vehicle", true)
	seedRegistryRow("Sprocket", true)
	seedRegistryRow("Phantom", false)
	seedRegistryRow("ghost", false)
	seedRegistryRow("Widget", false)
	// Asset deliberately has no row: the registry is a per-project overlay on
	// the pack's declarations, not a precondition for them.

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider := NewMemorySchemaProvider(db, log)

	schemas, err := provider.GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)

	for _, typeName := range []string{"Asset", "Vehicle", "Sprocket"} {
		assert.Contains(t, schemas.ObjectSchemas, typeName,
			"an enabled or unregistered type must stay offered")
	}
	assert.NotContains(t, schemas.ObjectSchemas, "Ghost",
		"a disabled type must not be offered to extraction or validation")
	assert.NotContains(t, schemas.ObjectSchemas, "Phantom",
		"a disabled type must not be offered to extraction or validation")
	assert.NotContains(t, schemas.ObjectSchemas, "Widget")

	// Inheritance still resolves through the definition universe: Vehicle keeps
	// its enabled ancestor's properties…
	vehicle, ok := schemas.ObjectSchemas["Vehicle"]
	require.True(t, ok)
	assert.Contains(t, vehicle.Properties, "assetTag")
	assert.Contains(t, vehicle.Properties, "vin")

	// …and Sprocket, the enabled child of a disabled ancestor, keeps the
	// properties that ancestor still declares. The flag filters the offer, not
	// the definition universe — the rule customizations.disabledTypes keeps.
	sprocket, ok := schemas.ObjectSchemas["Sprocket"]
	require.True(t, ok)
	assert.Contains(t, sprocket.Properties, "phantomCode",
		"a disabled ancestor still contributes inherited properties")
	assert.Contains(t, sprocket.Properties, "size")

	// The flag is a live read: enabling the row offers the type on the next
	// load, with no cache to expire.
	_, err = db.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET enabled = true
		WHERE project_id = ?::uuid AND lower(type_name) = 'widget'
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	schemas, err = provider.GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)
	assert.Contains(t, schemas.ObjectSchemas, "Widget",
		"re-enabling the registry row must offer the type again")
}
