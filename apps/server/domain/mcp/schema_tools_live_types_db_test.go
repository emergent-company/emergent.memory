package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestSchemaToolTypeListsExcludeRetiredRows covers task 2.11 for the two MCP
// reads that enumerate a pack's object types. Both are raw queries living
// outside domain/schemaregistry, which is why the first version of the live-read
// sweep — and the file-scoped lint that went with it — missed them: a retired
// row keeps its definition under the archived `~superseded` spelling, and
// listing it shows a deleted type as a live type of an installed pack.
func TestSchemaToolTypeListsExcludeRetiredRows(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode (#2377)")
	}
	// These handlers run behind the authority gate when driven through
	// ExecuteTool, the way an agent run reaches them.
	ctx := ContextWithTrustedInternal(context.Background(), true)
	tdb := testdb.SetupTestDBOrFail(t, ctx, "mcp_schema_live_types")
	t.Cleanup(tdb.Close)
	_, projectID := seedProject(t, tdb.DB)
	svc := newSchemaToolsService(tdb)

	var packID string
	require.NoError(t, tdb.DB.NewRaw(`
		INSERT INTO kb.graph_schemas
			(project_id, name, version, source, object_type_schemas)
		VALUES (?, 'live-types-pack', '1.0.0', 'custom', '{}'::jsonb)
		RETURNING id
	`, projectID).Scan(ctx, &packID))
	if _, err := tdb.DB.NewRaw(`
		INSERT INTO kb.project_schemas (project_id, schema_id, active)
		VALUES (?, ?, true)
	`, projectID, packID).Exec(ctx); err != nil {
		t.Fatalf("assign pack: %v", err)
	}

	// The retired row keeps enabled = TRUE, so only the live-row predicate can
	// exclude it.
	for _, row := range []struct {
		name       string
		superseded bool
	}{
		{name: "Person"},
		{name: "Person~superseded-aaaaaaaa", superseded: true},
	} {
		supersededAt := "NULL"
		if row.superseded {
			supersededAt = "NOW()"
		}
		_, err := tdb.DB.NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_id, schema_version, json_schema, enabled, superseded_at)
			VALUES (?, ?, 'template', ?, 1, '{"type":"object"}'::jsonb, true, `+supersededAt+`)
		`, projectID, row.name, packID).Exec(ctx)
		require.NoError(t, err, "seed %s", row.name)
	}

	// schema-get and schema-compiled-types describe the same set under
	// different keys (type_name / name), so the key is a parameter.
	typeNames := func(res *ToolResult, key string) []string {
		rows, ok := res.StructuredContent["object_types"].([]any)
		require.True(t, ok, "the tool must return an object_types array")
		out := make([]string, 0, len(rows))
		for _, r := range rows {
			row, ok := r.(map[string]any)
			require.True(t, ok)
			name, _ := row[key].(string)
			out = append(out, name)
		}
		return out
	}

	res, err := svc.ExecuteTool(ctx, projectID, "schema-get", map[string]any{"schema_id": packID})
	require.NoError(t, err)
	require.Equal(t, []string{"Person"}, typeNames(res, "type_name"),
		"schema-get must not list a retired `~superseded` spelling as a live type")

	res, err = svc.ExecuteTool(ctx, projectID, "schema-compiled-types", map[string]any{})
	require.NoError(t, err)
	require.Equal(t, []string{"Person"}, typeNames(res, "name"),
		"schema-compiled-types must not list a retired `~superseded` spelling as a live type")
}
