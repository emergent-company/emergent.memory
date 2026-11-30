package mcp

// The create-schema tool used to refuse a pack that names a type the project
// holds only as a structural projection (#1575): PrepareTypeBatch treated every
// live name as authored, so the pack failed with "already registered". These
// tests drive the tool through the scenario in the issue: one pack projects
// CreativeWork as Movie's parent, a second pack declares CreativeWork itself.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

type adoptedTypeRow struct {
	Source     string          `bun:"source"`
	SchemaID   *string         `bun:"schema_id"`
	ParentType *string         `bun:"parent_type"`
	Projected  bool            `bun:"projected"`
	JSONSchema json.RawMessage `bun:"json_schema"`
}

func TestCreateSchemaAdoptsProjectedType(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode (#1575)")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "mcp_schema_create_adopt_projection")
	t.Cleanup(tdb.Close)
	_, projectID := seedProject(t, tdb.DB)
	svc := newSchemaToolsService(tdb)

	// Movie's declared parent resolves only in the catalogue, so CreativeWork is
	// materialised as a projection with the catalogue definition and edge.
	_, err := svc.executeCreateSchema(ctx, projectID, map[string]any{
		"name":    "first-pack",
		"version": "1.0.0",
		"object_type_schemas": map[string]any{
			"Movie": map[string]any{"parent": "CreativeWork"},
		},
	})
	require.NoError(t, err)

	readRow := func() adoptedTypeRow {
		t.Helper()
		var row adoptedTypeRow
		require.NoError(t, tdb.DB.NewRaw(`
			SELECT source, schema_id, parent_type, projected, json_schema
			FROM kb.project_object_schema_registry
			WHERE project_id = ? AND lower(type_name) = lower('CreativeWork')
			  AND superseded_at IS NULL
		`, projectID).Scan(ctx, &row))
		return row
	}
	require.True(t, readRow().Projected, "the first pack must project CreativeWork")

	// The second pack authors CreativeWork. It used to be refused; it now adopts
	// the projected row: the definition is replaced, the marker cleared, and the
	// edge the projection stored (Thing) kept (D14).
	result, err := svc.executeCreateSchema(ctx, projectID, map[string]any{
		"name":    "adopting-pack",
		"version": "1.0.0",
		"object_type_schemas": map[string]any{
			"CreativeWork": map[string]any{
				"properties": map[string]any{
					"adoptedMarker": map[string]any{"type": "string"},
				},
			},
		},
	})
	require.Contains(t, toolResultText(t, result, err), "Adopted the projected object type(s): CreativeWork",
		"a projected type must be adopted, not refused")

	var packID string
	require.NoError(t, tdb.DB.NewRaw(`
		SELECT id FROM kb.graph_schemas
		WHERE project_id = ? AND name = 'adopting-pack'
	`, projectID).Scan(ctx, &packID))

	row := readRow()
	require.False(t, row.Projected, "adoption clears the projected marker")
	require.Equal(t, "custom", row.Source, "the row now belongs to the custom pack this tool created")
	require.NotNil(t, row.SchemaID)
	require.Equal(t, packID, *row.SchemaID, "the adopting pack owns the row")
	require.NotNil(t, row.ParentType)
	require.Equal(t, "Thing", *row.ParentType, "adoption keeps the stored parent edge (D14)")
	require.Contains(t, string(row.JSONSchema), "adoptedMarker",
		"the registry row carries the definition the caller wrote")
	require.NotContains(t, string(row.JSONSchema), "headline",
		"the catalogue copy is replaced, not merged into")

	var liveRows int
	require.NoError(t, tdb.DB.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = lower('CreativeWork')
		  AND superseded_at IS NULL
	`, projectID).Scan(ctx, &liveRows))
	require.Equal(t, 1, liveRows, "adoption rewrites the row instead of inserting a duplicate")
}

func TestCreateSchemaStillRefusesAnAuthoredType(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode (#1575)")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "mcp_schema_create_authored_refusal")
	t.Cleanup(tdb.Close)
	_, projectID := seedProject(t, tdb.DB)
	svc := newSchemaToolsService(tdb)

	_, err := svc.executeCreateSchema(ctx, projectID, map[string]any{
		"name":    "authoring-pack",
		"version": "1.0.0",
		"object_type_schemas": map[string]any{
			"Person": map[string]any{},
		},
	})
	require.NoError(t, err)

	// Person is authored (projected = false), so the adoption rule must not
	// let a second pack silently overwrite it.
	_, err = svc.executeCreateSchema(ctx, projectID, map[string]any{
		"name":    "shadow-pack",
		"version": "1.0.0",
		"object_type_schemas": map[string]any{
			"Person": map[string]any{},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "already registered")
}
