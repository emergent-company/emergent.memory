package testdb

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/joho/godotenv"
	"github.com/pressly/goose/v3"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/migrations"
)

const (
	templateDBName = "go_test_template"

	// templateMetaTable records a fingerprint of the exact schema the template
	// was built from. It lives in the `public` schema so it is not truncated by
	// TruncateTables (which only touches kb/core) and does not shadow any
	// application table.
	templateMetaTable = "public.go_test_template_meta"
)

// templateLockKey is a stable Postgres advisory-lock key that serializes
// access to go_test_template across concurrent processes. It is a session-level
// lock, so it is released automatically if the holding process dies.
//
// The bootstrap (check, drop, create, migrate) takes the exclusive lock; the
// CREATE DATABASE ... TEMPLATE copy takes the shared lock. A shared holder
// therefore always observes a template that is either fully migrated or absent,
// never one that is mid-rebuild (issue #1565), while copies from different
// package binaries still run concurrently with each other.
const templateLockKey int64 = 0x6d656d6f7279 // "memory"

// truncateLockKey is a stable Postgres advisory-lock key that serializes
// TruncateTables across concurrent test processes against the same database.
// TRUNCATE takes an ACCESS EXCLUSIVE lock on every target table; when two
// resets race (or a reset races a still-writing background job), the per-table
// lock acquisitions can invert and Postgres reports `truncate tables: deadlock
// detected` (SQLSTATE 40P01). Holding one session-level advisory lock for the
// whole reset turns concurrent resets into a single critical section instead of
// a lock-order race (issue #2325).
//
// The lock cannot cover writers that do not take it — most notably the
// in-process test server's background workers, which poll the very same
// throwaway database while a suite's SetupTest resets it. Those resets can
// still deadlock, so the TRUNCATE itself is retried (issue #2410).
const truncateLockKey int64 = 0x7472756e63617465 // "truncate"

const (
	// templateCopyAttempts bounds how many times SetupTestDB recreates a
	// throwaway database from go_test_template when the copy lost the race with
	// a rebuild: it saw the template dropped (3D000) or cloned a template that
	// another worktree with a different migration set had just rebuilt (#1565).
	// The retry repairs the template for this process's migration set and copies
	// again, so a transient rebuild never reaches the suite as a half-migrated
	// database. Three attempts ride out an interleaved rebuild without turning a
	// permanently divergent template into an unbounded loop.
	templateCopyAttempts = 3

	// truncateAttempts bounds how many times a reset statement that failed
	// with a transient lock error is attempted before the failure is surfaced.
	// Four retries with short backoff ride out the brief lock-order inversion
	// between a reset and a background worker without hiding a real hang.
	truncateAttempts = 5

	// truncateRetryMinDelay and truncateRetryMaxDelay bound the jittered
	// exponential backoff between attempts (50–100 ms, 50–200 ms, 50–400 ms,
	// then capped at 50–500 ms). They are deliberately short: the failure being
	// retried is a deadlock, which Postgres has already resolved by aborting one
	// side.
	truncateRetryMinDelay = 50 * time.Millisecond
	truncateRetryMaxDelay = 500 * time.Millisecond
)

// truncateLockTimeout bounds how long a single TRUNCATE attempt waits for a
// conflicting lock (typically a background worker's ACCESS SHARE held in a
// transaction that outlives the reset) before Postgres aborts the statement
// with 55P03 (lock_not_available). Without it TRUNCATE simply waits, no error
// is produced, and the retry loop below never fires — the suite then hangs to
// the job timeout instead of failing loudly (issue #2449).
//
// It is a variable rather than a constant only so the wiring tests can shorten
// it; production always uses the 5 s default.
var truncateLockTimeout = 5 * time.Second

// isTransientLockError reports whether err is a PostgreSQL deadlock (40P01) or
// lock_not_available (55P03). Both mean "another session held a conflicting
// lock at the time"; the statement was aborted, no rows were truncated, and it
// is safe to retry on the same connection once the other side has finished.
func isTransientLockError(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	if !ok {
		return false
	}
	return pgErr.Code == "40P01" || pgErr.Code == "55P03"
}

// truncateRetryWindow returns the upper bound of the jittered backoff before
// retry attempt (0-based): min(truncateRetryMinDelay<<(attempt+1),
// truncateRetryMaxDelay). The first attempt already has a 50–100 ms window, and
// the 500 ms cap is reached at attempt 3 (the fourth of truncateAttempts).
func truncateRetryWindow(attempt int) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	window := truncateRetryMaxDelay
	if attempt < 8 {
		if exp := truncateRetryMinDelay << (attempt + 1); exp < window {
			window = exp
		}
	}
	if window < truncateRetryMinDelay {
		return truncateRetryMinDelay
	}
	return window
}

