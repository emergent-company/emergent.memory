package schemaregistry

// Ancestry reconciliation (design D8, plan tasks 2.5-2.8).
//
// Migration 00330 adds structure and asserts nothing about the tree: immediately
// after adding parent_type every row is NULL. SQL cannot synthesise a missing
// ancestor (that needs the ancestor's full embedded-catalogue definition) and it
// cannot assert a tree invariant the ALTER has just falsified, so this pass
// backfills the parents and proves the invariants per project:
//
//   - every missing ancestor is projected from the shipped catalogue, with its
//     catalogue parent, `source = 'catalog'` and `projected = true`, recursively
//     until the reserved root (`Thing` has no row: it is implicit, design D3);
//   - a live row whose name is in the catalogue takes the catalogue parent, and
//     a row spelled exactly `Thing` keeps a null parent and has the catalogue's
//     `Thing` definition merged into it additively;
//   - every other live non-root row is adopted by `Thing`;
//   - an already-set parent is untouched, so a second run changes nothing;
//   - the last step asserts the tree: at most one live null-parent row and it is
//     `Thing`, every parent resolves in the project or is the reserved root, and
//     no live row is in a cycle. A violation aborts the project's transaction,
//     names the offenders, and (at startup) stops the server from serving.
//
// Each project runs in its own transaction under pg_advisory_xact_lock(hashtext(
// project_id)), the same lock the case-collision repair takes, so two instances
// starting together cannot interleave.
//
// The one-time policy lift also lives here (task 2.7): the shipped catalogue is
// 71 types and discovery's `max_total_types` default rises to the validate cap,
// so a project that stored the old default 40 is lifted to 200. A project that
// stores any other value is left alone, which is how an operator who wants 40
// keeps it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/pipeline"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

const (
	// legacyMaxTotalTypes is the discovery.max_total_types default before the
	// hierarchy landed. A stored value of exactly this is the old default rather
	// than a deliberate choice, so the reconciliation lifts it.
	legacyMaxTotalTypes = 40
	// raisedMaxTotalTypes is the current validate cap, and the lifted value: the
	// shipped catalogue alone is 71 types, so a 40-type ceiling would decline the
	// auto-apply path for a project converging onto a large part of it.
	raisedMaxTotalTypes = 200
)

// TreeViolation is one reason a project's type tree is not provable.
type TreeViolation struct {
	// Kind is one of the TreeViolation* constants.
	Kind string
	// Type is the live row the violation is reported against.
	Type string
	// Parent is the declared parent, when the violation is about the edge.
	Parent string
	// Detail is the sentence shown to the operator.
	Detail string
}

const (
	// TreeViolationSecondRoot: more than one live row has no parent.
	TreeViolationSecondRoot = "second-root"
	// TreeViolationRootParented: the row spelled Thing declares a parent.
	TreeViolationRootParented = "root-declares-parent"
	// TreeViolationDanglingParent: a parent names neither a live row nor the root.
	TreeViolationDanglingParent = "dangling-parent"
	// TreeViolationCycle: following parent edges revisits a row.
	TreeViolationCycle = "cycle"
)

// TreeIntegrityError reports the violations that made a project's tree
// unprovable. The reconciliation returns it from inside the project's
// transaction, so a refusal commits nothing.
type TreeIntegrityError struct {
	ProjectID  string
	Violations []TreeViolation
}

func (e *TreeIntegrityError) Error() string {
	parts := make([]string, 0, len(e.Violations))
	for _, v := range e.Violations {
		parts = append(parts, v.Detail)
	}
	return fmt.Sprintf("project %s: object-type tree is invalid: %s",
		e.ProjectID, strings.Join(parts, "; "))
}

