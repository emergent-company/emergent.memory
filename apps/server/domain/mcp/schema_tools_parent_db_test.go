package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// The create-schema tool used to insert kb.project_object_schema_registry rows
// with a column list that omitted parent_type (#1301). These tests drive the
// tool against a real registry: a declared parent must be stored, a catalogue
// parent must be projected so the edge resolves, and a tree the validator
// refuses must leave nothing behind.

type schemaParentRow struct {
	Source     string          `bun:"source"`
	ParentType *string         `bun:"parent_type"`
	Projected  bool            `bun:"projected"`
	JSONSchema json.RawMessage `bun:"json_schema"`
}

func TestCreateSchemaPersistsDeclaredParent(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode (#1301)")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "mcp_schema_create_parent")
	t.Cleanup(tdb.Close)
	_, projectID := seedProject(t, tdb.DB)
	svc := newSchemaToolsService(tdb)

	_, err := svc.executeCreateSchema(ctx, projectID, map[string]any{
		"name":    "hierarchy-pack",
		"version": "1.0.0",
		"object_type_schemas": map[string]any{
			// A declared parent that is a catalogue type only: the writer must
			// project CreativeWork (and its root) so Movie's chain resolves.
			"Movie": map[string]any{
				"parent":     "CreativeWork",
				"properties": map[string]any{"title": map[string]any{"type": "string"}},
			},
			// No declared parent: a registry create defaults to the reserved
			// root, which is where the read path would otherwise show it.
			"Series": map[string]any{
				"properties": map[string]any{"name": map[string]any{"type": "string"}},
			},
		},
	})
	require.NoError(t, err)

	read := func(typeName string) schemaParentRow {
		t.Helper()
		var row schemaParentRow
		require.NoError(t, tdb.DB.NewRaw(`
			SELECT source, parent_type, projected, json_schema
			FROM kb.project_object_schema_registry
			WHERE project_id = ? AND type_name = ? AND superseded_at IS NULL
		`, projectID, typeName).Scan(ctx, &row))
		return row
	}

	movie := read("Movie")
	require.NotNil(t, movie.ParentType, "the declared parent must be stored (#1301)")
	require.Equal(t, "CreativeWork", *movie.ParentType)

	series := read("Series")
	require.NotNil(t, series.ParentType, "an omitted parent is the reserved root, not NULL")
	require.Equal(t, "Thing", *series.ParentType)

	creativeWork := read("CreativeWork")
	require.True(t, creativeWork.Projected,
		"a catalogue-only parent must be projected so the declared chain resolves")
	require.Equal(t, "catalog", creativeWork.Source)
	require.NotNil(t, creativeWork.ParentType)
	require.Equal(t, "Thing", *creativeWork.ParentType)
	require.NotEmpty(t, creativeWork.JSONSchema)

	// The stored pack carries the same edge, so compiled types read after an
	// install see the hierarchy the caller declared.
	var packParent string
	require.NoError(t, tdb.DB.NewRaw(`
		SELECT object_type_schemas->'Movie'->>'parent'
		FROM kb.graph_schemas
		WHERE project_id = ? AND name = ?
	`, projectID, "hierarchy-pack").Scan(ctx, &packParent))
	require.Equal(t, "CreativeWork", packParent)
}

func TestCreateSchemaPersistsParentTypeAlias(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode (#1301)")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "mcp_schema_create_parent_alias")
	t.Cleanup(tdb.Close)
	_, projectID := seedProject(t, tdb.DB)
	svc := newSchemaToolsService(tdb)

	_, err := svc.executeCreateSchema(ctx, projectID, map[string]any{
		"name":    "alias-pack",
		"version": "1.0.0",
		"object_type_schemas": map[string]any{
			"Report": map[string]any{"parent_type": "CreativeWork"},
		},
	})
	require.NoError(t, err)

	var row struct {
		ParentType *string `bun:"parent_type"`
	}
	require.NoError(t, tdb.DB.NewRaw(`
		SELECT parent_type FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Report' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &row))
	require.NotNil(t, row.ParentType)
	require.Equal(t, "CreativeWork", *row.ParentType)

	var packedParent string
	require.NoError(t, tdb.DB.NewRaw(`
		SELECT object_type_schemas->'Report'->>'parent'
		FROM kb.graph_schemas
		WHERE project_id = ? AND name = 'alias-pack'
	`, projectID).Scan(ctx, &packedParent))
	require.Equal(t, "CreativeWork", packedParent,
		"the alias must be normalised in the stored definition, not only in the registry column")
}

func TestCreateSchemaRefusedTreeWritesNothing(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode (#1301)")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "mcp_schema_create_parent_refusal")
	t.Cleanup(tdb.Close)
	_, projectID := seedProject(t, tdb.DB)
	svc := newSchemaToolsService(tdb)

	count := func(schemaName string) (packs, types int) {
		t.Helper()
		require.NoError(t, tdb.DB.NewRaw(`
			SELECT count(*) FROM kb.graph_schemas WHERE project_id = ? AND name = ?
		`, projectID, schemaName).Scan(ctx, &packs))
		require.NoError(t, tdb.DB.NewRaw(`
			SELECT count(*) FROM kb.project_object_schema_registry
			WHERE project_id = ? AND schema_id IN (
				SELECT id FROM kb.graph_schemas WHERE project_id = ? AND name = ?
			)
		`, projectID, projectID, schemaName).Scan(ctx, &types))
		return packs, types
	}

	t.Run("an unresolvable parent is refused", func(t *testing.T) {
		_, err := svc.executeCreateSchema(ctx, projectID, map[string]any{
			"name":    "orphan-pack",
			"version": "1.0.0",
			"object_type_schemas": map[string]any{
				"Orphan": map[string]any{"parent": "NoSuchType"},
			},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "neither a live type in the project nor a catalogue type")
		packs, types := count("orphan-pack")
		require.Zero(t, packs, "a refused create must not leave the schema row behind")
		require.Zero(t, types, "a refused create must not leave registry rows behind")
	})

	t.Run("a cycle is refused", func(t *testing.T) {
		_, err := svc.executeCreateSchema(ctx, projectID, map[string]any{
			"name":    "cycle-pack",
			"version": "1.0.0",
			"object_type_schemas": map[string]any{
				"CycleA": map[string]any{"parent": "CycleB"},
				"CycleB": map[string]any{"parent": "CycleA"},
			},
		})
		require.Error(t, err)
		packs, types := count("cycle-pack")
		require.Zero(t, packs)
		require.Zero(t, types)
	})
}
