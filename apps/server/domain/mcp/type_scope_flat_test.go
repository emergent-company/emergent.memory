package mcp

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemas"
)

// TestTypeScopeToolLayerNeverReadsTheTypeTree is task 7.3's grep guard: the MCP
// tool layer applies an exact-membership test to the flat scope it reads from
// context, and must never resolve the type tree itself. Expansion is the
// executor's job at derivation (design D11); a tree lookup here would be a
// second, silent derivation that could disagree with the run's scope.
//
// It scans the package's own non-test sources, so it fails if a later change adds
// a resolver or tree-expansion call to a tool path instead of relying on the
// context scope.
func TestTypeScopeToolLayerNeverReadsTheTypeTree(t *testing.T) {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)

	forbidden := []string{
		"NewTypeTreeResolver(",
		".Descendants(",
		"ExpandObjectTypeScope(",
		"LoadTypeTreeState(",
		"LoadTypeTreeShape(",
	}
	scanned := 0
	sawService := false
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		scanned++
		if name == "service.go" {
			sawService = true
		}
		src, err := os.ReadFile(name)
		require.NoError(t, err)
		text := string(src)
		for _, call := range forbidden {
			if strings.Contains(text, call) {
				t.Errorf("%s calls %s: the tool layer must apply the flat context scope, not resolve the type tree", name, call)
			}
		}
	}
	// A scan that found nothing would pass vacuously, so pin that it read the
	// package and a known tool-layer file in it.
	require.Greater(t, scanned, 0, "the guard must scan at least one non-test source file")
	require.True(t, sawService, "the guard must scan service.go; a moved/renamed tree would otherwise pass vacuously")
}

// queryEntitiesScoped executes entity-query under the given type scope and
// decodes the result, so the read-path test drives the real handler and the real
// exact-membership check rather than a scope method directly.
func queryEntitiesScoped(t *testing.T, svc *Service, ctx context.Context, projectID string, args map[string]any) (QueryEntitiesResult, error) {
	t.Helper()
	res, err := svc.executeQueryEntities(ctx, projectID, args)
	if err != nil {
		return QueryEntitiesResult{}, err
	}
	text := toolResultText(t, res, nil)
	var env struct {
		OK   bool                `json:"ok"`
		Data QueryEntitiesResult `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(text), &env))
	require.True(t, env.OK, "entity-query envelope ok=false: %s", text)
	return env.Data, nil
}

// TestReadPathDescendantOfAllowedTypeIsReturned is task 7.4's real read-path
// check. It seeds a real type tree and real graph objects, derives the scope
// through the real schemas repository (the executor's expansion seam), and then
// drives the real `entity-query` handler:
//
//   - a Movie, parented to the allowed CreativeWork, is returned because the
//     derived scope contains it; and
//   - an Organization, a sibling under Thing, is refused by the same handler
//     because it is not in the derived scope.
//
// The pre-expansion scope (CreativeWork only) is asserted to refuse Movie, which
// is what makes this a fail-first proof of the expansion rather than of the
// scope shape.
func TestReadPathDescendantOfAllowedTypeIsReturned(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)

	tree := []struct {
		name   string
		parent string
	}{
		{"Thing", ""},
		{"CreativeWork", "Thing"},
		{"Movie", "CreativeWork"},
		{"Novel", "CreativeWork"},
		{"Person", "Thing"},
		{"Organization", "Thing"},
	}
	for _, row := range tree {
		var parentArg any
		if row.parent != "" {
			parentArg = row.parent
		}
		_, err := db.ExecContext(context.Background(), `
			INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
			VALUES (?, ?, 'custom', 1, '{"type":"object","properties":{}}', ?, false, true)
		`, projectID, row.name, parentArg)
		require.NoError(t, err)
	}

	movieID := insertGraphObject(t, db, projectID, "Movie", "movie-1")
	insertGraphObject(t, db, projectID, "Organization", "org-1")

	repo := schemas.NewRepository(db, slog.Default())
	expanded, err := repo.ExpandObjectTypeScope(context.Background(), projectID, []string{"CreativeWork"})
	require.NoError(t, err)
	require.Equal(t, []string{"CreativeWork", "Movie", "Novel"}, expanded,
		"the derivation must expand the allowed parent to its descendants")

	svc := &Service{db: db}

	t.Run("the unexpanded allowlist refuses the descendant", func(t *testing.T) {
		ctx := scopedCtx([]string{"CreativeWork"}, nil)
		_, err := queryEntitiesScoped(t, svc, ctx, projectID, map[string]any{"type_name": "Movie"})
		require.Error(t, err, "before expansion, a parent does not allow its child")
	})

	t.Run("the derived scope returns the descendant", func(t *testing.T) {
		ctx := scopedCtx(expanded, nil)
		out, err := queryEntitiesScoped(t, svc, ctx, projectID, map[string]any{"type_name": "Movie"})
		require.NoError(t, err)
		require.Len(t, out.Entities, 1)
		require.Equal(t, movieID, out.Entities[0].ID)
		require.Equal(t, "Movie", out.Entities[0].Type)
	})

	t.Run("the excluded sibling stays refused", func(t *testing.T) {
		ctx := scopedCtx(expanded, nil)
		_, err := queryEntitiesScoped(t, svc, ctx, projectID, map[string]any{"type_name": "Organization"})
		require.Error(t, err, "a sibling of the allowed type must not be reachable")
	})

	// The same two cases through the search read path, so 7.4's "search-* and
	// entity-*" both drive a real handler.
	insertSearchEntity(t, db, projectID, "Movie", "movie/search", "", "Movie Search Hit", "", time.Now())
	insertSearchEntity(t, db, projectID, "Organization", "org/search", "", "Organization Search Hit", "", time.Now())

	t.Run("search refuses the descendant before expansion", func(t *testing.T) {
		ctx := scopedCtx([]string{"CreativeWork"}, nil)
		_, err := svc.executeSearchEntities(ctx, projectID, map[string]any{"query": "Movie", "type_name": "Movie"})
		require.Error(t, err, "before expansion, a parent does not allow its child on search either")
	})

	t.Run("search returns the descendant under the derived scope", func(t *testing.T) {
		ctx := scopedCtx(expanded, nil)
		res, err := svc.executeSearchEntities(ctx, projectID, map[string]any{"query": "Movie", "type_name": "Movie"})
		require.NoError(t, err)
		text := toolResultText(t, res, nil)
		var env struct {
			OK   bool                 `json:"ok"`
			Data SearchEntitiesResult `json:"data"`
		}
		require.NoError(t, json.Unmarshal([]byte(text), &env))
		require.True(t, env.OK, "entity-search envelope ok=false: %s", text)
		require.NotEmpty(t, env.Data.Entities, "the descendant must be returned by search")
		for _, e := range env.Data.Entities {
			require.Equal(t, "Movie", e.Type, "search under the derived scope must only return the allowed descendant")
		}
	})

	t.Run("search keeps the excluded sibling refused", func(t *testing.T) {
		ctx := scopedCtx(expanded, nil)
		_, err := svc.executeSearchEntities(ctx, projectID, map[string]any{"query": "Organization", "type_name": "Organization"})
		require.Error(t, err, "a sibling of the allowed type must not be reachable on search either")
	})
}
