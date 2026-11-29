package discoveryjobs

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
)

// refreshedRow is the slice of a registry row the refresh tests assert on.
type refreshedRow struct {
	ID            uuid.UUID       `bun:"id"`
	TypeName      string          `bun:"type_name"`
	SchemaVersion int             `bun:"schema_version"`
	JSONSchema    json.RawMessage `bun:"json_schema"`
	UIConfig      json.RawMessage `bun:"ui_config"`
	SchemaID      *uuid.UUID      `bun:"schema_id"`
	ParentType    *string         `bun:"parent_type"`
	Projected     bool            `bun:"projected"`
}

func (h *treeHarness) refreshedRow(t *testing.T, name string) refreshedRow {
	t.Helper()
	var row refreshedRow
	require.NoError(t, h.db.NewRaw(`
		SELECT id, type_name, schema_version, json_schema, ui_config, schema_id, parent_type, projected
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
	`, h.projectID, name).Scan(h.ctx, &row))
	return row
}

// versionSnapshot is one row of a type's definition history.
type versionSnapshot struct {
	SchemaVersion int             `bun:"schema_version"`
	JSONSchema    json.RawMessage `bun:"json_schema"`
}

func (h *treeHarness) versionHistory(t *testing.T, name string) []versionSnapshot {
	t.Helper()
	var rows []versionSnapshot
	require.NoError(t, h.db.NewRaw(`
		SELECT v.schema_version, v.json_schema
		FROM kb.project_object_schema_registry_versions v
		JOIN kb.project_object_schema_registry r ON r.id = v.registry_id
		WHERE r.project_id = ? AND lower(r.type_name) = lower(?)
		ORDER BY v.schema_version DESC
	`, h.projectID, name).Scan(h.ctx, &rows))
	return rows
}

// TestMaybeAutoApplyRefreshesAMaterialisedType is #1336's core regression: a
// second apply whose reconciled definition adds a property must update the
// materialised row's json_schema, because the registry listing prefers the row
// over pack synthesis and would otherwise serve the first definition forever.
//
// The refresh is versioned (schema_version bumps, both definitions stay in the
// history) and it does not touch the project's tree state: parent_type and
// projected keep the values the row already had.
func TestMaybeAutoApplyRefreshesAMaterialisedType(t *testing.T) {
	h := newTreeHarness(t, "autoapply_refresh_type")

	first := h.pendingPack(t, JSONMap{
		"Person": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
		},
	})
	h.apply(t, first, "Person")
	require.Equal(t, 1, h.reader.bumped)

	before := h.refreshedRow(t, "Person")
	require.Equal(t, 1, before.SchemaVersion)
	require.NotNil(t, before.SchemaID)
	require.Equal(t, first, *before.SchemaID)

	// Make the row look like a projected catalogue ancestor, so the assertion
	// below shows the refresh leaving the project's tree state alone rather than
	// writing the insert default back.
	_, err := h.db.NewRaw(`
		UPDATE kb.project_object_schema_registry SET projected = true WHERE id = ?
	`, before.ID).Exec(h.ctx)
	require.NoError(t, err)

	second := h.pendingPack(t, JSONMap{
		"Person": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":  map[string]any{"type": "string"},
				"email": map[string]any{"type": "string"},
			},
		},
	})
	h.apply(t, second, "Person")

	after := h.refreshedRow(t, "Person")
	require.Contains(t, string(after.JSONSchema), `"email"`, "the refreshed definition must reach the materialised row")
	require.Equal(t, 2, after.SchemaVersion, "a definition refresh must be a versioned update")

	require.NotNil(t, after.ParentType)
	require.Equal(t, "Thing", *after.ParentType, "a refresh keeps the stored parent")
	require.True(t, after.Projected, "a refresh keeps the project's projected flag")
	require.NotNil(t, after.SchemaID)
	require.Equal(t, second, *after.SchemaID, "the refresh adopts the applied pack's schema_id")

	// The registry listing prefers the row over pack synthesis, so it is the
	// read path this fix has to satisfy.
	catalogue, err := schemaregistry.NewShippedCatalogue()
	require.NoError(t, err)
	registry := schemaregistry.NewRepository(h.db, catalogue)
	entries, err := registry.GetProjectTypes(h.ctx, h.projectID.String(), schemaregistry.ListTypesQuery{})
	require.NoError(t, err)
	listed := make(map[string]schemaregistry.SchemaRegistryEntryDTO, len(entries))
	for _, entry := range entries {
		listed[entry.Type] = entry
	}
	person, ok := listed["Person"]
	require.True(t, ok, "the materialised type must be listed")
	require.Contains(t, string(person.JSONSchema), `"email"`, "the registry listing must serve the refreshed definition")
	require.Equal(t, 2, person.SchemaVersion)

	// Both definitions stay in the history: the refresh must not overwrite the
	// snapshot the first apply recorded.
	versions := h.versionHistory(t, "Person")
	require.Len(t, versions, 2, "the history must keep the old and the new definition")
	require.Equal(t, 2, versions[0].SchemaVersion)
	require.Contains(t, string(versions[0].JSONSchema), `"email"`)
	require.Equal(t, 1, versions[1].SchemaVersion)
	require.Contains(t, string(versions[1].JSONSchema), `"name"`)
	require.NotContains(t, string(versions[1].JSONSchema), `"email"`, "the v1 snapshot must keep the first definition")
}

