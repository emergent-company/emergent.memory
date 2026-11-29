package schemas_test

// A retirement must survive the pack that still declares the type (#1327).
// Retiring a type archives its registry row but leaves the pack's
// object_type_schemas JSON untouched, so a reader that takes the pack's
// declarations at face value would keep offering the type — and a pack
// re-install would write a fresh live row for it, silently undoing the
// retirement. These tests pin both halves at the schemas repository boundary:
// the compiled-types view drops a retired declaration, and an install skips it.
//
// A name the project has declared live again is not hidden (retirement frees the
// spelling for a new declaration), so the last test proves this change does not
// narrow the feature that shipped in #1317.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// newPackRetirer returns the schema-registry repository the retirement endpoint
// uses, over the same database.
func newPackRetirer(t *testing.T, db bun.IDB) *schemaregistry.Repository {
	t.Helper()
	catalogue, err := schemaregistry.NewShippedCatalogue()
	require.NoError(t, err)
	return schemaregistry.NewRepository(db, catalogue)
}

// compiledTypeNames returns the compiled object type names by the given spelling.
func compiledTypeNames(t *testing.T, repo *schemas.Repository, ctx context.Context, projectID string) []string {
	t.Helper()
	compiled, err := repo.GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)
	names := make([]string, len(compiled.ObjectTypes))
	for i := range compiled.ObjectTypes {
		names[i] = compiled.ObjectTypes[i].Name
	}
	return names
}

// installRetirablePack creates a pack declaring Gadget and Keep and installs it,
// returning the pack id.
func installRetirablePack(t *testing.T, repo *schemas.Repository, ctx context.Context, projectID string) string {
	t.Helper()
	pack, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name:    "retirable-pack",
		Version: "1.0.0",
		ObjectTypeSchemasSnake: json.RawMessage(`[
			{"name":"Gadget","properties":{"name":{"type":"string"}}},
			{"name":"Keep","properties":{"name":{"type":"string"}}}
		]`),
	})
	require.NoError(t, err)
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	require.NoError(t, err)
	return pack.ID
}

// liveAndArchivedRows counts the live and archived registry rows for a declared
// spelling.
func liveAndArchivedRows(t *testing.T, ctx context.Context, db bun.IDB, projectID, declared string) (live, archived int) {
	t.Helper()
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
	`, projectID, declared).Scan(ctx, &live))
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name LIKE ? AND superseded_at IS NOT NULL
	`, projectID, declared+"~superseded-%").Scan(ctx, &archived))
	return live, archived
}

// TestCompiledTypesDropsARetiredPackDeclaration is the reported defect: the pack
// still declares the type, the registry read drops it, and the compiled view must
// agree with the registry.
func TestCompiledTypesDropsARetiredPackDeclaration(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	installRetirablePack(t, repo, ctx, projectID)

	assert.ElementsMatch(t, []string{"Gadget", "Keep"}, compiledTypeNames(t, repo, ctx, projectID),
		"both declarations are offered before the retirement")

	retired, err := newPackRetirer(t, db).RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)
	require.Contains(t, retired.ArchivedTypeName, "~superseded-")

	assert.Equal(t, []string{"Keep"}, compiledTypeNames(t, repo, ctx, projectID),
		"the pack declaration must not re-offer a retired type")
}

// TestPackReinstallDoesNotResurrectARetiredType is the second half of the
// defect: the registry lookup the install plan uses excludes retired rows, so an
// unchanged pack would otherwise be treated as a first install and write a new
// live row.
func TestPackReinstallDoesNotResurrectARetiredType(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	packID := installRetirablePack(t, repo, ctx, projectID)

	_, err := newPackRetirer(t, db).RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)
	live, archived := liveAndArchivedRows(t, ctx, db, projectID, "Gadget")
	require.Zero(t, live)
	require.Equal(t, 1, archived)

	// A dry run reports the retired declaration without writing anything.
	preview, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: packID, DryRun: true})
	require.NoError(t, err)
	assert.Contains(t, preview.RetiredTypes, "Gadget")
	assert.NotContains(t, preview.InstalledTypes, "Gadget")
	live, archived = liveAndArchivedRows(t, ctx, db, projectID, "Gadget")
	require.Zero(t, live)
	require.Equal(t, 1, archived, "a preview writes nothing")

	result, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: packID})
	require.NoError(t, err)
	assert.Equal(t, []string{"Gadget"}, result.RetiredTypes,
		"the install reports the declaration it left retired, exactly once")
	assert.NotContains(t, result.InstalledTypes, "Gadget")
	assert.NotContains(t, result.ReplacedTypes, "Gadget")
	assert.Contains(t, append(result.InstalledTypes, result.ReplacedTypes...), "Keep",
		"the rest of the pack is still installed")

	live, archived = liveAndArchivedRows(t, ctx, db, projectID, "Gadget")
	assert.Zero(t, live, "a re-install must not write a live row for a retired type")
	assert.Equal(t, 1, archived, "the archived row keeps the definition history")
	assert.Equal(t, []string{"Keep"}, compiledTypeNames(t, repo, ctx, projectID))
}

// TestRedeclaringARetiredPackTypeLiveKeepsItOffered pins the boundary: retirement
// frees the spelling for a new declaration (#1317), so once the project declares
// the name again the pack's declaration is no longer filtered.
func TestRedeclaringARetiredPackTypeLiveKeepsItOffered(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	installRetirablePack(t, repo, ctx, projectID)
	registryRepo := newPackRetirer(t, db)

	_, err := registryRepo.RetireType(ctx, projectID, "Gadget")
	require.NoError(t, err)
	assert.Equal(t, []string{"Keep"}, compiledTypeNames(t, repo, ctx, projectID))

	_, err = registryRepo.CreateType(ctx, projectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: json.RawMessage(`{"type":"object"}`),
	})
	require.NoError(t, err, "the retired spelling is still declarable")

	assert.ElementsMatch(t, []string{"Gadget", "Keep"}, compiledTypeNames(t, repo, ctx, projectID),
		"a live declaration of the same name is the current one and must be offered")
}
