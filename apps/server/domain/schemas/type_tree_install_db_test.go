package schemas_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// insertInstallPack stores a builtin-scoped pack, the scope the catalog installer
// and the blueprint seeder write. Scope matters to the install: a pack
// re-installing its own name replaces the row, while a different pack's name is
// the cross-pack shadow path (task 3.4).
func insertInstallPack(t *testing.T, ctx context.Context, db bun.IDB, name, version, objectSchemas string) *schemas.GraphMemorySchema {
	t.Helper()
	now := time.Now()
	builtin := "builtin"
	pack := &schemas.GraphMemorySchema{
		ID:                      uuid.NewString(),
		Name:                    name,
		Version:                 version,
		Source:                  &builtin,
		ObjectTypeSchemas:       []byte(objectSchemas),
		RelationshipTypeSchemas: []byte(`[]`),
		UIConfigs:               []byte(`{}`),
		ExtractionPrompts:       []byte(`{}`),
		PublishedAt:             &now,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if _, err := db.NewInsert().Model(pack).Exec(ctx); err != nil {
		t.Fatalf("insert pack %s@%s: %v", name, version, err)
	}
	return pack
}

// typeTreeRow is one registry row as the tree gate writes it.
type typeTreeRow struct {
	TypeName  string  `bun:"type_name"`
	Source    string  `bun:"source"`
	Parent    *string `bun:"parent_type"`
	Projected bool    `bun:"projected"`
	Version   int     `bun:"schema_version"`
}

func treeRows(t *testing.T, ctx context.Context, db bun.IDB, projectID string) map[string]typeTreeRow {
	t.Helper()
	var rows []typeTreeRow
	if err := db.NewRaw(`
		SELECT type_name, source, parent_type, projected, schema_version
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
		ORDER BY type_name
	`, projectID).Scan(ctx, &rows); err != nil {
		t.Fatalf("read registry rows: %v", err)
	}
	out := make(map[string]typeTreeRow, len(rows))
	for _, row := range rows {
		out[row.TypeName] = row
	}
	return out
}

func parentOfRow(t *testing.T, rows map[string]typeTreeRow, name string) string {
	t.Helper()
	row, ok := rows[name]
	if !ok {
		t.Fatalf("no live registry row for %q; rows: %v", name, rowNames(rows))
	}
	if row.Parent == nil {
		return ""
	}
	return *row.Parent
}

func rowNames(rows map[string]typeTreeRow) []string {
	names := make([]string, 0, len(rows))
	for name := range rows {
		names = append(names, name)
	}
	return names
}

func countAssignments(t *testing.T, ctx context.Context, db bun.IDB, projectID, schemaID string) int {
	t.Helper()
	var row struct {
		Count int `bun:"count"`
	}
	if err := db.NewRaw(`
		SELECT COUNT(*) AS count FROM kb.project_schemas WHERE project_id = ? AND schema_id = ?
	`, projectID, schemaID).Scan(ctx, &row); err != nil {
		t.Fatalf("count assignments: %v", err)
	}
	return row.Count
}

// TestAssignPackWithTypesPersistsDeclaredParents is task 3.3's valid nested
// manifest: a pack that declares a two-hop tree installs rows that carry the
// declared parents, and the ancestor it declares itself is not projected.
func TestAssignPackWithTypesPersistsDeclaredParents(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	pack := insertInstallPack(t, ctx, db, "nested-hierarchy", "1.0.0", `[
		{"name":"Movie","parent":"CreativeWork","properties":{"title":{"type":"string"}}},
		{"name":"CreativeWork","parent":"Thing","properties":{"name":{"type":"string"}}}
	]`)

	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	if err != nil {
		t.Fatalf("install nested pack: %v", err)
	}
	if len(res.ProjectedTypes) != 0 {
		t.Errorf("projected types = %v, want none: both types are declared by the pack", res.ProjectedTypes)
	}

	rows := treeRows(t, ctx, db, projectID)
	if got := parentOfRow(t, rows, "Movie"); got != "CreativeWork" {
		t.Errorf("Movie parent = %q, want CreativeWork", got)
	}
	if got := parentOfRow(t, rows, "CreativeWork"); got != "Thing" {
		t.Errorf("CreativeWork parent = %q, want Thing", got)
	}
	if rows["CreativeWork"].Projected {
		t.Error("CreativeWork must be installed, not projected")
	}
	if rows["CreativeWork"].Source != "template" {
		t.Errorf("CreativeWork source = %q, want template", rows["CreativeWork"].Source)
	}
}

// TestAssignPackWithTypesRefusesAnUnknownParent is task 3.3's manifest with an
// unknown parent: the install refuses and writes nothing at all.
func TestAssignPackWithTypesRefusesAnUnknownParent(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	pack := insertInstallPack(t, ctx, db, "dangling-parent", "1.0.0", `[
		{"name":"Gadget","parent":"Widget","properties":{}},
		{"name":"Bystander","properties":{}}
	]`)

	// The preview refuses too: a plan the install will not apply is not a
	// preview (#1303).
	_, dryErr := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: pack.ID, DryRun: true})
	if dryErr == nil {
		t.Fatal("dry run accepted a type whose parent resolves in neither the project nor the catalogue")
	}
	for _, want := range []string{`"Gadget"`, `"Widget"`} {
		if !strings.Contains(dryErr.Error(), want) {
			t.Errorf("dry-run refusal %q does not name %s", dryErr, want)
		}
	}

	_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	if err == nil {
		t.Fatal("install accepted a type whose parent resolves in neither the project nor the catalogue")
	}
	for _, want := range []string{`"Gadget"`, `"Widget"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %s", err, want)
		}
	}
	if rows := treeRows(t, ctx, db, projectID); len(rows) != 0 {
		t.Errorf("refused install wrote registry rows: %v", rowNames(rows))
	}
	if n := countAssignments(t, ctx, db, projectID, pack.ID); n != 0 {
		t.Errorf("refused install wrote %d assignment rows, want 0", n)
	}
}

// TestAssignPackWithTypesProjectsCatalogueParents is task 3.3's install whose
// parent is a catalogue type the project does not hold: both parents are
// projected, reported in projectedTypes, and the installed rows carry them.
func TestAssignPackWithTypesProjectsCatalogueParents(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	pack := insertInstallPack(t, ctx, db, "catalogue-parents", "1.0.0", `[
		{"name":"Movie","parent":"CreativeWork","properties":{}},
		{"name":"Studio","parent":"Organization","properties":{}}
	]`)

	// The preview reports the same plan and writes nothing (#1303).
	preview, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: pack.ID, DryRun: true})
	if err != nil {
		t.Fatalf("dry-run install: %v", err)
	}
	if got, want := strings.Join(preview.ProjectedTypes, ","), "CreativeWork,Organization"; got != want {
		t.Errorf("dry-run projected types = %q, want %q", got, want)
	}
	if rows := treeRows(t, ctx, db, projectID); len(rows) != 0 {
		t.Fatalf("dry run wrote registry rows: %v", rowNames(rows))
	}

	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	if err != nil {
		t.Fatalf("install pack with catalogue parents: %v", err)
	}
	if got, want := strings.Join(res.ProjectedTypes, ","), "CreativeWork,Organization"; got != want {
		t.Errorf("projected types = %q, want %q", got, want)
	}

	rows := treeRows(t, ctx, db, projectID)
	for name, parent := range map[string]string{"Movie": "CreativeWork", "Studio": "Organization"} {
		if got := parentOfRow(t, rows, name); got != parent {
			t.Errorf("%s parent = %q, want %q", name, got, parent)
		}
	}
	for _, ancestor := range []string{"CreativeWork", "Organization"} {
		row, ok := rows[ancestor]
		if !ok {
			t.Fatalf("ancestor %q was not projected; rows: %v", ancestor, rowNames(rows))
		}
		if !row.Projected || row.Source != "catalog" {
			t.Errorf("%q must be a projected catalogue row, got source=%q projected=%v", ancestor, row.Source, row.Projected)
		}
		if got := parentOfRow(t, rows, ancestor); got != "Thing" {
			t.Errorf("%q projected parent = %q, want Thing", ancestor, got)
		}
	}
}

// TestAssignPackWithTypesReinstallReparentsTheRow covers the install half of a
// re-parent: a version bump that changes a parent updates the row (rather than
// skipping or deleting it), and the version trigger records the new edge as a new
// version because parent_type is in its condition.
func TestAssignPackWithTypesReinstallReparentsTheRow(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	first := insertInstallPack(t, ctx, db, "reparent-pack", "1.0.0",
		`[{"name":"Person","parent":"Thing","properties":{"name":{"type":"string"}}}]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: first.ID}); err != nil {
		t.Fatalf("install v1: %v", err)
	}

	// A new version of the same pack declares a new parent, and installs the
	// parent it names itself.
	second := insertInstallPack(t, ctx, db, "reparent-pack", "1.1.0", `[
		{"name":"Person","parent":"Company","properties":{"name":{"type":"string"}}},
		{"name":"Company","parent":"Thing","properties":{"name":{"type":"string"}}}
	]`)
	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: second.ID})
	if err != nil {
		t.Fatalf("install v1.1: %v", err)
	}
	if len(res.ProjectedTypes) != 0 {
		t.Errorf("projected types = %v, want none: Company is declared by the pack", res.ProjectedTypes)
	}

	rows := treeRows(t, ctx, db, projectID)
	if got := parentOfRow(t, rows, "Person"); got != "Company" {
		t.Fatalf("Person parent = %q, want Company", got)
	}
	// The version snapshot follows the stored row: the trigger records the new
	// edge because parent_type is in its condition, so the current version carries
	// Company. (Bumping schema_version so the *previous* row keeps Thing is task
	// 3.7's contract, not this one's.)
	var versions []struct {
		Version int     `bun:"schema_version"`
		Parent  *string `bun:"parent_type"`
	}
	if err := db.NewRaw(`
		SELECT v.schema_version, v.parent_type
		FROM kb.project_object_schema_registry_versions v
		JOIN kb.project_object_schema_registry r ON r.id = v.registry_id
		WHERE r.project_id = ? AND r.type_name = 'Person'
		ORDER BY v.schema_version DESC
		LIMIT 1
	`, projectID).Scan(ctx, &versions); err != nil {
		t.Fatalf("read version history: %v", err)
	}
	if len(versions) != 1 {
		t.Fatalf("version rows = %d, want the row's current version", len(versions))
	}
	if versions[0].Parent == nil || *versions[0].Parent != "Company" {
		t.Errorf("newest version parent = %v, want Company", versions[0].Parent)
	}
	if versions[0].Version != rows["Person"].Version {
		t.Errorf("version snapshot is v%d while the row is v%d", versions[0].Version, rows["Person"].Version)
	}
}

