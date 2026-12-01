package discoveryjobs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMergeObjectSchemaValuesKeepsExistingPropertiesAndUnionsRequired pins the
// property-collision rule reconcile applies when a run rediscovers a type that is
// already in the project's pending pack (service.go:3174 mergeObjectSchemaValues,
// called from reconcileDiscoveredSchema at :2954): on a colliding property key the
// definition already in the pack wins, a key the pack does not hold is added from
// this run, and `required` is the sorted union of both sides.
//
// The losing direction would be silent and expensive: discovery re-invents
// `title` as a number on some later run, and letting that win would change the
// shape of a type the project has already reviewed.
func TestMergeObjectSchemaValuesKeepsExistingPropertiesAndUnionsRequired(t *testing.T) {
	existing := map[string]any{
		"type":        "object",
		"description": "the description the pack already carries",
		"properties": map[string]any{
			"title":  map[string]any{"type": "string"},
			"rating": map[string]any{"type": "number"},
		},
		// A pack read back from JSONB holds []any, not []string.
		"required": []any{"title"},
	}
	incoming := map[string]any{
		"type":        "object",
		"description": "what this run discovered",
		"properties": map[string]any{
			"title": map[string]any{"type": "number"},
			"isbn":  map[string]any{"type": "string"},
		},
		"required": []string{"isbn"},
	}

	merged := mergeObjectSchemaValues(existing, incoming).(map[string]any)

	properties := merged["properties"].(map[string]any)
	require.Equal(t, map[string]any{"type": "string"}, properties["title"],
		"a colliding property keeps the definition already in the pack")
	require.Equal(t, map[string]any{"type": "number"}, properties["rating"],
		"a property only the pack declares survives")
	require.Equal(t, map[string]any{"type": "string"}, properties["isbn"],
		"a property only this run declares is added")

	require.Equal(t, []string{"isbn", "title"}, merged["required"],
		"required is the union of both sides, in sorted order")

	// The asymmetry worth knowing about: `properties` is existing-wins, but a
	// scalar top-level field is replaced by this run's value (service.go:3196).
	// A reviewer reading the property rule may assume `description` is curated
	// too; it is not. The same branch is what lets a rediscovered catalogue
	// parent be written into the pack, while `planInstallTypeTree` still refuses
	// to re-parent a live row (keepStoredEdges).
	require.Equal(t, "what this run discovered", merged["description"],
		"a scalar field comes from this run, unlike a property definition")
}

// TestMergePropertyMapsAddsWithoutOverwriting pins the same rule one level down,
// where the two map shapes the caller can pass (a decoded pack and a freshly
// built definition) still have to merge by key.
func TestMergePropertyMapsAddsWithoutOverwriting(t *testing.T) {
	existing := map[string]any{"title": "pack", "rating": "pack"}
	incoming := map[string]any{"title": "run", "isbn": "run"}

	merged := mergePropertyMaps(existing, incoming).(map[string]any)

	require.Equal(t, "pack", merged["title"], "the pack's definition wins a collision")
	require.Equal(t, "pack", merged["rating"])
	require.Equal(t, "run", merged["isbn"], "a key only this run declares is added")
}
