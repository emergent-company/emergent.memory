// Command schemaregistry resolves legacy case-insensitive object-type name
// collisions.
//
// It exists for one moment: before the object-type hierarchy change deploys,
// kb.project_object_schema_registry stops allowing two live rows whose names
// differ only in case, so a project holding both "Person" and "person" blocks the
// migration. This command is the explicit, one-off repair an operator runs first.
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
	"errors"
	"flag"
	"fmt"
	"io"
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
	os.Exit(run(os.Args[1:], os.Getenv))
}

// run is main without the process exit, so the exit codes and the environment
// resolution are testable.
func run(args []string, getenv func(string) string) int {
	// ContinueOnError, not ExitOnError: exit 2 is "refused" and a flag error is a
	// usage error (3), so the flag package must not exit on its own.
	fs := flag.NewFlagSet("schemaregistry", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		projectID   string
		allProjects bool
		confirm     bool
		allowLocal  bool
	)
	fs.StringVar(&projectID, "project", "", "project ID to repair (one project)")
	fs.BoolVar(&allProjects, "all-projects", false, "repair every project")
	fs.BoolVar(&confirm, "confirm", false, "apply the plan; without it the command only reports")
	fs.BoolVar(&allowLocal, "allow-localhost", false, "permit a loopback database (mutating commands refuse one by default)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printUsage()
			return exitOK
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		printUsage()
		return exitUsage
	}

	if projectID == "" && !allProjects {
		fmt.Fprintln(os.Stderr, "Error: pass exactly one of -project <uuid> or -all-projects")
		printUsage()
		return exitUsage
	}
	if projectID != "" && allProjects {
		fmt.Fprintln(os.Stderr, "Error: -project and -all-projects are mutually exclusive")
		printUsage()
		return exitUsage
	}
	if projectID != "" {
		if _, err := uuid.Parse(projectID); err != nil {
			fmt.Fprintf(os.Stderr, "Error: invalid project ID %q: %v\n", projectID, err)
			return exitUsage
		}
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		printUsage()
		return exitUsage
	}

	dbURL, warning, err := databaseURL(getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitError
	}
	if warning != "" {
		fmt.Fprintf(os.Stderr, "Warning: %s\n", warning)
	}
	if confirm && !allowLocal && isLoopback(dbURL) {
		fmt.Fprintln(os.Stderr, "Error: refusing a mutating run against a loopback database; pass -allow-localhost if that is really intended")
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

	cat, err := catalog.Load()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error loading the object-type catalogue: %v\n", err)
		return exitError
	}

	ctx := context.Background()
	projectIDs, err := resolveProjects(ctx, db, projectID, allProjects)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitError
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
			if _, ok := asRefusal(err); ok {
				fmt.Fprintf(os.Stderr, "project %s: %v\n", id, err)
				refused = true
				continue
			}
			fmt.Fprintf(os.Stderr, "Error planning project %s: %v\n", id, err)
			return exitError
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
			if _, ok := asRefusal(err); ok {
				fmt.Fprintf(os.Stderr, "project %s: %v\n", id, err)
				refused = true
				continue
			}
			fmt.Fprintf(os.Stderr, "Error applying project %s: %v\n", id, err)
			return exitError
		}
		printPlan(applied, true)
		tally.add(applied)
	}

	switch {
	case refused:
		return exitRefused
	case !reported:
		fmt.Printf("no case-insensitive type-name collisions found in %s\n", scope(projectID, allProjects))
	case !confirm:
		fmt.Printf("\n%s planned. Nothing changed: re-run with -confirm to apply.\n", tally)
	default:
		fmt.Printf("\n%s applied.\n", tally)
	}
	return exitOK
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
		if len(repair.NewlyRequired) > 0 {
			fmt.Printf("    merge newly requires: %s (the loser's constraint is kept; an existing object without one keeps its value but fails the next write's validation)\n",
				strings.Join(repair.NewlyRequired, ", "))
		}
		if len(repair.LoserLiveConfig) > 0 {
			fmt.Printf("    the loser's live %s does not carry over; its snapshots, now in the winner's history, keep it\n",
				strings.Join(repair.LoserLiveConfig, ", "))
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

// asRefusal reports whether err is the repair's refusal error, wrapped or not.
func asRefusal(err error) (*schemaregistry.CaseCollisionRefusalError, bool) {
	return errors.AsType[*schemaregistry.CaseCollisionRefusalError](err)
}

// databaseURL resolves the connection target from the environment with the same
// precedence as cmd/migrate/target.go, because the operator runs this command in
// the same container as emergent-migrate and with the same variables:
//
//   - DATABASE_URL, when set, is a complete override;
//   - otherwise host is the first non-empty of DB_HOST, POSTGRES_HOST,
//     MEMORY_PG_HOST, port of DB_PORT, POSTGRES_PORT, MEMORY_PG_PORT, user of
//     POSTGRES_USER, MEMORY_PG_USER, database of POSTGRES_DATABASE, POSTGRES_DB,
//     MEMORY_PG_DB, and sslmode of DB_SSL_MODE, POSTGRES_SSL_MODE.
//
// It returns a warning when the resolved target is loopback but another variable
// names a remote host, or when no host was configured at all: both are the shapes
// that silently run an operator command against a laptop database.
//
// A change to the precedence must be made to both resolvers; the two commands run
// in one container and an operator expects them to agree.
func databaseURL(getenv func(string) string) (dsn, warning string, err error) {
	if raw := strings.TrimSpace(getenv("DATABASE_URL")); raw != "" {
		return withApplicationName(raw, getenv), "", nil
	}
	pass := getenv("POSTGRES_PASSWORD")
	if pass == "" {
		return "", "", fmt.Errorf("DATABASE_URL or POSTGRES_PASSWORD must be set")
	}

	host := firstNonEmpty(getenv, "DB_HOST", "POSTGRES_HOST", "MEMORY_PG_HOST")
	explicitHost := host != ""
	if !explicitHost {
		host = "localhost"
	}
	port := firstNonEmpty(getenv, "DB_PORT", "POSTGRES_PORT", "MEMORY_PG_PORT")
	if port == "" {
		port = "5432"
	}
	user := firstNonEmpty(getenv, "POSTGRES_USER", "MEMORY_PG_USER")
	if user == "" {
		user = "emergent"
	}
	database := firstNonEmpty(getenv, "POSTGRES_DATABASE", "POSTGRES_DB", "MEMORY_PG_DB")
	if database == "" {
		database = "emergent"
	}
	sslMode := firstNonEmpty(getenv, "DB_SSL_MODE", "POSTGRES_SSL_MODE")
	if sslMode == "" {
		sslMode = "disable"
	}

	query := url.Values{"sslmode": {sslMode}}
	name := firstNonEmpty(getenv, "DB_APPLICATION_NAME")
	if name == "" {
		name = applicationName
	}
	query.Set("application_name", name)
	u := &url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, pass),
		Host:     net.JoinHostPort(host, port),
		Path:     "/" + database,
		RawQuery: query.Encode(),
	}

	if isLocalHost(host) {
		for _, name := range []string{"DB_HOST", "POSTGRES_HOST", "MEMORY_PG_HOST"} {
			value := strings.TrimSpace(getenv(name))
			if value == "" || isLocalHost(value) || strings.EqualFold(value, host) {
				continue
			}
			warning = fmt.Sprintf("%s=%s points somewhere other than the resolved loopback host %s; pass -allow-localhost only if the local database is the intended target", name, value, host)
			break
		}
		if warning == "" && !explicitHost {
			warning = fmt.Sprintf("no database host was configured, so the target defaults to %s; set POSTGRES_HOST (or DB_HOST/DATABASE_URL)", host)
		}
	}
	return u.String(), warning, nil
}