// TestAssignPackWithTypesDoesNotProjectOverALiveRow is design D5's other half: a
// parent the project already holds is not a catalogue projection, so the install
// neither reports it nor replaces the project's own definition with the
// catalogue's.
func TestAssignPackWithTypesDoesNotProjectOverALiveRow(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	const liveSchema = `{"type":"object","properties":{"serial":{"type":"string"}}}`
	if _, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?, 'CreativeWork', 'custom', 1, ?, 'Thing', false, true)
	`, projectID, liveSchema).Exec(ctx); err != nil {
		t.Fatalf("seed live CreativeWork: %v", err)
	}

	pack := insertInstallPack(t, ctx, db, "live-parent", "1.0.0",
		`[{"name":"Movie","parent":"CreativeWork","properties":{"title":{"type":"string"}}}]`)
	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	if err != nil {
		t.Fatalf("install under a live parent: %v", err)
	}
	if len(res.ProjectedTypes) != 0 {
		t.Errorf("projected types = %v, want none: the project already holds CreativeWork", res.ProjectedTypes)
	}

	var stored struct {
		Source    string `bun:"source"`
		Projected bool   `bun:"projected"`
		Schema    string `bun:"json_schema"`
	}
	if err := db.NewRaw(`
		SELECT source, projected, json_schema::text AS json_schema
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'CreativeWork' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &stored); err != nil {
		t.Fatalf("read CreativeWork row: %v", err)
	}
	if stored.Source != "custom" || stored.Projected {
		t.Errorf("CreativeWork source=%q projected=%v, want the project's own unprojected row", stored.Source, stored.Projected)
	}
	if !strings.Contains(stored.Schema, `"serial"`) || strings.Contains(stored.Schema, `"title"`) {
		t.Errorf("CreativeWork definition = %s, want the project's own definition with serial and no Movie property", stored.Schema)
	}
	if got := parentOfRow(t, treeRows(t, ctx, db, projectID), "Movie"); got != "CreativeWork" {
		t.Errorf("Movie parent = %q, want CreativeWork", got)
	}
}