// truncateRetryDelay returns the backoff before retry attempt (0-based): a
// jittered delay in [truncateRetryMinDelay, truncateRetryWindow(attempt)].
// Jitter keeps parallel resets from retrying in lockstep and colliding again.
func truncateRetryDelay(attempt int) time.Duration {
	window := truncateRetryWindow(attempt)
	if window <= truncateRetryMinDelay {
		return truncateRetryMinDelay
	}
	// Window includes the lower bound: delay ∈ [50ms, window].
	return truncateRetryMinDelay + time.Duration(rand.Int64N(int64(window-truncateRetryMinDelay)+1))
}

// sleepWithContext waits for d, returning early with ctx.Err() if the context
// is cancelled. It is the production sleeper for retryOnTransientLock.
func sleepWithContext(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// retryOnTransientLock runs op up to truncateAttempts times, retrying only
// deadlock (40P01) / lock_not_available (55P03) failures. Any other error is
// returned immediately: it is not something a retry can fix. If the last
// attempt still fails with a transient error, the original error is returned
// wrapped together with the attempt count, so a persistent hang stays loud
// instead of being silently absorbed by the retry loop.
//
// sleep is injected so the retry behaviour is unit-testable without real
// delays.
func retryOnTransientLock(ctx context.Context, sleep func(context.Context, time.Duration) error, op func() error) error {
	var lastErr error
	for attempt := 0; attempt < truncateAttempts; attempt++ {
		lastErr = op()
		if lastErr == nil {
			return nil
		}
		if !isTransientLockError(lastErr) {
			return lastErr
		}
		if attempt == truncateAttempts-1 {
			break
		}
		if err := sleep(ctx, truncateRetryDelay(attempt)); err != nil {
			return fmt.Errorf("%w (after %d attempt(s); retry interrupted: %w)", lastErr, attempt+1, err)
		}
	}
	return fmt.Errorf("%w (after %d attempts)", lastErr, truncateAttempts)
}

// schemaFingerprint identifies the embedded migration set a template was built
// from. A template whose recorded fingerprint differs — a stale template left
// on a persistent Postgres by an older migration set, or a bootstrap that
// stopped before recording it — is treated as incomplete and rebuilt under the
// advisory lock, so throwaway databases can never be cloned from an out-of-date
// schema.
var schemaFingerprint = migrationsFingerprint()

// migrationsFingerprint hashes the embedded migration set (filename + content,
// sorted) so the template is rebuilt whenever any migration changes. This is
// the same guarantee the old schema.sql content hash provided, but keyed to the
// single source of truth (migrations) instead of a snapshot that could drift
// behind it (issue #820).
func migrationsFingerprint() string {
	h := sha256.New()
	entries, err := migrations.FS.ReadDir(".")
	if err != nil {
		panic(fmt.Sprintf("read embedded migrations: %v", err))
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		fmt.Fprintf(h, "%s\x00", e.Name())
		b, err := migrations.FS.ReadFile(e.Name())
		if err != nil {
			panic(fmt.Sprintf("read migration %q: %v", e.Name(), err))
		}
		h.Write(b)
		h.Write([]byte{0})
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

var (
	// templateMu guards the per-process template bootstrap state below. A
	// successful verification is cached for the rest of the process (the
	// template is not re-checked for every throwaway database); a failed one is
	// returned as-is on later calls instead of hammering a broken Postgres.
	//
	// It replaces the previous sync.Once because a copy that lost the race with
	// another process's rebuild must be able to repair the template and try
	// again (issue #1565), which sync.Once cannot express.
	templateMu       sync.Mutex
	templateVerified bool
	templateErr      error
)

// ensureTemplateDBOnce runs the template bootstrap at most once per process.
func ensureTemplateDBOnce(ctx context.Context, baseCfg *config.Config, log *slog.Logger) error {
	templateMu.Lock()
	defer templateMu.Unlock()
	if templateVerified || templateErr != nil {
		return templateErr
	}
	templateErr = ensureTemplateDB(ctx, baseCfg, log)
	templateVerified = templateErr == nil
	return templateErr
}

// rebuildTemplateDB re-runs the bootstrap, bypassing the once-per-process
// cache. It is called when a copy observed a template that was missing or built
// from a different migration set, so the next copy has a chance to see the
// schema this process needs. ensureTemplateDB is cheap when the template is
// already correct: it re-reads the fingerprint under the exclusive lock.
func rebuildTemplateDB(ctx context.Context, baseCfg *config.Config, log *slog.Logger) error {
	templateMu.Lock()
	defer templateMu.Unlock()
	templateErr = ensureTemplateDB(ctx, baseCfg, log)
	templateVerified = templateErr == nil
	return templateErr
}

// TestDB holds test database resources
type TestDB struct {
	Config  *config.Config
	Pool    *pgxpool.Pool
	DB      *bun.DB
	Name    string
	cleanup func()

	// Transaction support for per-test isolation
	tx    bun.Tx
	hasTx bool
}

// Close releases test database resources
func (t *TestDB) Close() {
	if t.cleanup != nil {
		t.cleanup()
	}
}

// GetDB returns the current database connection.
// If a transaction is active, returns the transaction; otherwise returns the base DB.
func (t *TestDB) GetDB() bun.IDB {
	if t.hasTx {
		return t.tx
	}
	return t.DB
}

// BeginTestTx starts a new transaction for test isolation.
// All database operations should use GetDB() which will return this transaction.
func (t *TestDB) BeginTestTx(ctx context.Context) error {
	if t.hasTx {
		return fmt.Errorf("transaction already started")
	}
	tx, err := t.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	t.tx = tx
	t.hasTx = true
	return nil
}

// RollbackTestTx rolls back the current transaction, discarding all changes.
// This provides fast test cleanup without TRUNCATE.
func (t *TestDB) RollbackTestTx() error {
	if !t.hasTx {
		return nil // No transaction to rollback
	}
	err := t.tx.Rollback()
	t.hasTx = false
	return err
}

// HasTx returns true if a transaction is currently active.
func (t *TestDB) HasTx() bool {
	return t.hasTx
}

// testDBIdentifierSuffix reduces a caller suffix to characters PostgreSQL
// accepts unquoted in an identifier. The test database name is built by
// concatenation and used in `CREATE DATABASE %s`, so a suffix carrying a
// hyphen — a subtest name such as "two-type cycle" — was a syntax error rather
// than a new database, and every DB test under that name failed as "test
// database unavailable". Sanitising here fixes the class, not one caller.
func testDBIdentifierSuffix(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('_')
	}
	out := b.String()
	if out == "" {
		return "test"
	}
	// Leave room for the go_test_ prefix and the nanosecond stamp inside
	// PostgreSQL's 63-byte identifier limit.
	if len(out) > 32 {
		out = out[:32]
	}
	return out
}

// SetupTestDB creates an isolated test database for Go e2e tests.
// It uses a template database pattern for maximum speed:
//   - First call: Creates template DB with schema (~1s)
//   - Subsequent calls: CREATE DATABASE ... TEMPLATE (~50ms)
//
// Requirements:
//   - PostgreSQL must be running
//   - The base database (from POSTGRES_DB) must exist
//
// The test database is automatically dropped when Close() is called.
func SetupTestDB(ctx context.Context, suffix string) (*TestDB, error) {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))

	// Load .env files if present (for local development), matching server startup.
	loadRepoEnvFiles()

	// Load base config from environment
	baseCfg, err := config.NewConfig(log)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	// Prefer an explicit test DSN over ambient POSTGRES_* so a test run cannot
	// accidentally target a shared / application database.
	if err := Apply(&baseCfg.Database); err != nil {
		return nil, err
	}
	// Distinct application_name so test harness connections are identifiable in
	// pg_stat_activity separately from the server pool.
	baseCfg.Database.ApplicationName = "memory-testdb"

	// Ensure template database exists (only done once per test run)
	if err := ensureTemplateDBOnce(ctx, baseCfg, log); err != nil {
		return nil, fmt.Errorf("ensure template db: %w", err)
	}

	// Create unique database name with go_test prefix. The suffix reaches
	// `CREATE DATABASE` unquoted (see copyTestDBFromTemplate), so it is reduced
	// to an identifier-safe tail here rather than at every caller: a subtest
	// name like "two-type cycle" produced `go_test_..._two-type_cycle_...`,
	// which PostgreSQL rejected with a syntax error and every DB test under
	// that name failed with "test database unavailable" (promotion, v0.110.0).
	testDBName := fmt.Sprintf("go_test_%s_%d", testDBIdentifierSuffix(suffix), time.Now().UnixNano())

	// Create the test database from the template (very fast - just copies file
	// pointers). The copy takes the shared template advisory lock, and a copy
	// that still lost the race with a rebuild is repaired and retried; see
	// copyTestDBFromTemplate and cloneFromTemplateWithRetry (#1565).
	err = cloneFromTemplateWithRetry(ctx, templateCloneHooks{
		clone: func() error {
			return copyTestDBFromTemplate(ctx, baseCfg, testDBName)
		},
		verify: func() error {
			return verifyCloneFingerprint(ctx, baseCfg, testDBName)
		},
		discard: func() {
			dropTestDB(ctx, baseCfg, testDBName)
		},
		repair: func() error {
			return rebuildTemplateDB(ctx, baseCfg, log)
		},
	})
	if err != nil {
		return nil, fmt.Errorf("create test db from template: %w", err)
	}

	log.Info("created test database from template", slog.String("name", testDBName))

	// Update config to use test database
	testCfg := *baseCfg
	testCfg.Database.Database = testDBName

	// Connect to test database
	testPool, err := createPool(ctx, &testCfg)
	if err != nil {
		dropTestDB(ctx, baseCfg, testDBName)
		return nil, fmt.Errorf("connect to test db: %w", err)
	}

	// Create Bun DB
	sqldb := stdlib.OpenDBFromPool(testPool)
	bunDB := bun.NewDB(sqldb, pgdialect.New())

	// Cleanup function
	cleanup := func() {
		bunDB.Close()
		testPool.Close()
		dropTestDB(context.Background(), baseCfg, testDBName)
		log.Info("dropped test database", slog.String("name", testDBName))
	}

	return &TestDB{
		Config:  &testCfg,
		Pool:    testPool,
		DB:      bunDB,
		Name:    testDBName,
		cleanup: cleanup,
	}, nil
}

