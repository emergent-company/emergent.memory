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
//     until the reserved root (which has no row: it is implicit, design D3);
//   - a live row whose name is in the catalogue takes the catalogue parent, and
//     a row spelled exactly as the reserved root keeps a null parent and has the
//     catalogue's root definition merged into it additively;
//   - every other live non-root row is adopted by the reserved root;
//   - an already-set parent is untouched, so a second run changes nothing — with
//     two exceptions a tenant can create through the ordinary API: a parent that
//     names no live type (its row was deleted) is re-adopted by the root, and a
//     root row that declares one has it cleared. Both are reported, never silent;
//   - the last step asserts the tree: at most one live null-parent row and it is
//     the reserved root, every parent resolves in the project or is the root, and
//     no live row is in a cycle. A violation aborts the project's transaction,
//     names the offenders, and (at startup) stops the server from serving.
//
// Each project runs in its own transaction under schemas.LockTypeTree — the
// project's type-tree key, hashtext(project_id) — the same lock every registry
// write and the case-collision repair take, so two instances starting together
// cannot interleave. That function is the only place the key may be spelled; a
// second inline copy is how a lock stops being the same lock (#1345).
//
// The one-time policy lift also lives here (task 2.7): 40 was discovery's
// `max_total_types` default before the hierarchy landed and 200 replaced it, so a
// project that stored the old default 40 is lifted to 200. Any other stored value
// is a deliberate setting and is left alone. A stored 40 cannot be told apart from
// the old default — the row does not record whether it was written or inherited —
// so it is lifted; a project that wants 40 sets another cap. The budget itself
// counts only types beyond the shipped catalogue, so the lift no longer carries
// the argument that the catalogue outgrows the number (#1546).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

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
	// raisedMaxTotalTypes is the default that replaced 40, and the value the lift
	// writes. It is not sized against the shipped catalogue: the budget counts
	// only types beyond the catalogue, so catalogue growth cannot outgrow it.
	raisedMaxTotalTypes = 200
)

// TreeViolation is one finding the check reports: a reason a project's type tree
// is not provable (which refuses a reconciliation), or a definition the
// reconciliation could not apply (which it reports and skips).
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
	// TreeViolationRootDefinition: the root row's definition conflicts with the
	// shipped catalogue's, so the merge is reported and skipped. The tree itself
	// is still valid; this is a definition finding, not a refusal.
	TreeViolationRootDefinition = "root-definition-conflict"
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
	// AdoptedRoots lists the rows this run parented to the reserved root because
	// the project holds no catalogue entry to place them under. The names are
	// reported, not just counted: adopting a tenant-defined type under the root
	// changes its effective property set, and the design asks the run to say
	// which types it did that to.
	AdoptedRoots []string
	// ParentsRepaired counts parent edges this run had to rewrite because they
	// did not resolve: a parent whose row was deleted (the child is adopted by
	// the root), or a root row that declared one (cleared).
	ParentsRepaired int
	// RepairedParents names each repaired edge, one sentence each.
	RepairedParents []string
	// Projected lists the ancestors inserted from the catalogue.
	Projected []string
	// DefinitionsMerged lists rows that gained catalogue-declared properties
	// (a Thing row adopting the catalogue Thing definition).
	DefinitionsMerged []string
	// CaseMatches lists live rows whose spelling differs from the catalogue's
	// for the same folded name (`person` where the catalogue spells `Person`),
	// one sentence each. The migration cannot report these -- the catalogue is
	// embedded in Go, not in the database -- so the reconciliation, which can
	// read it, does. The row keeps its spelling and every object keeps its
	// type: the unique index is satisfied, and canonicalising a live name is an
	// operator decision, not something a startup pass may do.
	CaseMatches []string
	// RootMergeError is set when the catalogue root definition could not be
	// merged into the project's root row. It is reported and skipped, never
	// fatal: the tree is valid without it, and one project's definition must not
	// stop every project's server from starting.
	RootMergeError string
	// PolicyLifted reports that a stored discovery.max_total_types of 40 became
	// the current default, 200.
	PolicyLifted bool
	// PolicyLiftError is set when a stored policy could not be parsed. The tree
	// is still reconciled and proved; the policy is left as it was and reported.
	PolicyLiftError string
	// ReservedRootRowsRemoved lists the ids of live registry rows this run
	// deleted because they were the reserved root an install materialised
	// between #1433 and #1515 (task 2.14). The root is implicit (design D3), so
	// such a row is not a type and every reader that enumerates the registry must
	// stop seeing it.
	ReservedRootRowsRemoved []string
	// ReservedRootPacksRefreshed lists the ids of stored packs this run rewrote
	// so they stop declaring the reserved root. The declaration outlives the row
	// on every reader that takes pack JSON at face value — the extraction
	// allowlist parses assigned packs directly, and the pack editor's
	// full-definition read returns the stored declarations — so the row is never
	// removed without it. The set is not catalogue-scoped: `source = 'template'`
	// is the mark of every AssignPackWithTypes install, and no pack name is
	// checked, so a user-authored pack that declared the root is refreshed too.
	ReservedRootPacksRefreshed []string
}

