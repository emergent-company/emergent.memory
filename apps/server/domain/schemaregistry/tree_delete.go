package schemaregistry

// The delete side of the object-type tree (design D10, plan task 3.6).
//
// Deleting a type is the one write that can break the tree for rows the request
// did not mention: every child keeps its stored parent edge, and that edge now
// names a type no live row holds. The next reconciliation would then repair the
// orphans — re-projecting a catalogue ancestor or adopting them under the root —
// which silently changes the children's effective property set. So a delete is
// refused while the type still has live children.
//
// "Child" is answered by schemas.ResolveTypeName over the project's live rows,
// not by comparing parent_type text: a stored edge is a spelling, and the write
// path stores the spelling the registry holds, while the registry's uniqueness
// folds case and the resolver's identity does not (design D8). A child stored
// under "creativework" is therefore a child of the live row spelled
// "CreativeWork", and refusing the delete is what stops an edge that resolves
// today from becoming one that resolves nowhere tomorrow.

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// deleteBlockerLimit bounds how many child names a refusal spells out. The whole
// set is always counted, so the message stays actionable without turning a
// project with a hundred children into a hundred-name error body.
const deleteBlockerLimit = 10

// liveChildrenOf returns the live types whose parent edge resolves to target.
//
// It takes every live row of the project (never a retired one: `superseded_at IS
// NULL` is the definition of a live type) and the folded-name → live-spelling map
// the resolver walks, and returns the children's stored spellings sorted, so the
// message and the tests are deterministic.
//
// The rule is the resolver's own: a declared edge resolves through
// schemas.ResolveTypeName, and a row that declares none is a child of the reserved
// root (design D3). So an unparented row blocks deleting a *materialized* root row
// — the one case where the root has a row with history to lose — and blocks
// nothing else. Two other shapes are deliberately not children:
//
//   - an edge that resolves to another live type: that child is unaffected by
//     this delete;
//   - an edge that resolves nowhere: a dangling parent is the reconciliation's
//     finding, not a reason to keep the row it names (the type is already gone).
//
// The target itself is skipped: a self-parenting row is a broken tree the
// reconciliation reports, and it must not make its own delete impossible.
func liveChildrenOf(target treeRow, liveRows []treeRow, live, catalogue map[string]string) []string {
	children := make([]string, 0, 4)
	for _, row := range liveRows {
		if row.ID == target.ID {
			continue
		}
		parent := row.parent()
		if parent == "" {
			// An unparented row reads as a child of the reserved root, so the only
			// delete it can block is one of a root row the project materialized.
			if target.TypeName == schemas.RootTypeName {
				children = append(children, row.TypeName)
			}
			continue
		}
		resolved, ok := schemas.ResolveTypeName(parent, live, catalogue)
		if !ok || resolved != target.TypeName {
			continue
		}
		children = append(children, row.TypeName)
	}
	sort.Strings(children)
	return children
}

// deleteRefusal is the state-conflict error a delete returns when the type still
// has live children. It is a 409, not a 400: the request is well formed and
// names a type that exists — the registry's state is what refuses it, the same
// way a case-insensitive duplicate name is a conflict on create (design D4).
func deleteRefusal(typeName string, children []string) error {
	return childrenRefusal("delete", typeName, children)
}

// retireRefusal is the same refusal for retirement. Retiring a parent would
// leave its children's edges naming an archived spelling no live type resolves,
// so retirement is refused for exactly the reason deletion is.
func retireRefusal(typeName string, children []string) error {
	return childrenRefusal("retire", typeName, children)
}

// childrenRefusal renders the 409 both leaf-removal paths share, naming the
// blocking children in a deterministic order.
func childrenRefusal(action, typeName string, children []string) error {
	named := children
	if len(named) > deleteBlockerLimit {
		named = named[:deleteBlockerLimit]
	}
	quoted := make([]string, len(named))
	for i, child := range named {
		quoted[i] = strconv.Quote(child)
	}
	list := strings.Join(quoted, ", ")
	if omitted := len(children) - len(named); omitted > 0 {
		list += fmt.Sprintf(", and %d more", omitted)
	}
	return apperror.NewConflict(fmt.Sprintf(
		"cannot %s type %q: %d live child types resolve their parent to it (%s); re-parent or delete them first",
		action, typeName, len(children), list,
	))
}
