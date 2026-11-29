package schemas_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/testutil"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// This file exercises the registry-restoring rollback end to end against a
// live database. Every test skips cleanly when Postgres is unavailable.
//
// The task's stated source table "kb.schema_migration_runs" does not carry
// from_schema_id/to_schema_id; it stores human version strings and is not
// written by the current migration path. kb.schema_migration_jobs is the table
// that persists from_schema_id/to_schema_id, so resolution uses it first.

func setupRollbackTest(t *testing.T) (context.Context, *schemas.Repository, bun.IDB, string, *config.Config) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping database integration test in short mode")
	}
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "restorereg")
	t.Cleanup(testDB.Close)

	db := testDB.GetDB()
	orgID := uuid.NewString()
	if err := testutil.CreateTestOrganization(ctx, db, orgID, "Restore Registry Org"); err != nil {
		t.Fatalf("create org: %v", err)
	}
	projectID := uuid.NewString()
	if err := testutil.CreateTestProject(ctx, db, testutil.TestProject{
		ID:    projectID,
		OrgID: orgID,
		Name:  "Restore Registry Project",
	}, testutil.AdminUser.ID); err != nil {
		t.Fatalf("create project: %v", err)
	}
	return ctx, schemas.NewRepository(db, slog.Default()), db, projectID, testDB.Config
}

