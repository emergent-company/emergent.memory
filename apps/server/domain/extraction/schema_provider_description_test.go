package extraction

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMergeSchemaAssignmentsFallsBackToUIConfigDescription pins the existing-pack
// half of #1806: discovery before the fix wrote a type description into
// ui_configs but not into the object definition, and a pack is not regenerated to
// pick up the fix. The extraction prompt renders the definition's description, so
// the provider must fall back to ui_configs[type].description when the definition
// carries none — while a definition's own description still wins.
func TestMergeSchemaAssignmentsFallsBackToUIConfigDescription(t *testing.T) {
	assignments := []ProjectMemorySchema{{
		MemorySchema: &GraphMemorySchema{
			ObjectTypeSchemas: json.RawMessage(`{
				"TurbochargerFrame": {"type":"object","properties":{"serial":{"type":"string"}}},
				"Component": {"type":"object","description":"A part of a larger assembly.","properties":{}},
				"Undocumented": {"type":"object","properties":{}}
			}`),
			UIConfigs: JSON{
				"TurbochargerFrame": map[string]interface{}{
					"icon":        "box",
					"description": " A cast frame that carries the turbocharger. ",
				},
				"Component": map[string]interface{}{
					"description": "UI wording that must not shadow the definition.",
				},
			},
		},
	}}

	declared, offered, _ := mergeSchemaAssignments(assignments, schemaReadOptions{})

	require.Equal(t, "A cast frame that carries the turbocharger.", declared["TurbochargerFrame"].Description,
		"a pack with no definition description must serve the ui_configs description")
	require.Equal(t, "A part of a larger assembly.", declared["Component"].Description,
		"the definition's own description wins over ui_configs")
	require.Empty(t, declared["Undocumented"].Description,
		"a type with no description anywhere stays bare")
	require.Contains(t, offered, "TurbochargerFrame")
}
