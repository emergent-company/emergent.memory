package blueprints

// The compiled view a catalogue install produces inherits the reserved root's
// declarations, measured through the real install path (type_tree_root.go in
// domain/schemas). #1515 stopped the install declaring the root — right, since
// the root is implicit and has no row — but the compiled type set is built from
// the pack's declarations, so an install of Movie compiled a Movie that no
// longer carried the properties Thing declares, while its Ancestors still named
// Thing.

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemas"
)

// compiledTypesByProject reads the compiled view and keys it by type name.
func compiledTypesByProject(t *testing.T, repo *schemas.Repository, projectID string) map[string]schemas.ObjectTypeSchema {
	t.Helper()
	resp, err := repo.GetCompiledTypesByProject(context.Background(), projectID)
	require.NoError(t, err)
	byName := make(map[string]schemas.ObjectTypeSchema, len(resp.ObjectTypes))
	for _, tp := range resp.ObjectTypes {
		byName[tp.Name] = tp
	}
	return byName
}

// resolvedPropertyKeys decodes a compiled type's resolved property keys.
func resolvedPropertyKeys(t *testing.T, tp schemas.ObjectTypeSchema) []string {
	t.Helper()
	var props map[string]json.RawMessage
	if len(tp.ResolvedProperties) > 0 {
		require.NoError(t, json.Unmarshal(tp.ResolvedProperties, &props))
	}
	keys := make([]string, 0, len(props))
	for key := range props {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// TestCatalogInstallCompiledTypesInheritTheRoot is the regression the install
// path shipped: Movie and its projected ancestor CreativeWork resolve the
// properties the shipped root declares, and the root stays out of the compiled
// types and out of the registry.
func TestCatalogInstallCompiledTypesInheritTheRoot(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	svc, _, schemasRepo := newMigrationService(t, db)

	_, err := svc.InstallCatalog(context.Background(), projectID, uuid.NewString(), []string{"Movie"},
		CatalogPackOptions{Name: "schemaorg-catalog", Version: "1.0.0"}, false, nil)
	require.NoError(t, err)

	compiled := compiledTypesByProject(t, schemasRepo, projectID)
	_, hasRoot := compiled[catalog.RootTypeName]
	require.False(t, hasRoot, "the reserved root must stay out of the compiled types")

	for name, wantAncestors := range map[string][]string{
		"Movie":        {"CreativeWork", catalog.RootTypeName},
		"CreativeWork": {catalog.RootTypeName},
	} {
		tp, ok := compiled[name]
		require.True(t, ok, "%s must be compiled", name)
		require.Equal(t, wantAncestors, tp.Ancestors)
		keys := resolvedPropertyKeys(t, tp)
		for _, inherited := range []string{"name", "description", "url", "same_as", "identifier"} {
			require.Contains(t, keys, inherited,
				"%s resolved properties %v must carry the root's %q", name, keys, inherited)
		}
	}

	// The fix restores the inherited definition; it does not put a root row back
	// (#1515's own decision, design D3).
	var rootRows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND parent_type IS NULL AND lower(type_name) = lower(?) AND superseded_at IS NULL`,
		projectID, catalog.RootTypeName).Scan(context.Background(), &rootRows))
	require.Zero(t, rootRows, "no registry row may exist for the reserved root")
}

// TestCatalogInstallCompiledRequiredInheritsRootName covers the required half of
// the merge: Offer's effective required set used to lose the root's `name`.
func TestCatalogInstallCompiledRequiredInheritsRootName(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	svc, _, schemasRepo := newMigrationService(t, db)

	_, err := svc.InstallCatalog(context.Background(), projectID, uuid.NewString(), []string{"Offer"},
		CatalogPackOptions{Name: "schemaorg-catalog", Version: "1.0.0"}, false, nil)
	require.NoError(t, err)

	offer, ok := compiledTypesByProject(t, schemasRepo, projectID)["Offer"]
	require.True(t, ok, "Offer must be compiled")
	require.Contains(t, offer.ResolvedRequired, "name",
		"Offer resolved required %v must carry the root's required name", offer.ResolvedRequired)
	require.NotEmpty(t, offer.ResolvedRequired)
	require.Equal(t, "price", offer.ResolvedRequired[0],
		"the type's own declarations stay ahead of the root's")
}

// TestProjectWithoutCataloguePackInheritsNoRootDeclaration bounds the fix: the
// reserved root is a terminal ancestor of a project's own top-level type, but
// its catalogue declarations do not reach an unrelated tree.
func TestProjectWithoutCataloguePackInheritsNoRootDeclaration(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	_, _, schemasRepo := newMigrationService(t, db)

	now := time.Now()
	pack := &schemas.GraphMemorySchema{
		ID:        uuid.NewString(),
		Name:      "own-" + uuid.NewString(),
		Version:   "1.0.0",
		ProjectID: &projectID,
		ObjectTypeSchemas: json.RawMessage(`[
			{"name":"Widget","properties":{"serial":{"type":"string"}},"required":["serial"]},
			{"name":"Gadget","parent":"Widget","properties":{"firmware":{"type":"string"}}}
		]`),
		RelationshipTypeSchemas: json.RawMessage(`[]`),
		UIConfigs:               json.RawMessage(`{}`),
		ExtractionPrompts:       json.RawMessage(`{}`),
		PublishedAt:             &now,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	_, err := db.NewInsert().Model(pack).Exec(context.Background())
	require.NoError(t, err)
	_, err = db.NewInsert().Model(&schemas.ProjectMemorySchema{
		ID:          uuid.NewString(),
		ProjectID:   projectID,
		SchemaID:    pack.ID,
		Active:      true,
		InstalledAt: now,
		CreatedAt:   now,
		UpdatedAt:   now,
	}).Exec(context.Background())
	require.NoError(t, err)

	compiled := compiledTypesByProject(t, schemasRepo, projectID)
	widget, ok := compiled["Widget"]
	require.True(t, ok, "Widget must be compiled")
	require.Equal(t, []string{catalog.RootTypeName}, widget.Ancestors,
		"the root is the type's terminal ancestor, by name")
	require.Equal(t, []string{"serial"}, resolvedPropertyKeys(t, widget),
		"an unrelated tree inherits none of the root's catalogue declarations")
	require.Equal(t, []string{"serial"}, widget.ResolvedRequired)
	require.Equal(t, []string{"firmware", "serial"}, resolvedPropertyKeys(t, compiled["Gadget"]))
}