func insertRollbackPack(t *testing.T, ctx context.Context, db bun.IDB, name, version, objectSchemas string) *schemas.GraphMemorySchema {
	t.Helper()
	now := time.Now()
	pack := &schemas.GraphMemorySchema{
		ID:                      uuid.NewString(),
		Name:                    name,
		Version:                 version,
		ObjectTypeSchemas:       json.RawMessage(objectSchemas),
		RelationshipTypeSchemas: json.RawMessage(`[]`),
		UIConfigs:               json.RawMessage(`{}`),
		ExtractionPrompts:       json.RawMessage(`{}`),
		PublishedAt:             &now,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if _, err := db.NewInsert().Model(pack).Exec(ctx); err != nil {
		t.Fatalf("insert pack %s@%s: %v", name, version, err)
	}
	return pack
}

func insertRollbackPackWithConfig(t *testing.T, ctx context.Context, db bun.IDB, name, version, objectSchemas, uiConfigs, extractionPrompts string) *schemas.GraphMemorySchema {
	t.Helper()
	now := time.Now()
	pack := &schemas.GraphMemorySchema{
		ID:                      uuid.NewString(),
		Name:                    name,
		Version:                 version,
		ObjectTypeSchemas:       json.RawMessage(objectSchemas),
		RelationshipTypeSchemas: json.RawMessage(`[]`),
		UIConfigs:               json.RawMessage(uiConfigs),
		ExtractionPrompts:       json.RawMessage(extractionPrompts),
		PublishedAt:             &now,
		CreatedAt:               now,
		UpdatedAt:               now,
	}
	if _, err := db.NewInsert().Model(pack).Exec(ctx); err != nil {
		t.Fatalf("insert pack %s@%s: %v", name, version, err)
	}
	return pack
}

func insertRegistryRow(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName, schemaID, jsonSchema string) {
	t.Helper()
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
		(project_id, type_name, source, schema_id, json_schema, ui_config, extraction_config, enabled)
		VALUES (uuid(?), ?, 'template', uuid(?), ?, '{}'::jsonb, '{}'::jsonb, true)
	`, projectID, typeName, schemaID, jsonSchema).Exec(ctx)
	if err != nil {
		t.Fatalf("insert registry row %s: %v", typeName, err)
	}
}

type registryRow struct {
	ID       string          `bun:"id"`
	SchemaID *string         `bun:"schema_id"`
	JSON     json.RawMessage `bun:"json_schema"`
	Enabled  bool            `bun:"enabled"`
}

func registryRows(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) []registryRow {
	t.Helper()
	var rows []registryRow
	if err := db.NewRaw(`
		SELECT id, schema_id, json_schema, enabled
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ?
	`, projectID, typeName).Scan(ctx, &rows); err != nil {
		t.Fatalf("read registry rows for %s: %v", typeName, err)
	}
	return rows
}

// allowLegacyDuplicateTypeNames drops the hierarchy migration's case-insensitive
// uniqueness index for the rest of this test's throwaway database. The restore
// guards below must still hold when a project holds two rows with the same type
// name owned by different packs. The post-hierarchy schema forbids creating that
// state through any supported path, but a rolling deploy (an old server still
// inserting) or a backup taken before the migration can still hand the restore
// path such rows, so the guard is worth keeping covered. SetupTestDB gives each
// test its own database, so this drop is not shared.
func allowLegacyDuplicateTypeNames(t *testing.T, ctx context.Context, db bun.IDB) {
	t.Helper()
	if _, err := db.NewRaw(
		"DROP INDEX IF EXISTS kb.uq_object_schema_registry_project_type_lower",
	).Exec(ctx); err != nil {
		t.Fatalf("drop the hierarchy uniqueness index to recreate a pre-migration duplicate state: %v", err)
	}
}

func TestRestoreTypeRegistryTx(t *testing.T) {
	ctx, repo, db, projectID, _ := setupRollbackTest(t)
	allowLegacyDuplicateTypeNames(t, ctx, db)

	fromPack := insertRollbackPack(t, ctx, db, "Test Pack", "1.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"}}},
		{"name":"Belief","properties":{"text":{"type":"string"}}}
	]`)
	toPack := insertRollbackPack(t, ctx, db, "Test Pack", "2.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"},"age":{"type":"number"}}},
		{"name":"Organization","properties":{"title":{"type":"string"}}}
	]`)
	otherPack := insertRollbackPack(t, ctx, db, "Other Pack", "9.9.9", `[]`)

	// Shared type owned by the to-pack, from-only type owned by the from-pack,
	// to-only type owned by the to-pack, and an unrelated pack's type.
	insertRegistryRow(t, ctx, db, projectID, "Person", toPack.ID, `{"properties":{"name":{"type":"string"},"age":{"type":"number"}}}`)
	insertRegistryRow(t, ctx, db, projectID, "Belief", fromPack.ID, `{"properties":{"text":{"type":"string"}}}`)
	insertRegistryRow(t, ctx, db, projectID, "Organization", toPack.ID, `{"properties":{"title":{"type":"string"}}}`)
	insertRegistryRow(t, ctx, db, projectID, "Foreign", otherPack.ID, `{"properties":{"x":{"type":"string"}}}`)
	// Same type name as a restored type but owned by another pack — must not be
	// touched.
	insertRegistryRow(t, ctx, db, projectID, "Person", otherPack.ID, `{"properties":{"other":{"type":"string"}}}`)

	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RestoreTypeRegistryTx(ctx, tx, projectID, "", fromPack, toPack)
	})
	if err != nil {
		t.Fatalf("RestoreTypeRegistryTx: %v", err)
	}

	personRows := registryRows(t, ctx, db, projectID, "Person")
	if len(personRows) != 2 {
		t.Fatalf("expected 2 Person rows (from-packed + other pack), got %d", len(personRows))
	}
	for _, row := range personRows {
		if row.SchemaID == nil {
			t.Fatalf("Person row %s has NULL schema_id", row.ID)
		}
		switch *row.SchemaID {
		case fromPack.ID:
			if strings.Contains(string(row.JSON), `"age"`) {
				t.Errorf("restored Person must use from-pack definition, got %s", row.JSON)
			}
			if !strings.Contains(string(row.JSON), `"name"`) {
				t.Errorf("restored Person missing from-pack property, got %s", row.JSON)
			}
			if !row.Enabled {
				t.Error("restored Person must be enabled")
			}
		case otherPack.ID:
			if !strings.Contains(string(row.JSON), `"other"`) {
				t.Errorf("other pack's Person row was modified, got %s", row.JSON)
			}
		default:
			t.Fatalf("unexpected Person row owner %s", *row.SchemaID)
		}
	}

	// From-only type restored to from-pack.
	beliefRows := registryRows(t, ctx, db, projectID, "Belief")
	if len(beliefRows) != 1 || beliefRows[0].SchemaID == nil || *beliefRows[0].SchemaID != fromPack.ID {
		t.Fatalf("Belief should be owned by from-pack, got %+v", beliefRows)
	}

	// To-only type removed.
	if orgRows := registryRows(t, ctx, db, projectID, "Organization"); len(orgRows) != 0 {
		t.Fatalf("expected Organization rows removed, got %d", len(orgRows))
	}

	// Unrelated pack's type untouched.
	foreignRows := registryRows(t, ctx, db, projectID, "Foreign")
	if len(foreignRows) != 1 || foreignRows[0].SchemaID == nil || *foreignRows[0].SchemaID != otherPack.ID {
		t.Fatalf("Foreign row should be untouched, got %+v", foreignRows)
	}
}

// TestRestoreTypeRegistryTxRename is the ownership-based reconciliation case:
// during a forward migration a type rename changes the registry row's
// type_name while preserving its schema_id (the owner). After rollback the
// renamed row must be gone, the from-name row must exist with the from-pack
// definition, and a same-named row owned by an unrelated pack must survive.
func TestRestoreTypeRegistryTxRename(t *testing.T) {
	ctx, repo, db, projectID, _ := setupRollbackTest(t)
	allowLegacyDuplicateTypeNames(t, ctx, db)

	fromPack := insertRollbackPack(t, ctx, db, "Rename Pack", "1.0.0", `[
		{"name":"Contract","properties":{"amount":{"type":"number"}}}
	]`)
	toPack := insertRollbackPack(t, ctx, db, "Rename Pack", "2.0.0", `[
		{"name":"Agreement","properties":{"amount":{"type":"number"},"signed":{"type":"boolean"}}}
	]`)
	otherPack := insertRollbackPack(t, ctx, db, "Other Pack", "9.9.9", `[]`)

	// Simulate a forward MigrateTypes rename that updated type_name in place:
	// the row is now named Agreement but still carries the from-pack owner.
	insertRegistryRow(t, ctx, db, projectID, "Agreement", fromPack.ID, `{"properties":{"amount":{"type":"number"},"signed":{"type":"boolean"}}}`)
	// A different pack independently owns a type with the same (renamed) name.
	insertRegistryRow(t, ctx, db, projectID, "Agreement", otherPack.ID, `{"properties":{"ref":{"type":"string"}}}`)

	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RestoreTypeRegistryTx(ctx, tx, projectID, "", fromPack, toPack)
	})
	if err != nil {
		t.Fatalf("RestoreTypeRegistryTx: %v", err)
	}

	// From-name restored with the from-pack definition and ownership.
	contract := registryRows(t, ctx, db, projectID, "Contract")
	if len(contract) != 1 || contract[0].SchemaID == nil || *contract[0].SchemaID != fromPack.ID {
		t.Fatalf("Contract should be restored to from-pack, got %+v", contract)
	}
	if !strings.Contains(string(contract[0].JSON), `"amount"`) {
		t.Errorf("restored Contract missing from-pack property: %s", contract[0].JSON)
	}

	// Renamed from-owned row removed; unrelated pack's same-named row intact.
	agreement := registryRows(t, ctx, db, projectID, "Agreement")
	if len(agreement) != 1 {
		t.Fatalf("expected only the other pack's Agreement row, got %+v", agreement)
	}
	if agreement[0].SchemaID == nil || *agreement[0].SchemaID != otherPack.ID {
		t.Fatalf("stale renamed from-owned row survived: %+v", agreement[0])
	}
	if !strings.Contains(string(agreement[0].JSON), `"ref"`) {
		t.Errorf("other pack's Agreement row was modified: %s", agreement[0].JSON)
	}
}

// TestRestoreTypeRegistryTxRestoresPaddedLegacyType proves a restore is a
// fidelity operation, not an install: the from-pack version is written back
// verbatim even when it declares a name the install path refuses (#1324).
// Refusing here aborted the whole object-data rollback for a project that had
// stored " Gadget" before the write-time guard existed, and the historic pack
// row is immutable, so the operator had no remedy.
func TestRestoreTypeRegistryTxRestoresPaddedLegacyType(t *testing.T) {
	ctx, repo, db, projectID, _ := setupRollbackTest(t)

	fromPack := insertRollbackPack(t, ctx, db, "Legacy Pack", "1.0.0", `[
		{"name":" Gadget","properties":{"label":{"type":"string"}}}
	]`)
	toPack := insertRollbackPack(t, ctx, db, "Legacy Pack", "2.0.0", `[
		{"name":"Gadget","properties":{"label":{"type":"string"}}}
	]`)

	// The forward migration normalised the stored spelling; rollback must
	// restore the padded one the from-pack actually declared.
	insertRegistryRow(t, ctx, db, projectID, "Gadget", toPack.ID, `{"properties":{"label":{"type":"string"}}}`)

	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RestoreTypeRegistryTx(ctx, tx, projectID, "", fromPack, toPack)
	})
	if err != nil {
		t.Fatalf("restore of a legacy padded pack must not be refused: %v", err)
	}

	padded := registryRows(t, ctx, db, projectID, " Gadget")
	if len(padded) != 1 || padded[0].SchemaID == nil || *padded[0].SchemaID != fromPack.ID {
		t.Fatalf("\" Gadget\" should be restored to from-pack, got %+v", padded)
	}
	if !padded[0].Enabled {
		t.Error("restored \" Gadget\" must be enabled")
	}
	if rows := registryRows(t, ctx, db, projectID, "Gadget"); len(rows) != 0 {
		t.Fatalf("normalised to-pack row must be removed by the rollback, got %+v", rows)
	}
}

// TestRestoreTypeRegistryTxRefusesACaseVariantPack pins the one install rule the
// restore keeps fatal. A stored pack that declares "Gadget" and "gadget" cannot
// be restored: the registry's uniqueness folds case, so only one row can exist,
// and picking one by map order would drop the other definition while the
// restore reports the pack restored verbatim. Refusing is the honest answer,
// and the message names both spellings (#1324).
func TestRestoreTypeRegistryTxRefusesACaseVariantPack(t *testing.T) {
	ctx, repo, db, projectID, _ := setupRollbackTest(t)

	fromPack := insertRollbackPack(t, ctx, db, "Case Variant Pack", "1.0.0", `[
		{"name":"Gadget","properties":{"label":{"type":"string"}}},
		{"name":"gadget","properties":{"label":{"type":"string"}}}
	]`)
	toPack := insertRollbackPack(t, ctx, db, "Case Variant Pack", "2.0.0", `[
		{"name":"Gadget","properties":{"label":{"type":"string"}}}
	]`)
	insertRegistryRow(t, ctx, db, projectID, "Gadget", toPack.ID, `{"properties":{"label":{"type":"string"}}}`)

	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RestoreTypeRegistryTx(ctx, tx, projectID, "", fromPack, toPack)
	})
	if err == nil {
		t.Fatal("a from-pack declaring one type under two casings must not be restored")
	}
	for _, spelling := range []string{`"Gadget"`, `"gadget"`} {
		if !strings.Contains(err.Error(), spelling) {
			t.Fatalf("the refusal should name %s, got %v", spelling, err)
		}
	}
	if rows := registryRows(t, ctx, db, projectID, "Gadget"); len(rows) != 1 || rows[0].SchemaID == nil || *rows[0].SchemaID != toPack.ID {
		t.Fatalf("refused restore must leave the to-pack row alone, got %+v", rows)
	}
	if rows := registryRows(t, ctx, db, projectID, "gadget"); len(rows) != 0 {
		t.Fatalf("refused restore must write no second casing, got %+v", rows)
	}
}

// TestRestoreTypeRegistryTxRefusesAnArchiveMarkerPack pins the restore rule
// that cannot be papered over by "restore verbatim": a live registry row cannot
// carry the archive marker (the hierarchy migration's CHECK enforces it), so a
// from-pack declaring an archived spelling would abort the whole rollback with
// a raw constraint violation after the operator was told its types were being
// restored. The refusal must happen before any write and name the spelling
// (#1363), while padding keeps its verbatim restore (the test above).
func TestRestoreTypeRegistryTxRefusesAnArchiveMarkerPack(t *testing.T) {
	ctx, repo, db, projectID, _ := setupRollbackTest(t)

	fromPack := insertRollbackPack(t, ctx, db, "Archive Marker Pack", "1.0.0", `[
		{"name":"Gadget~superseded-abc12345","properties":{"label":{"type":"string"}}}
	]`)
	toPack := insertRollbackPack(t, ctx, db, "Archive Marker Pack", "2.0.0", `[
		{"name":"Gadget","properties":{"label":{"type":"string"}}}
	]`)
	insertRegistryRow(t, ctx, db, projectID, "Gadget", toPack.ID, `{"properties":{"label":{"type":"string"}}}`)

	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return repo.RestoreTypeRegistryTx(ctx, tx, projectID, "", fromPack, toPack)
	})
	if err == nil {
		t.Fatal("a from-pack declaring a spelling carrying the archive marker must not be restored")
	}

	appErr, ok := errors.AsType[*apperror.Error](err)
	if !ok {
		t.Fatalf("the refusal must be an app error, got %T: %v", err, err)
	}
	if appErr.HTTPStatus != 400 {
		t.Errorf("a pack the operator cannot fix is a 400-shaped refusal, got %d", appErr.HTTPStatus)
	}
	for _, want := range []string{
		"a rollback cannot restore",            // why this rollback is impossible
		`"Gadget~superseded-abc12345"`,         // the offending spelling, so the pack is identifiable
		"reserved for archived type spellings", // the rule the pack breaks
	} {
		if !strings.Contains(appErr.Message, want) {
			t.Errorf("the refusal should mention %q, got %q", want, appErr.Message)
		}
	}

	// The refusal happens before the reconciliation delete and the restore
	// write, so the to-pack row is untouched and no archived spelling exists.
	if rows := registryRows(t, ctx, db, projectID, "Gadget"); len(rows) != 1 || rows[0].SchemaID == nil || *rows[0].SchemaID != toPack.ID {
		t.Fatalf("refused restore must leave the to-pack row alone, got %+v", rows)
	}
	if rows := registryRows(t, ctx, db, projectID, "Gadget~superseded-abc12345"); len(rows) != 0 {
		t.Fatalf("refused restore must write no archived spelling, got %+v", rows)
	}
}

// TestRollbackSchemaMigrationReportsTheCaseVariantRefusal is the same refusal
// through the service an operator actually calls. The rollback converts an
// *apperror.Error back to the caller unchanged, dropping any fmt.Errorf wrapper,
// so a message built outside the app error would never reach the API response —
// and the gate's own text ("declare the type under a single spelling") is an
// impossible instruction for a historic pack version nobody can edit. This
// pins that the operator sees why a rollback cannot proceed, not only the rule
// the pack breaks.
func TestRollbackSchemaMigrationReportsTheCaseVariantRefusal(t *testing.T) {
	ctx, repo, db, projectID, cfg := setupRollbackTest(t)
	svc := newRollbackService(t, db, repo, cfg)

	fromPack := insertRollbackPack(t, ctx, db, "Case Variant Rollback", "1.0.0", `[
		{"name":"Gadget","properties":{"label":{"type":"string"}}},
		{"name":"gadget","properties":{"label":{"type":"string"}}}
	]`)
	toPack := insertRollbackPack(t, ctx, db, "Case Variant Rollback", "2.0.0", `[
		{"name":"Gadget","properties":{"label":{"type":"string"}}}
	]`)
	insertRegistryRow(t, ctx, db, projectID, "Gadget", toPack.ID, `{"properties":{"label":{"type":"string"}}}`)

	if err := repo.CreateMigrationJob(ctx, &schemas.SchemaMigrationJob{
		ProjectID:    projectID,
		FromSchemaID: fromPack.ID,
		ToSchemaID:   toPack.ID,
		Chain:        []schemas.MigrationHop{{FromSchemaID: fromPack.ID, ToSchemaID: toPack.ID}},
		Status:       "completed",
		CreatedAt:    time.Now(),
	}); err != nil {
		t.Fatalf("create migration job: %v", err)
	}

	_, err := svc.RollbackSchemaMigration(ctx, projectID, &schemas.SchemaMigrationRollbackRequest{
		ToVersion:           "2.0.0",
		RestoreTypeRegistry: true,
	})
	if err == nil {
		t.Fatal("a rollback over a case-variant from-pack must be refused")
	}

	appErr, ok := errors.AsType[*apperror.Error](err)
	if !ok {
		t.Fatalf("the operator needs an app error, got %T: %v", err, err)
	}
	if appErr.HTTPStatus != 400 {
		t.Errorf("a pack the operator cannot fix is a 400-shaped refusal, got %d", appErr.HTTPStatus)
	}
	for _, want := range []string{
		"a rollback cannot restore", // why this rollback is impossible, not just what the pack breaks
		"ignoring case",             // the gate's own rule, so the cause is named
		`"Gadget"`, `"gadget"`,      // and both spellings, so the pack can be identified
	} {
		if !strings.Contains(appErr.Message, want) {
			t.Errorf("the refusal should mention %q, got %q", want, appErr.Message)
		}
	}

	if rows := registryRows(t, ctx, db, projectID, "Gadget"); len(rows) != 1 || rows[0].SchemaID == nil || *rows[0].SchemaID != toPack.ID {
		t.Fatalf("a refused rollback must leave the to-pack row alone, got %+v", rows)
	}
	if rows := registryRows(t, ctx, db, projectID, "gadget"); len(rows) != 0 {
		t.Fatalf("a refused rollback must write no second casing, got %+v", rows)
	}
}

func newRollbackService(t *testing.T, db bun.IDB, repo *schemas.Repository, cfg *config.Config) *schemas.Service {
	t.Helper()
	// graph.NewService only needs the repository for object listing; other
	// dependencies are unused by RollbackSchemaMigration.
	log := slog.Default()
	gRepo := graph.NewRepository(db, log, cfg)
	gSvc := graph.NewService(gRepo, log, nil, nil, nil, nil, nil, nil, nil, nil)
	return schemas.NewService(repo, gSvc, log, cfg)
}

func TestRollbackSchemaMigrationRestoreTypeRegistryFlag(t *testing.T) {
	ctx, repo, db, projectID, cfg := setupRollbackTest(t)
	svc := newRollbackService(t, db, repo, cfg)

	fromPack := insertRollbackPack(t, ctx, db, "Flag Pack", "1.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"}}}
	]`)
	toPack := insertRollbackPack(t, ctx, db, "Flag Pack", "2.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"},"age":{"type":"number"}}},
		{"name":"Organization","properties":{"title":{"type":"string"}}}
	]`)
	insertRegistryRow(t, ctx, db, projectID, "Person", toPack.ID, `{"properties":{"name":{"type":"string"},"age":{"type":"number"}}}`)
	insertRegistryRow(t, ctx, db, projectID, "Organization", toPack.ID, `{"properties":{"title":{"type":"string"}}}`)

	// Record the migration so pack resolution can find from/to.
	if err := repo.CreateMigrationJob(ctx, &schemas.SchemaMigrationJob{
		ProjectID:    projectID,
		FromSchemaID: fromPack.ID,
		ToSchemaID:   toPack.ID,
		Chain:        []schemas.MigrationHop{{FromSchemaID: fromPack.ID, ToSchemaID: toPack.ID}},
		Status:       "completed",
		CreatedAt:    time.Now(),
	}); err != nil {
		t.Fatalf("create migration job: %v", err)
	}

	// flag=false: data-only rollback must leave the registry untouched.
	if _, err := svc.RollbackSchemaMigration(ctx, projectID, &schemas.SchemaMigrationRollbackRequest{
		ToVersion:           "2.0.0",
		RestoreTypeRegistry: false,
	}); err != nil {
		t.Fatalf("rollback flag=false: %v", err)
	}
	personAfterFalse := registryRows(t, ctx, db, projectID, "Person")
	if len(personAfterFalse) != 1 || personAfterFalse[0].SchemaID == nil || *personAfterFalse[0].SchemaID != toPack.ID {
		t.Fatalf("flag=false must not touch registry, got %+v", personAfterFalse)
	}
	if orgRows := registryRows(t, ctx, db, projectID, "Organization"); len(orgRows) != 1 {
		t.Fatalf("flag=false must leave to-only rows, got %d", len(orgRows))
	}

	// flag=true: full rollback restores the registry.
	if _, err := svc.RollbackSchemaMigration(ctx, projectID, &schemas.SchemaMigrationRollbackRequest{
		ToVersion:           "2.0.0",
		RestoreTypeRegistry: true,
	}); err != nil {
		t.Fatalf("rollback flag=true: %v", err)
	}
	personAfterTrue := registryRows(t, ctx, db, projectID, "Person")
	if len(personAfterTrue) != 1 || personAfterTrue[0].SchemaID == nil || *personAfterTrue[0].SchemaID != fromPack.ID {
		t.Fatalf("flag=true must restore Person to from-pack, got %+v", personAfterTrue)
	}
	if strings.Contains(string(personAfterTrue[0].JSON), `"age"`) {
		t.Errorf("flag=true Person must use from-pack definition, got %s", personAfterTrue[0].JSON)
	}
	if orgRows := registryRows(t, ctx, db, projectID, "Organization"); len(orgRows) != 0 {
		t.Fatalf("flag=true must remove to-only rows, got %d", len(orgRows))
	}
}

func TestAssignPackWithTypesRegistryWrites(t *testing.T) {
	ctx, repo, db, projectID, _ := setupRollbackTest(t)

	pack := insertRollbackPackWithConfig(t, ctx, db, "Assign Pack", "1.0.0",
		`[{"name":"Person","properties":{"name":{"type":"string"}}},{"name":"Belief","properties":{"text":{"type":"string"}}}]`,
		`{"Person":{"icon":"lucide--user"}}`,
		`{"Belief":{"prompt":"extract belief"}}`)

	res, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{SchemaID: pack.ID})
	if err != nil {
		t.Fatalf("assign pack: %v", err)
	}
	if len(res.InstalledTypes) != 2 {
		t.Fatalf("installed types = %v, want 2", res.InstalledTypes)
	}

	person := registryRows(t, ctx, db, projectID, "Person")
	if len(person) != 1 || person[0].SchemaID == nil || *person[0].SchemaID != pack.ID {
		t.Fatalf("Person row not installed from pack: %+v", person)
	}
	var personRow struct {
		UIConfig string `bun:"ui_config"`
	}
	if err := db.NewRaw(`SELECT ui_config FROM kb.project_object_schema_registry WHERE project_id = ? AND type_name = 'Person'`, projectID).Scan(ctx, &personRow); err != nil {
		t.Fatalf("read ui_config: %v", err)
	}
	if !strings.Contains(personRow.UIConfig, "lucide--user") {
		t.Errorf("Person ui_config not applied: %s", personRow.UIConfig)
	}

	// Merge a second pack: add a new property to the existing Person type.
	pack2 := insertRollbackPack(t, ctx, db, "Assign Pack Merge", "1.0.0",
		`[{"name":"Person","properties":{"name":{"type":"string"},"nickname":{"type":"string"}}}]`)
	res2, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{
		SchemaID: pack2.ID,
		Merge:    true,
	})
	if err != nil {
		t.Fatalf("merge assign: %v", err)
	}
	if len(res2.MergedTypes) != 1 || res2.MergedTypes[0] != "Person" {
		t.Fatalf("merged types = %v, want [Person]", res2.MergedTypes)
	}
	person = registryRows(t, ctx, db, projectID, "Person")
	if len(person) != 1 || !strings.Contains(string(person[0].JSON), `"nickname"`) {
		t.Fatalf("merge did not extend Person schema: %+v", person)
	}

	// Dry-run must not write anything.
	pack3 := insertRollbackPack(t, ctx, db, "Assign Pack Dry", "1.0.0",
		`[{"name":"DryType","properties":{"x":{"type":"string"}}}]`)
	if _, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{
		SchemaID: pack3.ID,
		DryRun:   true,
	}); err != nil {
		t.Fatalf("dry-run assign: %v", err)
	}
	if rows := registryRows(t, ctx, db, projectID, "DryType"); len(rows) != 0 {
		t.Fatalf("dry-run must not write registry rows, got %d", len(rows))
	}
}

func TestRollbackSchemaMigrationUnresolvablePackFails(t *testing.T) {
	ctx, repo, db, projectID, cfg := setupRollbackTest(t)
	svc := newRollbackService(t, db, repo, cfg)

	// No migration job and no run record: the explicit flag must error, not
	// silently no-op.
	if _, err := svc.RollbackSchemaMigration(ctx, projectID, &schemas.SchemaMigrationRollbackRequest{
		ToVersion:           "9.9.9",
		RestoreTypeRegistry: true,
	}); err == nil {
		t.Fatal("expected error when from/to packs cannot be resolved")
	}

	// Job exists but its from-pack row is gone: still a loud error.
	fromPack := insertRollbackPack(t, ctx, db, "Gone Pack", "1.0.0", `[]`)
	toPack := insertRollbackPack(t, ctx, db, "Gone Pack", "2.0.0", `[]`)
	if err := repo.CreateMigrationJob(ctx, &schemas.SchemaMigrationJob{
		ProjectID:    projectID,
		FromSchemaID: fromPack.ID,
		ToSchemaID:   toPack.ID,
		Chain:        []schemas.MigrationHop{{FromSchemaID: fromPack.ID, ToSchemaID: toPack.ID}},
		Status:       "completed",
		CreatedAt:    time.Now(),
	}); err != nil {
		t.Fatalf("create migration job: %v", err)
	}
	if _, err := db.NewRaw(`DELETE FROM kb.graph_schemas WHERE id = uuid(?)`, fromPack.ID).Exec(ctx); err != nil {
		t.Fatalf("delete from-pack: %v", err)
	}
	if _, err := svc.RollbackSchemaMigration(ctx, projectID, &schemas.SchemaMigrationRollbackRequest{
		ToVersion:           "2.0.0",
		RestoreTypeRegistry: true,
	}); err == nil {
		t.Fatal("expected error when the from-pack cannot be resolved")
	}
}

// assignPackToProject makes a pack discoverable by GetProjectPackByVersion.
func assignPackToProject(t *testing.T, ctx context.Context, db bun.IDB, projectID, schemaID string) {
	t.Helper()
	_, err := db.NewRaw(`
		INSERT INTO kb.project_schemas
		(id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (uuid(?), uuid(?), uuid(?), true, now(), now(), now())
	`, uuid.NewString(), projectID, schemaID).Exec(ctx)
	if err != nil {
		t.Fatalf("assign pack to project: %v", err)
	}
}

// TestRollbackSchemaMigrationVersionOnlyFallback covers the fallback resolution
// path used when no migration job exists (a synchronous execute): the migration
// is identified from the version-only kb.schema_migration_runs record.
func TestRollbackSchemaMigrationVersionOnlyFallback(t *testing.T) {
	ctx, repo, db, projectID, cfg := setupRollbackTest(t)
	svc := newRollbackService(t, db, repo, cfg)

	fromPack := insertRollbackPack(t, ctx, db, "Fallback Pack", "1.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"}}}
	]`)
	toPack := insertRollbackPack(t, ctx, db, "Fallback Pack", "2.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"},"age":{"type":"number"}}},
		{"name":"Organization","properties":{"title":{"type":"string"}}}
	]`)
	assignPackToProject(t, ctx, db, projectID, toPack.ID)
	insertRegistryRow(t, ctx, db, projectID, "Person", toPack.ID, `{"properties":{"name":{"type":"string"},"age":{"type":"number"}}}`)
	insertRegistryRow(t, ctx, db, projectID, "Organization", toPack.ID, `{"properties":{"title":{"type":"string"}}}`)

	if _, err := db.NewRaw(`
		INSERT INTO kb.schema_migration_runs
		(project_id, from_version, to_version, status, total_objects, successful, failed)
		VALUES (uuid(?), ?, ?, 'completed', 0, 0, 0)
	`, projectID, fromPack.Version, toPack.Version).Exec(ctx); err != nil {
		t.Fatalf("insert migration run: %v", err)
	}

	if _, err := svc.RollbackSchemaMigration(ctx, projectID, &schemas.SchemaMigrationRollbackRequest{
		ToVersion:           "2.0.0",
		RestoreTypeRegistry: true,
	}); err != nil {
		t.Fatalf("rollback via version-only fallback: %v", err)
	}

	person := registryRows(t, ctx, db, projectID, "Person")
	if len(person) != 1 || person[0].SchemaID == nil || *person[0].SchemaID != fromPack.ID {
		t.Fatalf("fallback must restore Person to from-pack, got %+v", person)
	}
	if orgRows := registryRows(t, ctx, db, projectID, "Organization"); len(orgRows) != 0 {
		t.Fatalf("fallback must remove to-only rows, got %d", len(orgRows))
	}
}

// TestExecuteSchemaMigrationRecordsRun verifies the previously-broken INSERT
// now writes a run row with the human version keys the rollback path reads.
func TestExecuteSchemaMigrationRecordsRun(t *testing.T) {
	ctx, repo, db, projectID, cfg := setupRollbackTest(t)
	svc := newRollbackService(t, db, repo, cfg)

	fromPack := insertRollbackPack(t, ctx, db, "Run Pack", "1.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"}}}
	]`)
	toPack := insertRollbackPack(t, ctx, db, "Run Pack", "2.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"}}}
	]`)

	if _, err := svc.ExecuteSchemaMigration(ctx, projectID, &schemas.SchemaMigrationExecuteRequest{
		FromSchemaID: fromPack.ID,
		ToSchemaID:   toPack.ID,
	}); err != nil {
		t.Fatalf("execute migration: %v", err)
	}

	var runs []struct {
		FromVersion string `bun:"from_version"`
		ToVersion   string `bun:"to_version"`
	}
	if err := db.NewRaw(`SELECT from_version, to_version FROM kb.schema_migration_runs WHERE project_id = ?`, projectID).Scan(ctx, &runs); err != nil {
		t.Fatalf("read runs: %v", err)
	}
	if len(runs) != 1 || runs[0].FromVersion != "1.0.0" || runs[0].ToVersion != "2.0.0" {
		t.Fatalf("run record = %+v, want one 1.0.0 -> 2.0.0", runs)
	}
}

// TestRollbackSchemaMigrationTakesTheTypeTreeLock pins #1431: the
// registry-restoring rollback is a writer of kb.project_object_schema_registry,
// so its transaction takes the same per-project type-tree advisory lock the
// install, the registry writes, retirement and the repair paths take. The
// install's locked re-read (and retirement's) is only as strong as the set of
// writers that join that critical section: a rollback that rewrote registry rows
// unlocked could race an install that had already re-read the registry under the
// lock and commit a registry neither of them planned.
//
// The test holds the lock on a dedicated connection, starts the rollback and a
// concurrent install, and releases the lock only once the rollback is queued on
// it. Both writers then serialize; the project must land in one of the two
// serial results, never in a mixture, and the install's write must survive.
func TestRollbackSchemaMigrationTakesTheTypeTreeLock(t *testing.T) {
	ctx, repo, db, testDB, projectID := setupTypeRegistryTestDB(t)
	svc := newRollbackService(t, db, repo, testDB.Config)

	fromPack := insertRollbackPack(t, ctx, db, "Locked Rollback Pack", "1.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"}}}
	]`)
	toPack := insertRollbackPack(t, ctx, db, "Locked Rollback Pack", "2.0.0", `[
		{"name":"Person","properties":{"name":{"type":"string"},"age":{"type":"number"}}},
		{"name":"Organization","properties":{"title":{"type":"string"}}}
	]`)
	insertRegistryRow(t, ctx, db, projectID, "Person", toPack.ID, `{"properties":{"name":{"type":"string"},"age":{"type":"number"}}}`)
	insertRegistryRow(t, ctx, db, projectID, "Organization", toPack.ID, `{"properties":{"title":{"type":"string"}}}`)

	if err := repo.CreateMigrationJob(ctx, &schemas.SchemaMigrationJob{
		ProjectID:    projectID,
		FromSchemaID: fromPack.ID,
		ToSchemaID:   toPack.ID,
		Chain:        []schemas.MigrationHop{{FromSchemaID: fromPack.ID, ToSchemaID: toPack.ID}},
		Status:       "completed",
		CreatedAt:    time.Now(),
	}); err != nil {
		t.Fatalf("create migration job: %v", err)
	}

	// A concurrent install of a different pack that merges into Person: whichever
	// of the two writers takes the lock first, the project must end in one of the
	// two serial orders.
	concurrent := insertInstallPack(t, ctx, db, "concurrent-pack", "1.0.0",
		`[{"name":"Person","properties":{"name":{"type":"string"},"nickname":{"type":"string"}}}]`)

	// Hold the tree lock from a dedicated connection, the way the install (or any
	// other type-tree writer) does while it re-reads the registry.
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

	rollbackDone := make(chan error, 1)
	go func() {
		_, err := svc.RollbackSchemaMigration(ctx, projectID, &schemas.SchemaMigrationRollbackRequest{
			ToVersion:           "2.0.0",
			RestoreTypeRegistry: true,
		})
		rollbackDone <- err
	}()

	// Before #1431 the rollback never joined the critical section: it ran (and
	// committed its registry restore) while this connection held the lock.
	if !waitForTreeLockWait(t, ctx, db, controllerPID) {
		t.Fatal("the registry-restoring rollback never blocked on the per-project type-tree lock")
	}

	installDone := make(chan error, 1)
	go func() {
		_, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID, &schemas.AssignPackRequest{
			SchemaID: concurrent.ID,
			Merge:    true,
		})
		installDone <- err
	}()

	if _, err := controller.Exec(ctx, `SELECT pg_advisory_unlock(hashtext($1))`, projectID); err != nil {
		t.Fatalf("release the type-tree advisory lock: %v", err)
	}

	for _, writer := range []struct {
		name string
		done <-chan error
	}{
		{name: "rollback", done: rollbackDone},
		{name: "install", done: installDone},
	} {
		select {
		case err := <-writer.done:
			if err != nil {
				t.Fatalf("%s under the type-tree lock: %v", writer.name, err)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("the %s did not finish after the type-tree lock was released", writer.name)
		}
	}

	// The rollback removed the to-only type; it must be gone regardless of the
	// order, because both writers ran to completion in sequence.
	if rows := registryRows(t, ctx, db, projectID, "Organization"); len(rows) != 0 {
		t.Fatalf("the to-only type survived the rollback: %+v", rows)
	}

	// Exactly one live Person row: a duplicate would be the registry mixture the
	// lock exists to prevent.
	person := registryRows(t, ctx, db, projectID, "Person")
	if len(person) != 1 {
		t.Fatalf("expected exactly one live Person row, got %+v", person)
	}
	if !person[0].Enabled {
		t.Error("Person must stay enabled")
	}
	// The install owns Person in both orders. Without the shared lock a rollback
	// that ran inside the install's critical section could restore the to-pack's
	// ownership after the install's merge committed.
	if person[0].SchemaID == nil || *person[0].SchemaID != concurrent.ID {
		t.Fatalf("Person owner = %v, want the installed pack %s", person[0].SchemaID, concurrent.ID)
	}

	var def struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(person[0].JSON, &def); err != nil {
		t.Fatalf("parse Person definition %s: %v", person[0].JSON, err)
	}
	// The install's property must survive whichever order the two writers ran
	// in, and the shared property the merge read under the lock must be kept.
	if _, ok := def.Properties["nickname"]; !ok {
		t.Errorf("Person definition %s lost the concurrently installed property", person[0].JSON)
	}
	if _, ok := def.Properties["name"]; !ok {
		t.Errorf("Person definition %s lost the pre-existing property", person[0].JSON)
	}
	// "age" is only present when the install merged first (it read the to-pack's
	// definition); both states are serial results, so its presence is not
	// asserted either way.
}
