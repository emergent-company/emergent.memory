package testdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/migrations"
)

// hierarchyMigrationVersion is the object-type hierarchy migration and
// hierarchyPredecessor the version it must be seeded against. The pair is named
// rather than derived: this test's whole method is "seed what the pre-migration
// schema permits, then apply the migration and see what it does with it".
const (
	hierarchyMigrationVersion = 330
	hierarchyPredecessor      = 329
)

// hierarchyScratch gives a test its own database with the migrations applied up
// to hierarchyPredecessor, leaving hierarchyMigrationVersion pending so the test
// can seed data the migration has to handle and then apply it.
func hierarchyScratch(t *testing.T) (context.Context, *pgxpool.Pool, *sql.DB) {
	t.Helper()
	if testing.Short() {
		SkipOrFatal(t, "skipping database integration test in short mode")
	}

	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))

	// Match SetupTestDB: pick up .env / .env.local so local credentials are
	// honored, otherwise this test would skip on the default (wrong) DSN.
	loadRepoEnvFiles()

	baseCfg, err := config.NewConfig(log)
	if err != nil {
		SkipOrFatal(t, "load config: %v", err)
	}
	if err := Apply(&baseCfg.Database); err != nil {
		t.Fatalf("apply %s: %v", URLEnv, err)
	}

	adminCfg := *baseCfg
	adminCfg.Database.Database = "postgres"
	adminPool, err := createPool(ctx, &adminCfg)
	if err != nil {
		SkipOrFatal(t, "postgres unavailable: %v", err)
	}
	if err := adminPool.Ping(ctx); err != nil {
		SkipOrFatal(t, "postgres unavailable: %v", err)
	}
	t.Cleanup(adminPool.Close)

	dbName := fmt.Sprintf("go_test_migrate_hierarchy_%d", time.Now().UnixNano())
	if _, err := adminPool.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
		t.Fatalf("create scratch database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = adminPool.Exec(ctx, fmt.Sprintf(`
			SELECT pg_terminate_backend(pid)
			FROM pg_stat_activity
			WHERE datname = '%s' AND pid <> pg_backend_pid()
		`, dbName))
		_, _ = adminPool.Exec(ctx, "DROP DATABASE IF EXISTS "+dbName)
	})

	scratchCfg := *baseCfg
	scratchCfg.Database.Database = dbName
	pool, err := createPool(ctx, &scratchCfg)
	if err != nil {
		t.Fatalf("connect to scratch database: %v", err)
	}
	t.Cleanup(pool.Close)

	sqlDB := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = sqlDB.Close() })

	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		t.Fatalf("set goose dialect: %v", err)
	}
	if err := goose.UpToContext(ctx, sqlDB, ".", hierarchyPredecessor); err != nil {
		t.Fatalf("apply migrations to %d: %v", hierarchyPredecessor, err)
	}
	return ctx, pool, sqlDB
}

// seedProject inserts an org and a project and returns the project id.
func seedProject(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name string) string {
	t.Helper()
	var orgID string
	if err := pool.QueryRow(ctx,
		"INSERT INTO kb.orgs (name) VALUES ($1) RETURNING id::text", "org-"+name).Scan(&orgID); err != nil {
		t.Fatalf("insert org: %v", err)
	}
	var projectID string
	if err := pool.QueryRow(ctx,
		"INSERT INTO kb.projects (organization_id, name) VALUES ($1, $2) RETURNING id::text",
		orgID, name).Scan(&projectID); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	return projectID
}

// seedType inserts one registry row at an explicit id and updated_at, so the
// retirement's ordering and its archived-spelling probe are both pinnable.
// The row goes in through the live table, so 00149's trigger writes its version
// snapshot exactly as production writes do.
func seedType(t *testing.T, ctx context.Context, pool *pgxpool.Pool, projectID, id, typeName string, version int, updatedAt time.Time) {
	t.Helper()
	if _, err := pool.Exec(ctx, `
		INSERT INTO kb.project_object_schema_registry
			(id, project_id, type_name, source, schema_version, json_schema, updated_at)
		VALUES ($1::uuid, $2::uuid, $3, 'user', $4, $5::jsonb, $6)`,
		id, projectID, typeName, version,
		fmt.Sprintf(`{"type":"object","properties":{"v%s":{"type":"string"}}}`, strings.ReplaceAll(id, "-", "")[:6]),
		updatedAt); err != nil {
		t.Fatalf("insert type %s v%d: %v", typeName, version, err)
	}
}

// liveTypes returns the live type names of a project, ordered.
func liveTypes(t *testing.T, ctx context.Context, pool *pgxpool.Pool, projectID string) []string {
	t.Helper()
	rows, err := pool.Query(ctx, `
		SELECT type_name FROM kb.project_object_schema_registry
		WHERE project_id = $1::uuid AND superseded_at IS NULL
		ORDER BY type_name`, projectID)
	if err != nil {
		t.Fatalf("read live types: %v", err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan live type: %v", err)
		}
		names = append(names, name)
	}
	return names
}

// TestHierarchyMigrationRetiresExactDuplicates is the retirement's contract: the
// row a reader most plausibly meant keeps the name, every other row survives as a
// renamed, retired, disabled row pointed at the winner, and no definition is lost.
func TestHierarchyMigrationRetiresExactDuplicates(t *testing.T) {
	ctx, pool, sqlDB := hierarchyScratch(t)

	projectID := seedProject(t, ctx, pool, "dup")
	older := time.Now().Add(-2 * time.Hour)
	loserID := "11111111-1111-4111-8111-111111111111"
	winnerID := "22222222-2222-4222-8222-222222222222"
	seedType(t, ctx, pool, projectID, loserID, "Person", 1, older)
	seedType(t, ctx, pool, projectID, winnerID, "Person", 2, time.Now())
	seedType(t, ctx, pool, projectID, "33333333-3333-4333-8333-333333333333", "Widget", 1, time.Now())

	// A project that holds the same spelling is independent: retirement is per
	// project, so this row must be untouched.
	otherID := seedProject(t, ctx, pool, "dup-other")
	otherRowID := "44444444-4444-4444-8444-444444444444"
	seedType(t, ctx, pool, otherID, otherRowID, "Person", 1, time.Now())

	if err := goose.UpContext(ctx, sqlDB, "."); err != nil {
		t.Fatalf("apply %d: %v", hierarchyMigrationVersion, err)
	}

	if got := liveTypes(t, ctx, pool, projectID); len(got) != 2 || got[0] != "Person" || got[1] != "Widget" {
		t.Fatalf("live types after retirement = %v, want [Person Widget]", got)
	}

	var (
		archivedName   string
		supersededBy   string
		supersededAt   sql.NullTime
		enabled        bool
		archivedSchema int
	)
	if err := pool.QueryRow(ctx, `
		SELECT type_name, superseded_by::text, superseded_at, enabled, schema_version
		FROM kb.project_object_schema_registry WHERE id = $1::uuid`, loserID).Scan(
		&archivedName, &supersededBy, &supersededAt, &enabled, &archivedSchema); err != nil {
		t.Fatalf("read retired row: %v", err)
	}
	if !strings.HasPrefix(archivedName, "Person~superseded-") {
		t.Fatalf("retired spelling = %q, want the Person~superseded-<id> form", archivedName)
	}
	if supersededBy != winnerID {
		t.Fatalf("superseded_by = %s, want the winner %s", supersededBy, winnerID)
	}
	if !supersededAt.Valid {
		t.Fatal("superseded_at is NULL on a retired row")
	}
	if enabled {
		t.Fatal("a retired row is still enabled")
	}
	if archivedSchema != 1 {
		t.Fatalf("retirement changed schema_version to %d; it must leave it alone", archivedSchema)
	}

	// The winner keeps its name and definition, and the loser's definition
	// survives under the loser's id and its ORIGINAL spelling: that is the
	// history the rename-instead-of-delete exists to keep.
	var winnerVersion int
	if err := pool.QueryRow(ctx,
		"SELECT schema_version FROM kb.project_object_schema_registry WHERE id = $1::uuid",
		winnerID).Scan(&winnerVersion); err != nil {
		t.Fatalf("read winner: %v", err)
	}
	if winnerVersion != 2 {
		t.Fatalf("winner schema_version = %d, want 2", winnerVersion)
	}
	var snapshots int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM kb.project_object_schema_registry_versions
		WHERE registry_id = $1::uuid AND type_name = 'Person'`, loserID).Scan(&snapshots); err != nil {
		t.Fatalf("count loser snapshots: %v", err)
	}
	if snapshots != 1 {
		t.Fatalf("loser has %d snapshots under its original spelling, want 1 (and no version row manufactured by the rename)", snapshots)
	}

	if got := liveTypes(t, ctx, pool, otherID); len(got) != 1 || got[0] != "Person" {
		t.Fatalf("the other project's types = %v, want [Person] untouched", got)
	}

	if !indexExists(ctx, pool, "kb", "uq_object_schema_registry_project_type_lower") {
		t.Fatal("the case-insensitive uniqueness index is missing")
	}
}