// TestMaybeAutoApplyRefreshesWithoutManufacturingAVersion pins the other side of
// the versioned update: re-applying an unchanged definition writes nothing, so a
// periodic re-apply does not grow the registry history for free.
func TestMaybeAutoApplyRefreshesWithoutManufacturingAVersion(t *testing.T) {
	h := newTreeHarness(t, "autoapply_refresh_noop")

	definition := JSONMap{
		"Person": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
		},
	}
	first := h.pendingPack(t, definition)
	h.apply(t, first, "Person")
	before := h.refreshedRow(t, "Person")

	second := h.pendingPack(t, definition)
	h.apply(t, second, "Person")

	after := h.refreshedRow(t, "Person")
	require.Equal(t, before.SchemaVersion, after.SchemaVersion, "an unchanged re-apply must not bump the version")
	require.Equal(t, string(before.JSONSchema), string(after.JSONSchema))
	require.Len(t, h.versionHistory(t, "Person"), 1)
}

// TestMaybeAutoApplyRefusesARefreshIncompatibleWithTheStoredParent is #1336's
// refusal half: the row keeps its stored parent, so the refreshed definition is
// proved against that parent — not against a parent the pack declares and the
// apply discards. A definition whose inherited override conflicts with the
// stored parent must refuse the whole apply: nothing installed, no version
// bumped, no generation bumped.
func TestMaybeAutoApplyRefusesARefreshIncompatibleWithTheStoredParent(t *testing.T) {
	h := newTreeHarness(t, "autoapply_refresh_refuse")

	first := h.pendingPack(t, JSONMap{
		"Company": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code": map[string]any{"type": "integer"},
			},
		},
		"Person": map[string]any{
			"type":   "object",
			"parent": "Company",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
		},
	})
	h.apply(t, first, "Company", "Person")
	require.Equal(t, 1, h.reader.bumped)

	before := h.refreshedRow(t, "Person")
	require.NotNil(t, before.ParentType)
	require.Equal(t, "Company", *before.ParentType)

	// The second pack redeclares Person under Organization, which would accept
	// the incompatible override. The row still stores Company, so the apply must
	// judge the refreshed definition against Company and refuse.
	second := h.pendingPack(t, JSONMap{
		"Person": map[string]any{
			"type":   "object",
			"parent": "Organization",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
				"code": map[string]any{"type": "string"},
			},
		},
		"Organization": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"code": map[string]any{"type": "string"},
			},
		},
	})
	h.apply(t, second, "Person", "Organization")

	require.Equal(t, 1, h.reader.bumped, "a refused refresh must not bump the schema generation")
	require.Equal(t, 0, h.assignmentCount(t, second), "a refused refresh must install nothing")
	require.True(t, h.packPending(t, second), "the refused pack must stay in review")

	after := h.refreshedRow(t, "Person")
	require.Equal(t, before.SchemaVersion, after.SchemaVersion, "a refused refresh must not bump the version")
	require.Equal(t, string(before.JSONSchema), string(after.JSONSchema), "a refused refresh must not half-write the definition")
	require.NotNil(t, after.ParentType)
	require.Equal(t, "Company", *after.ParentType, "a refused refresh must leave the stored parent alone")
	require.NotContains(t, string(after.JSONSchema), `"code"`)

	autoApplied, report := h.jobReport(t)
	require.True(t, autoApplied, "the decision must be recorded so the pack is not retried silently")
	require.Equal(t, false, report["applied"])
	declined, _ := report["declined"].(string)
	require.Contains(t, declined, "type tree refused")
	require.Contains(t, declined, "code", "the recorded reason must name the conflicting property")
}

