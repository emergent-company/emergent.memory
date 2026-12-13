package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/search"
)

// toolDefByName resolves a tool definition by name through the service index,
// which includes the deprecated per-verb aliases. The consolidated catalog
// advertises `entity`, but the alias keeps the exact schema these tests pin.
func toolDefByName(t *testing.T, svc *Service, name string) ToolDefinition {
	t.Helper()
	// Rebuild the index for this service so a per-service configuration (for
	// example entityQueryFullMaxLimit) is reflected in the definition.
	svc.GetToolDefinitions()
	def := svc.GetToolByName(name)
	if def == nil {
		t.Fatalf("tool %q not found in the catalog index", name)
	}
	return *def
}

// =============================================================================
// min_score schema exposure
// =============================================================================

func TestGetToolDefinitions_MinScoreSchema(t *testing.T) {
	svc := &Service{}

	searchTools := []string{"search-hybrid", "search-semantic"}
	for _, name := range searchTools {
		t.Run(name, func(t *testing.T) {
			tool := toolDefByName(t, svc, name)
			prop, ok := tool.InputSchema.Properties["min_score"]
			require.True(t, ok, "tool %q must expose a min_score property", name)
			assert.Equal(t, "number", prop.Type)
			assert.NotEmpty(t, prop.Description)
		})
	}
}

// =============================================================================
// parseMinScoreArg
// =============================================================================

func TestParseMinScoreArg(t *testing.T) {
	tests := []struct {
		name    string
		args    map[string]any
		want    *float32
		wantErr bool
	}{
		{
			name: "absent argument returns nil",
			args: map[string]any{"query": "foo"},
			want: nil,
		},
		{
			name: "in-range value parsed",
			args: map[string]any{"min_score": 0.4},
			want: float32Ptr(0.4),
		},
		{
			name:    "above range rejected",
			args:    map[string]any{"min_score": 1.5},
			wantErr: true,
		},
		{
			name:    "below range rejected",
			args:    map[string]any{"min_score": -0.1},
			wantErr: true,
		},
		{
			name: "zero allowed",
			args: map[string]any{"min_score": 0.0},
			want: float32Ptr(0),
		},
		{
			name: "one allowed",
			args: map[string]any{"min_score": 1.0},
			want: float32Ptr(1),
		},
		{
			name:    "present non-number string rejected",
			args:    map[string]any{"min_score": "0.4"},
			wantErr: true,
		},
		{
			name:    "present non-number bool rejected",
			args:    map[string]any{"min_score": true},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseMinScoreArg(tt.args)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tt.want == nil {
				assert.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			assert.Equal(t, *tt.want, *got)
		})
	}
}

// =============================================================================
// include_relationships plumbing
// =============================================================================

func TestToolDefinitions_IncludeRelationshipsSchema(t *testing.T) {
	svc := &Service{}

	t.Run("entity-type-list exposes include_relationships", func(t *testing.T) {
		tool := toolDefByName(t, svc, "entity-type-list")
		prop, ok := tool.InputSchema.Properties["include_relationships"]
		require.True(t, ok, "entity-type-list must expose include_relationships")
		assert.Equal(t, "boolean", prop.Type)
		assert.NotEmpty(t, prop.Description)
	})

	t.Run("search-hybrid does not expose include_relationships", func(t *testing.T) {
		tool := toolDefByName(t, svc, "search-hybrid")
		_, ok := tool.InputSchema.Properties["include_relationships"]
		assert.False(t, ok, "search-hybrid must not expose include_relationships (the relationship leg is always skipped for MCP)")
	})
}

func TestBuildHybridUnifiedRequest_IncludeRelationships(t *testing.T) {
	req := buildHybridUnifiedRequest(map[string]any{}, "q", 20, nil, nil, nil, "", false)
	require.NotNil(t, req.IncludeRelationships)
	assert.False(t, *req.IncludeRelationships, "MCP search-hybrid must always skip the relationship leg")
}

func TestBuildHybridUnifiedRequest_ResultTypes(t *testing.T) {
	t.Run("default is graph-only", func(t *testing.T) {
		req := buildHybridUnifiedRequest(map[string]any{}, "q", 20, nil, nil, nil, "", false)
		assert.Equal(t, search.ResultTypeGraph, req.ResultTypes,
			"without include_chunks the request must be graph-only so the chunk leg never runs")
	})

	t.Run("include_chunks enables both", func(t *testing.T) {
		req := buildHybridUnifiedRequest(map[string]any{}, "q", 20, nil, nil, nil, "", true)
		assert.Equal(t, search.ResultTypeBoth, req.ResultTypes,
			"include_chunks=true must run both graph and text legs")
	})
}

// TestBuildHybridUnifiedRequest_NamespaceMapping pins #1910: the default (absent)
// namespace must scope the chunk leg to the null namespace, while "all" stays
// unfiltered and an explicit namespace filters by value.
func TestBuildHybridUnifiedRequest_NamespaceMapping(t *testing.T) {
	t.Run("default namespace scopes chunks to null", func(t *testing.T) {
		req := buildHybridUnifiedRequest(map[string]any{}, "q", 20, nil, nil, nil, "", true)
		assert.True(t, req.NamespaceIsNull,
			"the default MCP search must scope the chunk leg to the null namespace (#1910)")
		assert.Nil(t, req.Namespace)
	})

	t.Run("all is unfiltered", func(t *testing.T) {
		req := buildHybridUnifiedRequest(map[string]any{}, "q", 20, nil, nil, nil, "all", true)
		assert.False(t, req.NamespaceIsNull, `namespace "all" must not scope chunks`)
		assert.Nil(t, req.Namespace)
	})

	t.Run("explicit namespace filters by value", func(t *testing.T) {
		req := buildHybridUnifiedRequest(map[string]any{}, "q", 20, nil, nil, nil, "system", true)
		require.NotNil(t, req.Namespace)
		assert.Equal(t, "system", *req.Namespace)
		assert.False(t, req.NamespaceIsNull)
	})
}