// TestAssignPackWithTypesRefusesAShadowWithADifferentParent is task 3.4: a second
// pack may not shadow a name another pack owns under a different parent, because
// the read paths would then resolve a tree the registry does not store.
func TestAssignPackWithTypesRefusesAShadowWithADifferentParent(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	owner := insertInstallPack(t, ctx, db, "owner-pack", "1.0.0", `[
		{"name":"Person","parent":"Company","properties":{"name":{"type":"string"}}},
		{"name":"Company","parent":"Thing","properties":{}}
	]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: owner.ID}); err != nil {
		t.Fatalf("install owner pack: %v", err)
	}

	shadower := insertInstallPack(t, ctx, db, "shadower-pack", "1.0.0", `[
		{"name":"Person","parent":"Organization","properties":{"name":{"type":"string"}}},
		{"name":"Bystander","parent":"Thing","properties":{}}
	]`)
	_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: shadower.ID})
	if err == nil {
		t.Fatal("install accepted a shadow whose parent differs from the owning pack's")
	}
	for _, want := range []string{`"Person"`, `"Company"`, `"Organization"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %s", err, want)
		}
	}

	rows := treeRows(t, ctx, db, projectID)
	if got := parentOfRow(t, rows, "Person"); got != "Company" {
		t.Errorf("Person parent = %q after the refusal, want the owner's Company", got)
	}
	if _, ok := rows["Bystander"]; ok {
		t.Error("the refused install still wrote its non-conflicting type")
	}
	if n := countAssignments(t, ctx, db, projectID, shadower.ID); n != 0 {
		t.Errorf("refused install wrote %d assignment rows, want 0", n)
	}
}

