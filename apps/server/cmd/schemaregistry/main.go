// Command schemaregistry resolves legacy case-insensitive object-type name
// collisions.
//
// It exists for one moment: before the object-type hierarchy change deploys,
// kb.project_object_schema_registry stops allowing two live rows whose names
// differ only in case, so a project holding both "Person" and "person" blocks the
// migration. This command is the explicit, one-off repair an operator runs first
// (design D8, task 2.10 of openspec/changes/object-type-hierarchy).
//
// It reports what it will do and changes nothing without -confirm. It runs against
// the pre-migration schema, in one transaction per project, and it refuses rather
// than guessing when a pack would be left offering a spelling the registry no
// longer holds. A refusal in one project under -all-projects leaves the other
// projects' repairs applied; re-running is idempotent, so the operator fixes the
// named pack or object and runs the command again.
//
// Usage:
//
//	schemaregistry -project <uuid>            # report only
//	schemaregistry -project <uuid> -confirm   # apply
//	schemaregistry -all-projects              # report every project
//	schemaregistry -all-projects -confirm     # apply every project
//
// Exit codes: 0 nothing to do or applied; 1 error; 2 refusal (the command names
// what to fix); 3 usage.
package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
)

const (
	exitOK      = 0
	exitError   = 1
	exitRefused = 2
	exitUsage   = 3
)

func main() {
	var (
		projectID   string
		allProjects bool
		confirm     bool
		allowLocal  bool
		showHelp    bool
	)
	flag.StringVar(&projectID, "project", "", "project ID to repair (one project)")
	flag.BoolVar(&allProjects, "all-projects", false, "repair every project")
	flag.BoolVar(&confirm, "confirm", false, "apply the plan; without it the command only reports")
	flag.BoolVar(&allowLocal, "allow-localhost", false, "permit a loopback database (mutating commands refuse one by default)")
	flag.BoolVar(&showHelp, "h", false, "show help")
	flag.Parse()

	if showHelp {
		printUsage()
		os.Exit(exitOK)
	}
	if projectID == "" && !allProjects {
		fmt.Fprintln(os.Stderr, "Error: pass exactly one of -project <uuid> or -all-projects")
		printUsage()
		os.Exit(exitUsage)
	}
	if projectID != "" && allProjects {
		fmt.Fprintln(os.Stderr, "Error: -project and -all-projects are mutually exclusive")
		printUsage()
		os.Exit(exitUsage)
	}
	if projectID != "" {
		if _, err := uuid.Parse(projectID); err != nil {
			fmt.Fprintf(os.Stderr, "Error: invalid project ID %q: %v\n", projectID, err)
			os.Exit(exitUsage)
		}
	}
	if flag.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Error: unexpected arguments: %s\n", strings.Join(flag.Args(), " "))
		printUsage()
		os.Exit(exitUsage)
	}

	dbURL, err := databaseURL()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(exitError)
	}
	if confirm && !allowLocal && isLoopback(dbURL) {
		fmt.Fprintln(os.Stderr, "Error: refusing a mutating run against a loopback database; pass -allow-localhost if that is really intended")
		os.Exit(exitUsage)
	}

	sqlDB, err := sql.Open("pgx", dbURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error connecting to database: %v\n", err)
		os.Exit(exitError)
	}
	if err := sqlDB.Ping(); err != nil {
		fmt.Fprintf(os.Stderr, "Error pinging database: %v\n", err)
		os.Exit(exitError)
	}
	db := bun.NewDB(sqlDB, pgdialect.New())
	defer db.Close()

	cat, err := catalog.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading the object-type catalogue: %v\n", err)
		os.Exit(exitError)
	}

	ctx := context.Background()
	projectIDs, err := resolveProjects(ctx, db, projectID, allProjects)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(exitError)
	}

	repairer := schemaregistry.NewCaseCollisionRepairer(db, schemaregistry.CatalogueFrom(cat))

	var (
		refused  bool
		tally    repairTally
		reported bool
	)
	for _, id := range projectIDs {
		plan, err := repairer.Plan(ctx, id)
		if err != nil {
			var refusal *schemaregistry.CaseCollisionRefusalError
			if asRefusal(err, &refusal) {
				fmt.Fprintf(os.Stderr, "project %s: %v\n", id, err)
				refused = true
				continue
			}
			fmt.Fprintf(os.Stderr, "Error planning project %s: %v\n", id, err)
			os.Exit(exitError)
		}
		if plan.Empty() {
			continue
		}
		reported = true
		if !confirm {
			printPlan(plan, false)
			tally.add(plan)
			continue
		}
		applied, err := repairer.Apply(ctx, id)
		if err != nil {
			var refusal *schemaregistry.CaseCollisionRefusalError
			if asRefusal(err, &refusal) {
				fmt.Fprintf(os.Stderr, "project %s: %v\n", id, err)
				refused = true
				continue
			}
			fmt.Fprintf(os.Stderr, "Error applying project %s: %v\n", id, err)
			os.Exit(exitError)
		}
		printPlan(applied, true)
		tally.add(applied)
	}

	switch {
	case refused:
		os.Exit(exitRefused)
	case !reported:
		fmt.Printf("no case-insensitive type-name collisions found in %s\n", scope(projectID, allProjects))
	case !confirm:
		fmt.Printf("\n%s planned. Nothing changed: re-run with -confirm to apply.\n", tally)
		os.Exit(exitOK)
	default:
		fmt.Printf("\n%s applied.\n", tally)
	}
}