// SetupTestDBOrFail is SetupTestDB with the repo's standard database-required
// behaviour: when REQUIRE_DB is set (CI's DB-backed job) a setup failure fails
// the test instead of skipping it, so database coverage cannot silently
// vanish. Locally (REQUIRE_DB unset) it skips exactly like the hand-rolled
// t.Skipf call sites it replaces.
//
// Prefer this over SetupTestDB in tests. See the package docs for the env vars.
func SetupTestDBOrFail(t testing.TB, ctx context.Context, suffix string) *TestDB {
	t.Helper()
	db, err := SetupTestDB(ctx, suffix)
	if err != nil {
		SkipOrFatal(t, UnavailableMsg, err)
	}
	return db
}

// loadRepoEnvFiles loads .env and .env.local from the nearest ancestor
// directory containing .env.local, matching server startup. This lets tests
// pick up local database credentials without re-exporting them.
func loadRepoEnvFiles() {
	wd, err := os.Getwd()
	if err != nil {
		return
	}
	for dir := wd; dir != "/"; dir = filepath.Dir(dir) {
		envLocal := filepath.Join(dir, ".env.local")
		if _, statErr := os.Stat(envLocal); statErr == nil {
			_ = godotenv.Load(filepath.Join(dir, ".env"))
			_ = godotenv.Overload(envLocal)
			return
		}
	}
}