// applicationName identifies this command's connections in pg_stat_activity.
const applicationName = "memory-schemaregistry"

// withApplicationName ensures a DATABASE_URL is identifiable in pg_stat_activity
// without disturbing any parameter the resolver does not model.
func withApplicationName(raw string, getenv func(string) string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	if strings.TrimSpace(q.Get("application_name")) != "" {
		return raw
	}
	q.Set("application_name", applicationName)
	u.RawQuery = q.Encode()
	return u.String()
}

func firstNonEmpty(getenv func(string) string, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(getenv(key)); value != "" {
			return value
		}
	}
	return ""
}

// isLoopback reports whether dsn targets this machine, so a mutating run against
// a laptop database needs a deliberate flag.
//
// It fails closed: a DSN it cannot interpret is treated as local. The guard is the
// only thing making a destructive local run deliberate, so "unknown" must not read
// as "remote" — a keyword/value DSN, a unix-socket host or an unparseable URL all
// point at *some* database, and refusing one a flag can override is recoverable
// while a silent run against the wrong database is not.
func isLoopback(dsn string) bool {
	hosts, ok := dsnHosts(dsn)
	if !ok {
		return true
	}
	for _, host := range hosts {
		if isLocalHost(host) || strings.HasPrefix(host, "/") || strings.HasPrefix(host, "@") {
			return true
		}
	}
	return false
}

