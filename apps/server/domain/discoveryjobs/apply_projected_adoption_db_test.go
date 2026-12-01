package discoveryjobs

// Task 4.8, discovery half: the apply writes its own registry rows, so a type the
// project holds only as a structural projection (design D5) is adopted there
// too — the discovered definition is written over the row, the flag is cleared,
// and the project's edge is kept (D14). The discovery apply's plan reports the
// held projection through PreparePackTypeTree, which is what makes the branch
// reachable.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
)

// TestMaybeAutoApplyAdoptsAProjectedAncestor is the adoption rule on the discovery
// path: a pack that declares more than the project's projection must install it,
// not treat the projection as a type the project already holds and preserve the
// catalogue's definition.
func TestMaybeAutoApplyAdoptsAProjectedAncestor(t *testing.T) {
	h := newTreeHarness(t, "autoapply_projected_adopt")

	// What a descendant's install leaves behind: CreativeWork exists only so a
	// child's chain resolves, with the catalogue's definition under Thing.
	_, err := h.db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?, 'CreativeWork', 'catalog', 1,
		        '{"type":"object","properties":{"name":{"type":"string"}}}'::jsonb,
		        'Thing', true, true)
	`, h.projectID).Exec(h.ctx)
	require.NoError(t, err)

	before := h.refreshedRow(t, "CreativeWork")
	require.True(t, before.Projected)

	packID := h.pendingPack(t, JSONMap{
		"CreativeWork": map[string]any{
			"type":   "object",
			"parent": "Thing",
			"properties": map[string]any{
				"name":     map[string]any{"type": "string"},
				"headline": map[string]any{"type": "string"},
			},
		},
	})
	h.apply(t, packID, "CreativeWork")

	after := h.refreshedRow(t, "CreativeWork")
	require.False(t, after.Projected, "a discovered declaration takes over a projection and clears the flag")
	require.Equal(t, before.ID, after.ID, "adoption updates the projection rather than inserting a second row")
	require.NotNil(t, after.SchemaID)
	require.Equal(t, packID, *after.SchemaID, "the row now points at the applied pack")
	require.Contains(t, string(after.JSONSchema), `"headline"`, "the discovered definition reaches the row")

	// D14: the project's tree state is not the pack's to rewrite, so the row
	// keeps the edge the projection gave it.
	require.NotNil(t, after.ParentType)
	require.Equal(t, "Thing", *after.ParentType, "adoption keeps the projection's edge")
	require.Equal(t, 2, after.SchemaVersion, "the definition change is a versioned write")
	require.Len(t, h.versionHistory(t, "CreativeWork"), 2, "both definitions stay in the history")

	// The apply reports the row as written, not as curated or preserved.
	_, report := h.jobReport(t)
	updated, ok := report["updated_types"].([]any)
	require.True(t, ok, "a written row is reported: %v", report)
	require.Contains(t, updated, "CreativeWork")
	curated, ok := report["curated_types"].([]any)
	require.True(t, ok)
	require.NotContains(t, curated, "CreativeWork", "an adopted projection is not a project-edited row")
	preserved, ok := report["preserved_types"].([]any)
	require.True(t, ok)
	require.NotContains(t, preserved, "CreativeWork", "an adopted projection is not preserved")

	// Reads agree: the registry listing reports the adopted type, unprojected.
	production, err := schemaregistry.NewShippedCatalogue()
	require.NoError(t, err)
	registry := schemaregistry.NewRepository(h.db, production)
	entries, err := registry.GetProjectTypes(h.ctx, h.projectID.String(), schemaregistry.ListTypesQuery{})
	require.NoError(t, err)
	listed := make(map[string]schemaregistry.SchemaRegistryEntryDTO, len(entries))
	for _, entry := range entries {
		listed[entry.Type] = entry
	}
	adopted, ok := listed["CreativeWork"]
	require.True(t, ok, "the adopted type must be listed")
	require.False(t, adopted.Projected, "the listing must stop marking the type projected")
	require.Contains(t, string(adopted.JSONSchema), `"headline"`, "the listing must serve the discovered definition")
}

// TestMaybeAutoApplyKeepsAHeldProjectionWithoutADeclaration pins the other half:
// a projection nothing declares stays projected, and the descendant's definition
// still refreshes over it.
func TestMaybeAutoApplyKeepsAHeldProjectionWithoutADeclaration(t *testing.T) {
	h := newTreeHarness(t, "autoapply_keep_projection")

	packID := h.pendingPack(t, JSONMap{
		"Movie": map[string]any{
			"type":   "object",
			"parent": "CreativeWork",
			"properties": map[string]any{
				"title": map[string]any{"type": "string"},
			},
		},
	})
	h.apply(t, packID, "Movie")

	creativeWork := h.refreshedRow(t, "CreativeWork")
	require.True(t, creativeWork.Projected, "the ancestor the pack does not declare stays a projection")
	require.Nil(t, creativeWork.SchemaID, "a projection carries no pack")
}