// TestHierarchyMigrationFindsAFreeArchivedSpelling proves the archived spelling
// is chosen to collide with nothing: the natural form is taken by an existing
// row, and a second loser of the same name folds to the same candidate, so the
// suffix has to lengthen for both.
func TestHierarchyMigrationFindsAFreeArchivedSpelling(t *testing.T) {
	ctx, pool, sqlDB := hierarchyScratch(t)

	projectID := seedProject(t, ctx, pool, "archive")
	// Winner plus two losers of the same name. Both losers share their first
	// eight hex digits, so their natural archived spellings are identical to
	// each other and to the pre-existing row below.
	winner := "cccccccc-0000-4000-8000-000000000000"
	loserA := "aaaaaaaa-0000-4000-8000-000000000001"
	loserB := "aaaaaaaa-0000-4000-8000-000000000002"
	taken := "Person~superseded-aaaaaaaa"
	seedType(t, ctx, pool, projectID, "55555555-5555-4555-8555-555555555555", taken, 1, time.Now())
	seedType(t, ctx, pool, projectID, winner, "Person", 1, time.Now())
	seedType(t, ctx, pool, projectID, loserA, "Person", 1, time.Now().Add(-time.Hour))
	seedType(t, ctx, pool, projectID, loserB, "Person", 1, time.Now().Add(-2*time.Hour))

	if err := goose.UpContext(ctx, sqlDB, "."); err != nil {
		t.Fatalf("apply %d: %v", hierarchyMigrationVersion, err)
	}

	var archivedA, archivedB string
	if err := pool.QueryRow(ctx, "SELECT type_name FROM kb.project_object_schema_registry WHERE id = $1::uuid", loserA).Scan(&archivedA); err != nil {
		t.Fatalf("read loser A: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT type_name FROM kb.project_object_schema_registry WHERE id = $1::uuid", loserB).Scan(&archivedB); err != nil {
		t.Fatalf("read loser B: %v", err)
	}
	if archivedA == taken || archivedB == taken {
		t.Fatalf("a retired row took the spelling already held by another row: A=%q B=%q taken=%q", archivedA, archivedB, taken)
	}
	if archivedA == archivedB {
		t.Fatalf("both retired rows got the same spelling %q", archivedA)
	}
	for _, name := range []string{archivedA, archivedB} {
		if !strings.HasPrefix(name, "Person~superseded-") {
			t.Fatalf("retired spelling %q does not carry the archive marker", name)
		}
	}
	// Only the pre-existing row still holds the taken spelling, so the unique
	// index could be created at all.
	got := liveTypes(t, ctx, pool, projectID)
	if len(got) != 2 || got[0] != "Person" || got[1] != taken {
		t.Fatalf("live types = %v, want [Person %s]", got, taken)
	}
}

// TestHierarchyMigrationRefusesACaseCollision is task 2.13's blocking finding:
// two live rows differing only in case stop the migration, the message names the
// command and every offending project, and nothing from the migration survives.
func TestHierarchyMigrationRefusesACaseCollision(t *testing.T) {
	ctx, pool, sqlDB := hierarchyScratch(t)

	first := seedProject(t, ctx, pool, "collide-a")
	second := seedProject(t, ctx, pool, "collide-b")
	seedType(t, ctx, pool, first, "66666666-6666-4666-8666-666666666661", "Person", 1, time.Now())
	seedType(t, ctx, pool, first, "66666666-6666-4666-8666-666666666662", "person", 1, time.Now())
	seedType(t, ctx, pool, second, "77777777-7777-4777-8777-777777777771", "Widget", 1, time.Now())
	seedType(t, ctx, pool, second, "77777777-7777-4777-8777-777777777772", "widget", 1, time.Now())

	err := goose.UpContext(ctx, sqlDB, ".")
	if err == nil {
		t.Fatal("the migration applied over two case-colliding pairs; it must refuse")
	}
	message := err.Error()
	for _, want := range []string{
		"emergent-schemaregistry", "-confirm",
		first, second, "Person", "person", "Widget", "widget",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("refusal message does not mention %q:\n%s", want, message)
		}
	}

	// The whole file is one transaction: the columns it added must be gone, and
	// so must the index, or a failed upgrade would leave a half-migrated schema.
	for _, column := range []string{"parent_type", "projected", "superseded_at", "superseded_by"} {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = 'kb' AND table_name = 'project_object_schema_registry' AND column_name = $1
			)`, column).Scan(&exists); err != nil {
			t.Fatalf("check column %s: %v", column, err)
		}
		if exists {
			t.Fatalf("column %s survived a failed migration; the up must roll back whole", column)
		}
	}
	if indexExists(ctx, pool, "kb", "uq_object_schema_registry_project_type_lower") {
		t.Fatal("the uniqueness index survived a failed migration")
	}
	// Both rows are still there and still spelled as the operator left them.
	// The hierarchy columns are gone (asserted above), so read without the
	// liveness predicate: on the pre-migration schema every row is live.
	var stored []string
	rows, err := pool.Query(ctx,
		"SELECT type_name FROM kb.project_object_schema_registry WHERE project_id = $1::uuid ORDER BY type_name", first)
	if err != nil {
		t.Fatalf("read stored types after refusal: %v", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatalf("scan stored type: %v", err)
		}
		stored = append(stored, name)
	}
	rows.Close()
	// Both spellings survived verbatim; order depends on the database's
	// collation, so compare as a set.
	got := map[string]bool{}
	for _, name := range stored {
		got[name] = true
	}
	if len(stored) != 2 || !got["Person"] || !got["person"] {
		t.Fatalf("stored types after the refusal = %v, want the seeded Person/person pair untouched", stored)
	}
}

// TestHierarchyMigrationAllowsALoneCaseMatchingName proves the other half of the
// distinction: one row whose spelling merely differs from the catalogue's is not
// a collision, so the migration proceeds and the row keeps its spelling. The
// report that flags it needs the embedded catalogue, so it belongs to the Go
// reconciliation, not here.
func TestHierarchyMigrationAllowsALoneCaseMatchingName(t *testing.T) {
	ctx, pool, sqlDB := hierarchyScratch(t)

	projectID := seedProject(t, ctx, pool, "lone")
	rowID := "88888888-8888-4888-8888-888888888888"
	seedType(t, ctx, pool, projectID, rowID, "person", 1, time.Now())

	if err := goose.UpContext(ctx, sqlDB, "."); err != nil {
		t.Fatalf("the migration refused a lone case-matching name: %v", err)
	}
	if got := liveTypes(t, ctx, pool, projectID); len(got) != 1 || got[0] != "person" {
		t.Fatalf("live types = %v, want [person] with its spelling kept", got)
	}
}

// TestHierarchyMigrationReservesTilde: the archive marker may not be produced by
// a user, and the constraint must still admit the rows the migration archived.
func TestHierarchyMigrationReservesTilde(t *testing.T) {
	ctx, pool, sqlDB := hierarchyScratch(t)

	projectID := seedProject(t, ctx, pool, "tilde")
	loserID := "99999999-9999-4999-8999-999999999991"
	seedType(t, ctx, pool, projectID, loserID, "Dupe", 1, time.Now().Add(-time.Hour))
	seedType(t, ctx, pool, projectID, "99999999-9999-4999-8999-999999999992", "Dupe", 2, time.Now())

	if err := goose.UpContext(ctx, sqlDB, "."); err != nil {
		t.Fatalf("apply %d: %v", hierarchyMigrationVersion, err)
	}
	// The archived row carries the marker, so the constraint admits retired rows.
	if got := liveTypes(t, ctx, pool, projectID); len(got) != 1 || got[0] != "Dupe" {
		t.Fatalf("live types = %v, want [Dupe]", got)
	}

	_, err := pool.Exec(ctx, `
		INSERT INTO kb.project_object_schema_registry (project_id, type_name, source, json_schema)
		VALUES ($1::uuid, 'Bad~Name', 'user', '{}'::jsonb)`, projectID)
	if err == nil {
		t.Fatal("a live type name containing ~ was accepted")
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok || pgErr.Code != "23514" {
		t.Fatalf("want a check-constraint violation (23514), got %v", err)
	}
	if !strings.Contains(pgErr.ConstraintName, "type_name_reserved_char") {
		t.Fatalf("want the reserved-character constraint to fire, got %q", pgErr.ConstraintName)
	}
}

// TestHierarchyMigrationDownAndUp covers task 2.4: the down path restores the
// previous trigger and drops the columns, deleting the retired rows on the way
// (documented as destructive, for a failed rollout only), and a second up is
// clean.
func TestHierarchyMigrationDownAndUp(t *testing.T) {
	ctx, pool, sqlDB := hierarchyScratch(t)

	projectID := seedProject(t, ctx, pool, "down")
	loserID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	seedType(t, ctx, pool, projectID, loserID, "Person", 1, time.Now().Add(-time.Hour))
	seedType(t, ctx, pool, projectID, "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff", "Person", 2, time.Now())

	// Pin the target: this test pairs one up with one down, so it must not
	// apply migrations that landed after 330 — an unpinned UpContext would take
	// the schema to head, and the single DownContext below would then revert
	// only the newest file, leaving the hierarchy columns in place.
	if err := goose.UpToContext(ctx, sqlDB, ".", hierarchyMigrationVersion); err != nil {
		t.Fatalf("apply %d: %v", hierarchyMigrationVersion, err)
	}
	var retired int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM kb.project_object_schema_registry WHERE superseded_at IS NOT NULL").Scan(&retired); err != nil {
		t.Fatalf("count retired: %v", err)
	}
	if retired != 1 {
		t.Fatalf("retired rows = %d, want 1", retired)
	}

	if err := goose.DownToContext(ctx, sqlDB, ".", hierarchyPredecessor); err != nil {
		t.Fatalf("roll back %d: %v", hierarchyMigrationVersion, err)
	}

	var columns int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = 'kb' AND table_name = 'project_object_schema_registry'
		  AND column_name IN ('parent_type','projected','superseded_at','superseded_by')`).Scan(&columns); err != nil {
		t.Fatalf("count columns after down: %v", err)
	}
	if columns != 0 {
		t.Fatalf("%d hierarchy columns survived the down", columns)
	}
	var remaining int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM kb.project_object_schema_registry WHERE type_name = 'Person'").Scan(&remaining); err != nil {
		t.Fatalf("count rows after down: %v", err)
	}
	// The winner stays; the retired row is gone, and so is its history (cascade).
	if remaining != 1 {
		t.Fatalf("rows spelled Person after down = %d, want only the winner", remaining)
	}
	var versions int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM kb.project_object_schema_registry_versions WHERE registry_id = $1::uuid`,
		loserID).Scan(&versions); err != nil {
		t.Fatalf("count loser versions after down: %v", err)
	}
	if versions != 0 {
		t.Fatalf("the retired row's version history survived the down (%d rows); it cascades", versions)
	}

	// The old trigger must work again: a plain update writes a snapshot and does
	// not reference the dropped parent_type column.
	if _, err := pool.Exec(ctx, `
		UPDATE kb.project_object_schema_registry SET json_schema = '{"type":"object"}'::jsonb
		WHERE type_name = 'Person'`); err != nil {
		t.Fatalf("update after down (trigger must not reference dropped columns): %v", err)
	}

	if err := goose.UpToContext(ctx, sqlDB, ".", hierarchyMigrationVersion); err != nil {
		t.Fatalf("re-apply %d: %v", hierarchyMigrationVersion, err)
	}
	if !indexExists(ctx, pool, "kb", "uq_object_schema_registry_project_type_lower") {
		t.Fatal("the uniqueness index is missing after re-applying")
	}
}

// TestHierarchyMigrationRefusesALoserWithoutItsSnapshot: retiring a duplicate by
// renaming it only preserves the definition if the row's current version has a
// snapshot to preserve. If it does not, the retirement would move a definition
// that exists nowhere, so the migration must fail and roll back instead of
// completing.
func TestHierarchyMigrationRefusesALoserWithoutItsSnapshot(t *testing.T) {
	ctx, pool, sqlDB := hierarchyScratch(t)

	projectID := seedProject(t, ctx, pool, "no-snapshot")
	loserID := "aaaa1111-1111-4111-8111-111111111111"
	winnerID := "bbbb2222-2222-4222-8222-222222222222"
	seedType(t, ctx, pool, projectID, loserID, "Person", 1, time.Now().Add(-time.Hour))
	seedType(t, ctx, pool, projectID, winnerID, "Person", 2, time.Now())

	// Remove the snapshot the trigger wrote for the loser's current version, so
	// the definition it holds has no copy in the versions table.
	if _, err := pool.Exec(ctx, `
		DELETE FROM kb.project_object_schema_registry_versions
		WHERE registry_id = $1::uuid AND schema_version = 1`, loserID); err != nil {
		t.Fatalf("delete loser snapshot: %v", err)
	}

	err := goose.UpContext(ctx, sqlDB, ".")
	if err == nil {
		t.Fatal("the migration retired a duplicate whose definition had no version snapshot")
	}
	if !strings.Contains(err.Error(), "no version snapshot") {
		t.Fatalf("failure does not explain the missing snapshot:\n%v", err)
	}

	// The whole file is one transaction: nothing it added may survive.
	for _, column := range []string{"parent_type", "projected", "superseded_at", "superseded_by"} {
		var exists bool
		if err := pool.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_schema = 'kb' AND table_name = 'project_object_schema_registry' AND column_name = $1
			)`, column).Scan(&exists); err != nil {
			t.Fatalf("check column %s: %v", column, err)
		}
		if exists {
			t.Fatalf("column %s survived a failed migration", column)
		}
	}
	// Both rows are still live and spelled as seeded.
	var stored int
	if err := pool.QueryRow(ctx,
		"SELECT count(*) FROM kb.project_object_schema_registry WHERE type_name = 'Person'").Scan(&stored); err != nil {
		t.Fatalf("count rows after refusal: %v", err)
	}
	if stored != 2 {
		t.Fatalf("Person rows after the refusal = %d, want the seeded pair untouched", stored)
	}
}
