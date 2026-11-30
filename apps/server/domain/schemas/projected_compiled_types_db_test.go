package schemas_test

// Task 4.7: the compiled-types read marks a projected ancestor.
//
// A projected row is a registry row no pack declares. It is written when a write
// introduces a type whose parent resolves only in the shipped catalogue — the
// discovery apply and the registry create/update are the paths that do it, while
// the catalogue install's own ancestors are pack declarations (projected=false)
// and the reserved root is never a row at all. The compiled view is built from
// pack declarations, so without this read a projected ancestor has no compiled
// entry and a descendant's ancestor chain stops at it instead of reaching the
// root.
//
// These tests pin the read rules the design adds around that:
//   - the projected row is served and marked, and the requested type is not;
//   - a descendant's chain resolves *through* the projected row;
//   - a pack declaration of the same name wins and stays unmarked;
//   - a retired projected row does not reappear;
//   - a project with no projected rows reads exactly as before.

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// installPackDeclaring creates a pack with the given object-type definitions and
// installs it through the real assign path, returning the pack id.
func installPackDeclaring(t *testing.T, ctx context.Context, repo *schemas.Repository, projectID string, objectSchemas string) string {
	t.Helper()
	pack, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
		Name:                   "projected-" + projectID[:8],
		Version:                "1.0.0",
		ObjectTypeSchemasSnake: json.RawMessage(objectSchemas),
	})
	require.NoError(t, err)
	_, err = repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: pack.ID})
	require.NoError(t, err)
	return pack.ID
}

// compiledEntriesNamed returns every compiled object-type entry carrying name, so
// a test can prove the read did not append a second entry for a name it should
// have left alone.
func compiledEntriesNamed(t *testing.T, repo *schemas.Repository, ctx context.Context, projectID, name string) []schemas.ObjectTypeSchema {
	t.Helper()
	compiled, err := repo.GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)
	var out []schemas.ObjectTypeSchema
	for _, objectType := range compiled.ObjectTypes {
		if objectType.Name == name {
			out = append(out, objectType)
		}
	}
	return out
}

// compiledObjectType returns the compiled entry for name, or nil.
func compiledObjectType(t *testing.T, repo *schemas.Repository, ctx context.Context, projectID, name string) *schemas.ObjectTypeSchema {
	t.Helper()
	compiled, err := repo.GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)
	for i := range compiled.ObjectTypes {
		if compiled.ObjectTypes[i].Name == name {
			return &compiled.ObjectTypes[i]
		}
	}
	return nil
}

