package mcp

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCreateSchemaTypeNodeReadsTheDeclaredParent is the pure half of #1301: the
// create-schema tool handed every type to the registry writer with no parent, so
// the writer could not persist a hierarchy even when the caller declared one.
// These cases pin what "declared" means at the tool's edge.
func TestCreateSchemaTypeNodeReadsTheDeclaredParent(t *testing.T) {
	t.Run("parent and the tree-relevant definition fields are read", func(t *testing.T) {
		def := map[string]any{
			"type_name":  "Movie",
			"parent":     "CreativeWork",
			"properties": map[string]any{"title": map[string]any{"type": "string"}},
			"required":   []any{"title"},
		}
		node, err := createSchemaTypeNode(def)
		require.NoError(t, err)
		require.Equal(t, "Movie", node.Name)
		require.Equal(t, "CreativeWork", node.Parent)
		require.Contains(t, node.Properties, "title")
		require.Equal(t, []string{"title"}, node.Required)
	})

	t.Run("parent_type is accepted and normalised to parent", func(t *testing.T) {
		def := map[string]any{
			"type_name":   "Movie",
			"parent_type": "CreativeWork",
			"properties":  map[string]any{"title": map[string]any{"type": "string"}},
		}
		node, err := createSchemaTypeNode(def)
		require.NoError(t, err)
		require.Equal(t, "CreativeWork", node.Parent)
		require.Equal(t, "CreativeWork", def["parent"],
			"the stored definition must carry the canonical parent key, so a read of the pack sees the same edge")
	})

	t.Run("parent wins when both spellings are present", func(t *testing.T) {
		def := map[string]any{
			"type_name":   "Movie",
			"parent":      "CreativeWork",
			"parent_type": "SomethingElse",
		}
		node, err := createSchemaTypeNode(def)
		require.NoError(t, err)
		require.Equal(t, "CreativeWork", node.Parent)
	})

	t.Run("an omitted parent stays empty for the writer to default to the root", func(t *testing.T) {
		node, err := createSchemaTypeNode(map[string]any{"type_name": "Person"})
		require.NoError(t, err)
		require.Empty(t, node.Parent)
		require.Equal(t, "Person", node.Name)
	})
}
