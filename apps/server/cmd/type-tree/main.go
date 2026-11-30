// Command type-tree reconciles and checks the object-type hierarchy.
//
// Migration 00330 adds the parent edge and asserts nothing about the tree, so a
// Go pass backfills it: catalogue ancestors are projected, catalogue-named rows
// take their catalogue parent, everything else is adopted by the reserved root,
// and the tree is asserted per project before the pass commits. The server runs
// the same pass at startup and refuses to serve when a project's tree cannot be
// proved; this command runs it on demand, or reports violations without writing.
//
// Usage:
//
//	type-tree -project <uuid>                        # report tree violations
//	type-tree -all-projects                          # report every project
//	type-tree -project <uuid> -apply                 # reconcile, then assert
//	type-tree -all-projects -apply                   # reconcile every live project
//	type-tree -project <uuid> -apply -cut <type>     # cut one parent edge, then reconcile
//
// Re-running -apply is idempotent: a reconciled project changes nothing, and the
// one-time discovery.max_total_types lift only moves a stored value of 40. An
// edge that no longer resolves — its parent row was deleted through the API,
// which does not check for children — is repaired to the reserved root and
// reported, so the tool can clear a state the server would otherwise refuse to
// start on. -apply also converges the synthetic root an install wrote between
// #1433 and #1515: it removes the reserved root's registry row, refreshes the
// stored pack that still declares it through the ordinary pack update, and bumps
// the schema generation, reporting every id it changed. The pack is not matched
// by name — any pack declaring the reserved root is refreshed — and the root is
// implicit (design D3), so that row is not a type and both halves must go
// together.
//
// A cycle is the one state -apply cannot repair by itself: every parent is
// already set, and an already-set parent is untouched. -cut names the type whose
// edge to cut, reparents it to the reserved root and reports what it cut and
// which violations remain. That keeps the startup refusal (design D8) survivable
// without hand SQL, so a violation that predates the write gate does not require
// weakening the assertion every tenant relies on. A cut is a write, so -cut
// requires -apply and one project; it is never applied to every project at once.
//
// Exit codes: 0 clean or applied; 1 error, or a tree violation (the offenders are
// named); 2 refusal; 3 usage.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/dbtarget"
)

const (
	exitOK      = 0
	exitError   = 1
	exitRefused = 2
	exitUsage   = 3

	// applicationName identifies this command's connections in pg_stat_activity.
	applicationName = "memory-type-tree"
)

func main() {
	os.Exit(run(os.Args[1:], os.Getenv))
}

func run(args []string, getenv func(string) string) int {
	fs := flag.NewFlagSet("type-tree", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var (
		projectID   string
		allProjects bool
		apply       bool
		cutType     string
		allowLocal  bool
	)
	fs.StringVar(&projectID, "project", "", "project ID to reconcile or check (one project)")
	fs.BoolVar(&allProjects, "all-projects", false, "reconcile or check every live project")
	fs.BoolVar(&apply, "apply", false, "reconcile the tree; without it the command only reports violations")
	fs.StringVar(&cutType, "cut", "", "cut this type's parent edge and reparent it to the reserved root (requires -apply and -project)")
	fs.BoolVar(&allowLocal, "allow-localhost", false, "permit a loopback database (a mutating run refuses one by default)")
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
		return exitUsage
	}
	if projectID != "" {
		if _, err := uuid.Parse(projectID); err != nil {
			fmt.Fprintf(os.Stderr, "Error: invalid project ID %q: %v\n", projectID, err)
			return exitUsage
		}
	}
	if cutType != "" {
		// A cut rewrites storage, so it is never implied by a read-only run and
		// never fanned out across every project by a single name.
		if !apply {
			fmt.Fprintln(os.Stderr, "Error: -cut rewrites a parent edge; pass -apply to write it")
			return exitUsage
		}
		if allProjects || projectID == "" {
			fmt.Fprintln(os.Stderr, "Error: -cut names one type in one project; pass -project <uuid>")
			return exitUsage
		}
		if strings.TrimSpace(cutType) == "" {
			fmt.Fprintln(os.Stderr, "Error: -cut needs a type name")
			return exitUsage
		}
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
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
	if apply && !allowLocal && dbtarget.IsLoopbackDSN(dbURL) {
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

	reconciler, err := schemaregistry.NewShippedTreeReconciler(db)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitError
	}

	ctx := context.Background()
	projectIDs, err := resolveProjects(ctx, db, projectID, allProjects)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return exitError
	}

	if !apply {
		return check(ctx, reconciler, projectIDs, projectID, allProjects)
	}

	if cutType != "" {
		cut, err := reconciler.CutParent(ctx, projectID, cutType)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error cutting the parent edge in project %s: %v\n", projectID, err)
			return exitError
		}
		printCut(cut)
	}

	report := &schemaregistry.TreeReconcileReport{}
	for _, id := range projectIDs {
		res, err := reconciler.ReconcileProject(ctx, id)
		if err != nil {
			if integrity, ok := errors.AsType[*schemaregistry.TreeIntegrityError](err); ok {
				fmt.Fprintf(os.Stderr, "%v\n", integrity)
				return exitError
			}
			fmt.Fprintf(os.Stderr, "Error reconciling project %s: %v\n", id, err)
			return exitError
		}
		report.Projects = append(report.Projects, res)
		printResult(res)
	}
	fmt.Printf("\n%d project(s) checked, %d changed, %d parent(s) set, %d parent(s) repaired, %d ancestor(s) projected, %d policy lifted.\n",
		len(report.Projects), report.Changed(), report.ParentsSet(), report.ParentsRepaired(), report.ProjectedCount(), report.PoliciesLifted())
	if report.ReservedRootRowsRemoved() > 0 || report.ReservedRootPacksRefreshed() > 0 {
		fmt.Printf("%d legacy reserved root row(s) removed, %d pack(s) that declared it refreshed.\n",
			report.ReservedRootRowsRemoved(), report.ReservedRootPacksRefreshed())
	}
	return exitOK
}