// TestCompiledTypesMarksAProjectedAncestor is the task's core case: a requested
// Movie whose parent CreativeWork was projected from the catalogue. The ancestor
// is served as its own entry and marked; the requested type is not.
func TestCompiledTypesMarksAProjectedAncestor(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	installPackDeclaring(t, ctx, repo, projectID,
		`[{"name":"Movie","parent":"CreativeWork","properties":{"name":{"type":"string"}}}]`)

	// The install materialised the ancestor as a projected registry row.
	var projected bool
	require.NoError(t, db.NewRaw(`
		SELECT projected FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'CreativeWork' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &projected))
	require.True(t, projected, "the install must have projected CreativeWork")

	movie := compiledObjectType(t, repo, ctx, projectID, "Movie")
	require.NotNil(t, movie, "the requested type must be compiled")
	assert.False(t, movie.Projected, "a requested type is never marked projected")
	assert.Equal(t, "CreativeWork", movie.Parent)
	assert.Equal(t, []string{"CreativeWork", "Thing"}, movie.Ancestors,
		"the chain walks through the projected ancestor to the reserved root")

	ancestor := compiledObjectType(t, repo, ctx, projectID, "CreativeWork")
	require.NotNil(t, ancestor, "the projected ancestor needs its own compiled entry")
	assert.True(t, ancestor.Projected, "the entry exists only for the descendant's chain, so it is projected")
	assert.Equal(t, "Thing", ancestor.Parent, "the row carries the catalogue edge it was materialised with")
	assert.Equal(t, []string{"Thing"}, ancestor.Ancestors)
	assert.Equal(t, "", ancestor.SchemaID,
		"a projected row has no pack, so the compiled entry names none")
}

// TestCompiledTypesResolvesADeeperProjectedChain pins that the mark is not
// cosmetic: installing a type two catalogue hops below the reserved root
// materialises both ancestors, and the requested type's chain reaches Thing.
func TestCompiledTypesResolvesADeeperProjectedChain(t *testing.T) {
	ctx, repo, _, projectID := setupTypeRegistryTest(t)
	// ScholarlyArticle -> Article -> CreativeWork -> Thing in the shipped catalogue.
	installPackDeclaring(t, ctx, repo, projectID,
		`[{"name":"ScholarlyArticle","parent":"Article","properties":{"headline":{"type":"string"}}}]`)

	scholarly := compiledObjectType(t, repo, ctx, projectID, "ScholarlyArticle")
	require.NotNil(t, scholarly)
	assert.False(t, scholarly.Projected, "the requested type is unmarked however deep its chain")
	assert.Equal(t, []string{"Article", "CreativeWork", "Thing"}, scholarly.Ancestors)

	for _, name := range []string{"Article", "CreativeWork"} {
		ancestor := compiledObjectType(t, repo, ctx, projectID, name)
		require.NotNil(t, ancestor, "%s must be compiled so the chain resolves through it", name)
		assert.True(t, ancestor.Projected, "%s was projected, not requested", name)
	}
}

// TestCompiledTypesPackDeclarationWinsOverAProjectedRow proves the shadowing
// rule: a name a pack declares is never projected, even if its live registry row
// is flagged. The read skips the projected copy rather than appending it and
// shadowing the pack's entry, because the resolver would then drop the pack's
// definition and let the catalogue's copy answer for the type.
//
// The API cannot produce this state — projection inserts with ON CONFLICT DO
// NOTHING, so it never overwrites a live declared row — but a row can be flipped
// by a direct write or a future migration, so the read must prefer the
// declaration.
func TestCompiledTypesPackDeclarationWinsOverAProjectedRow(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	packID := installPackDeclaring(t, ctx, repo, projectID,
		`[{"name":"Widget","properties":{"name":{"type":"string"}}}]`)

	_, err := db.NewRaw(`
		UPDATE kb.project_object_schema_registry SET projected = true
		WHERE project_id = ? AND type_name = 'Widget' AND superseded_at IS NULL
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	widgets := compiledEntriesNamed(t, repo, ctx, projectID, "Widget")
	require.Len(t, widgets, 1,
		"the projected copy must be skipped, not appended beside the declaration")
	assert.False(t, widgets[0].Projected, "a pack-declared type is never marked projected")
	assert.Equal(t, packID, widgets[0].SchemaID,
		"the pack's definition wins, so the entry still names its pack")
}

// TestCompiledTypesOmitsARetiredProjectedRow proves the live-row predicate: once
// a projected row is retired (superseded_at set), the compiled read must not
// serve it. Retiring a projected ancestor through the API is refused while a
// descendant needs it (design D3), so this covers the paths that do retire a row
// — a duplicate collision or a restore — rather than the retire endpoint.
func TestCompiledTypesOmitsARetiredProjectedRow(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	installPackDeclaring(t, ctx, repo, projectID,
		`[{"name":"Movie","parent":"CreativeWork","properties":{"name":{"type":"string"}}}]`)
	require.NotNil(t, compiledObjectType(t, repo, ctx, projectID, "CreativeWork"),
		"the projected ancestor is served while it is live")

	_, err := db.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET superseded_at = now()
		WHERE project_id = ? AND type_name = 'CreativeWork' AND projected = true
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	assert.Nil(t, compiledObjectType(t, repo, ctx, projectID, "CreativeWork"),
		"a retired projected row must not reappear in the compiled view")
	// The requested type is still served; its chain now ends at the parent the
	// compiled set no longer defines, which is the pre-4.7 read for an unresolved
	// ancestor.
	movie := compiledObjectType(t, repo, ctx, projectID, "Movie")
	require.NotNil(t, movie)
	assert.Equal(t, []string{"CreativeWork"}, movie.Ancestors,
		"lifecycle drift is not a tree question: the read still reports the declared edge, and the chain stops where the set no longer defines it")
}

// TestCompiledTypesUnchangedWithoutProjectedRows is the no-regression half: a
// project whose pack declares every type it holds must read exactly its
// declarations, with nothing marked and nothing added.
func TestCompiledTypesUnchangedWithoutProjectedRows(t *testing.T) {
	ctx, repo, _, projectID := setupTypeRegistryTest(t)
	installPackDeclaring(t, ctx, repo, projectID,
		`[{"name":"Gadget","properties":{"name":{"type":"string"}}},
		  {"name":"Keep","properties":{"name":{"type":"string"}}}]`)

	compiled, err := repo.GetCompiledTypesByProject(ctx, projectID)
	require.NoError(t, err)
	require.Len(t, compiled.ObjectTypes, 2)
	for _, objectType := range compiled.ObjectTypes {
		assert.False(t, objectType.Projected, "%s is declared, not projected", objectType.Name)
		assert.Equal(t, []string{"Thing"}, objectType.Ancestors,
			"an unparented declaration is a child of the reserved root")
	}
}
