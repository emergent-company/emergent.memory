package extraction

// #1588: a type authored in the project's own registry (source 'custom', no
// schema_id) is not declared by any pack, so the assignment merge never offered
// it and extraction quarantined its objects. GetProjectSchemas now unions those
// rows into the offered set. These are the database-backed assertions for the
// query's liveness predicates and the parent walk over custom types; the pure
// merge and conversion are unit-tested in schema_provider_authored_test.go.

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

func TestProjectAuthoredTypesAreOfferedToExtraction(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "integration test requires database")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "extraction_authored_types")
	t.Cleanup(tdb.Close)
	db := tdb.GetDB()

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.orgs (id, name, created_at, updated_at)
		VALUES (?::uuid, 'Authored Types Org', NOW(), NOW())
	`, orgID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.projects (id, name, organization_id, created_at, updated_at)
		VALUES (?::uuid, 'Authored Types Project', ?::uuid, NOW(), NOW())
	`, projectID, orgID).Exec(ctx)
	require.NoError(t, err)

	// What the registry create path writes: a custom declaration with no pack,
	// plus a custom child to prove the parent edge resolves within the custom set.
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES
			(?::uuid, 'Agreement', 'custom', 1,
			 '{"type":"object","properties":{"signed_on":{"type":"string"}},"required":["signed_on"]}'::jsonb,
			 'Thing', false, true),
			(?::uuid, 'Contract', 'custom', 1,
			 '{"type":"object","properties":{"value":{"type":"number"}}}'::jsonb,
			 'Agreement', false, true)
	`, projectID, projectID).Exec(ctx)
	require.NoError(t, err)

	// Rows that must stay out: a projection (a structural ancestor, never a
	// declaration), a disabled type, and a retired row.
	_, err = db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled, superseded_at)
		VALUES
			(?::uuid, 'CreativeWork', 'catalog', 1, '{"type":"object"}'::jsonb, 'Thing', true, true, NULL),
			(?::uuid, 'DisabledCustom', 'custom', 1, '{"type":"object"}'::jsonb, 'Thing', false, false, NULL),
			(?::uuid, 'RetiredCustom', 'custom', 1, '{"type":"object"}'::jsonb, 'Thing', false, true, NOW())
	`, projectID, projectID, projectID).Exec(ctx)
	require.NoError(t, err)

	// A project-authored type is offered even though no pack is installed: that
	// is the whole point of reading the registry rather than only the packs.
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	schemas, err := NewMemorySchemaProvider(db, log).GetProjectSchemas(ctx, projectID)
	require.NoError(t, err)

	agreement, ok := schemas.ObjectSchemas["Agreement"]
	require.True(t, ok, "a live project-authored type must be offered to extraction")
	if _, ok := agreement.Properties["signed_on"]; !ok {
		t.Errorf("Agreement properties = %v, want the registry row's signed_on", agreement.Properties)
	}

	contract, ok := schemas.ObjectSchemas["Contract"]
	require.True(t, ok, "a second project-authored type must be offered")
	if contract.Parent != "Agreement" {
		t.Errorf("Contract parent = %q, want the registry row's parent Agreement", contract.Parent)
	}
	if len(contract.Ancestors) != 2 || contract.Ancestors[0] != "Agreement" || contract.Ancestors[1] != "Thing" {
		t.Errorf("Contract ancestors = %v, want [Agreement Thing]", contract.Ancestors)
	}
	if _, ok := contract.Properties["signed_on"]; !ok {
		t.Errorf("Contract properties = %v, want the custom parent's inherited signed_on", contract.Properties)
	}
	if _, ok := contract.Properties["value"]; !ok {
		t.Errorf("Contract properties = %v, want its own value", contract.Properties)
	}

	for _, name := range []string{"CreativeWork", "DisabledCustom", "RetiredCustom"} {
		if _, offered := schemas.ObjectSchemas[name]; offered {
			t.Errorf("%q must not be offered: it is not a live, unprojected custom declaration", name)
		}
	}
}