// TestAssignPackWithTypesMovesTheRegistryOwnerOfASameParentShadow is task 3.4's
// other half plus #1589: a same-parent shadow is allowed (only a disagreeing
// parent is refused), and the registry owner moves to the pack whose declaration
// the read paths now resolve. The stored definition stays the previous owner's —
// a skip writes no definition, and only a merge does that.
func TestAssignPackWithTypesMovesTheRegistryOwnerOfASameParentShadow(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	owner := insertInstallPack(t, ctx, db, "owner-pack", "1.0.0", `[
		{"name":"Person","parent":"Company","properties":{"name":{"type":"string"}}},
		{"name":"Company","parent":"Thing","properties":{}}
	]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: owner.ID}); err != nil {
		t.Fatalf("install owner pack: %v", err)
	}

	shadower := insertInstallPack(t, ctx, db, "shadower-pack", "1.0.0", `[
		{"name":"Person","parent":"Company","properties":{"name":{"type":"string"},"age":{"type":"number"}}}
	]`)
	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: shadower.ID})
	if err != nil {
		t.Fatalf("same-parent shadow was refused: %v", err)
	}
	if len(res.ShadowedTypes) != 1 || res.ShadowedTypes[0].TypeName != "Person" {
		t.Fatalf("shadowed types = %+v, want Person reported", res.ShadowedTypes)
	}
	if !res.ShadowedTypes[0].RegistryOwnerMoved {
		t.Errorf("shadowed type = %+v, want the registry owner moved to the newest declaration", res.ShadowedTypes[0])
	}

	rows := treeRows(t, ctx, db, projectID)
	if got := parentOfRow(t, rows, "Person"); got != "Company" {
		t.Errorf("Person parent = %q, want the unchanged Company", got)
	}
	if n := countAssignments(t, ctx, db, projectID, shadower.ID); n != 1 {
		t.Errorf("assignment rows for the shadowing pack = %d, want 1", n)
	}

	// The registry row names the pack whose declaration the read paths resolve ...
	var row struct {
		SchemaID   string `bun:"schema_id"`
		JSONSchema string `bun:"json_schema"`
	}
	if err := db.NewRaw(`
		SELECT schema_id, json_schema::text AS json_schema
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = 'person' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &row); err != nil {
		t.Fatalf("read Person row: %v", err)
	}
	if row.SchemaID != shadower.ID {
		t.Errorf("Person registry owner = %q, want the newest pack %q", row.SchemaID, shadower.ID)
	}
	// ... and the definition write was still skipped: only a merge adds "age".
	if strings.Contains(row.JSONSchema, `"age"`) {
		t.Errorf("skipped Person definition = %s, want the previous owner's definition kept", row.JSONSchema)
	}
}