// ensureTemplateDB creates the template database with schema if it doesn't
// already exist complete. It normally runs once per test run (ensureTemplateDBOnce)
// but is also re-run by rebuildTemplateDB after a copy lost the race with a
// rebuild, so its correctness does not depend on being called once: the whole
// check + create + apply-schema sequence runs under a Postgres session-level
// advisory lock, in exclusive mode, so concurrent package binaries can neither
// race the CREATE DATABASE nor copy the template mid-rebuild (issue #1565).
func ensureTemplateDB(ctx context.Context, baseCfg *config.Config, log *slog.Logger) error {
	adminCfg := *baseCfg
	adminCfg.Database.Database = "postgres"

	adminPool, err := createPool(ctx, &adminCfg)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer adminPool.Close()

	// Serialize the bootstrap across processes: acquire a session-level
	// advisory lock on one dedicated connection and hold it until the template
	// is verified complete or fully rebuilt.
	conn, err := adminPool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire template lock connection: %w", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", templateLockKey); err != nil {
		return fmt.Errorf("acquire template advisory lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", templateLockKey)
	}()

	complete, err := templateDBComplete(ctx, baseCfg)
	if err != nil {
		return err
	}
	if complete {
		log.Info("template database already exists", slog.String("name", templateDBName))
		return nil
	}

	// Missing or incomplete (e.g. a crashed bootstrap): drop any stale copy and
	// rebuild from scratch, all still under the advisory lock.
	var exists bool
	err = conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)", templateDBName).Scan(&exists)
	if err != nil {
		return fmt.Errorf("check template exists: %w", err)
	}
	if exists {
		if err := dropDatabaseConn(ctx, conn, templateDBName); err != nil {
			return fmt.Errorf("drop incomplete template: %w", err)
		}
	}

	log.Info("creating template database", slog.String("name", templateDBName))
	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s", templateDBName)); err != nil {
		return fmt.Errorf("create template db: %w", err)
	}

	// Connect to template database
	templateCfg := *baseCfg
	templateCfg.Database.Database = templateDBName
	templatePool, err := createPool(ctx, &templateCfg)
	if err != nil {
		_ = dropDatabaseConn(ctx, conn, templateDBName)
		return fmt.Errorf("connect to template db: %w", err)
	}
	defer templatePool.Close()

	// Apply the embedded migrations to head. The baseline migration (00001)
	// creates the kb/core schemas and the pgcrypto / uuid-ossp / vector
	// extensions, so the template is built from the exact same source
	// production migrates — it can no longer drift from a stale schema.sql
	// snapshot (issue #820).
	if err := applyMigrations(ctx, templatePool); err != nil {
		_ = dropDatabaseConn(ctx, conn, templateDBName)
		return fmt.Errorf("apply migrations to template: %w", err)
	}

	// Record the schema fingerprint last, so its presence proves the schema was
	// applied completely. templateDBComplete() compares it on reuse.
	if _, err := templatePool.Exec(ctx, fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s (fingerprint text NOT NULL)", templateMetaTable),
	); err != nil {
		_ = dropDatabaseConn(ctx, conn, templateDBName)
		return fmt.Errorf("create template meta table: %w", err)
	}
	if _, err := templatePool.Exec(ctx, fmt.Sprintf(
		"INSERT INTO %s (fingerprint) VALUES ($1)", templateMetaTable),
		schemaFingerprint,
	); err != nil {
		_ = dropDatabaseConn(ctx, conn, templateDBName)
		return fmt.Errorf("record template schema fingerprint: %w", err)
	}

	log.Info("template database created with schema", slog.String("name", templateDBName))
	return nil
}

