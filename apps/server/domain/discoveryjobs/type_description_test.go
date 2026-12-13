package discoveryjobs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestTypesToObjectSchemasCarriesDescription pins the discovery-run half of
// #1806: the pack's object definition must carry the type's description, not
// only the side-channel ui_configs entry. BuildEntityExtractionPrompt renders the
// description from the definition, so a definition without it hands extraction a
// bare list of type names even though the UI shows the description.
func TestTypesToObjectSchemasCarriesDescription(t *testing.T) {
	svc := &Service{log: quietLogger()}

	const description = "A cast frame that carries the turbocharger and its mounts."
	schemas := svc.typesToObjectSchemas([]DiscoveredType{{
		TypeName:    "TurbochargerFrame",
		Description: description,
		Properties:  map[string]any{"serial": map[string]any{"type": "string"}},
	}})

	definition, ok := schemas["TurbochargerFrame"].(map[string]any)
	require.True(t, ok, "expected a pack-shaped definition")
	require.Equal(t, description, definition["description"],
		"the object definition must carry the description extraction renders")
}

// TestBuildIncludedTypeSchemasCarriesDescription pins the finalize half of the
// same bug: buildIncludedTypeSchemas wrote the description only into ui_configs,
// so a manually finalized pack reached extraction with no type descriptions.
func TestBuildIncludedTypeSchemasCarriesDescription(t *testing.T) {
	svc := &Service{log: quietLogger()}

	const description = "An identified market segment the product sells into."
	objects, uis := svc.buildIncludedTypeSchemas([]IncludedType{{
		TypeName:    "MarketSegment",
		Description: description,
		Properties:  map[string]any{"name": map[string]any{"type": "string"}},
	}})

	definition, ok := objects["MarketSegment"].(map[string]any)
	require.True(t, ok, "expected a pack-shaped definition")
	require.Equal(t, description, definition["description"],
		"the finalized definition must carry the description extraction renders")
	require.Contains(t, uis, "MarketSegment",
		"the UI config is still written; the definition is the addition")
}

// TestGeneratedDefinitionCarriesDescription pins the rich-finalize rebuild path,
// which reconstructs a definition from a converged DiscoveredType. It re-attaches
// type-level extras, but the description must be there even when the generated
// definition it came from carried none (the pre-#1806 pack shape).
func TestGeneratedDefinitionCarriesDescription(t *testing.T) {
	svc := &Service{log: quietLogger()}

	const description = "A framework a web service is built on."
	definition := svc.generatedDefinition(DiscoveredType{
		TypeName:    "WebFramework",
		Description: description,
		Properties:  map[string]any{"name": map[string]any{"type": "string"}},
	}, map[string]JSONMap{})

	require.Equal(t, description, definition["description"],
		"the rebuilt definition must not drop the converged type's description")
}

// TestDescriptionAloneIsNotARedefinition pins the reconcile interaction: now that
// the pack builder emits a description, a registered declaration that has none
// must not read as a redefinition on every run. Description is prose about the
// type, not part of its structural declaration.
func TestDescriptionAloneIsNotARedefinition(t *testing.T) {
	declared := JSONMap{
		"type":       "object",
		"properties": map[string]any{"serial": map[string]any{"type": "string"}},
	}
	proposed := map[string]any{
		"type":        "object",
		"description": "A cast frame.",
		"properties":  map[string]any{"serial": map[string]any{"type": "string"}},
	}

	_, different := extensionFor("TurbochargerFrame", proposed, declared, DiscoveredType{TypeName: "TurbochargerFrame"})
	require.False(t, different,
		"a differently phrased description must not be reported as a redefinition")
}