// TestPreparePackTypeTreeReportsParentsAndHeldNames pins the shared primitive the
// discovery apply calls (task 3.5): one call validates a pack's declarations,
// materialises the catalogue ancestor a declared parent needs, and marks a name
// the project already holds as installed, so a caller that writes its own rows
// knows which to insert and never overwrites a live type.
func TestPreparePackTypeTreeReportsParentsAndHeldNames(t *testing.T) {
	ctx, _, db, projectID := setupTypeRegistryTest(t)

	// The project already holds "person" (a project-authored type), so a pack
	// declaring "Person" must be told to write nothing for it.
	if _, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, enabled)
		VALUES (?, 'person', 'custom', 1, '{"type":"object","properties":{}}', 'Thing', true)
	`, projectID).Exec(ctx); err != nil {
		t.Fatalf("seed the live project type: %v", err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin transaction: %v", err)
	}
	defer func() { _ = tx.Rollback() }()

	plan, err := schemas.PreparePackTypeTree(ctx, tx, projectID, map[string]json.RawMessage{
		"Person": json.RawMessage(`{"type":"object","properties":{}}`),
		// A case variant of the catalogue spelling: the row must store the
		// catalogue's spelling, and the ancestor it names must be materialised.
		"Movie": json.RawMessage(`{"type":"object","parent":"creativework","properties":{}}`),
	})
	if err != nil {
		t.Fatalf("prepare pack types: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit transaction: %v", err)
	}

	byName := make(map[string]schemas.PackType, len(plan.Types))
	for _, tp := range plan.Types {
		byName[tp.Name] = tp
	}

	if person, ok := byName["Person"]; !ok || !person.Installed {
		t.Errorf("Person = %+v, want installed (the project holds it as \"person\")", person)
	}
	movie, ok := byName["Movie"]
	if !ok {
		t.Fatal("Movie is missing from the plan")
	}
	if movie.Installed {
		t.Error("Movie must be reported as new")
	}
	if movie.Parent != "CreativeWork" {
		t.Errorf("Movie parent = %q, want the catalogue spelling CreativeWork", movie.Parent)
	}
	if len(plan.Projected) != 1 || plan.Projected[0] != "CreativeWork" {
		t.Errorf("projected = %v, want [CreativeWork]", plan.Projected)
	}

	rows := treeRows(t, ctx, db, projectID)
	if !rows["CreativeWork"].Projected || rows["CreativeWork"].Source != "catalog" {
		t.Errorf("CreativeWork row = %+v, want a projected catalog row", rows["CreativeWork"])
	}
	if got := parentOfRow(t, rows, "CreativeWork"); got != "Thing" {
		t.Errorf("CreativeWork parent = %q, want Thing", got)
	}
}

// TestAssignPackWithTypesPlansInsideTheTreeLock pins #1323: the install takes the
// same per-project advisory lock the registry create/update paths take, and it
// re-plans inside the write transaction rather than persisting the pre-lock
// preview. A tree edge that lands while the install waits is therefore the edge
// the installed row is written against.
func TestAssignPackWithTypesPlansInsideTheTreeLock(t *testing.T) {
	ctx, repo, db, testDB, projectID := setupTypeRegistryTestDB(t)

	pack := insertInstallPack(t, ctx, db, "locked-plan", "1.0.0",
		`[{"name":"Movie","parent":"CreativeWork","properties":{"title":{"type":"string"}}}]`)

	// Hold the tree lock from a dedicated connection, the way a concurrent
	// CreateType/UpdateType transaction would.
	controller, err := testDB.Pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire controller connection: %v", err)
	}
	defer controller.Release()
	if _, err := controller.Exec(ctx, `SELECT pg_advisory_lock(hashtext($1))`, projectID); err != nil {
		t.Fatalf("hold the type-tree advisory lock: %v", err)
	}
	defer func() {
		_, _ = controller.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtext($1))`, projectID)
	}()
	var controllerPID int32
	if err := controller.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&controllerPID); err != nil {
		t.Fatalf("read the controller backend pid: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
			&schemas.AssignPackRequest{SchemaID: pack.ID})
		done <- err
	}()

	if !waitForTreeLockWait(t, ctx, db, controllerPID) {
		t.Fatal("the install never blocked on the per-project type-tree lock")
	}

	// While the install waits, another writer installs CreativeWork under a
	// lower-case spelling. It commits before the install's transaction can start,
	// so a plan made under the lock resolves Movie's parent to that stored
	// spelling; the pre-lock preview would have stored the catalogue's
	// "CreativeWork" instead.
	if _, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?, 'creativework', 'custom', 1, '{"type":"object"}', 'Thing', false, true)
	`, projectID).Exec(ctx); err != nil {
		t.Fatalf("seed a live parent while the install waits: %v", err)
	}

	if _, err := controller.Exec(ctx, `SELECT pg_advisory_unlock(hashtext($1))`, projectID); err != nil {
		t.Fatalf("release the type-tree advisory lock: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("install under the type-tree lock: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the install did not finish after the type-tree lock was released")
	}

	rows := treeRows(t, ctx, db, projectID)
	if got := parentOfRow(t, rows, "Movie"); got != "creativework" {
		t.Errorf("Movie parent = %q, want %q: the install persisted its preview plan instead of re-planning under the lock",
			got, "creativework")
	}
	parent, ok := rows["creativework"]
	if !ok {
		t.Fatalf("the live parent row disappeared; rows: %v", rowNames(rows))
	}
	if parent.Source != "custom" || parent.Projected {
		t.Errorf("creativework source=%q projected=%v, want the live custom row untouched",
			parent.Source, parent.Projected)
	}
	if got := parentOfRow(t, rows, "creativework"); got != "Thing" {
		t.Errorf("creativework parent = %q, want Thing", got)
	}
}

// waitForTreeLockWait blocks until a backend is waiting (granted=false) on an
// advisory lock whose key the given holder backend owns. It pairs the waiter with
// the holder through pg_locks rather than re-deriving hashtext in Go, so the
// check cannot drift from the key the code takes.
func waitForTreeLockWait(t *testing.T, ctx context.Context, db bun.IDB, holderPID int32) bool {
	t.Helper()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiters int
		err := db.NewRaw(`
			SELECT count(*)
			FROM pg_locks waiter
			JOIN pg_locks holder
			  ON holder.classid = waiter.classid
			 AND holder.objid = waiter.objid
			 AND holder.database = waiter.database
			 AND holder.pid = ?
			WHERE waiter.locktype = 'advisory'
			  AND NOT waiter.granted
			  AND holder.locktype = 'advisory'
			  AND holder.granted
		`, holderPID).Scan(ctx, &waiters)
		if err == nil && waiters > 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}
	}
}

// seedRegistryRow writes one live registry row directly, modelling a state a
// project can hold without the install gate having written it: a project-authored
// row (schema_id NULL, source custom) or a definition that predates the
// inherited-property check.
func seedRegistryRow(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName, source, objectSchema, parent string) {
	t.Helper()
	var parentArg any
	if parent != "" {
		parentArg = parent
	}
	if _, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?, ?, ?, 1, ?, ?, false, true)
	`, projectID, typeName, source, objectSchema, parentArg).Exec(ctx); err != nil {
		t.Fatalf("seed registry row %s: %v", typeName, err)
	}
}