// TreeReconcileResult reports what one project's reconciliation changed.
type TreeReconcileResult struct {
	ProjectID string
	// ParentsSet counts rows whose parent this run filled in.
	ParentsSet int
	// Projected lists the ancestors inserted from the catalogue.
	Projected []string
	// DefinitionsMerged lists rows that gained catalogue-declared properties
	// (a Thing row adopting the catalogue Thing definition).
	DefinitionsMerged []string
	// PolicyLifted reports that a stored discovery.max_total_types of 40 became
	// 200.
	PolicyLifted bool
	// PolicyLiftError is set when a stored policy could not be parsed. The tree
	// is still reconciled and proved; the policy is left as it was and reported.
	PolicyLiftError string
}

// Changed reports whether the run wrote anything.
func (r *TreeReconcileResult) Changed() bool {
	return r != nil && (r.ParentsSet > 0 || len(r.Projected) > 0 || len(r.DefinitionsMerged) > 0 || r.PolicyLifted)
}

// TreeReconcileReport is the per-project result of a reconciliation run.
type TreeReconcileReport struct {
	Projects []*TreeReconcileResult
}

// Changed counts the projects the run wrote to.
func (r *TreeReconcileReport) Changed() int {
	n := 0
	for _, p := range r.Projects {
		if p.Changed() {
			n++
		}
	}
	return n
}

// ParentsSet totals parents filled in across projects.
func (r *TreeReconcileReport) ParentsSet() int {
	n := 0
	for _, p := range r.Projects {
		n += p.ParentsSet
	}
	return n
}

// ProjectedCount totals ancestors inserted across projects.
func (r *TreeReconcileReport) ProjectedCount() int {
	n := 0
	for _, p := range r.Projects {
		n += len(p.Projected)
	}
	return n
}

// PoliciesLifted counts projects whose stored max_total_types was lifted.
func (r *TreeReconcileReport) PoliciesLifted() int {
	n := 0
	for _, p := range r.Projects {
		if p.PolicyLifted {
			n++
		}
	}
	return n
}

// TreeReconciler backfills the parent edge and proves each project's tree.
type TreeReconciler struct {
	db        bun.IDB
	catalogue Catalogue
	byFolded  map[string]catalogType
}

// catalogType is the reconciler's view of one shipped catalogue type.
type catalogType struct {
	spelling   string
	parent     string
	definition json.RawMessage
}

// NewTreeReconciler builds a reconciler over db. The catalogue is the same
// value the case-collision repair uses, so the two commands cannot disagree about
// a spelling or a definition.
func NewTreeReconciler(db bun.IDB, catalogue Catalogue) *TreeReconciler {
	r := &TreeReconciler{
		db:        db,
		catalogue: catalogue,
		byFolded:  make(map[string]catalogType, len(catalogue.Spelling)),
	}
	for folded, spelling := range catalogue.Spelling {
		r.byFolded[folded] = catalogType{
			spelling:   spelling,
			parent:     catalogue.Parents[spelling],
			definition: catalogue.Definitions[spelling],
		}
	}
	return r
}

// NewShippedTreeReconciler builds a reconciler over the embedded catalogue.
func NewShippedTreeReconciler(db bun.IDB) (*TreeReconciler, error) {
	cat, err := catalog.Load()
	if err != nil {
		return nil, fmt.Errorf("load the shipped catalogue: %w", err)
	}
	return NewTreeReconciler(db, CatalogueFrom(cat)), nil
}

// ReconcileAll reconciles every live project, one transaction each, in a stable
// order. It stops at the first project whose tree it cannot prove: the projects
// already reconciled stay committed (the run is idempotent), and the caller is
// expected to refuse to serve.
func (r *TreeReconciler) ReconcileAll(ctx context.Context) (*TreeReconcileReport, error) {
	if err := r.requireHierarchySchema(ctx); err != nil {
		return nil, err
	}
	var ids []string
	if err := r.db.NewRaw(`
		SELECT id::text
		FROM kb.projects
		WHERE deleted_at IS NULL
		ORDER BY created_at, id
	`).Scan(ctx, &ids); err != nil {
		return nil, fmt.Errorf("list projects for ancestry reconciliation: %w", err)
	}
	report := &TreeReconcileReport{}
	for _, id := range ids {
		res, err := r.reconcileOne(ctx, id)
		if err != nil {
			return report, err
		}
		report.Projects = append(report.Projects, res)
	}
	return report, nil
}

