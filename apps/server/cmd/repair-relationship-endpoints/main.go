// Command repair-relationship-endpoints repoints live main-branch relationships
// whose endpoint names a canonical that a merge absorbed into another canonical.
//
// A branch merge clones a branch-created entity under a new canonical on the
// target and stamps kb.graph_objects.merged_to_canonical_id on the source row.
// Before applyMerge resolved relationship endpoints against the target branch's
// live canonicals, a re-merge of the same branch cloned the relationship with the
// branch-local endpoint still in src_id/dst_id, so main held an edge whose
// endpoint it could not read: the object page rendered that end as a bare "#id"
// with no type or name. This command repairs those rows from the same merge
// ledger the write path now follows.
//
// Usage:
//
//	repair-relationship-endpoints -project <uuid> -dry-run   # report the plan
//	repair-relationship-endpoints -project <uuid>            # apply it
//
// The run is scoped to one project and reports four counts: rows scanned,
// rows repointed, rows skipped because the repoint would collide with an
// existing live head for the same (type, src, dst), and rows touching an endpoint
// with no live head and no ledger target (unrepairable from the ledger). A
// collision is not repointed: uq_graph_relationships_head_main does not exempt
// deleted rows, so the duplicate cannot be retired by versioning a tombstone, and
// the unique index would reject a second head on that key. Read paths that load
// labels with include_merged resolve those rows through the ledger until a
// follow-up folds them (#2038).
//
// -dry-run reads and plans everything and writes nothing, so its counts match a
// real run. Re-running a real run is safe: rows it already repointed resolve to
// themselves and are left alone.
//
// Exit codes: 0 success; 1 error; 2 refusal (a mutating run against a loopback
// database without -allow-localhost); 3 usage.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/dbtarget"
)

const (
	exitOK      = 0
	exitError   = 1
	exitRefused = 2
	exitUsage   = 3

	// applicationName identifies this command's connections in pg_stat_activity.
	applicationName = "memory-repair-relationship-endpoints"
)

func main() {
	os.Exit(run(os.Args[1:], os.Getenv))
}

func run(args []string, getenv func(string) string) int {
	fs := flag.NewFlagSet("repair-relationship-endpoints", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		projectID  string
		dryRun     bool
		batchSize  int
		allowLocal bool
	)
	fs.StringVar(&projectID, "project", "", "project UUID whose main-branch relationships to repair (required)")
	fs.BoolVar(&dryRun, "dry-run", false, "report the plan without writing")
	fs.IntVar(&batchSize, "batch-size", 500, "relationships examined per batch")
	fs.BoolVar(&allowLocal, "allow-localhost", false, "allow a mutating run against a loopback database")

	if err := fs.Parse(args); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		printUsage()
		return exitUsage
	}
	if projectID == "" {
		fmt.Fprintln(os.Stderr, "Error: -project <uuid> is required")
		printUsage()
		return exitUsage
	}
	pid, err := uuid.Parse(projectID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: invalid project ID %q: %v\n", projectID, err)
		return exitUsage
	}
	if batchSize <= 0 {
		fmt.Fprintln(os.Stderr, "Error: -batch-size must be positive")
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Error: unexpected arguments: %v\n", fs.Args())
		return exitUsage
	}

	target, err := dbtarget.Resolve(getenv, applicationName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitError
	}
	dbURL, err := target.ConnectionURL(getenv("DATABASE_URL"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitError
	}
	if warning := target.ConflictWarning(); warning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", warning)
	}
	if !dryRun && !allowLocal && dbtarget.IsLoopbackDSN(dbURL) {
		fmt.Fprintln(os.Stderr, "Error: refusing a mutating run against a loopback database; pass -dry-run or -allow-localhost")
		return exitRefused
	}

	sqlDB, err := sql.Open("pgx", dbURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error connecting to database: %v\n", err)
		return exitError
	}
	if err := sqlDB.Ping(); err != nil {
		fmt.Fprintf(os.Stderr, "Error pinging database: %v\n", err)
		return exitError
	}
	db := bun.NewDB(sqlDB, pgdialect.New())
	defer db.Close()

	cfg := &config.Config{}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	repo := graph.NewRepository(db, log, cfg)

	ctx := context.Background()
	report, err := repo.RepairRelationshipEndpoints(ctx, pid, dryRun, batchSize)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitError
	}

	fmt.Printf("scanned=%d repointed=%d collisions=%d unresolved=%d dry_run=%t\n",
		report.Scanned, report.Repointed, report.Collisions, report.Unresolved, report.DryRun)
	if report.Collisions > 0 {
		fmt.Printf("note: %d row(s) were left as-is because repointing them would duplicate a live edge; read paths resolve them through the merge ledger\n", report.Collisions)
	}
	if report.Unresolved > 0 {
		fmt.Printf("note: %d row(s) touch an endpoint with no live object and no merge-ledger target\n", report.Unresolved)
	}
	return exitOK
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `usage: repair-relationship-endpoints -project <uuid> [-dry-run] [-batch-size N] [-allow-localhost]`)
}