// TestAssignPackWithTypesNamesTheProjectAsTheShadowOwner is #1325's first
// follow-up: when the registry row is project-authored (schema_id IS NULL), the
// different-parent refusal must name the project rather than report `pack ""`.
func TestAssignPackWithTypesNamesTheProjectAsTheShadowOwner(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	seedRegistryRow(t, ctx, db, projectID, "Widget", "custom",
		`{"type":"object","properties":{"label":{"type":"string"}}}`, "Thing")

	pack := insertInstallPack(t, ctx, db, "pack-with-widget", "1.0.0", `[
		{"name":"Widget","parent":"Organization","properties":{"label":{"type":"string"}}}
	]`)
	_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: pack.ID})
	if err == nil {
		t.Fatal("install accepted a shadow whose parent differs from the stored one")
	}
	if strings.Contains(err.Error(), `pack ""`) {
		t.Errorf("refusal %q names an empty pack", err)
	}
	for _, want := range []string{`"Widget"`, "the project's own type", `"Thing"`, `"Organization"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %s", err, want)
		}
	}
}

// TestAssignPackWithTypesSkipDoesNotRevalidateTheStoredDefinition is #1325's
// second follow-up: a skip writes no row, so the tree gate proves only its
// declared parent. A project whose live row already conflicts with an inherited
// property — a state written before the install gate existed — must still be able
// to install a pack that only shadows that type.
func TestAssignPackWithTypesSkipDoesNotRevalidateTheStoredDefinition(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	// The live row redeclares the root's inherited `url` as a number. No write path
	// would create this today; seeding it directly models an older project.
	seedRegistryRow(t, ctx, db, projectID, "Widget", "custom",
		`{"type":"object","properties":{"url":{"type":"number"}}}`, "Thing")

	pack := insertInstallPack(t, ctx, db, "widget-shadow", "1.0.0", `[
		{"name":"Widget","parent":"Thing","properties":{"url":{"type":"string"}}},
		{"name":"Gadget","parent":"Thing","properties":{"label":{"type":"string"}}}
	]`)

	preview, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: pack.ID, DryRun: true})
	if err != nil {
		t.Fatalf("dry run refused an install whose only collision is skipped: %v", err)
	}
	if len(preview.SkippedTypes) != 1 || preview.SkippedTypes[0] != "Widget" {
		t.Errorf("dry-run skipped types = %v, want Widget", preview.SkippedTypes)
	}
	if len(preview.InstalledTypes) != 1 || preview.InstalledTypes[0] != "Gadget" {
		t.Errorf("dry-run installed types = %v, want Gadget", preview.InstalledTypes)
	}

	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: pack.ID}); err != nil {
		t.Fatalf("install refused an install whose only collision is skipped: %v", err)
	}

	rows := treeRows(t, ctx, db, projectID)
	if _, ok := rows["Gadget"]; !ok {
		t.Errorf("Gadget was not installed; rows: %v", rowNames(rows))
	}
	var stored struct {
		Schema string `bun:"json_schema"`
	}
	if err := db.NewRaw(`
		SELECT json_schema::text AS json_schema
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Widget' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &stored); err != nil {
		t.Fatalf("read Widget row: %v", err)
	}
	if !strings.Contains(stored.Schema, `"number"`) || strings.Contains(stored.Schema, `"string"`) {
		t.Errorf("skipped Widget definition = %s, want the stored url: number kept unchanged", stored.Schema)
	}
}