// dsnHosts returns the host(s) a DSN names. pgx accepts a URL (including a
// multi-host authority) and the libpq keyword/value form; ok is false when no host
// can be determined, which the caller treats as local.
func dsnHosts(dsn string) ([]string, bool) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, false
	}
	if strings.Contains(dsn, "://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return nil, false
		}
		// Hostname() strips brackets from an IPv6 literal; a comma-separated
		// multi-host authority comes back in Host, so take it from there.
		authority := u.Host
		if i := strings.LastIndex(authority, "@"); i >= 0 {
			authority = authority[i+1:]
		}
		var hosts []string
		for _, part := range strings.Split(authority, ",") {
			part = strings.TrimSpace(part)
			// Drop a port: the last colon that is not inside brackets.
			if strings.HasPrefix(part, "[") {
				if end := strings.Index(part, "]"); end >= 0 {
					hosts = append(hosts, strings.ToLower(strings.Trim(part[:end+1], "[]")))
				}
				continue
			}
			if i := strings.LastIndex(part, ":"); i >= 0 && strings.Count(part, ":") == 1 {
				part = part[:i]
			}
			hosts = append(hosts, strings.ToLower(part))
		}
		if len(hosts) == 0 {
			return nil, true
		}
		return hosts, true
	}
	// libpq keyword/value form, e.g. `host=/var/run/postgresql user=emergent`.
	for _, field := range splitLibpqFields(dsn) {
		key, value, found := strings.Cut(field, "=")
		if found && strings.EqualFold(strings.TrimSpace(key), "host") {
			return []string{strings.ToLower(strings.Trim(strings.TrimSpace(value), "'\""))}, true
		}
	}
	return nil, false
}

// splitLibpqFields splits a keyword/value DSN on unquoted whitespace.
func splitLibpqFields(dsn string) []string {
	var (
		fields  []string
		current strings.Builder
		quote   rune
	)
	for _, r := range dsn {
		switch {
		case quote != 0:
			current.WriteRune(r)
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
			current.WriteRune(r)
		case r == ' ' || r == '\t' || r == '\n':
			if current.Len() > 0 {
				fields = append(fields, current.String())
				current.Reset()
			}
		default:
			current.WriteRune(r)
		}
	}
	if current.Len() > 0 {
		fields = append(fields, current.String())
	}
	return fields
}

// isLocalHost reports whether host names this machine (or "no particular
// interface", which is equally local). An empty host is a unix socket.
func isLocalHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	h = strings.Trim(h, "[]")
	h = strings.TrimSuffix(h, ".")
	switch h {
	case "", "localhost", "localhost.localdomain", "0.0.0.0", "::", "::1":
		return true
	}
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return false
}

func printUsage() {
	fmt.Fprint(os.Stderr, `schemaregistry resolves legacy case-insensitive object-type name collisions.

  -project <uuid>    repair one project
  -all-projects      repair every project
  -confirm           apply the plan (default: report only)
  -allow-localhost   permit a mutating run against a loopback database

Run this before deploying the release whose migration makes lower(type_name)
unique. Without -confirm nothing is written.

The target comes from the same variables emergent-migrate reads: DATABASE_URL when
set, otherwise POSTGRES_HOST/POSTGRES_PORT/POSTGRES_DB/POSTGRES_USER/
POSTGRES_PASSWORD (or the DB_* and MEMORY_PG_* spellings), so it can be run inside
the server container as-is.

Exit codes: 0 nothing to do or applied; 1 error; 2 refusal; 3 usage.
`)
}