// ReconcileProject reconciles one project. It is the command-mode entry point;
// running it twice changes nothing the second time.
func (r *TreeReconciler) ReconcileProject(ctx context.Context, projectID string) (*TreeReconcileResult, error) {
	if err := r.requireHierarchySchema(ctx); err != nil {
		return nil, err
	}
	return r.reconcileOne(ctx, projectID)
}

// CheckProject reports a project's tree violations without writing anything.
// It is the read-only half of the assertion, for the recurring integrity report.
func (r *TreeReconciler) CheckProject(ctx context.Context, projectID string) ([]TreeViolation, error) {
	if err := r.requireHierarchySchema(ctx); err != nil {
		return nil, err
	}
	rows, err := loadLiveTreeRows(ctx, r.db, projectID)
	if err != nil {
		return nil, err
	}
	return checkTree(rows), nil
}

func (r *TreeReconciler) reconcileOne(ctx context.Context, projectID string) (*TreeReconcileResult, error) {
	result := &TreeReconcileResult{ProjectID: projectID}
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.NewRaw(`SELECT pg_advisory_xact_lock(hashtext(?))`, projectID).Exec(ctx); err != nil {
			return fmt.Errorf("take the ancestry advisory lock for project %s: %w", projectID, err)
		}
		if err := r.reconcileTx(ctx, tx, projectID, result); err != nil {
			return err
		}
		// The assertion runs on the tree this transaction just wrote, in the
		// same transaction: a violation rolls the backfill back, so nothing can
		// read a half-reconciled tree.
		rows, err := loadLiveTreeRows(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if violations := checkTree(rows); len(violations) > 0 {
			return &TreeIntegrityError{ProjectID: projectID, Violations: violations}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(result.Projected)
	sort.Strings(result.DefinitionsMerged)
	return result, nil
}

func (r *TreeReconciler) reconcileTx(ctx context.Context, tx bun.Tx, projectID string, result *TreeReconcileResult) error {
	rows, err := loadLiveTreeRows(ctx, tx, projectID)
	if err != nil {
		return err
	}
	// folded name -> the spelling the project actually uses. A parent is written
	// as a live spelling, never as the catalogue's, so the tree resolves: a row
	// spelled `person` is the only `Person` this project has, and loading `Person`
	// beside it is what the unique index forbids.
	live := make(map[string]string, len(rows))
	for _, row := range rows {
		live[row.Folded] = row.TypeName
	}

	for i := range rows {
		row := &rows[i]
		if row.parent() != "" {
			continue // an already-set parent is untouched (idempotence)
		}
		if row.TypeName == catalog.RootTypeName {
			if err := r.mergeRootDefinition(ctx, tx, row, result); err != nil {
				return err
			}
			continue
		}
		parent := catalog.RootTypeName
		if ct, ok := r.byFolded[row.Folded]; ok {
			parent, err = r.resolveAncestor(ctx, tx, projectID, ct.parent, live, 0, result)
			if err != nil {
				return err
			}
			if parent == "" {
				// A catalogue type with no parent that is not spelled Thing: the
				// catalogue has exactly one root, so this is only reachable for a
				// case variant of it, which adopts under the reserved root.
				parent = catalog.RootTypeName
			}
		}
		if err := setParent(ctx, tx, row.ID, parent); err != nil {
			return err
		}
		result.ParentsSet++
	}
	return r.liftPolicy(ctx, tx, projectID, result)
}

// resolveAncestor returns the live spelling that stands for name, projecting the
// catalogue chain above it when the project has no row. `Thing` is returned
// without a row: it is the implicit reserved root (design D3).
func (r *TreeReconciler) resolveAncestor(
	ctx context.Context,
	tx bun.Tx,
	projectID, name string,
	live map[string]string,
	depth int,
	result *TreeReconcileResult,
) (string, error) {
	if name == "" {
		return "", nil
	}
	if name == catalog.RootTypeName {
		return catalog.RootTypeName, nil
	}
	if depth > schemas.MaxTypeTreeDepth {
		return "", fmt.Errorf("catalogue parent chain for %q is deeper than %d; the shipped catalogue is not a tree", name, schemas.MaxTypeTreeDepth)
	}
	folded := strings.ToLower(name)
	if spelling, ok := live[folded]; ok {
		return spelling, nil
	}
	ct, ok := r.byFolded[folded]
	if !ok {
		// Not a catalogue type and not installed: the assertion refuses the
		// dangling edge rather than inventing a row for it.
		return "", nil
	}
	if len(ct.definition) == 0 {
		return "", fmt.Errorf("the shipped catalogue has no definition for %q, so its projection cannot be written", ct.spelling)
	}
	parent, err := r.resolveAncestor(ctx, tx, projectID, ct.parent, live, depth+1, result)
	if err != nil {
		return "", err
	}
	if parent == "" {
		parent = catalog.RootTypeName
	}
	if _, err := tx.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
		VALUES (?, ?, 'catalog', 1, ?, ?, true, true)
	`, projectID, ct.spelling, string(ct.definition), parent).Exec(ctx); err != nil {
		return "", fmt.Errorf("project catalogue ancestor %q: %w", ct.spelling, err)
	}
	live[folded] = ct.spelling
	result.Projected = append(result.Projected, ct.spelling)
	return ct.spelling, nil
}

// setParent fills an unset parent, advancing the row's version so the trigger
// records the new effective property set instead of overwriting the snapshot the
// row already had at that version (the parent edge is in the snapshot condition).
func setParent(ctx context.Context, tx bun.Tx, id, parent string) error {
	if _, err := tx.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET parent_type = ?, schema_version = schema_version + 1, updated_at = now()
		WHERE id = ? AND superseded_at IS NULL AND (parent_type IS NULL OR parent_type = '')
	`, parent, id).Exec(ctx); err != nil {
		return fmt.Errorf("set parent of registry row %s to %q: %w", id, parent, err)
	}
	return nil
}

// mergeRootDefinition folds the catalogue's Thing definition into a project row
// spelled Thing. It writes only when the merge adds something, so a second run
// leaves the row (and its version) alone.
func (r *TreeReconciler) mergeRootDefinition(ctx context.Context, tx bun.Tx, row *treeRow, result *TreeReconcileResult) error {
	ct, ok := r.byFolded[strings.ToLower(catalog.RootTypeName)]
	if !ok || len(ct.definition) == 0 {
		return fmt.Errorf("the shipped catalogue has no %q definition to merge", catalog.RootTypeName)
	}
	merged, added, newlyRequired, err := mergeDefinitions(row.JSONSchema, ct.definition, row.TypeName, ct.spelling)
	if err != nil {
		return fmt.Errorf("merge the catalogue %s definition into %q: %w", catalog.RootTypeName, row.TypeName, err)
	}
	if len(added) == 0 && len(newlyRequired) == 0 {
		return nil
	}
	if _, err := tx.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET json_schema = ?, schema_version = schema_version + 1, updated_at = now()
		WHERE id = ? AND superseded_at IS NULL
	`, string(merged), row.ID).Exec(ctx); err != nil {
		return fmt.Errorf("merge the catalogue %s definition into %q: %w", catalog.RootTypeName, row.TypeName, err)
	}
	result.DefinitionsMerged = append(result.DefinitionsMerged, row.TypeName)
	return nil
}

// liftPolicy performs the one-time discovery.max_total_types lift (task 2.7).
// Only a stored value of exactly the old default moves; anything else is a
// deliberate setting and is left alone. The project row is locked so a concurrent
// policy write cannot lose the lift.
func (r *TreeReconciler) liftPolicy(ctx context.Context, tx bun.Tx, projectID string, result *TreeReconcileResult) error {
	var stored struct {
		Mode   string          `bun:"pipeline_mode"`
		Policy json.RawMessage `bun:"pipeline_policy"`
	}
	if err := tx.NewRaw(`
		SELECT pipeline_mode, pipeline_policy
		FROM kb.projects
		WHERE id = ?
		FOR UPDATE
	`, projectID).Scan(ctx, &stored); err != nil {
		return fmt.Errorf("read the stored pipeline policy: %w", err)
	}
	if len(stored.Policy) == 0 {
		return nil // no stored policy: the project already reads the raised default
	}
	policy, err := pipeline.Parse(stored.Policy)
	if err != nil {
		// A stored policy that no longer parses is a data defect the policy
		// endpoint already fails on. Refusing to start the whole server for it
		// would trade a broken settings page for an outage, so the tree is still
		// reconciled and proved and the policy is reported as left alone.
		result.PolicyLiftError = err.Error()
		return nil
	}
	if policy.Discovery.MaxTotalTypes != legacyMaxTotalTypes {
		return nil
	}
	policy.Discovery.MaxTotalTypes = raisedMaxTotalTypes
	if _, err := tx.NewRaw(`
		UPDATE kb.projects
		SET pipeline_policy = ?, updated_at = now()
		WHERE id = ?
	`, string(policy.Marshal()), projectID).Exec(ctx); err != nil {
		return fmt.Errorf("lift discovery.max_total_types: %w", err)
	}
	result.PolicyLifted = true
	return nil
}

// requireHierarchySchema turns "migration 00330 has not been applied" into an
// error that names the remedy instead of a bare undefined-column failure.
func (r *TreeReconciler) requireHierarchySchema(ctx context.Context) error {
	var present bool
	if err := r.db.NewRaw(`
		SELECT EXISTS (
			SELECT 1
			FROM information_schema.columns
			WHERE table_schema = 'kb'
			  AND table_name = 'project_object_schema_registry'
			  AND column_name = 'parent_type'
		)
	`).Scan(ctx, &present); err != nil {
		return fmt.Errorf("check the type-registry schema: %w", err)
	}
	if !present {
		return errors.New("kb.project_object_schema_registry has no parent_type column: apply migration 00330 before the ancestry reconciliation")
	}
	return nil
}

// treeRow is the live-registry subset the reconciliation reads.
type treeRow struct {
	ID            string          `bun:"id"`
	TypeName      string          `bun:"type_name"`
	Folded        string          `bun:"folded"`
	ParentType    *string         `bun:"parent_type"`
	Projected     bool            `bun:"projected"`
	JSONSchema    json.RawMessage `bun:"json_schema"`
	SchemaVersion int             `bun:"schema_version"`
}

func (r treeRow) parent() string {
	if r.ParentType == nil {
		return ""
	}
	return strings.TrimSpace(*r.ParentType)
}

func loadLiveTreeRows(ctx context.Context, q bun.IDB, projectID string) ([]treeRow, error) {
	var rows []treeRow
	if err := q.NewRaw(`
		SELECT id, type_name, lower(type_name) AS folded, parent_type, projected,
		       json_schema, schema_version
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
		ORDER BY created_at, id
	`, projectID).Scan(ctx, &rows); err != nil {
		return nil, fmt.Errorf("read live object-type rows: %w", err)
	}
	return rows, nil
}

// checkTree reports every way the live rows fail to be a tree: more than one
// root, a `Thing` row that declares a parent, a parent that resolves nowhere, and
// a cycle. It is pure over the rows so the reconciliation's assertion and the
// read-only integrity report cannot disagree.
func checkTree(rows []treeRow) []TreeViolation {
	parentOf := make(map[string]string, len(rows))
	live := make(map[string]string, len(rows))
	for _, row := range rows {
		parentOf[row.Folded] = row.parent()
		live[row.Folded] = row.TypeName
	}
	foldedRoot := strings.ToLower(catalog.RootTypeName)

	var out []TreeViolation
	var roots []treeRow
	for _, row := range rows {
		if row.parent() == "" {
			roots = append(roots, row)
		}
	}
	if len(roots) > 1 {
		names := make([]string, 0, len(roots))
		for _, row := range roots {
			names = append(names, row.TypeName)
		}
		sort.Strings(names)
		for _, row := range roots {
			out = append(out, TreeViolation{
				Kind: TreeViolationSecondRoot,
				Type: row.TypeName,
				Detail: fmt.Sprintf("%q has no parent, but the project has %d live roots (%s) and only one of them may be %q",
					row.TypeName, len(roots), strings.Join(names, ", "), catalog.RootTypeName),
			})
		}
	}
	for _, row := range rows {
		if row.Folded == foldedRoot && row.parent() != "" {
			out = append(out, TreeViolation{
				Kind:   TreeViolationRootParented,
				Type:   row.TypeName,
				Parent: row.parent(),
				Detail: fmt.Sprintf("%q declares parent %q, but the row spelled %q is the reserved root and must have no parent",
					row.TypeName, row.parent(), catalog.RootTypeName),
			})
		}
	}
	for _, row := range rows {
		parent := row.parent()
		if parent == "" || parent == catalog.RootTypeName {
			continue
		}
		if _, ok := live[strings.ToLower(parent)]; !ok {
			out = append(out, TreeViolation{
				Kind:   TreeViolationDanglingParent,
				Type:   row.TypeName,
				Parent: parent,
				Detail: fmt.Sprintf("%q declares parent %q, which is neither a live type in this project nor the reserved root %q",
					row.TypeName, parent, catalog.RootTypeName),
			})
		}
	}
	for _, row := range rows {
		seen := map[string]bool{row.Folded: true}
		parent := row.parent()
		for steps := 0; parent != "" && parent != catalog.RootTypeName; steps++ {
			if steps >= schemas.MaxTypeTreeDepth {
				out = append(out, TreeViolation{
					Kind:   TreeViolationCycle,
					Type:   row.TypeName,
					Parent: parent,
					Detail: fmt.Sprintf("%q has a parent chain longer than %d, which can only be a cycle", row.TypeName, schemas.MaxTypeTreeDepth),
				})
				break
			}
			folded := strings.ToLower(parent)
			next, ok := live[folded]
			if !ok {
				break // dangling, reported above
			}
			if seen[folded] {
				out = append(out, TreeViolation{
					Kind:   TreeViolationCycle,
					Type:   row.TypeName,
					Parent: parent,
					Detail: fmt.Sprintf("%q is in a parent cycle through %q", row.TypeName, next),
				})
				break
			}
			seen[folded] = true
			parent = parentOf[folded]
		}
	}
	return out
}

// RegisterTreeReconcile runs the reconciliation while the fx app is being
// constructed, not from an OnStart hook (design D8: the server does not begin
// serving until every project's reconciliation has committed).
//
// The ordering is the reason. `server.Module` is registered before
// `schemaregistry.Module` in cmd/server/main.go, and its OnStart hook starts
// listening immediately, so an OnStart hook here would leave a window in which
// the server answers requests over a project whose tree has not been proved. fx
// runs every Invoke before any lifecycle hook, so this pass commits — or refuses
// — before a listener exists. It is idempotent, so an ordinary boot on a
// reconciled database writes nothing.
func RegisterTreeReconcile(db bun.IDB, log *slog.Logger) error {
	log = log.With(logger.Scope("schemaregistry.tree_reconcile"))
	reconciler, err := NewShippedTreeReconciler(db)
	if err != nil {
		return err
	}
	report, err := reconciler.ReconcileAll(context.Background())
	if err != nil {
		return fmt.Errorf("object-type ancestry reconciliation: %w", err)
	}
	log.Info("object-type ancestry reconciliation complete",
		"projects", len(report.Projects),
		"changed", report.Changed(),
		"parents_set", report.ParentsSet(),
		"projected", report.ProjectedCount(),
		"policies_lifted", report.PoliciesLifted(),
	)
	for _, project := range report.Projects {
		if project.PolicyLiftError != "" {
			log.Warn("stored pipeline policy was left alone by the max_total_types lift",
				"project", project.ProjectID, "error", project.PolicyLiftError)
		}
	}
	return nil
}