// Changed reports whether the run wrote anything.
func (r *TreeReconcileResult) Changed() bool {
	return r != nil && (r.ParentsSet > 0 || r.ParentsRepaired > 0 || len(r.Projected) > 0 ||
		len(r.DefinitionsMerged) > 0 || r.PolicyLifted ||
		len(r.ReservedRootRowsRemoved) > 0 || len(r.ReservedRootPacksRefreshed) > 0)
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

// ParentsRepaired totals parent edges rewritten across projects.
func (r *TreeReconcileReport) ParentsRepaired() int {
	n := 0
	for _, p := range r.Projects {
		n += p.ParentsRepaired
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

// ReservedRootRowsRemoved totals the legacy reserved root registry rows deleted
// across projects (task 2.14).
func (r *TreeReconcileReport) ReservedRootRowsRemoved() int {
	n := 0
	for _, p := range r.Projects {
		n += len(p.ReservedRootRowsRemoved)
	}
	return n
}

// ReservedRootPacksRefreshed totals the stored packs rewritten to stop declaring
// the reserved root across projects (task 2.14).
func (r *TreeReconcileReport) ReservedRootPacksRefreshed() int {
	n := 0
	for _, p := range r.Projects {
		n += len(p.ReservedRootPacksRefreshed)
	}
	return n
}

// CaseMatchCount totals the live rows whose spelling differs from the
// catalogue's only in case across projects.
func (r *TreeReconcileReport) CaseMatchCount() int {
	n := 0
	for _, p := range r.Projects {
		n += len(p.CaseMatches)
	}
	return n
}

// AdoptedRootCount totals the rows adopted by the reserved root across projects.
func (r *TreeReconcileReport) AdoptedRootCount() int {
	n := 0
	for _, p := range r.Projects {
		n += len(p.AdoptedRoots)
	}
	return n
}

// TreeReconciler backfills the parent edge and proves each project's tree.
type TreeReconciler struct {
	db        bun.IDB
	catalogue Catalogue
	byFolded  map[string]catalogType
	// log is used by the pack writer the catalogue-root backfill refreshes a
	// stored pack through (task 2.14). The pass's own reporting goes through
	// TreeReconcileResult and the caller's logger, never through this one.
	log *slog.Logger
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
		log:       slog.Default(),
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
	catalogue, err := NewShippedCatalogue()
	if err != nil {
		return nil, err
	}
	return NewTreeReconciler(db, catalogue), nil
}

// ReconcileAll reconciles every live project, one transaction each, in a stable
// order. It stops at the first project whose tree it cannot prove: the projects
// already reconciled stay committed (the run is idempotent), and the caller is
// expected to refuse to serve.
//
// The refusal is the recorded decision (design D8) and is kept, because the write
// paths validate every new edge and a tree the database cannot prove is not a
// state a request may read. What the decision did not have is an operator repair
// for a violation that predates the write gate: the pass leaves an already-set
// parent untouched, so it cannot break a cycle. CutParent is that repair, reported
// and scoped to one named edge, so the refusal is survivable rather than a reason
// to hand-write SQL.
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

// CheckProject reports a project's findings without writing anything. It is the
// read-only half of the assertion, for the recurring integrity report: the tree
// violations that would refuse a reconciliation, plus the root definition the
// reconciliation could not apply (which is reported and skipped, not refused).
func (r *TreeReconciler) CheckProject(ctx context.Context, projectID string) ([]TreeViolation, error) {
	if err := r.requireHierarchySchema(ctx); err != nil {
		return nil, err
	}
	rows, err := loadLiveTreeRows(ctx, r.db, projectID)
	if err != nil {
		return nil, err
	}
	return append(checkTree(rows), r.definitionFindings(rows)...), nil
}

func (r *TreeReconciler) reconcileOne(ctx context.Context, projectID string) (*TreeReconcileResult, error) {
	result := &TreeReconcileResult{ProjectID: projectID}
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The project's type-tree key has one spelling, schemas.LockTypeTree:
		// an inline copy is how a lock stops being the same lock (#1345).
		if err := schemas.LockTypeTree(ctx, tx, projectID); err != nil {
			return err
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
	sort.Strings(result.AdoptedRoots)
	sort.Strings(result.CaseMatches)
	sort.Strings(result.RepairedParents)
	sort.Strings(result.ReservedRootRowsRemoved)
	sort.Strings(result.ReservedRootPacksRefreshed)
	return result, nil
}

func (r *TreeReconciler) reconcileTx(ctx context.Context, tx bun.Tx, projectID string, result *TreeReconcileResult) error {
	// Converge the synthetic root an install wrote before #1515 before the tree
	// is read (task 2.14). The row is not a type (design D3), so it must not be
	// validated, re-blessed with a definition merge or offered by any read of the
	// tree this pass proves. Doing it here — inside the project's transaction,
	// under the tree lock, before loadLiveTreeRows — is what makes the declared
	// pack, the removed row and the bumped generation one state.
	if err := r.backfillReservedRoot(ctx, tx, projectID, result); err != nil {
		return err
	}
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
		if match, ok := r.caseMatch(*row); ok {
			result.CaseMatches = append(result.CaseMatches, match)
		}
		declared := row.parent()
		if row.TypeName == catalog.RootTypeName {
			// The reserved root is implicit and has no parent. A root row that
			// declares one — a real name, or a value that is only whitespace,
			// which parent() trims away but storage still holds — is not a state
			// a request can produce today (no handler writes the edge), but
			// clearing it here means the one repair command can fix a tree it did
			// not create instead of refusing forever.
			if stored := row.rawParent(); stored != "" {
				changed, err := rewriteParent(ctx, tx, row.ID, stored, "")
				if err != nil {
					return err
				}
				if changed {
					result.ParentsRepaired++
					result.RepairedParents = append(result.RepairedParents,
						fmt.Sprintf("%s: declared parent %q on the reserved root, cleared", row.TypeName, stored))
				}
			}
			// A definition conflict is reported, never fatal: a single project's
			// root row must not stop every project's server from starting.
			if err := r.mergeRootDefinition(ctx, tx, row, result); err != nil {
				result.RootMergeError = err.Error()
			}
			continue
		}
		// A row that names itself as its parent is a cycle, and it cannot be left
		// to the "already-set parent is untouched" rule below: the assertion would
		// refuse the tree on every run, including -apply's. It is reachable as soon
		// as parent_type is writable from a request — a client sending `THING` for
		// a row spelled `THING` folds to itself. A parent naming the reserved root
		// exactly is excluded: that is a valid edge to the implicit root, not a
		// self-edge, and the root's own spelling is matched exactly (design D3).
		selfParent := declared != "" && declared != catalog.RootTypeName && strings.EqualFold(declared, row.TypeName)
		if declared != "" && !selfParent {
			if _, ok := liveType(live, declared); ok {
				continue // an already-set parent is untouched (idempotence)
			}
			// The parent names no live row: it was deleted through the ordinary
			// API, which does not check for children (task 3.6). A catalogue type
			// is re-projected rather than flattened — the catalogue still supplies
			// the ancestor and its definition, and flattening would change the
			// child's effective property set (D5, D6). A tenant-defined parent the
			// project deleted can only be adopted by the root; either way the
			// repair is reported, so it is not silent, and refusing would turn one
			// tenant's delete into a fleet-wide refusal to start.
			repairedTo, err := r.resolveAncestor(ctx, tx, projectID, declared, live, 0, result)
			if err != nil {
				return err
			}
			var message string
			switch repairedTo {
			case "":
				repairedTo = catalog.RootTypeName
				message = fmt.Sprintf("%s: parent %q has no live row and is not a catalogue type, adopted by the reserved root", row.TypeName, declared)
			case catalog.RootTypeName:
				// The name is the reserved root in another case: it is implicit
				// and never projected, so the edge is folded to its spelling.
				message = fmt.Sprintf("%s: parent %q is the reserved root in another case, folded to %q", row.TypeName, declared, repairedTo)
			default:
				message = fmt.Sprintf("%s: parent %q has no live row, re-projected from the catalogue", row.TypeName, declared)
			}
			changed, err := rewriteParent(ctx, tx, row.ID, row.rawParent(), repairedTo)
			if err != nil {
				return err
			}
			if changed {
				result.ParentsRepaired++
				result.RepairedParents = append(result.RepairedParents, message)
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
		// Reaching here means the row holds no parent it can keep: the value is
		// NULL/empty (fill it in), only whitespace (parent() trimmed it to nothing,
		// but setParent's guard does not match it), or the row named itself (the
		// cycle above). The last two are storage a fill-in silently skips — the row
		// stays unset, the pass reports success, and the assertion then refuses the
		// tree as a second root on every run — so they are rewritten from the value
		// actually stored and reported as repairs, like every other rewrite.
		if stored := row.rawParent(); stored != "" {
			changed, err := rewriteParent(ctx, tx, row.ID, stored, parent)
			if err != nil {
				return err
			}
			if changed {
				result.ParentsRepaired++
				message := fmt.Sprintf("%s: stored parent %q is only whitespace, set to %q", row.TypeName, stored, parent)
				if selfParent {
					message = fmt.Sprintf("%s: declared itself as its parent, set to %q", row.TypeName, parent)
				}
				result.RepairedParents = append(result.RepairedParents, message)
			}
			continue
		}
		changed, err := setParent(ctx, tx, row.ID, parent)
		if err != nil {
			return err
		}
		if changed {
			result.ParentsSet++
			if parent == catalog.RootTypeName {
				result.AdoptedRoots = append(result.AdoptedRoots, row.TypeName)
			}
		}
	}
	return r.liftPolicy(ctx, tx, projectID, result)
}

// caseMatch reports a live row whose spelling differs from the catalogue's for
// the same folded name (`person` beside catalogue `Person`), as the sentence an
// operator reads. It is not a failure and the row is never renamed: the unique
// index is satisfied and nothing is broken yet. Reporting it is the half the
// migration cannot do -- SQL cannot read the embedded catalogue, which lives in
// Go -- so the reconciliation, which can, is where the finding comes from
// (#1664).
func (r *TreeReconciler) caseMatch(row treeRow) (string, bool) {
	ct, ok := r.byFolded[row.Folded]
	if !ok || ct.spelling == row.TypeName {
		return "", false
	}
	return fmt.Sprintf("%s: stored spelling differs from catalogue %q only in case; left unchanged",
		row.TypeName, ct.spelling), true
}

// liveType resolves name to the spelling the project uses for it. A name is
// compared case-insensitively because the unique index on lower(type_name) makes
// one live row the answer for a spelling; the reserved root resolves without a
// row (design D3). The root itself is matched exactly, as it is everywhere in
// the model: a row spelled in another case is a project type adopted by the
// root, not the root.
func liveType(live map[string]string, name string) (string, bool) {
	if name == catalog.RootTypeName {
		return name, true
	}
	spelling, ok := live[strings.ToLower(name)]
	return spelling, ok
}

// resolveAncestor returns the live spelling that stands for name, projecting the
// catalogue chain above it when the project has no row. The reserved root is
// returned without a row: it is implicit (design D3), and that holds for a name
// that only folds to it — projecting the catalogue's root entry would write a row
// spelled Thing whose own parent is Thing, a self-parented root the assertion
// refuses and -apply could not clear.
func (r *TreeReconciler) resolveAncestor(
	ctx context.Context,
	q bun.IDB,
	projectID, name string,
	live map[string]string,
	depth int,
	result *TreeReconcileResult,
) (string, error) {
	if name == "" {
		return "", nil
	}
	// One rule for what a name stands for, shared with the write validator
	// (schemas.ResolveTypeName): a live row's spelling wins, a case variant of the
	// reserved root is the root, and otherwise the catalogue's spelling is projected
	// with the chain above it (D5).
	folded := strings.ToLower(name)
	spelling, ok := schemas.ResolveTypeName(name, live, r.catalogue.Spelling)
	if !ok {
		// Not a catalogue type and not installed: the assertion refuses the
		// dangling edge rather than inventing a row for it.
		return "", nil
	}
	if spelling == catalog.RootTypeName {
		// The root is implicit, so no row is projected for it (design D3).
		return catalog.RootTypeName, nil
	}
	if _, installed := live[folded]; installed {
		return spelling, nil
	}
	if depth > schemas.MaxTypeTreeDepth {
		return "", fmt.Errorf("catalogue parent chain for %q is deeper than %d; the shipped catalogue is not a tree", name, schemas.MaxTypeTreeDepth)
	}
	ct, ok := r.byFolded[strings.ToLower(spelling)]
	if !ok {
		return "", nil
	}
	if len(ct.definition) == 0 {
		return "", fmt.Errorf("the shipped catalogue has no definition for %q, so its projection cannot be written", ct.spelling)
	}
	parent, err := r.resolveAncestor(ctx, q, projectID, ct.parent, live, depth+1, result)
	if err != nil {
		return "", err
	}
	if parent == "" {
		parent = catalog.RootTypeName
	}
	if _, err := q.NewRaw(`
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
// It reports whether it wrote, so a run that only races another brings no false
// count.
func setParent(ctx context.Context, tx bun.Tx, id, parent string) (bool, error) {
	res, err := tx.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET parent_type = ?, schema_version = schema_version + 1, updated_at = now()
		WHERE id = ? AND superseded_at IS NULL AND (parent_type IS NULL OR parent_type = '')
	`, parent, id).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("set parent of registry row %s to %q: %w", id, parent, err)
	}
	written, _ := res.RowsAffected()
	return written > 0, nil
}

// rewriteParent replaces a parent that is already set, guarded on the value it
// replaces so a concurrent writer is never overwritten. An empty to clears the
// edge (the reserved root has none). This is repair, not backfill: it is used
// only for an edge that no longer resolves, or on the root itself.
func rewriteParent(ctx context.Context, tx bun.Tx, id, from, to string) (bool, error) {
	var value any // nil writes NULL
	if to != "" {
		value = to
	}
	res, err := tx.NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET parent_type = ?, schema_version = schema_version + 1, updated_at = now()
		WHERE id = ? AND superseded_at IS NULL AND parent_type = ?
	`, value, id, from).Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("rewrite the parent of registry row %s from %q to %q: %w", id, from, to, err)
	}
	written, _ := res.RowsAffected()
	return written > 0, nil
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

// parent returns the parent a row declares, trimmed. Empty means it declares none
// (a NULL, or a whitespace-only value a legacy writer left).
func (r treeRow) parent() string {
	if r.ParentType == nil {
		return ""
	}
	return strings.TrimSpace(*r.ParentType)
}

// rawParent returns the stored value exactly as written, untrimmed. A guarded
// rewrite must match that value: parent() trims, so a guard built from it would
// silently write nothing for a row stored with surrounding space, leaving the
// edge it was repairing in place — and the boot refusal with it.
func (r treeRow) rawParent() string {
	if r.ParentType == nil {
		return ""
	}
	return *r.ParentType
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

// definitionFindings reports a root row whose definition the catalogue merge
// cannot reconcile. The reconciliation skips such a merge instead of refusing —
// one project's definition must not stop every project's server from starting —
// so the report is the only place an operator learns it was skipped.
func (r *TreeReconciler) definitionFindings(rows []treeRow) []TreeViolation {
	ct, ok := r.byFolded[strings.ToLower(catalog.RootTypeName)]
	if !ok || len(ct.definition) == 0 {
		return nil
	}
	for _, row := range rows {
		if row.TypeName != catalog.RootTypeName {
			continue
		}
		if _, _, _, err := mergeDefinitions(row.JSONSchema, ct.definition, row.TypeName, ct.spelling); err != nil {
			return []TreeViolation{{
				Kind:   TreeViolationRootDefinition,
				Type:   row.TypeName,
				Detail: fmt.Sprintf("%q declares a definition the catalogue root cannot be merged into, so it is left unchanged: %v", row.TypeName, err),
			}}
		}
	}
	return nil
}

// checkTree reports every way the live rows fail to be a tree: more than one
// root, a root row that declares a parent, a parent that resolves nowhere, and a
// cycle. It is pure over the rows so the reconciliation's assertion and the
// read-only integrity report cannot disagree.
//
// The reserved root is matched by its exact spelling, as it is in the resolver
// and in the pass itself: a row spelled in another case is a project type adopted
// by the root (design D3/D8), not a second root, so it is allowed a parent and is
// the one row the pass gives the root as its parent.
func checkTree(rows []treeRow) []TreeViolation {
	parentOf := make(map[string]string, len(rows))
	live := make(map[string]string, len(rows))
	for _, row := range rows {
		parentOf[row.Folded] = row.parent()
		live[row.Folded] = row.TypeName
	}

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
		if row.TypeName == catalog.RootTypeName && row.parent() != "" {
			out = append(out, TreeViolation{
				Kind:   TreeViolationRootParented,
				Type:   row.TypeName,
				Parent: row.parent(),
				Detail: fmt.Sprintf("%q declares parent %q, but it is the reserved root and must have no parent",
					row.TypeName, row.parent()),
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

// startupReconcileTimeout bounds the whole startup pass. pgx has its own connect
// and statement timeouts, but pg_advisory_xact_lock waits indefinitely for a
// competing instance, and fx's StartTimeout does not cover an Invoke — so without
// a deadline a lock held by a stuck process would hold construction open forever.
const startupReconcileTimeout = 10 * time.Minute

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
func RegisterTreeReconcile(db bun.IDB, catalogue Catalogue, log *slog.Logger) error {
	log = log.With(logger.Scope("schemaregistry.tree_reconcile"))
	reconciler := NewTreeReconciler(db, catalogue)
	reconciler.log = log
	ctx, cancel := context.WithTimeout(context.Background(), startupReconcileTimeout)
	defer cancel()
	report, err := reconciler.ReconcileAll(ctx)
	if err != nil {
		// Name the remedy. The pass cannot repair an edge it did not create (an
		// already-set parent is untouched), so a pre-existing cycle would
		// otherwise read as "fix it in SQL" — and CutParent is exactly that fix.
		return fmt.Errorf("object-type ancestry reconciliation: %w; "+
			"inspect with `emergent-type-tree -all-projects`, then cut the offending edge with "+
			"`emergent-type-tree -project <uuid> -apply -cut <type>`", err)
	}
	log.Info("object-type ancestry reconciliation complete",
		"projects", len(report.Projects),
		"changed", report.Changed(),
		"parents_set", report.ParentsSet(),
		"parents_repaired", report.ParentsRepaired(),
		"projected", report.ProjectedCount(),
		"policies_lifted", report.PoliciesLifted(),
		"reserved_root_rows_removed", report.ReservedRootRowsRemoved(),
		"reserved_root_packs_refreshed", report.ReservedRootPacksRefreshed(),
		"adopted_roots", report.AdoptedRootCount(),
		"case_matches", report.CaseMatchCount(),
	)
	for _, project := range report.Projects {
		// A case-only spelling difference is reported by name on every boot: it
		// is the one finding the migration could not raise, and it stays true
		// until an operator decides to canonicalise the spelling.
		if len(project.AdoptedRoots) > 0 {
			log.Info("object types adopted by the reserved root",
				"project", project.ProjectID, "types", project.AdoptedRoots)
		}
		for _, match := range project.CaseMatches {
			log.Info("object-type spelling differs from the catalogue only in case; left unchanged",
				"project", project.ProjectID, "finding", match)
		}
		if project.PolicyLifted {
			log.Info("lifted the legacy discovery.max_total_types default",
				"project", project.ProjectID, "from", legacyMaxTotalTypes, "to", raisedMaxTotalTypes)
		}
		// The backfill changed the project's type set, so the ids are logged by
		// name: an operator reading the boot log can tell which project
		// converged and which pack was rewritten, without a query.
		if len(project.ReservedRootRowsRemoved) > 0 || len(project.ReservedRootPacksRefreshed) > 0 {
			log.Info("converged the legacy reserved root state",
				"project", project.ProjectID,
				"rows_removed", project.ReservedRootRowsRemoved,
				"packs_refreshed", project.ReservedRootPacksRefreshed)
		}
		if project.PolicyLiftError != "" {
			log.Warn("stored pipeline policy was left alone by the max_total_types lift",
				"project", project.ProjectID, "error", project.PolicyLiftError)
		}
		if project.RootMergeError != "" {
			log.Warn("catalogue root definition could not be merged into the project's root type; left unchanged",
				"project", project.ProjectID, "error", project.RootMergeError)
		}
		for _, repair := range project.RepairedParents {
			log.Warn("repaired a parent edge that did not resolve", "project", project.ProjectID, "repair", repair)
		}
	}
	return nil
}