func TestToolDefinitions_IncludeChunksSchema(t *testing.T) {
	svc := &Service{}

	for _, name := range []string{"search-hybrid", "search-semantic"} {
		t.Run(name, func(t *testing.T) {
			tool := toolDefByName(t, svc, name)
			prop, ok := tool.InputSchema.Properties["include_chunks"]
			require.True(t, ok, "tool %q must expose include_chunks", name)
			assert.Equal(t, "boolean", prop.Type)
			assert.NotEmpty(t, prop.Description)
			assert.Equal(t, false, prop.Default, "include_chunks must default to false")
		})
	}
}

// =============================================================================
// filterSearchItemsByScope
// =============================================================================

func TestFilterSearchItemsByScope(t *testing.T) {
	items := []*graph.SearchResultItem{
		{Object: &graph.GraphObjectResponse{Type: "Person"}},
		{Object: &graph.GraphObjectResponse{Type: "Org"}},
		{Object: &graph.GraphObjectResponse{Type: "Dog"}},
		{Object: &graph.GraphObjectResponse{Type: "text_chunk"}},
		nil,
		{Object: nil},
	}

	// nil/unrestricted scope returns the same slice unchanged.
	var nilScope *TypeScope
	assert.Same(t, &items[0], &filterSearchItemsByScope(nilScope, items)[0])

	restricted := NewTypeScope([]string{"Person", "Org"}, nil)
	got := filterSearchItemsByScope(restricted, items)
	// Person + Org allowed, text_chunk let through (chunks are governed by
	// include_chunks, not the agent type-scope), Dog/nil/nil-object dropped.
	require.Len(t, got, 3)
	assert.Equal(t, "Person", got[0].Object.Type)
	assert.Equal(t, "Org", got[1].Object.Type)
	assert.Equal(t, "text_chunk", got[2].Object.Type)
}

// =============================================================================
// executeHybridSearch / executeSemanticSearch — type-scope denied short-circuit
// =============================================================================

// The non-denied executor paths (scope expansion that rewrites `types` to the
// scope allowlist, then maps results) are gated behind s.searchSvc — a concrete
// *search.Service whose only constructor (search.NewService) requires a concrete
// *graph.Service plus a live DB and embedding service. There is no interface
// seam to inject a fake unified search from this package, so those paths are
// covered at the composing-unit level: FilterRequestedObjectTypes
// (type_scope_test.go), buildHybridUnifiedRequest ResultTypes (above), and
// mapUnifiedToSearchResponse's types check (namespace_filter_test.go).
//
// The denied short-circuit is the one executor path reachable without those
// dependencies (the rejection happens before any DB/search work), so it is
// pinned directly here.

func TestExecuteHybridSearch_ScopedForbiddenTypesDenied(t *testing.T) {
	svc := &Service{} // nil db/searchSvc/graphService: rejected before they are reached
	ctx := ContextWithTypeScope(context.Background(), NewTypeScope([]string{"LegalParagraph"}, nil))
	res, err := svc.executeHybridSearch(ctx, "00000000-0000-0000-0000-000000000000", map[string]any{
		"query":          "any",
		"types":          []any{"ForbiddenType"},
		"include_chunks": true,
	})
	env := decodeEnvelope(t, res, err)
	data, ok := env["data"].(map[string]any)
	require.True(t, ok, "envelope must carry a data payload")
	assert.Empty(t, data["data"], "denied scope must short-circuit with zero items (no chunks)")
}

func TestExecuteSemanticSearch_ScopedForbiddenTypesDenied(t *testing.T) {
	svc := &Service{}
	ctx := ContextWithTypeScope(context.Background(), NewTypeScope([]string{"LegalParagraph"}, nil))
	res, err := svc.executeSemanticSearch(ctx, "00000000-0000-0000-0000-000000000000", map[string]any{
		"query":          "any",
		"types":          []any{"ForbiddenType"},
		"include_chunks": true,
	})
	env := decodeEnvelope(t, res, err)
	data, ok := env["data"].(map[string]any)
	require.True(t, ok)
	assert.Empty(t, data["data"], "denied scope must short-circuit with zero items (no chunks)")
}

// =============================================================================
// relationship-list cursor pagination schema
// =============================================================================

// TestToolDefinitions_RelationshipListCursorSchema pins #2031: the response has
// always carried has_more/next_cursor, but the input schema advertised no way to
// replay the cursor, so an agent could not page past the first 100 relationships.
func TestToolDefinitions_RelationshipListCursorSchema(t *testing.T) {
	svc := &Service{}
	tool := toolDefByName(t, svc, "relationship-list")
	prop, ok := tool.InputSchema.Properties["cursor"]
	require.True(t, ok, "relationship-list must expose cursor so next_cursor can be replayed")
	assert.Equal(t, "string", prop.Type)
	assert.NotEmpty(t, prop.Description)
}
