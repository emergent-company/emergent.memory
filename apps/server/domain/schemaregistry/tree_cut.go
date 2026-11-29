package schemaregistry

// Targeted edge repair for the startup assertion (design D8, issue #1331).
//
// The startup pass refuses to build the server when a project's tree cannot be
// proved (ReconcileAll returns TreeIntegrityError, which RegisterTreeReconcile
// propagates out of an fx Invoke). That decision stands: a tree the database
// cannot prove is not a state a request may read, and every write path validates
// the edge it writes, so the remaining source of a violation is state written
// before that gate existed — a pre-#1318 install, a hand SQL repair, a migration
// that moved rows.
//
// What does not stand is the remedy. The reconciliation leaves an already-set
// parent untouched, so it cannot break a cycle, and the documented repair used to
// be hand SQL. CutParent is that repair as an operation: the operator names the
// type whose edge to cut, it is reparented to the reserved root, and the cut is
// reported. One tenant's pre-existing state is then repairable without weakening
// the assertion for every tenant.

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemas"
)

// TreeCutResult reports one targeted parent-edge cut and the state of the tree
// immediately after it.
type TreeCutResult struct {
	ProjectID string
	// Type is the live spelling of the row whose edge was cut.
	Type string
	// FromParent is the parent the row declared before the cut.
	FromParent string
	// ToParent is the parent the row holds after the cut: the reserved root.
	ToParent string
	// Changed reports whether the cut wrote. Cutting an edge that already names
	// the reserved root is a no-op, so an operator can re-run the command safely.
	Changed bool
	// Remaining holds the violations the tree still has after the cut, read in
	// the same transaction. Cutting an edge that is not part of a cycle leaves
	// the cycle in place; this records it so the command can report it instead
	// of implying the tree is now provable.
	Remaining []TreeViolation
}

// CutParent reparents one live type to the reserved root, cutting the parent edge
// it declares.
//
// The edge is matched by the type's name, case-insensitively, exactly as the tree
// resolver matches a parent: the live row's spelling wins, and only the exact
// spelling of the reserved root is the root itself (a row spelled THING is a
// project type and may be cut). Cutting the root, a type with no parent, and a
// type that does not exist are refused; cutting an edge that already names the
// root is reported as unchanged.
//
// The cut runs in its own transaction under schemas.LockTypeTree, the per-project
// type-tree key the reconciliation and every registry write take, so it cannot
// interleave with a pass or a write, and it is
// committed before the caller reconciles: an operator's explicit action is not
// rolled back by a later refusal. The caller is expected to run ReconcileProject
// afterwards, which backfills anything the cut left unset and proves the tree.
func (r *TreeReconciler) CutParent(ctx context.Context, projectID, typeName string) (*TreeCutResult, error) {
	if err := r.requireHierarchySchema(ctx); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(typeName)
	if name == "" {
		return nil, fmt.Errorf("cut needs a type name")
	}
	result := &TreeCutResult{ProjectID: projectID, ToParent: catalog.RootTypeName}
	err := r.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// The project's type-tree key has one spelling, schemas.LockTypeTree:
		// an inline copy is how a lock stops being the same lock (#1345).
		if err := schemas.LockTypeTree(ctx, tx, projectID); err != nil {
			return err
		}
		rows, err := loadLiveTreeRows(ctx, tx, projectID)
		if err != nil {
			return err
		}
		if name == catalog.RootTypeName {
			// The reserved root is implicit and has no parent edge. A row spelled
			// Thing is the root; a name that only folds to it (THING) is a project
			// type below, so it is not captured here.
			return fmt.Errorf("the reserved root %q has no parent edge to cut", catalog.RootTypeName)
		}
		spelling := ""
		for _, row := range rows {
			if row.Folded == strings.ToLower(name) {
				spelling = row.TypeName
				break
			}
		}
		if spelling == "" {
			return fmt.Errorf("no live object type named %q in project %s", name, projectID)
		}
		if spelling == catalog.RootTypeName {
			// Only reachable when the input is a case variant of the root and the
			// project holds a row spelled Thing: that row is the root itself.
			return fmt.Errorf("the reserved root %q has no parent edge to cut", catalog.RootTypeName)
		}
		var row *treeRow
		for i := range rows {
			if rows[i].Folded == strings.ToLower(spelling) {
				row = &rows[i]
				break
			}
		}
		if row == nil {
			// Unreachable: spelling came from rows. Kept so a future edit cannot
			// turn the lookup above into a nil dereference.
			return fmt.Errorf("no live object type named %q in project %s", name, projectID)
		}
		result.Type = row.TypeName
		result.FromParent = row.rawParent()
		if row.parent() == "" {
			return fmt.Errorf("%q declares no parent, so there is no parent edge to cut", row.TypeName)
		}
		if row.rawParent() != catalog.RootTypeName {
			changed, err := rewriteParent(ctx, tx, row.ID, row.rawParent(), catalog.RootTypeName)
			if err != nil {
				return err
			}
			if !changed {
				// The guard matches the value that was read; zero rows means a
				// concurrent writer changed the edge, so this cut did not happen.
				return fmt.Errorf("the parent of %q changed while the cut was planned; re-run the check and cut again", row.TypeName)
			}
			result.Changed = true
		}
		after, err := loadLiveTreeRows(ctx, tx, projectID)
		if err != nil {
			return err
		}
		result.Remaining = checkTree(after)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sortViolations(result.Remaining)
	return result, nil
}

// sortViolations orders a violation list so two runs print the same report.
func sortViolations(violations []TreeViolation) {
	if len(violations) < 2 {
		return
	}
	sort.Slice(violations, func(i, j int) bool {
		a, b := violations[i], violations[j]
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		if a.Type != b.Type {
			return a.Type < b.Type
		}
		return a.Parent < b.Parent
	})
}