// copyTestDBFromTemplate clones templateDBName into dbName.
//
// It holds the template advisory lock in *shared* mode for the duration of the
// CREATE DATABASE ... TEMPLATE. ensureTemplateDB rebuilds the template under the
// same key in exclusive mode, so a copy can no longer observe the template
// dropped (SQLSTATE 3D000) or created but not yet migrated (SQLSTATE 42P01 on
// the first kb table, e.g. kb.orgs) — the race recorded in issue #1565. The
// lock is shared rather than exclusive so package binaries running in parallel
// still copy concurrently; only a rebuild has to wait for them.
//
// The shared lock also keeps a concurrent templateDBComplete probe (which opens
// a connection to the template database) from overlapping the copy: Postgres
// refuses to clone a database that other sessions are connected to.
//
// Any error is returned unwrapped so isTemplateRaceError can classify it.
func copyTestDBFromTemplate(ctx context.Context, baseCfg *config.Config, dbName string) error {
	adminCfg := *baseCfg
	adminCfg.Database.Database = "postgres"

	adminPool, err := createPool(ctx, &adminCfg)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer adminPool.Close()

	// Pin the shared lock and the CREATE DATABASE to one session: the advisory
	// lock is session-scoped, so acquiring it on one pool connection and
	// running the copy on another would protect nothing.
	conn, err := adminPool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("acquire template copy connection: %w", err)
	}
	defer conn.Release()

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock_shared($1)", templateLockKey); err != nil {
		return fmt.Errorf("acquire template copy advisory lock: %w", err)
	}
	defer func() {
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock_shared($1)", templateLockKey)
	}()

	// dbName is a generated constant-shaped identifier and templateDBName is a
	// package constant, so the interpolation is safe.
	if _, err := conn.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", dbName, templateDBName)); err != nil {
		return err
	}
	return nil
}

