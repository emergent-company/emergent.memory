package schemas_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// registryRowCounts counts the project's registry rows by liveness.
func registryRowCounts(t *testing.T, ctx context.Context, db bun.IDB, projectID string) (live, superseded int) {
	t.Helper()
	var row struct {
		Live       int `bun:"live"`
		Superseded int `bun:"superseded"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT
		    count(*) FILTER (WHERE superseded_at IS NULL)     AS live,
		    count(*) FILTER (WHERE superseded_at IS NOT NULL) AS superseded
		FROM kb.project_object_schema_registry
		WHERE project_id = ?
	`, projectID).Scan(ctx, &row))
	return row.Live, row.Superseded
}

// TestAssignPackWithTypesAfterRegistrySupersede is the #1803 regression: a pack
// re-assigned to a project whose registry rows are all superseded must restore
// its types instead of failing the whole install on the uniqueness index.
//
// The planner reads live rows only, so a superseded row that keeps its declared
// spelling is invisible to it: the type is planned as `install`, the INSERT is
// attempted, and a whole-table unique index used to reject it with a 23505. The
// install then rolled back, and the project (whose client had already detached
// the previous pack) was left offering no types at all. 00352 makes the
// uniqueness predicate partial on `superseded_at IS NULL`, matching the reads:
// a superseded row is history, not a claim on the spelling.
func TestAssignPackWithTypesAfterRegistrySupersede(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	pack := insertInstallPack(t, ctx, db, "superseded-reinstall", "1.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"}}},
		{"name":"Organization","properties":{"title":{"type":"string"}}}
	]`)

	first, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: pack.ID})
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"Organization", "Person"}, first.InstalledTypes)
	live, superseded := registryRowCounts(t, ctx, db, projectID)
	require.Equal(t, 2, live)
	require.Equal(t, 0, superseded)

	// Supersede every live row while keeping its declared spelling — the state a
	// prune or a soft delete leaves, and the one the issue reproduced.
	_, err = db.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET superseded_at = now()
		WHERE project_id = ? AND superseded_at IS NULL
	`, projectID).Exec(ctx)
	require.NoError(t, err)
	live, superseded = registryRowCounts(t, ctx, db, projectID)
	require.Equal(t, 0, live)
	require.Equal(t, 2, superseded)

	// Re-assigning used to 500 with a duplicate-key error and roll back, leaving
	// the project with no live type.
	second, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: pack.ID})
	require.NoError(t, err, "a re-assign over superseded rows must restore the pack's types")
	require.ElementsMatch(t, []string{"Organization", "Person"}, second.InstalledTypes)

	// A fresh live row per declared type sits beside its archived history row,
	// which is kept: the partial uniqueness index only constrains live rows.
	live, superseded = registryRowCounts(t, ctx, db, projectID)
	require.Equal(t, 2, live)
	require.Equal(t, 2, superseded)

	compiled, err := repo.GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)
	owners := make(map[string]string, len(compiled.ObjectTypes))
	for _, objectType := range compiled.ObjectTypes {
		owners[objectType.Name] = objectType.SchemaName
	}
	require.Equal(t, pack.Name, owners["Person"])
	require.Equal(t, pack.Name, owners["Organization"])
}