// TestAssignPackWithTypesMergeValidatesTheMergedDefinition is #1325's third
// follow-up, first half: a merge whose raw declaration would conflict with the
// root is accepted when the merged result — the existing definition winning a
// conflicting property — is valid. If the gate validated the raw declaration
// instead, this install would be refused.
func TestAssignPackWithTypesMergeValidatesTheMergedDefinition(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	owner := insertInstallPack(t, ctx, db, "widget-owner", "1.0.0", `[
		{"name":"Widget","parent":"Thing","properties":{"url":{"type":"url"}}}
	]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: owner.ID}); err != nil {
		t.Fatalf("install owner pack: %v", err)
	}

	// `url: number` on its own conflicts with the root's `url: url`, but the merge
	// keeps the owner's declaration for the conflicting property.
	incoming := insertInstallPack(t, ctx, db, "widget-merge", "1.0.0", `[
		{"name":"Widget","parent":"Thing","properties":{"url":{"type":"number"},"code":{"type":"string"}}}
	]`)
	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: incoming.ID, Merge: true})
	if err != nil {
		t.Fatalf("merge refused although the merged definition is valid: %v", err)
	}
	if len(res.MergedTypes) != 1 || res.MergedTypes[0] != "Widget" {
		t.Errorf("merged types = %v, want Widget", res.MergedTypes)
	}

	var stored struct {
		Schema string `bun:"json_schema"`
	}
	if err := db.NewRaw(`
		SELECT json_schema::text AS json_schema
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Widget' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &stored); err != nil {
		t.Fatalf("read Widget row: %v", err)
	}
	var def struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(stored.Schema), &def); err != nil {
		t.Fatalf("parse merged Widget definition %s: %v", stored.Schema, err)
	}
	if got := def.Properties["url"].Type; got != "url" {
		t.Errorf("merged url declaration = %q, want the existing url", got)
	}
	if got := def.Properties["code"].Type; got != "string" {
		t.Errorf("merged code declaration = %q, want the incoming string", got)
	}
}

