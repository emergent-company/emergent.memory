# Database Migrations with Goose

This document describes the database migration workflow using [Goose](https://pressly.github.io/goose/) for the Go server.

## Overview

The Go server uses Goose for database migrations. Migrations are stored in `apps/server/migrations/` as SQL files and are embedded in the binary using Go's `embed` package.

## Directory Structure

```
apps/server/
├── migrations/
│   ├── embed.go              # Go embed directive for SQL files
│   ├── 00001_baseline.sql    # Baseline schema (full export)
│   └── 00002_*.sql           # Future migrations
├── cmd/migrate/
│   └── main.go               # CLI tool for running migrations
└── internal/migrate/
    └── migrate.go            # Programmatic migration API
```

## Migration Commands

### Using the tasks (recommended)

Run these from the repository root — the root Taskfile is the one that loads
`.env`, and it passes the target (`DB_HOST`, `DB_PORT`, `POSTGRES_DATABASE`) on
to the binary:

```bash
task migrate:up        # apply everything pending
task migrate:status    # what is applied, what is pending
task migrate:down      # roll back the last migration
```

### Using the CLI Tool directly

The binary reads **no** `.env` files, and a mutating command (`up`, `up-to`,
`down`, `mark-applied`) refuses to run against a loopback host unless the host
was set explicitly — a missing `POSTGRES_HOST` must not silently migrate your
local database. So pass the whole target:

```bash
cd apps/server
export POSTGRES_HOST=localhost POSTGRES_PORT=5432 \
       POSTGRES_USER=emergent POSTGRES_DB=emergent \
       POSTGRES_PASSWORD=your-password

# Check migration status
go run ./cmd/migrate -c status

# Run all pending migrations
go run ./cmd/migrate -c up

# Run migrations up to a specific version
go run ./cmd/migrate -c up-to -v 2

# Rollback the last migration
go run ./cmd/migrate -c down

# Get current database version
go run ./cmd/migrate -c version

# Create a new migration
go run ./cmd/migrate -c create add_new_table

# Mark a migration as applied (for existing databases)
go run ./cmd/migrate -c mark-applied -v 1

# Apply pending migrations, allowing out-of-order (missing) migrations
go run ./cmd/migrate -c up -allow-missing

# Verify post-conditions (detect indexes left invalid by killed concurrent DDL)
go run ./cmd/migrate -c verify
```

`DATABASE_URL` overrides the whole target when set. The full environment
contract is printed by `go run ./cmd/migrate -h`.

### Environment Variables

| Variable            | Description                       | Default    |
| ------------------- | --------------------------------- | ---------- |
| `DATABASE_URL`      | Full PostgreSQL connection string | -          |
| `DB_HOST`           | Database host                     | localhost  |
| `DB_PORT`           | Database port                     | 5432       |
| `POSTGRES_USER`     | Database user                     | emergent   |
| `POSTGRES_PASSWORD` | Database password                 | (required) |
| `POSTGRES_DATABASE` | Database name                     | emergent   |
| `DB_SSL_MODE`       | SSL mode                          | disable    |

## Creating New Migrations

### 1. Create the Migration File

Migrations follow the naming convention: `{version}_{name}.sql`

```bash
# Using the CLI
go run ./cmd/migrate -c create add_user_preferences

# Or manually create
touch migrations/00002_add_user_preferences.sql
```

### 2. Write the Migration

```sql
-- +goose Up
-- +goose StatementBegin
CREATE TABLE kb.user_preferences (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES core.user_profiles(id),
    key TEXT NOT NULL,
    value JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_user_preferences_user_id ON kb.user_preferences(user_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS kb.user_preferences;
-- +goose StatementEnd
```

### 3. Run the Migration

```bash
POSTGRES_PASSWORD=your-password go run ./cmd/migrate -c up
```

## Merge Order and Out-of-Order Migrations

Goose orders migrations by the numeric version parsed from `NNNNN_name.sql`. If it finds a
migration whose version is **lower than a version already recorded** in `goose_db_version`
it refuses to run and the server crash-loops:

```
Error running migrations: found 2 missing migrations before current version 172:
        version 170: 00170_embedding_indexes_hnsw.sql
        version 171: 00171_graph_relationships_embedding_hnsw.sql
```

This happens when a higher-numbered migration merges and is applied **before** a
lower-numbered one (issue #750). Each PR was individually valid; the merge order produced
the gap.

### CI guard (required check)

The `Migration Order Guard` job fails a PR that **adds** a migration below the base
branch's maximum version. It compares the PR's added `.sql` files against `origin/main`'s
highest version. Renames/reformats are covered by the separate `Migration Immutability`
job, and a PR that adds no migrations always passes.

To run it locally:

```bash
cd apps/server
go run ./cmd/migration-order-guard -base origin/main
```

**Remediation for a violation:** renumber the migration **above** the base maximum. The
failure message names the next free version.

```bash
git mv apps/server/migrations/00170_thing.sql \
       apps/server/migrations/00177_thing.sql
```

**Escape hatch — deliberately filling a gap.** Adding a migration below the base max is
sometimes legitimate (the lower version was never applied anywhere and you are filling the
gap). Mark the added migration with a reason:

```sql
-- out-of-order-migration-allowed: filling the 00170/00171 gap (issue #750)
```

The reason is required; a bare directive does not exempt the file.

### Migration Immutability (preflight + CI)

Once a migration has merged it must never be **modified, renamed, or deleted**:
goose records applied migrations by numeric version, so renumbering an applied
migration makes goose silently skip it on any environment that recorded the old
version, and deleting it makes the embedded set inconsistent.

This is enforced by a single script,
`scripts/preflight/migration-immutability.sh` (default base `origin/main`), called
both by the local preflight (`scripts/preflight/migration-number.sh`) and by CI's
`Migration Immutability` job. Both gates therefore agree. Run it directly with:

```bash
bash scripts/preflight/migration-immutability.sh --base origin/main
```

**Narrow exception — duplicate-version repair (`REPAIR`).** If two migrations on
the base branch share a version `V` (a pathological state), goose panics at
startup before applying anything, so no environment can have applied either one
and renumbering one of them is safe. The rule is relaxed for removing/renaming a
base migration whose version is **duplicated among the base migrations (≥2 base
files share it)** when the PR adds a **contiguous replacement** whose versions run
`max(base)+1 .. max(base)+N` with no gaps or duplicates; a `REPAIR` notice is
printed instead of a failure. This is exactly the #1646 repair (`00227_blueprint_origin.sql`
had to become `00228_blueprint_origin.sql`). Everything else is unchanged — a
plain rename/modify/delete of a non-duplicated migration still fails, and
modifying a migration is *never* exempt.

The embedded set is additionally asserted to have **unique versions** by
`apps/server/internal/migrationguard` (`TestEmbeddedMigrationsHaveUniqueVersions`),
which collects the migrations through goose itself — the definitive guard against
the `goose: duplicate version N detected` panic.

### Applying a gap to an existing database

If a gap already exists on a running environment, apply the missing migrations
out-of-order:

```bash
POSTGRES_PASSWORD=... go run ./cmd/migrate -c up -allow-missing
```

The runner names the missing files and this remedy in its error output.

## Verifying Out-of-Band Version Records

`mark-applied` (and a manual `INSERT INTO goose_db_version`) records a version **without
running its migration**, so Goose can never run it later and any objects it should have
created are unchecked. Migration `00164` is the cautionary example: its version was
recorded while a `CREATE INDEX CONCURRENTLY` never took effect (issue #734).

`mark-applied` prints a loud warning, and post-conditions can be checked at any time:

```bash
POSTGRES_PASSWORD=... go run ./cmd/migrate -c verify
```

`verify` runs the read-only query below and fails if any index in `kb`/`core` is not both
`indisvalid` and `indisready` — the residue a killed concurrent index build leaves:

```sql
SELECT n.nspname AS schema, c.relname AS table, i.relname AS index
FROM pg_index x
JOIN pg_class c ON c.oid = x.indrelid
JOIN pg_class i ON i.oid = x.indexrelid
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname IN ('kb', 'core')
  AND NOT (x.indisvalid AND x.indisready)
ORDER BY n.nspname, c.relname, i.relname;
```

This check finds indexes that **exist** in the catalog but are not usable. An object that is
missing entirely has no `pg_index` row, so it is **not** reported here — that is the case
`00164` actually hit. When a version is recorded without its object, verify the expected
objects yourself and repair forward with a new migration; `00175` is the example (its
`DO`-block guard raises if the HNSW index is missing or invalid, so goose refuses to record
the version). Migrations `00170`/`00175` show the in-migration `indisvalid` post-condition
guard convention.

Remediation: `REINDEX INDEX CONCURRENTLY <index>`, or re-run the owning forward migration.

## Goose Directives

- `-- +goose Up` - Marks the start of the "up" migration
- `-- +goose Down` - Marks the start of the "down" migration
- `-- +goose StatementBegin` / `-- +goose StatementEnd` - For multi-statement blocks
- `-- +goose NO TRANSACTION` - Disable transaction wrapping (for CREATE INDEX CONCURRENTLY, etc.)

## Best Practices

### 1. Always Include Down Migrations

Even if you don't plan to rollback, include down migrations for:

- Development flexibility
- Testing migration scripts
- Emergency rollbacks

### 2. Use Schema-Qualified Names

Always use schema prefixes (`kb.`, `core.`) for table names:

```sql
CREATE TABLE kb.new_table (...)  -- Good
CREATE TABLE new_table (...)     -- Bad
```

### 3. Make Migrations Idempotent

Use `IF NOT EXISTS` / `IF EXISTS` where possible:

```sql
CREATE TABLE IF NOT EXISTS kb.my_table (...);
CREATE INDEX IF NOT EXISTS idx_my_index ON kb.my_table(...);
DROP TABLE IF EXISTS kb.my_table;
```

### 4. Split Large Migrations

For large schema changes, split into multiple migrations:

- One for adding new tables
- One for data migration
- One for removing old tables

### 5. Build indexes CONCURRENTLY on pre-existing tables

A plain `CREATE INDEX` holds a `SHARE` lock on its table for the whole build, so it
blocks every write (not reads) until it finishes. That is fine inside the migration
that creates the table — nothing else can see it yet — and wrong for a table an
earlier migration created, which may already hold millions of rows.

On a table that already exists, build the index concurrently:

```sql
-- +goose NO TRANSACTION
-- +goose Up
DROP INDEX CONCURRENTLY IF EXISTS kb.idx_jobs_org_id;
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_jobs_org_id
    ON kb.jobs (org_id);
```

`00012_add_relationship_embedding_index.sql` is the earliest use in the tree and
already documents why; `00161` (embedding indexes) and `00170` are the recent
reference implementations — `00170` in particular carries the post-condition
guard. The rules:

- **`-- +goose NO TRANSACTION`** — `CREATE`/`DROP INDEX CONCURRENTLY` cannot run
  inside a transaction, so the file cannot be wrapped in one. Each statement then
  commits on its own: a run that fails halfway leaves the earlier statements
  applied and the version unrecorded.
- **Drop the target name first, then create.** `CONCURRENTLY IF NOT EXISTS`
  silently skips an `INVALID` index left by an interrupted build, so a retry would
  otherwise complete without a usable index. The drop makes the retry rebuild.
- **Raise if the index is not valid.** Append the `DO` block from `00170`
  (`pg_index.indisvalid AND indisready`) so goose refuses to record the version
  when the build did not take effect — this is the failure `00164` hit (issue #734)
  and the reason `mark-applied` must not be used to paper over it.
  `go run ./cmd/migrate -c verify` is the read-only relative: it reports indexes
  that exist but are not `indisvalid`/`indisready`, so it catches an invalid build
  and not one that left no index at all.
- **Index names stay unqualified** in `CREATE INDEX`; the schema comes from the
  table reference.
- **Adding a foreign key?** Add the index for the referencing column when the
  child table is large or an org/project delete matters — most scoped tables
  already carry one, but not all (`kb.projects` and `kb.backup_schedules` are the
  org-side exceptions, 8 of the 46 project FKs have none) — and split the
  constraint: `ADD CONSTRAINT … NOT VALID` in one migration, `VALIDATE CONSTRAINT`
  in the next (`00257` -> `00258`, `00266` -> `00267`, `00306` -> `00308`). Both
  statements in one transaction hold the `ADD`'s `SHARE ROW EXCLUSIVE` — which
  blocks writes — until the `VALIDATE`'s scan finishes; alone, the `ADD` commits at
  once and the `VALIDATE` takes only `SHARE UPDATE EXCLUSIVE`.
- **A `CHECK` that existing rows may violate is `NOT VALID` and stays that way.**
  The split above assumes the data already satisfies the constraint, so the
  `VALIDATE` follows. When the predicate is a *new* rule — a value reservation,
  an invariant introduced after the data — validating it would fail on a
  legitimate legacy row and block the upgrade. Add it `NOT VALID`: PostgreSQL
  enforces it for every new or updated row and leaves the existing ones alone.
  Never follow with `VALIDATE CONSTRAINT`, and say in the migration that this is
  deliberate, or the next reader treats the missing `VALIDATE` as an oversight.
  `00330`'s `~` reservation on `kb.project_object_schema_registry.type_name` is
  the worked example: the rule is forward-only, so a live row that already
  looks archived must not fail a scan.

`scripts/preflight/migration-number.sh` enforces this for **new** migrations: a
plain `CREATE INDEX` on a table that exists on the base branch fails the preflight
and CI, in the `Up` and the `Down` alike (a rollback that rebuilds an index on a
populated table locks it just the same). For a deliberate exception write
`-- index-concurrently-allowed: <reason>` on the line before the statement. The
plain index builds already applied by earlier migrations — including several after
`00161`, so this is a convention that was followed unevenly rather than a cut-off
— are applied migrations and are deliberately left alone; rewriting them would be
a locking no-op on every environment (`#844`, section 2).

### 6. Baseline `"IDX_<hash>"` index names are deliberate

`00001_baseline.sql` carries 28 quoted `"IDX_<hash>"` index names (and `"FK_<hash>"`
constraint names) from the ORM that produced the baseline export. They sit beside
conventional `idx_*` / `uq_*` names, look like junk in `\di`, and are **not** a
finding: renaming one is a locking `ALTER INDEX` on a production object for zero
behaviour change. New schema uses the `idx_*` / `uq_*` convention; the baseline
hash names stay as history.

### 7. Test Migrations

```bash
# Apply
POSTGRES_PASSWORD=... go run ./cmd/migrate -c up

# Verify
POSTGRES_PASSWORD=... go run ./cmd/migrate -c status

# Rollback
POSTGRES_PASSWORD=... go run ./cmd/migrate -c down

# Re-apply
POSTGRES_PASSWORD=... go run ./cmd/migrate -c up
```

## Migrating Existing Databases

For databases that already have the schema (e.g., an existing production database):

```bash
# 1. Ensure goose_db_version table exists
POSTGRES_PASSWORD=... go run ./cmd/migrate -c status

# 2. Mark the baseline as applied
POSTGRES_PASSWORD=... go run ./cmd/migrate -c mark-applied -v 1

# 3. Verify
POSTGRES_PASSWORD=... go run ./cmd/migrate -c status
```

## Programmatic Usage

The `internal/migrate` package provides a programmatic API:

```go
import (
    "context"
    "github.com/emergent-company/emergent.memory/internal/migrate"
)

func runMigrations(migrator *migrate.Migrator) error {
    ctx := context.Background()

    // Run all pending migrations
    if err := migrator.Up(ctx); err != nil {
        return err
    }

    // Or run up to a specific version
    if err := migrator.UpTo(ctx, 5); err != nil {
        return err
    }

    // Get current version
    version, err := migrator.Version(ctx)
    if err != nil {
        return err
    }

    return nil
}
```

## Troubleshooting

### Migration Fails

```bash
# Check current state
POSTGRES_PASSWORD=... go run ./cmd/migrate -c status

# Try rolling back
POSTGRES_PASSWORD=... go run ./cmd/migrate -c down

# Fix the migration file and retry
POSTGRES_PASSWORD=... go run ./cmd/migrate -c up
```

### Version Mismatch

If `goose_db_version` shows a different version than expected:

```sql
-- Check the table directly
SELECT * FROM goose_db_version ORDER BY id;
```

### Embed Issues

If migrations aren't being found:

1. Ensure `embed.go` exists in `migrations/`
2. Ensure migration files end in `.sql`
3. Rebuild: `go build ./...`
