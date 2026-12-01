package discoveryjobs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestIncludedTypesToDiscoveredCarriesParent pins that the create-mode finalize
// hands the extraction-prompt builders the same tree the pack is built with: a
// catalog-derived parent on the request's type must survive the projection
// instead of producing a flat prompt input (#1665).
func TestIncludedTypesToDiscoveredCarriesParent(t *testing.T) {
	discovered := includedTypesToDiscovered([]IncludedType{
		{
			TypeName:           "Movie",
			Parent:             "CreativeWork",
			Description:        "A film.",
			Properties:         map[string]any{"title": map[string]any{"type": "string"}},
			RequiredProperties: []string{"title"},
			ExampleInstances:   []any{"Casablanca"},
			Frequency:          4,
		},
		{TypeName: "Person"}, // no edge: stays a child of the reserved root
	})

	require.Len(t, discovered, 2)
	require.Equal(t, "CreativeWork", discovered[0].Parent, "the catalogue edge must be carried")
	require.Equal(t, "Movie", discovered[0].TypeName)
	require.Equal(t, "A film.", discovered[0].Description)
	require.Equal(t, []string{"title"}, discovered[0].RequiredProperties)
	require.Equal(t, 4, discovered[0].Frequency)
	require.Empty(t, discovered[1].Parent)
}
