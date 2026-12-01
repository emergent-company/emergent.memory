package schemas

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The resolver is the seam the object write path, the property-validation tool
// and the DB test harness all share (graph.EffectiveTypeResolver). It adds no
// rule of its own: it must hand graph.ResolveTypeSet's answer back unchanged —
// ancestor chain, child-first property merge and the required union — because a
// caller that validated against the child's declaration alone would accept a
// value the ancestor's bound, enum or required entry refuses.
func TestEffectiveTypeResolverReturnsTheResolvedSet(t *testing.T) {
	declared := map[string]json.RawMessage{
		"FixtureMachine": mustRawJSON(t, map[string]any{
			"parent": RootTypeName,
			"properties": map[string]any{
				"runtime":   map[string]any{"type": "integer", "maximum": 240},
				"hullClass": map[string]any{"type": "string", "enum": []string{"compact", "full"}},
				"color":     map[string]any{"type": "string", "description": "machinery color"},
			},
			"required": []string{"runtime"},
		}),
		"FixtureVehicle": mustRawJSON(t, map[string]any{
			"parent": "FixtureMachine",
		}),
		"FixtureCar": mustRawJSON(t, map[string]any{
			"parent": "FixtureVehicle",
			"properties": map[string]any{
				"vin":   map[string]any{"type": "string"},
				"color": map[string]any{"type": "string", "description": "car color"},
			},
		}),
	}

	resolver := NewEffectiveTypeResolver()
	resolved, err := resolver.ResolveEffectiveTypes(declared)
	require.NoError(t, err)
	require.Len(t, resolved, len(declared))

	car, ok := resolved["FixtureCar"]
	require.True(t, ok, "every declared type must be resolved")
	assert.Equal(t, []string{"FixtureVehicle", "FixtureMachine", RootTypeName}, car.Ancestors)

	var props map[string]map[string]any
	require.NoError(t, json.Unmarshal(car.Properties, &props))

	// Inherited from the grandparent, not declared by the child.
	runtime, ok := props["runtime"]
	require.True(t, ok, "the grandparent's property must be merged in")
	assert.Equal(t, "integer", runtime["type"])
	assert.Equal(t, float64(240), runtime["maximum"])
	assert.Equal(t, []any{"compact", "full"}, props["hullClass"]["enum"])

	// Declared by the child only.
	assert.Equal(t, "string", props["vin"]["type"])

	// Declared on both: the child's declaration wins on the collision.
	assert.Equal(t, "car color", props["color"]["description"])

	// The required union carries the grandparent's entry to the child.
	assert.Equal(t, []string{"runtime"}, car.Required)

	// The direct ancestor still sees its own declaration as its own.
	vehicle, ok := resolved["FixtureVehicle"]
	require.True(t, ok)
	assert.Equal(t, []string{"FixtureMachine", RootTypeName}, vehicle.Ancestors)
	assert.Equal(t, []string{"runtime"}, vehicle.Required)
}

// A declaration the resolver cannot decode must be reported, not silently
// treated as declaring nothing: the write path falls back to the declared set
// and logs on this error rather than validating against an empty schema.
func TestEffectiveTypeResolverReportsAnUndecodableDeclaration(t *testing.T) {
	_, err := NewEffectiveTypeResolver().ResolveEffectiveTypes(map[string]json.RawMessage{
		"FixtureBroken": json.RawMessage(`{"parent":`),
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "FixtureBroken")
}

func mustRawJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return raw
}