// TestMaybeAutoApplyDoesNotRefreshATypeItDoesNotOwn is the provenance half of
// #1336: a discovery pack that reuses the name of a project-authored type must
// not rewrite that type's definition. A discovery apply materialises a type by
// inserting a row whose schema_id points at the discovered pack it installed; a
// row with no such pointer (a project-authored `custom` row, or one installed from
// another pack) is not discovery's to redefine. The apply preserves it, reports it
// under preserved_types, and still installs the pack.
func TestMaybeAutoApplyDoesNotRefreshATypeItDoesNotOwn(t *testing.T) {
	h := newTreeHarness(t, "autoapply_refresh_curated")

	_, err := h.db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, ui_config,
			 extraction_config, enabled, parent_type, projected)
		VALUES (?, 'Person', 'custom', 1,
		        '{"type":"object","properties":{"name":{"type":"string"}}}'::jsonb,
		        '{"label":"Curated"}'::jsonb, '{}'::jsonb, true, 'Thing', false)
	`, h.projectID).Exec(h.ctx)
	require.NoError(t, err)

	before := h.refreshedRow(t, "Person")

	pack := h.pendingPack(t, JSONMap{
		"Person": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":  map[string]any{"type": "string"},
				"email": map[string]any{"type": "string"},
			},
		},
	})
	h.apply(t, pack, "Person")

	after := h.refreshedRow(t, "Person")
	require.Equal(t, before.ID, after.ID)
	require.Equal(t, string(before.JSONSchema), string(after.JSONSchema),
		"a project-authored definition must not be rewritten by the auto-apply path")
	require.NotContains(t, string(after.JSONSchema), `"email"`)
	require.Equal(t, string(before.UIConfig), string(after.UIConfig),
		"a curated ui_config must not be rewritten")
	require.Nil(t, after.SchemaID, "the curated row must keep its NULL schema_id")
	require.Equal(t, before.SchemaVersion, after.SchemaVersion,
		"a preserved row must not bump its version")
	require.Len(t, h.versionHistory(t, "Person"), 1,
		"a preserved row must not manufacture a version snapshot")

	require.Equal(t, 1, h.assignmentCount(t, pack),
		"the pack still installs; only the curated definition is left alone")

	autoApplied, report := h.jobReport(t)
	require.True(t, autoApplied)
	preserved, ok := report["preserved_types"].([]any)
	require.True(t, ok, "the apply must report the held types it preserved: %v", report)
	require.Contains(t, preserved, "Person")
}

// TestMaybeAutoApplyKeepsACuratedUIConfigWhenThePackDeclaresNone covers the other
// half of the review's finding: a discovered type's json_schema refresh must not
// carry an empty ui_config over a value the project curated. Only a UI config the
// pack actually declares is written.
func TestMaybeAutoApplyKeepsACuratedUIConfigWhenThePackDeclaresNone(t *testing.T) {
	h := newTreeHarness(t, "autoapply_refresh_ui_kept")

	first := h.pendingPack(t, JSONMap{
		"Person": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
		},
	})
	h.apply(t, first, "Person")

	_, err := h.db.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET ui_config = '{"label":"Curated"}'::jsonb
		WHERE project_id = ? AND lower(type_name) = lower('Person')
	`, h.projectID).Exec(h.ctx)
	require.NoError(t, err)

	second := h.pendingPack(t, JSONMap{
		"Person": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name":  map[string]any{"type": "string"},
				"email": map[string]any{"type": "string"},
			},
		},
	})
	h.apply(t, second, "Person")

	after := h.refreshedRow(t, "Person")
	require.Contains(t, string(after.JSONSchema), `"email"`,
		"the definition refresh must still reach the discovery-owned row")
	require.Contains(t, string(after.UIConfig), `"Curated"`,
		"a pack that declares no UI metadata must not erase the curated value")
	require.Equal(t, 2, after.SchemaVersion)
}

// TestMaybeAutoApplyWritesADeclaredUIConfigToADiscoveredType pins the positive
// side of the ui_config rule: a pack that does declare UI metadata for a type it
// owns still refreshes it. Without this, "never write ui_config" would pass the
// test above while silently dropping every pack-declared UI hint.
func TestMaybeAutoApplyWritesADeclaredUIConfigToADiscoveredType(t *testing.T) {
	h := newTreeHarness(t, "autoapply_refresh_ui_declared")

	definition := JSONMap{
		"Person": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string"},
			},
		},
	}
	first := h.pendingPack(t, definition)
	h.apply(t, first, "Person")

	second := h.pendingPack(t, definition)
	uiConfigs, err := json.Marshal(JSONMap{
		"Person": map[string]any{"label": "Person", "color": "blue"},
	})
	require.NoError(t, err)
	_, err = h.db.NewRaw(`
		UPDATE kb.graph_schemas SET ui_configs = ?::jsonb WHERE id = ?
	`, string(uiConfigs), second).Exec(h.ctx)
	require.NoError(t, err)

	h.apply(t, second, "Person")

	after := h.refreshedRow(t, "Person")
	require.Contains(t, string(after.UIConfig), `"blue"`,
		"a pack-declared ui_config must reach the discovery-owned row")
	require.Equal(t, 2, after.SchemaVersion,
		"a ui-config-only refresh is a versioned update, not a silent overwrite")
}