// check reports violations without writing. It exits 1 when any project's tree
// is invalid, naming the offenders, so a scheduled run fails loudly.
func check(ctx context.Context, reconciler *schemaregistry.TreeReconciler, projectIDs []string, projectID string, allProjects bool) int {
	invalid := false
	for _, id := range projectIDs {
		violations, err := reconciler.CheckProject(ctx, id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error checking project %s: %v\n", id, err)
			return exitError
		}
		if len(violations) == 0 {
			continue
		}
		invalid = true
		fmt.Printf("project %s\n", id)
		for _, violation := range violations {
			fmt.Printf("  [%s] %s\n", violation.Kind, violation.Detail)
		}
	}
	if invalid {
		return exitError
	}
	fmt.Printf("object-type trees are valid in %s\n", scope(projectID, allProjects))
	return exitOK
}

// printCut reports the edge that was cut, or that there was nothing to cut, plus
// any violation the tree still has: a cut that does not break a cycle must not
// read like a repair.
func printCut(cut *schemaregistry.TreeCutResult) {
	fmt.Printf("project %s\n", cut.ProjectID)
	if cut.Changed {
		fmt.Printf("  cut %s: parent %q -> %q\n", cut.Type, cut.FromParent, cut.ToParent)
	} else {
		fmt.Printf("  %s already declares %q as its parent; nothing to cut\n", cut.Type, cut.ToParent)
	}
	if len(cut.Remaining) > 0 {
		fmt.Printf("  %d violation(s) remain after the cut:\n", len(cut.Remaining))
		for _, violation := range cut.Remaining {
			fmt.Printf("    [%s] %s\n", violation.Kind, violation.Detail)
		}
	}
}

func printResult(res *schemaregistry.TreeReconcileResult) {
	if res.RootMergeError != "" {
		fmt.Fprintf(os.Stderr, "  warning: project %s: catalogue root definition left unchanged: %s\n", res.ProjectID, res.RootMergeError)
	}
	if !res.Changed() {
		return
	}
	fmt.Printf("project %s\n", res.ProjectID)
	if res.ParentsSet > 0 {
		fmt.Printf("  parents set: %d\n", res.ParentsSet)
	}
	if res.ParentsRepaired > 0 {
		fmt.Printf("  parents repaired: %d\n", res.ParentsRepaired)
		for _, repair := range res.RepairedParents {
			fmt.Printf("    %s\n", repair)
		}
	}
	if len(res.Projected) > 0 {
		fmt.Printf("  ancestors projected: %s\n", strings.Join(res.Projected, ", "))
	}
	if len(res.DefinitionsMerged) > 0 {
		fmt.Printf("  catalogue Thing definition merged into: %s\n", strings.Join(res.DefinitionsMerged, ", "))
	}
	if len(res.ReservedRootRowsRemoved) > 0 {
		fmt.Printf("  legacy reserved root rows removed: %s\n", strings.Join(res.ReservedRootRowsRemoved, ", "))
	}
	if len(res.ReservedRootPacksRefreshed) > 0 {
		fmt.Printf("  packs refreshed to stop declaring the reserved root: %s\n", strings.Join(res.ReservedRootPacksRefreshed, ", "))
	}
	if res.PolicyLifted {
		fmt.Printf("  discovery.max_total_types lifted 40 -> 200\n")
	}
	if res.PolicyLiftError != "" {
		fmt.Fprintf(os.Stderr, "  warning: stored pipeline policy left alone: %s\n", res.PolicyLiftError)
	}
}

// resolveProjects returns the projects to act on, in the reconciliation's order.
func resolveProjects(ctx context.Context, db *bun.DB, projectID string, allProjects bool) ([]string, error) {
	if !allProjects {
		var exists bool
		if err := db.NewRaw(`SELECT EXISTS (SELECT 1 FROM kb.projects WHERE id = ? AND deleted_at IS NULL)`, projectID).Scan(ctx, &exists); err != nil {
			return nil, fmt.Errorf("look up project: %w", err)
		}
		if !exists {
			return nil, fmt.Errorf("no live project with id %s", projectID)
		}
		return []string{projectID}, nil
	}
	var ids []string
	if err := db.NewRaw(`
		SELECT id::text
		FROM kb.projects
		WHERE deleted_at IS NULL
		ORDER BY created_at, id
	`).Scan(ctx, &ids); err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	return ids, nil
}

func scope(projectID string, allProjects bool) string {
	if allProjects {
		return "every live project"
	}
	return "project " + projectID
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `Usage:
  type-tree -project <uuid>                        report tree violations
  type-tree -all-projects                          report every project
  type-tree -project <uuid> -apply                 reconcile, then assert
  type-tree -all-projects -apply                   reconcile every live project
  type-tree -project <uuid> -apply -cut <type>     cut one parent edge, then reconcile

Flags:
  -project <uuid>    project to act on
  -all-projects      act on every live project
  -apply             reconcile (writes); without it the command only reports
  -cut <type>        reparent one type to the reserved root (needs -apply and
                     -project); use it to break a cycle -apply cannot repair
  -allow-localhost   permit a loopback database for -apply`)
}
