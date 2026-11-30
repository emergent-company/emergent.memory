package schemas_test

// Task 4.8: a pack install that names a type the project holds only as a
// structural projection (design D5) writes its declaration over that row and
// clears the flag, and the project's other projections are left alone.
//
// Every way a pack reaches a project — the catalogue install, the generic
// POST /api/schemas/projects/:projectId/assign, a blueprint apply (builtin or
// imported manifest) and the MCP schema-assign tool — funnels through
// AssignPackWithTypes, so these tests cover the pack-install and manifest-import
// paths at once. The registry create/update and the discovery apply write their
// own rows and are covered in their own packages.

import (
	"context"
	"strings"
	"testing"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// versionRowsFor counts the definition-history rows one type holds. The snapshot
// trigger writes on INSERT and on a change to json_schema, ui_config,
// extraction_config, parent_type or schema_version — never on `projected` or
// `updated_at` (migration 00330), which is why an adoption that leaves the
// definition at its stored version updates the existing snapshot in place.
func versionRowsFor(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) int {
	t.Helper()
	var n int
	if err := db.NewRaw(`
		SELECT count(*)
		FROM kb.project_object_schema_registry_versions v
		JOIN kb.project_object_schema_registry r ON r.id = v.registry_id
		WHERE r.project_id = ? AND r.type_name = ?
	`, projectID, typeName).Scan(ctx, &n); err != nil {
		t.Fatalf("count version rows for %q: %v", typeName, err)
	}
	return n
}

// storedDefinition returns the live row's json_schema as text.
func storedDefinition(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) string {
	t.Helper()
	var def string
	if err := db.NewRaw(`
		SELECT json_schema::text
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ? AND superseded_at IS NULL
	`, projectID, typeName).Scan(ctx, &def); err != nil {
		t.Fatalf("read the definition for %q: %v", typeName, err)
	}
	return def
}

// TestPackInstallWritesOverAProjectedAncestor is the pack-install half of the
// adoption rule: the first install projects CreativeWork so Movie's declared
// parent resolves; a second pack that explicitly declares CreativeWork writes its
// definition over that row, clears the flag, and leaves the descendant's edge
// alone. The compiled read then serves the pack's declaration, unmarked.
func TestPackInstallWritesOverAProjectedAncestor(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	descendant := insertInstallPack(t, ctx, db, "descendant-pack", "1.0.0",
		`[{"name":"Movie","parent":"CreativeWork","properties":{"title":{"type":"string"}}}]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: descendant.ID}); err != nil {
		t.Fatalf("install descendant pack: %v", err)
	}
	rows := treeRows(t, ctx, db, projectID)
	if !rows["CreativeWork"].Projected {
		t.Fatalf("CreativeWork = %+v, want the first install to have projected it", rows["CreativeWork"])
	}
	if got := versionRowsFor(t, ctx, db, projectID, "CreativeWork"); got != 1 {
		t.Fatalf("projected CreativeWork has %d version rows, want the insert's one", got)
	}

	ancestor := insertInstallPack(t, ctx, db, "ancestor-pack", "1.0.0",
		`[{"name":"CreativeWork","parent":"Thing","properties":{"name":{"type":"string"},"headline":{"type":"string"}}}]`)
	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: ancestor.ID})
	if err != nil {
		t.Fatalf("install ancestor pack: %v", err)
	}
	if len(res.ProjectedTypes) != 0 {
		t.Errorf("projected types = %v, want none: CreativeWork is declared by the pack", res.ProjectedTypes)
	}

	rows = treeRows(t, ctx, db, projectID)
	creativeWork := rows["CreativeWork"]
	if creativeWork.Projected {
		t.Error("CreativeWork is still marked projected after a pack declared it")
	}
	if creativeWork.Source != "template" {
		t.Errorf("CreativeWork source = %q, want template: the row now belongs to a pack", creativeWork.Source)
	}
	if got := parentOfRow(t, rows, "CreativeWork"); got != "Thing" {
		t.Errorf("CreativeWork parent = %q, want Thing", got)
	}
	if got := parentOfRow(t, rows, "Movie"); got != "CreativeWork" {
		t.Errorf("Movie parent = %q after the adoption, want its unchanged CreativeWork", got)
	}
	if def := storedDefinition(t, ctx, db, projectID, "CreativeWork"); !strings.Contains(def, `"headline"`) {
		t.Errorf("CreativeWork definition = %s, want the pack's declaration", def)
	}

	// Readers agree: the compiled view serves the pack's declaration, unmarked.
	entry := compiledObjectType(t, repo, ctx, projectID, "CreativeWork")
	if entry == nil {
		t.Fatal("CreativeWork must still be compiled from the pack that declares it")
	}
	if entry.Projected {
		t.Error("the compiled entry is still marked projected after the adoption")
	}
	if entry.Parent != "Thing" {
		t.Errorf("compiled CreativeWork parent = %q, want Thing", entry.Parent)
	}
	if entry.SchemaID == "" {
		t.Error("the adopted compiled entry must name the pack that now declares it")
	}

	// The adoption leaves schema_version alone, so the trigger updates the
	// snapshot recorded at that version rather than manufacturing a second one.
	if got := versionRowsFor(t, ctx, db, projectID, "CreativeWork"); got != 1 {
		t.Errorf("CreativeWork has %d version rows after the adoption, want the one insert's snapshot updated in place", got)
	}
	if got := rows["CreativeWork"].Version; got != 1 {
		t.Errorf("adopted CreativeWork version = %d, want the projection's 1", got)
	}
}

// TestPackInstallReparentsTheAdoptedProjection pins the one place the adoption
// writers differ on the edge. The first install projects CreativeWork under its
// catalogue parent, Thing. The pack that adopts it declares a different parent
// (Intangible), and the install — which is authoritative over the tree its pack
// declares, the same rule the replace action follows on a re-install — moves the
// row to the declared edge. The discovery apply and the create-schema batch keep
// the stored edge instead: neither is an install of a declared tree, and D14 makes
// re-parenting the registry update's write. The descendant's edge is untouched
// either way.
func TestPackInstallReparentsTheAdoptedProjection(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	descendant := insertInstallPack(t, ctx, db, "descendant-pack", "1.0.0",
		`[{"name":"Movie","parent":"CreativeWork","properties":{"title":{"type":"string"}}}]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: descendant.ID}); err != nil {
		t.Fatalf("install descendant pack: %v", err)
	}
	rows := treeRows(t, ctx, db, projectID)
	if !rows["CreativeWork"].Projected {
		t.Fatalf("CreativeWork = %+v, want the first install to have projected it", rows["CreativeWork"])
	}
	if got := parentOfRow(t, rows, "CreativeWork"); got != "Thing" {
		t.Fatalf("projected CreativeWork parent = %q, want the catalogue edge Thing", got)
	}

	ancestor := insertInstallPack(t, ctx, db, "ancestor-pack", "1.0.0",
		`[{"name":"CreativeWork","parent":"Intangible","properties":{"name":{"type":"string"}}}]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: ancestor.ID}); err != nil {
		t.Fatalf("install ancestor pack: %v", err)
	}

	rows = treeRows(t, ctx, db, projectID)
	if rows["CreativeWork"].Projected {
		t.Error("CreativeWork is still marked projected after a pack declared it")
	}
	if got := parentOfRow(t, rows, "CreativeWork"); got != "Intangible" {
		t.Errorf("adopted CreativeWork parent = %q, want the pack's declared Intangible", got)
	}
	if got := parentOfRow(t, rows, "Movie"); got != "CreativeWork" {
		t.Errorf("Movie parent = %q after the adoption, want its unchanged CreativeWork", got)
	}
}

// TestPackInstallAdoptionLeavesAncestorsProjected pins design D5's boundary: only
// the name the pack requests stops being projected. A deeper projection stays a
// projection, and the descendant's chain still resolves through it.
func TestPackInstallAdoptionLeavesAncestorsProjected(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	// ScholarlyArticle -> Article -> CreativeWork -> Thing in the shipped
	// catalogue, so the first install projects both ancestors.
	deep := insertInstallPack(t, ctx, db, "deep-pack", "1.0.0",
		`[{"name":"ScholarlyArticle","parent":"Article","properties":{"headline":{"type":"string"}}}]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: deep.ID}); err != nil {
		t.Fatalf("install deep pack: %v", err)
	}
	rows := treeRows(t, ctx, db, projectID)
	for _, name := range []string{"Article", "CreativeWork"} {
		if !rows[name].Projected {
			t.Fatalf("%s = %+v, want the first install to have projected it", name, rows[name])
		}
	}

	middle := insertInstallPack(t, ctx, db, "middle-pack", "1.0.0",
		`[{"name":"Article","parent":"CreativeWork","properties":{"headline":{"type":"string"},"wordCount":{"type":"integer"}}}]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: middle.ID}); err != nil {
		t.Fatalf("install middle pack: %v", err)
	}

	rows = treeRows(t, ctx, db, projectID)
	if rows["Article"].Projected {
		t.Error("Article is still marked projected after a pack declared it")
	}
	if !rows["CreativeWork"].Projected {
		t.Error("CreativeWork was never requested, so its projection must stand")
	}
	if got := parentOfRow(t, rows, "Article"); got != "CreativeWork" {
		t.Errorf("Article parent = %q, want the projected CreativeWork", got)
	}

	scholarly := compiledObjectType(t, repo, ctx, projectID, "ScholarlyArticle")
	if scholarly == nil {
		t.Fatal("ScholarlyArticle must stay compiled")
	}
	if got := strings.Join(scholarly.Ancestors, ","); got != "Article,CreativeWork,Thing" {
		t.Errorf("ScholarlyArticle ancestors = %v, want the chain through the standing projection", scholarly.Ancestors)
	}
	if article := compiledObjectType(t, repo, ctx, projectID, "Article"); article == nil {
		t.Fatal("Article must still be compiled from the pack")
	} else if article.Projected {
		t.Error("the compiled Article entry is still marked projected")
	}
	if creativeWork := compiledObjectType(t, repo, ctx, projectID, "CreativeWork"); creativeWork == nil {
		t.Fatal("the standing projection must still be compiled")
	} else if !creativeWork.Projected {
		t.Error("the compiled CreativeWork entry lost its projected mark")
	}
}

// TestPackInstallNeverTurnsAHeldTypeIntoAProjection is the reverse direction: an
// adopted type is a declaration, so a later install that names it as an ancestor
// must not re-project it or replace the project's definition.
func TestPackInstallNeverTurnsAHeldTypeIntoAProjection(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	descendant := insertInstallPack(t, ctx, db, "descendant-pack", "1.0.0",
		`[{"name":"Movie","parent":"CreativeWork","properties":{"title":{"type":"string"}}}]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: descendant.ID}); err != nil {
		t.Fatalf("install descendant pack: %v", err)
	}
	ancestor := insertInstallPack(t, ctx, db, "ancestor-pack", "1.0.0",
		`[{"name":"CreativeWork","parent":"Thing","properties":{"name":{"type":"string"}}}]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: ancestor.ID}); err != nil {
		t.Fatalf("install ancestor pack: %v", err)
	}

	// A third pack uses the adopted type as a parent. Nothing about that names
	// CreativeWork, so its declaration stands.
	sibling := insertInstallPack(t, ctx, db, "sibling-pack", "1.0.0",
		`[{"name":"Journal","parent":"CreativeWork","properties":{"issn":{"type":"string"}}}]`)
	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: sibling.ID})
	if err != nil {
		t.Fatalf("install sibling pack: %v", err)
	}
	if len(res.ProjectedTypes) != 0 {
		t.Errorf("projected types = %v, want none: CreativeWork is a declaration", res.ProjectedTypes)
	}

	rows := treeRows(t, ctx, db, projectID)
	if rows["CreativeWork"].Projected {
		t.Error("a later install re-projected a type the project had adopted")
	}
	if got := parentOfRow(t, rows, "Journal"); got != "CreativeWork" {
		t.Errorf("Journal parent = %q, want CreativeWork", got)
	}
	if def := storedDefinition(t, ctx, db, projectID, "CreativeWork"); strings.Contains(def, `"issn"`) {
		t.Errorf("CreativeWork definition = %s, want the adopted declaration untouched", def)
	}
	var live int
	if err := db.NewRaw(`
		SELECT count(*)
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = 'creativework' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &live); err != nil {
		t.Fatalf("count live CreativeWork rows: %v", err)
	}
	if live != 1 {
		t.Errorf("live CreativeWork rows = %d, want the one adopted row", live)
	}
}
