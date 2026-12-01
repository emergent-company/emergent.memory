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
//	type-tree -project <uuid> -parity                # check extraction/compiled schema parity
//	type-tree -all-projects -parity                  # check parity for every live project
//
// -parity is read-only and reports something different from the tree check: for
// each project it reads the extraction view
// (MemorySchemaProvider.GetProjectSchemas) and what every other reader is shown
// (schemas.Repository.GetCompiledTypesByProject), compares them, and reports any
// offered-set difference plus the own-vs-resolved report over the compiled set.
// It writes nothing, refuses to run with -apply or -cut, exits 1 when a project
// differs and 2 when a project could not be read (an unread project is not a
// clean one). It is the same comparison the startup sweep logs and the 6.1 DB
// test asserts.
//
// The comparison runs on the axis the two reads share. A per-assignment
// enabledTypes/disabledTypes entry and a registry row with enabled = false
// withhold a name from what extraction is offered, but the compiled read does not
// model either, so the extraction side is read with those filters off: a type the
// project turned off is not a divergence. It is not hidden either — it stays in
// both views and its parent, ancestors and effective properties are compared.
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
// Exit codes: 0 clean or applied; 1 error, a tree violation or a schema parity
// difference (the offenders are named); 2 refusal, or a check that could not
// verify every project it was asked about; 3 usage.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/emergent-company/emergent.memory/domain/extraction"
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
		parity      bool
		allowLocal  bool
	)
	fs.StringVar(&projectID, "project", "", "project ID to reconcile or check (one project)")
	fs.BoolVar(&allProjects, "all-projects", false, "reconcile or check every live project")
	fs.BoolVar(&apply, "apply", false, "reconcile the tree; without it the command only reports violations")
	fs.StringVar(&cutType, "cut", "", "cut this type's parent edge and reparent it to the reserved root (requires -apply and -project)")
	fs.BoolVar(&parity, "parity", false, "check extraction/compiled schema parity (read-only; refuses -apply and -cut; exits 1 on a difference, 2 when a project cannot be read)")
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
	if parity && (apply || cutType != "") {
		// The parity check is a read. Combining it with a write would either
		// hide the write behind an exit code chosen by the read, or write a tree
		// the parity result was not computed against.
		fmt.Fprintln(os.Stderr, "Error: -parity is read-only; it cannot be combined with -apply or -cut")
		return exitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "Error: unexpected arguments: %s\n", strings.Join(fs.Args(), " "))
		return exitUsage
	}

	target, err := dbtarget.Resolve(getenv, applicationName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return readErrorCode(parity)
	}
	dbURL, err := target.ConnectionURL(getenv("DATABASE_URL"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return readErrorCode(parity)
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
		return readErrorCode(parity)
	}
	if err := sqlDB.Ping(); err != nil {
		fmt.Fprintf(os.Stderr, "Error pinging database: %v\n", err)
		return readErrorCode(parity)
	}
	db := bun.NewDB(sqlDB, pgdialect.New())
	defer db.Close()

	// A parity run only reads, so it never needs the reconciler. Build it after
	// the parity branch for the other modes, which preserves their original
	// order of the reconciler and project-resolution failures exactly.
	var reconciler *schemaregistry.TreeReconciler
	if !parity {
		var reconcilerErr error
		reconciler, reconcilerErr = schemaregistry.NewShippedTreeReconciler(db)
		if reconcilerErr != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", reconcilerErr)
			return exitError
		}
	}

	ctx := context.Background()
	projectIDs, err := resolveProjects(ctx, db, projectID, allProjects)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return readErrorCode(parity)
	}

	if parity {
		return checkParity(ctx, db, projectIDs, projectID, allProjects)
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
	fmt.Printf("\n%d project(s) checked, %d changed, %d parent(s) set, %d parent(s) repaired, %d ancestor(s) projected, %d policy lifted, %d adopted by the root, %d case match(es).\n",
		len(report.Projects), report.Changed(), report.ParentsSet(), report.ParentsRepaired(), report.ProjectedCount(), report.PoliciesLifted(), report.AdoptedRootCount(), report.CaseMatchCount())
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

// checkParity reports schema parity without writing. It exits 1 when a project's
// two views disagree or the compiled set drops an own property, and 2 when any
// project could not be read: an unread project is not a clean one, and
// unverified is the stronger claim, so 2 wins when both occur. Both conditions
// are still reported, so one unreadable project does not hide a divergence.
//
// The finding lines go to stdout, because that is the report this mode exists to
// print and a caller piping the command wants them alone. Diagnostics (a read
// that failed) and a non-clean summary go to stderr with the rest of the
// binary's errors, so they cannot be mistaken for a finding.
func checkParity(ctx context.Context, db *bun.DB, projectIDs []string, projectID string, allProjects bool) int {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	differing := 0
	unverified := 0
	for _, id := range projectIDs {
		report, err := extraction.CheckProjectSchemaParity(ctx, db, log, id)
		if err != nil && report.Verified() {
			// CheckProjectSchemaParity returns read failures joined, and also
			// records them per side. Keep this guard so an error can never be
			// read as a clean result.
			report.ExtractionErr = err
		}
		if !report.Verified() {
			unverified++
			fmt.Fprintf(os.Stderr, "project %s\n", id)
			if report.ExtractionErr != nil {
				fmt.Fprintf(os.Stderr, "  [unverified] extraction view could not be read: %v\n", report.ExtractionErr)
			}
			if report.CompiledErr != nil {
				fmt.Fprintf(os.Stderr, "  [unverified] compiled view could not be read: %v\n", report.CompiledErr)
			}
			continue
		}
		if !report.Differs() {
			continue
		}
		differing++
		fmt.Printf("project %s\n", id)
		for _, diff := range report.OfferedDiff {
			fmt.Printf("  [%s] %s\n", diff.Kind, diff.String())
		}
		for _, diff := range report.MissingTypeDiffs() {
			fmt.Printf("  [%s] %s: resolved set dropped own properties %s\n",
				extraction.OfferedDiffKindMissing, diff.Name, strings.Join(diff.Missing, ", "))
		}
	}

	if unverified > 0 {
		fmt.Fprintf(os.Stderr, "schema parity could not be verified in %s: %d project(s) unreadable, %d differing\n",
			scope(projectID, allProjects), unverified, differing)
		return exitRefused
	}
	if differing > 0 {
		fmt.Fprintf(os.Stderr, "schema parity diverges in %d project(s)\n", differing)
		return exitError
	}
	fmt.Printf("schema parity holds in %s\n", scope(projectID, allProjects))
	return exitOK
}

// readErrorCode maps a failed read to the exit code the mode claims. A parity
// run cannot verify what it could not read, so it refuses (2) instead of
// reporting a generic error (1); every other mode keeps its documented code.
func readErrorCode(parity bool) int {
	if parity {
		return exitRefused
	}
	return exitError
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
	if !res.Changed() && len(res.CaseMatches) == 0 {
		return
	}
	fmt.Printf("project %s\n", res.ProjectID)
	if res.ParentsSet > 0 {
		fmt.Printf("  parents set: %d\n", res.ParentsSet)
	}
	if len(res.AdoptedRoots) > 0 {
		fmt.Printf("  adopted by the reserved root: %s\n", strings.Join(res.AdoptedRoots, ", "))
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
	if len(res.CaseMatches) > 0 {
		fmt.Printf("  case match(es) left unchanged:\n")
		for _, match := range res.CaseMatches {
			fmt.Printf("    %s\n", match)
		}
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
  type-tree -project <uuid> -parity                check extraction/compiled schema parity
  type-tree -all-projects -parity                  check parity for every live project

Flags:
  -project <uuid>    project to act on
  -all-projects      act on every live project
  -apply             reconcile (writes); without it the command only reports
  -cut <type>        reparent one type to the reserved root (needs -apply and
                     -project); use it to break a cycle -apply cannot repair
  -parity            check extraction/compiled schema parity, read-only; exits 1
                     on a difference and 2 when a project could not be read
  -allow-localhost   permit a loopback database for -apply`)
}