// TestAssignPackWithTypesRefusesAMergeWhoseMergedDefinitionConflicts is the
// second half of #1325's third follow-up: when the stored definition already
// conflicts and it wins the merge, the merged result still conflicts with the
// root, so the install is refused and writes nothing.
func TestAssignPackWithTypesRefusesAMergeWhoseMergedDefinitionConflicts(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	seedRegistryRow(t, ctx, db, projectID, "Widget", "custom",
		`{"type":"object","properties":{"url":{"type":"number"}}}`, "Thing")

	incoming := insertInstallPack(t, ctx, db, "widget-merge", "1.0.0", `[
		{"name":"Widget","parent":"Thing","properties":{"code":{"type":"string"}}}
	]`)
	_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: incoming.ID, Merge: true})
	if err == nil {
		t.Fatal("merge accepted a merged definition whose url conflicts with the root")
	}
	for _, want := range []string{`"Widget"`, `"url"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %s", err, want)
		}
	}
	if rows := treeRows(t, ctx, db, projectID); len(rows) != 1 {
		t.Errorf("refused merge wrote registry rows: %v", rowNames(rows))
	}
	if n := countAssignments(t, ctx, db, projectID, incoming.ID); n != 0 {
		t.Errorf("refused merge wrote %d assignment rows, want 0", n)
	}
}

// TestAssignPackWithTypesMergesTheDefinitionItReadUnderTheLock pins #1345's first
// finding: the definitions the install writes come from the same locked read that
// proves the tree. A merge computed from a pre-lock row would overwrite a
// definition change that won the lock first — a lost update, not a corruption,
// but the same defect class as #1323 one field over.
func TestAssignPackWithTypesMergesTheDefinitionItReadUnderTheLock(t *testing.T) {
	ctx, repo, db, testDB, projectID := setupTypeRegistryTestDB(t)

	owner := insertInstallPack(t, ctx, db, "widget-owner", "1.0.0", `[
		{"name":"Widget","parent":"Thing","properties":{"url":{"type":"url"}}}
	]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
		&schemas.AssignPackRequest{SchemaID: owner.ID}); err != nil {
		t.Fatalf("install owner pack: %v", err)
	}

	// A different pack, merged over the owner: the install reads Widget's live
	// definition and computes its merged schema from it.
	incoming := insertInstallPack(t, ctx, db, "widget-merge", "1.0.0", `[
		{"name":"Widget","parent":"Thing","properties":{"code":{"type":"string"}}}
	]`)

	// Hold the tree lock from a dedicated connection, the way a concurrent
	// UpdateType would: it wins the lock, changes Widget's definition and
	// commits before the install's transaction can take the lock.
	controller, err := testDB.Pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire controller connection: %v", err)
	}
	defer controller.Release()
	if _, err := controller.Exec(ctx, `SELECT pg_advisory_lock(hashtext($1))`, projectID); err != nil {
		t.Fatalf("hold the type-tree advisory lock: %v", err)
	}
	defer func() {
		_, _ = controller.Exec(context.Background(), `SELECT pg_advisory_unlock(hashtext($1))`, projectID)
	}()
	var controllerPID int32
	if err := controller.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&controllerPID); err != nil {
		t.Fatalf("read the controller backend pid: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
			&schemas.AssignPackRequest{SchemaID: incoming.ID, Merge: true})
		done <- err
	}()

	if !waitForTreeLockWait(t, ctx, db, controllerPID) {
		t.Fatal("the install never blocked on the per-project type-tree lock")
	}

	// The concurrent writer's change, committed before the install holds the
	// lock. A merge derived from the pre-lock read would write over it and drop
	// "size"; a merge derived under the lock keeps it and adds "code".
	if _, err := controller.Exec(ctx, `
		UPDATE kb.project_object_schema_registry
		SET json_schema = '{"type":"object","properties":{"url":{"type":"url"},"size":{"type":"number"}}}',
		    updated_at = now()
		WHERE project_id = $1 AND type_name = 'Widget' AND superseded_at IS NULL
	`, projectID); err != nil {
		t.Fatalf("change Widget's definition while the install waits: %v", err)
	}

	if _, err := controller.Exec(ctx, `SELECT pg_advisory_unlock(hashtext($1))`, projectID); err != nil {
		t.Fatalf("release the type-tree advisory lock: %v", err)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("merge installation: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the install did not finish after the type-tree lock was released")
	}

	var stored struct {
		Schema string `bun:"json_schema"`
	}
	if err := db.NewRaw(`
		SELECT json_schema::text AS json_schema
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Widget' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &stored); err != nil {
		t.Fatalf("read Widget row: %v", err)
	}
	var def struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
	}
	if err := json.Unmarshal([]byte(stored.Schema), &def); err != nil {
		t.Fatalf("parse merged Widget definition %s: %v", stored.Schema, err)
	}
	if got := def.Properties["size"].Type; got != "number" {
		t.Errorf("Widget definition %s lost the concurrent writer's size property: the merge was computed from the pre-lock read (#1345)", stored.Schema)
	}
	if got := def.Properties["code"].Type; got != "string" {
		t.Errorf("Widget definition %s does not carry the incoming code property", stored.Schema)
	}
}

// TestAssignPackWithTypesRefusesAReservedRootDeclaration is #1528: a stored pack
// may predate the write-time pack guard, so the install refuses a declaration of
// the reserved root before it plans a row for it. The root is implicit and
// cannot be installed (design D3); installing it would write a root registry row
// the compiled types, the extraction allowlist and the Schema page would present
// as an installed type. Declaring it alone and beside another type are both
// refused, and nothing at all is written.
func TestAssignPackWithTypesRefusesAReservedRootDeclaration(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	cases := []struct {
		name         string
		declarations string
	}{
		{
			name:         "the root alone",
			declarations: `[{"name":"Thing","properties":{}}]`,
		},
		{
			name: "the root beside another type",
			declarations: `[
				{"name":"Thing","properties":{}},
				{"name":"Movie","parent":"CreativeWork","properties":{"title":{"type":"string"}}}
			]`,
		},
	}
	for _, tc := range cases {
		pack := insertInstallPack(t, ctx, db, "reserved-root-"+strings.ReplaceAll(tc.name, " ", "-"), "1.0.0", tc.declarations)
		_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
		if err == nil {
			t.Fatalf("%s: install accepted a pack declaring the reserved root", tc.name)
		}
		for _, want := range []string{"reserved root", "implicit", "cannot be installed"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: refusal %q does not contain %q", tc.name, err, want)
			}
		}
		if n := countAssignments(t, ctx, db, projectID, pack.ID); n != 0 {
			t.Errorf("%s: refused install wrote %d assignment rows, want 0", tc.name, n)
		}
	}

	if rows := treeRows(t, ctx, db, projectID); len(rows) != 0 {
		t.Errorf("refused installs wrote registry rows: %v", rowNames(rows))
	}
}

// TestAssignPackWithTypesReconcilesAPreExistingRootRow is #1528's exemption. A
// project installed through the catalogue before #1515 carries a root row; a
// re-install of a pack that names the root must reconcile that row (and install
// the rest of its types) instead of being refused, or the project is stranded on
// a pack it cannot re-install.
func TestAssignPackWithTypesReconcilesAPreExistingRootRow(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	const rootSchema = `{"type":"object","properties":{}}`
	if _, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, enabled)
		VALUES (?, 'Thing', 'custom', 1, ?, NULL, true)
	`, projectID, rootSchema).Exec(ctx); err != nil {
		t.Fatalf("seed the pre-#1515 root row: %v", err)
	}

	pack := insertInstallPack(t, ctx, db, "stale-root-reconcile", "1.0.0", `[
		{"name":"Thing","properties":{}},
		{"name":"Movie","parent":"CreativeWork","properties":{"title":{"type":"string"}}}
	]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID}); err != nil {
		t.Fatalf("re-install on a project that already holds the root row: %v", err)
	}

	var rootRows int
	if err := db.NewRaw(`
		SELECT COUNT(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
	`, projectID, schemas.RootTypeName).Scan(ctx, &rootRows); err != nil {
		t.Fatalf("count root rows: %v", err)
	}
	if rootRows != 1 {
		t.Errorf("live root rows = %d, want the project's single pre-existing row", rootRows)
	}

	rows := treeRows(t, ctx, db, projectID)
	if got := parentOfRow(t, rows, "Movie"); got != "CreativeWork" {
		t.Errorf("Movie parent = %q, want CreativeWork", got)
	}
}
