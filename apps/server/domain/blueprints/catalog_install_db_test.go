package blueprints

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// installedRegistryRow is the registry state an install persists for one type.
type installedRegistryRow struct {
	TypeName  string  `bun:"type_name"`
	Parent    *string `bun:"parent_type"`
	Source    string  `bun:"source"`
	Projected bool    `bun:"projected"`
}

// TestInstallCatalogWritesNoReservedRootRow is design D3 measured on the real
// install path: installing a catalogue type projects its ancestor closure, but
// the reserved root stays implicit — it has no registry row, so the compiled
// view, the extraction allowlist and discovery's existing-type list never
// present it as an installed type.
func TestInstallCatalogWritesNoReservedRootRow(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	svc, _, _ := newMigrationService(t, db)

	res, err := svc.InstallCatalog(context.Background(), projectID, uuid.NewString(), []string{"Movie"},
		CatalogPackOptions{Name: "schemaorg-catalog", Version: "1.0.0"}, false, nil)
	require.NoError(t, err)

	require.Contains(t, res.Types, "Movie")
	for _, name := range res.Types {
		require.False(t, strings.EqualFold(name, catalog.RootTypeName),
			"the reserved root is implicit and must not be reported as a declared type")
	}

	var rows []installedRegistryRow
	require.NoError(t, db.NewRaw(`
		SELECT type_name, parent_type, source, projected
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
		ORDER BY type_name`, projectID).Scan(context.Background(), &rows))

	byName := make(map[string]installedRegistryRow, len(rows))
	for _, row := range rows {
		byName[row.TypeName] = row
	}
	_, hasRoot := byName[catalog.RootTypeName]
	require.False(t, hasRoot, "the install must write no row for the reserved root")

	movie, ok := byName["Movie"]
	require.True(t, ok, "the requested type is installed")
	require.NotNil(t, movie.Parent)
	require.Equal(t, "CreativeWork", *movie.Parent, "the ancestor closure supplies Movie's parent")

	creative, ok := byName["CreativeWork"]
	require.True(t, ok, "the ancestor below the root is materialised")
	require.NotNil(t, creative.Parent)
	require.Equal(t, catalog.RootTypeName, *creative.Parent,
		"a top-level type's edge names the reserved root, which resolves without a row")
}

// TestInstallCatalogRefusesAReservedRootOnlyRequest pins the companion case: a
// request that names only the implicit root declares nothing, so it is refused
// rather than materialising an empty pack.
func TestInstallCatalogRefusesAReservedRootOnlyRequest(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	svc, _, _ := newMigrationService(t, db)

	_, err := svc.InstallCatalog(context.Background(), projectID, uuid.NewString(), []string{catalog.RootTypeName},
		CatalogPackOptions{Name: "schemaorg-catalog", Version: "1.0.0"}, false, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "reserved root")

	var rows []installedRegistryRow
	require.NoError(t, db.NewRaw(`
		SELECT type_name, parent_type, source, projected
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL`, projectID).Scan(context.Background(), &rows))
	require.Empty(t, rows, "a refused request writes no registry row")
}
