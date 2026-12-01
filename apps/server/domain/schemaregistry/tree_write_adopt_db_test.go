package schemaregistry_test

// A batch write that names a type the project holds only as a structural
// projection adopts that row instead of refusing it (#1575). The create-schema
// MCP tool is the batch writer this covers: it used to fail with "already
// registered" because it treated every live name as authored. These tests drive
// PrepareTypeBatch directly; the tool-level assertions live in domain/mcp.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/domain/schemas"
)

func seedProjectedRow(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName, parent, schema string) {
	t.Helper()
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?, ?, 'catalog', 1, ?::jsonb, ?, true, true)
	`, projectID, typeName, schema, parent).Exec(ctx)
	require.NoError(t, err, "seed projected type %q", typeName)
}

func TestPrepareTypeBatchAdoptsProjectedType(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Batch Adopt Projection")
	// The row exists only to make Movie's declared parent resolvable, so it
	// carries the catalogue definition and the catalogue edge (Thing).
	seedProjectedRow(t, ctx, db, projectID, "CreativeWork", "Thing",
		`{"type":"object","properties":{"headline":{"type":"string"}}}`)
	repo := newRegistryRepository(t, db)

	var batch *schemaregistry.PreparedTypeBatch
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var prepErr error
		batch, prepErr = repo.PrepareTypeBatch(ctx, tx, projectID, []schemas.TypeNode{{
			Name: "CreativeWork",
			// A parent the caller declares: adoption keeps the stored edge
			// instead (D14), so the tree does not move.
			Parent:     "Intangible",
			Properties: map[string]json.RawMessage{"title": json.RawMessage(`{"type":"string"}`)},
		}})
		return prepErr
	})
	require.NoError(t, err, "a projected row is adopted, not refused")

	require.Equal(t, []string{"CreativeWork"}, batch.Adopted)
	require.Len(t, batch.Writes, 1)
	require.Equal(t, "CreativeWork", batch.Writes[0].Name)
	require.Equal(t, "Thing", batch.Writes[0].Parent,
		"adoption keeps the parent the projection stored (D14)")
}

func TestPrepareTypeBatchStillRefusesAnAuthoredType(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Batch Refuse Authored")
	// A row the project authored: projected = false, so the write must not
	// silently replace it.
	seedRegistryRow(t, ctx, db, projectID, "Article", "Thing", `{"type":"object"}`)
	repo := newRegistryRepository(t, db)

	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		_, prepErr := repo.PrepareTypeBatch(ctx, tx, projectID, []schemas.TypeNode{{
			Name:   "Article",
			Parent: "Thing",
		}})
		return prepErr
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "already registered")
}