// errTemplateSchemaMismatch marks a clone whose recorded schema fingerprint is
// not the one this process's migration set produces: another worktree with a
// different migration set rebuilt the shared template between the per-process
// verification and the copy. It is retryable: rebuilding the template for this
// process's migrations and copying again usually fixes it.
var errTemplateSchemaMismatch = errors.New("template database cloned with a different schema fingerprint")

// isTemplateRaceError reports whether err is a lost race with a template
// rebuild and is therefore worth retrying: the template vanished between the
// completeness check and the copy (3D000 undefined_database), or the clone
// carried a different schema fingerprint.
func isTemplateRaceError(err error) bool {
	if errors.Is(err, errTemplateSchemaMismatch) {
		return true
	}
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "3D000"
}

// verifyCloneFingerprint checks that the freshly cloned database carries the
// schema fingerprint built from this process's migration set. CREATE DATABASE
// ... TEMPLATE copies public.go_test_template_meta along with the schema, so the
// check needs no extra round trip against the template and catches the case
// where another worktree rebuilt the template mid-flight (#1565).
func verifyCloneFingerprint(ctx context.Context, baseCfg *config.Config, dbName string) error {
	recorded, err := dbSchemaFingerprint(ctx, baseCfg, dbName)
	if err != nil {
		return fmt.Errorf("%w: read fingerprint from clone: %w", errTemplateSchemaMismatch, err)
	}
	if recorded != schemaFingerprint {
		return fmt.Errorf("%w: got %.12s, want %.12s", errTemplateSchemaMismatch, recorded, schemaFingerprint)
	}
	return nil
}

// templateCloneHooks are the steps cloneFromTemplateWithRetry drives. They are
// injected so the bounded retry policy is unit-testable without Postgres.
type templateCloneHooks struct {
	// clone creates the throwaway database from the template.
	clone func() error
	// verify confirms the clone carries this process's schema fingerprint.
	verify func() error
	// discard drops a partial/wrong clone before the template is repaired.
	discard func()
	// repair reconciles the template with this process's migration set.
	repair func() error
}

// cloneFromTemplateWithRetry copies the template with bounded retries, repairing
// the template whenever a copy lost the race with a rebuild. A non-race error
// (permissions, disk) is returned immediately: retrying cannot fix it. If the
// last attempt is still racing, the error is returned with the attempt count so
// a persistently divergent template stays loud instead of flaky.
func cloneFromTemplateWithRetry(ctx context.Context, hooks templateCloneHooks) error {
	var lastErr error
	for attempt := 0; attempt < templateCopyAttempts; attempt++ {
		lastErr = hooks.clone()
		if lastErr == nil {
			lastErr = hooks.verify()
		}
		if lastErr == nil {
			return nil
		}
		if !isTemplateRaceError(lastErr) {
			return lastErr
		}
		if attempt == templateCopyAttempts-1 {
			break
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%w (after %d attempt(s); retry interrupted: %w)", lastErr, attempt+1, err)
		}
		// DROP ... IF EXISTS, so discarding is safe both when the clone was
		// never created and when it exists with the wrong schema.
		hooks.discard()
		if err := hooks.repair(); err != nil {
			return fmt.Errorf("%w (after %d attempt(s); rebuild template db: %w)", lastErr, attempt+1, err)
		}
	}
	return fmt.Errorf("%w (after %d attempts)", lastErr, templateCopyAttempts)
}

// dbSchemaFingerprint returns the schema fingerprint recorded in dbName's
// template metadata table. Any failure (database missing, metadata table
// missing) is returned as an error; callers treat that as "not built from the
// current migration set".
func dbSchemaFingerprint(ctx context.Context, baseCfg *config.Config, dbName string) (string, error) {
	cfg := *baseCfg
	cfg.Database.Database = dbName
	pool, err := createPool(ctx, &cfg)
	if err != nil {
		return "", err
	}
	defer pool.Close()

	var recorded string
	if err := pool.QueryRow(ctx, fmt.Sprintf("SELECT fingerprint FROM %s LIMIT 1", templateMetaTable)).Scan(&recorded); err != nil {
		return "", err
	}
	return recorded, nil
}

// templateDBComplete reports whether the template database already holds the
// schema built from the *current* migration set. It compares the fingerprint the
// template recorded at build time against schemaFingerprint; a template that is
// missing the fingerprint table (built by an older harness, or by a bootstrap
// that stopped before recording it) or records a different one is treated as
// incomplete and must be rebuilt.
func templateDBComplete(ctx context.Context, baseCfg *config.Config) (bool, error) {
	recorded, err := dbSchemaFingerprint(ctx, baseCfg, templateDBName)
	if err != nil {
		// Cannot connect / missing metadata table → template does not exist yet
		// or is stale or incomplete.
		return false, nil
	}
	return recorded == schemaFingerprint, nil
}