// repairTally counts the two shapes so the summary distinguishes a blocking
// collision from a spelling that only case-matches the catalogue.
type repairTally struct {
	collisions int
	renames    int
}

func (t *repairTally) add(plan *schemaregistry.CaseCollisionPlan) {
	for _, repair := range plan.Repairs {
		if repair.Rename {
			t.renames++
			continue
		}
		t.collisions++
	}
}

func (t repairTally) String() string {
	total := t.collisions + t.renames
	return fmt.Sprintf("%d repair(s): %d case collision(s), %d catalogue spelling(s)",
		total, t.collisions, t.renames)
}

func printPlan(plan *schemaregistry.CaseCollisionPlan, applied bool) {
	fmt.Printf("project %s\n", plan.ProjectID)
	for _, repair := range plan.Repairs {
		if repair.Rename {
			fmt.Printf("  lone spelling %q -> catalogue %q\n", repair.Loser.TypeName, repair.Winner.TypeName)
			fmt.Printf("    retype %d object(s); row advances v%d -> v%d (no row removed)\n",
				repair.Loser.Objects, repair.Loser.SchemaVersion, repair.NextVersion)
		} else {
			fmt.Printf("  collision %q\n", repair.Collision)
			fmt.Printf("    winner %q v%d (%s, %d object(s), %d version(s))\n",
				repair.Winner.TypeName, repair.Winner.SchemaVersion, repair.Winner.Source,
				repair.Winner.Objects, repair.Winner.Versions)
			fmt.Printf("    loser  %q v%d (%s, %d object(s), %d version(s))\n",
				repair.Loser.TypeName, repair.Loser.SchemaVersion, repair.Loser.Source,
				repair.Loser.Objects, repair.Loser.Versions)
			if repair.Loser.Versions > 0 {
				fmt.Printf("    carry versions %d..%d under the winner; winner %s to v%d\n",
					repair.CarriedFrom, repair.CarriedFrom+repair.Loser.Versions-1, advanceVerb(applied), repair.NextVersion)
			}
		}
		if len(repair.AddedProperties) > 0 {
			fmt.Printf("    merge adds propert%s: %s\n",
				plural(len(repair.AddedProperties), "y", "ies"), strings.Join(repair.AddedProperties, ", "))
		} else {
			fmt.Printf("    merge adds no properties\n")
		}
		fmt.Printf("    next ordinary write lands at v%d\n", repair.NextVersion+1)
	}
}

func advanceVerb(applied bool) string {
	if applied {
		return "advanced"
	}
	return "would advance"
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func scope(projectID string, all bool) string {
	if all {
		return "any project"
	}
	return "project " + projectID
}

func resolveProjects(ctx context.Context, db *bun.DB, projectID string, all bool) ([]string, error) {
	if !all {
		return []string{projectID}, nil
	}
	var ids []string
	if err := db.NewRaw(`SELECT id FROM kb.projects ORDER BY id`).Scan(ctx, &ids); err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	return ids, nil
}

// asRefusal reports whether err is the repair's refusal error. It is a plain type
// assertion rather than errors.As so the caller's two branches stay readable.
func asRefusal(err error, target **schemaregistry.CaseCollisionRefusalError) bool {
	refusal, ok := err.(*schemaregistry.CaseCollisionRefusalError)
	if ok {
		*target = refusal
	}
	return ok
}

func databaseURL() (string, error) {
	if dbURL := os.Getenv("DATABASE_URL"); dbURL != "" {
		return dbURL, nil
	}
	pass := os.Getenv("POSTGRES_PASSWORD")
	if pass == "" {
		return "", fmt.Errorf("DATABASE_URL or POSTGRES_PASSWORD must be set")
	}
	return fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s",
		getEnvDefault("POSTGRES_USER", "emergent"),
		url.QueryEscape(pass),
		getEnvDefault("DB_HOST", "localhost"),
		getEnvDefault("DB_PORT", "5432"),
		getEnvDefault("POSTGRES_DATABASE", "emergent"),
		getEnvDefault("DB_SSL_MODE", "disable"),
	), nil
}

// isLoopback reports whether the DSN names a loopback host, so a mutating run
// against a laptop database needs a deliberate flag.
func isLoopback(dbURL string) bool {
	parsed, err := url.Parse(dbURL)
	if err != nil {
		return false
	}
	host := parsed.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func getEnvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func printUsage() {
	fmt.Fprint(os.Stderr, `schemaregistry resolves legacy case-insensitive object-type name collisions.

  -project <uuid>    repair one project
  -all-projects      repair every project
  -confirm           apply the plan (default: report only)
  -allow-localhost   permit a mutating run against a loopback database

Run this before deploying the release whose migration makes lower(type_name)
unique. Without -confirm nothing is written.

Exit codes: 0 nothing to do or applied; 1 error; 2 refusal; 3 usage.
`)
}