// applyMigrations runs the embedded goose migrations to head against the given
// pool. It is used by both the template bootstrap and the TestMigrationsApplyToHead
// guard, so the two can never drift on how migrations are applied. Goose is
// used directly rather than via internal/migrate because internal/migrate's own
// tests import this package, which would form an import cycle.
func applyMigrations(ctx context.Context, pool *pgxpool.Pool) error {
	goose.SetBaseFS(migrations.FS)
	if err := goose.SetDialect("postgres"); err != nil {
		return fmt.Errorf("set goose dialect: %w", err)
	}
	sqlDB := stdlib.OpenDBFromPool(pool)
	defer sqlDB.Close()
	if err := goose.UpContext(ctx, sqlDB, "."); err != nil {
		return fmt.Errorf("run migrations: %w", err)
	}
	return nil
}

// createPool creates a pgx connection pool
func createPool(ctx context.Context, cfg *config.Config) (*pgxpool.Pool, error) {
	poolConfig, err := pgxpool.ParseConfig(cfg.Database.DSN())
	if err != nil {
		return nil, err
	}
	poolConfig.MaxConns = 5
	return pgxpool.NewWithConfig(ctx, poolConfig)
}

// dropTestDB drops a test database
func dropTestDB(ctx context.Context, baseCfg *config.Config, dbName string) {
	// Connect to postgres database (not app database) to drop
	adminCfg := *baseCfg
	adminCfg.Database.Database = "postgres"

	pool, err := createPool(ctx, &adminCfg)
	if err != nil {
		return
	}
	defer pool.Close()

	// Terminate all connections to the test database
	_, _ = pool.Exec(ctx, fmt.Sprintf(`
		SELECT pg_terminate_backend(pid) 
		FROM pg_stat_activity 
		WHERE datname = '%s' AND pid <> pg_backend_pid()
	`, dbName))

	// Drop the database
	_, _ = pool.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName))
}

// dropDatabaseConn drops a database using an already-acquired admin connection
// (used under the template advisory lock). dbName is a constant, not
// user-controlled, so the interpolation is safe.
func dropDatabaseConn(ctx context.Context, conn *pgxpool.Conn, dbName string) error {
	_, err := conn.Exec(ctx, fmt.Sprintf(`
		SELECT pg_terminate_backend(pid)
		FROM pg_stat_activity
		WHERE datname = '%s' AND pid <> pg_backend_pid()
	`, dbName))
	if err != nil {
		return err
	}
	_, err = conn.Exec(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName))
	return err
}

// TruncateTables truncates all tables in the test database.
// Use this between tests to reset state without recreating the database.
// Note: When using transaction rollback pattern, this is typically not needed.
//
// The reset is serialized with a session-level advisory lock and runs entirely
// on a single connection: the advisory lock and the session_replication_role
// switch are both session-scoped, so spreading them across a pool's connections
// would leave the lock unlocked and let the role switch silently not apply to
// the TRUNCATE. The lock also removes the lock-order race between concurrent
// resets that surfaced as a 40P01 deadlock (issue #2325).
//
// The lock only serializes resets that take it. Background workers started by
// the in-process test server share the same database and can hold locks on a
// different subset of tables while the next test resets, which is still a
// valid 40P01. The TRUNCATE is therefore retried with short bounded backoff;
// a failure that outlives the retries is returned with its attempt count
// (issue #2410).
//
// A worker that holds ACCESS SHARE in a long-lived transaction does not
// deadlock: TRUNCATE waits for it instead. The pinned connection therefore sets
// a lock_timeout, so that case surfaces as 55P03 and rides the same retry loop
// (issue #2449). Both the role switch and the lock timeout are session-scoped,
// so they are restored on the way out, while the advisory lock is still held.
func TruncateTables(ctx context.Context, db bun.IDB) error {
	// Get all tables from kb and core schemas using raw SQL
	type tableInfo struct {
		Schema string `bun:"schemaname"`
		Table  string `bun:"tablename"`
	}
	var tables []tableInfo

	err := db.NewRaw(`
		SELECT schemaname, tablename 
		FROM pg_tables 
		WHERE schemaname IN ('kb', 'core') 
		AND tablename != 'migrations'
	`).Scan(ctx, &tables)
	if err != nil {
		return fmt.Errorf("list tables: %w", err)
	}

	if len(tables) == 0 {
		return nil
	}

	// Build single TRUNCATE statement for all tables (much faster than individual truncates)
	var tableNames []string
	for _, t := range tables {
		tableNames = append(tableNames, fmt.Sprintf("%s.%s", t.Schema, t.Table))
	}

	// Single TRUNCATE for all tables is much faster than 60 individual truncates
	truncateSQL := fmt.Sprintf("TRUNCATE TABLE %s CASCADE", strings.Join(tableNames, ", "))

	// Pin the reset to one session. A *bun.DB is a pool: acquire a dedicated
	// connection and run lock + role switch + truncate + unlock all on it. A Tx
	// or Conn already binds a single session, so use it as-is.
	conn := db
	var closeConn func()
	if pooled, ok := db.(*bun.DB); ok {
		c, err := pooled.Conn(ctx)
		if err != nil {
			return fmt.Errorf("acquire truncate lock connection: %w", err)
		}
		conn = &c
		closeConn = func() { _ = c.Close() }
	}
	if closeConn != nil {
		defer closeConn()
	}

	if _, err := conn.NewRaw("SELECT pg_advisory_lock(?)", truncateLockKey).Exec(ctx); err != nil {
		return fmt.Errorf("acquire truncate advisory lock: %w", err)
	}
	defer func() {
		_, _ = conn.NewRaw("SELECT pg_advisory_unlock(?)", truncateLockKey).Exec(context.Background())
	}()

	// Disable triggers and truncate all tables in one statement, on the locked
	// connection so the role switch is guaranteed to apply and cannot race a
	// concurrent reset.
	_, _ = conn.NewRaw("SET session_replication_role = 'replica'").Exec(ctx)
	defer func() {
		_, _ = conn.NewRaw("SET session_replication_role = 'origin'").Exec(context.Background())
	}()

	// Bound how long one attempt waits for a conflicting lock. A background
	// worker holding ACCESS SHARE makes TRUNCATE wait instead of deadlocking:
	// without a timeout there is no error, so the retry below never fires and
	// the suite hangs to the job timeout (issue #2449). With it, a blocking
	// holder surfaces as 55P03 (lock_not_available) and rides the retry loop.
	//
	// SET LOCAL only takes effect inside a transaction block, and this reset
	// runs in autocommit (see the retry note below), so the setting is
	// session-level. It is reset on the way out, before the advisory lock is
	// released so a reused pool connection cannot inherit a 5 s timeout.
	if _, err := conn.NewRaw(fmt.Sprintf("SET lock_timeout = '%dms'", truncateLockTimeout.Milliseconds())).Exec(ctx); err != nil {
		return fmt.Errorf("set truncate lock timeout: %w", err)
	}
	defer func() {
		_, _ = conn.NewRaw("RESET lock_timeout").Exec(context.Background())
	}()

	// Retrying inside a caller-managed transaction would be useless: the
	// deadlock has already aborted that transaction, so the retry would only
	// replace the original 40P01 with "current transaction is aborted". Every
	// call site passes the pool (*bun.DB), where the statement is autocommit
	// and a retry is safe.
	retryable := true
	switch db.(type) {
	case bun.Tx, *bun.Tx:
		retryable = false
	}

	execTruncate := func() error {
		_, execErr := conn.NewRaw(truncateSQL).Exec(ctx)
		return execErr
	}
	if retryable {
		err = retryOnTransientLock(ctx, sleepWithContext, execTruncate)
	} else {
		err = execTruncate()
	}
	if err != nil {
		return fmt.Errorf("truncate tables: %w", err)
	}

	return nil
}

// DropTemplateDB drops the template database. Call this at the end of a test run
// if you want to force schema refresh on next run.
func DropTemplateDB(ctx context.Context) error {
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))

	// Resolve the DSN exactly like SetupTestDB: load local dotenv files and let
	// TEST_DATABASE_URL override ambient POSTGRES_*. Otherwise a caller with a
	// throwaway TEST_DATABASE_URL but no matching POSTGRES_* would silently
	// target the shared localhost:5432 default here.
	loadRepoEnvFiles()
	baseCfg, err := config.NewConfig(log)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if err := Apply(&baseCfg.Database); err != nil {
		return err
	}
	baseCfg.Database.ApplicationName = "memory-testdb"
	dropTestDB(ctx, baseCfg, templateDBName)
	return nil
}
