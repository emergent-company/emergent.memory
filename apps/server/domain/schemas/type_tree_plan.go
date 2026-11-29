package schemas

// The one implementation of validate-and-project (design D10).
//
// Three callers introduce a type: the registry's create and update
// (domain/schemaregistry), the registry's batch endpoint the MCP tool drives
// (PrepareTypeBatch), and the pack install (this package). domain/schemas cannot
// import domain/schemaregistry — the latter imports this package — so the core
// lives here and every caller reaches down to it:
//
//   - PlanTypeTree is the pure core for a write set: it runs ValidateTypeTree and
//     then computes the catalogue rows a declared parent needs. It returns the
//     normalised writes (parents resolved to the spelling the registry holds) and
//     the ancestor rows to insert, ancestors first.
//   - WriteProjectedAncestors writes those rows from a catalogue view, which is
//     how each caller supplies its own definition source.
//
// All three share one walk of the catalogue chain (resolveParentChain), so a
// parent the install projects and one the registry projects are the same row.

import (
	"context"
	"fmt"
	"strings"

	"github.com/uptrace/bun"
)

// TypeTreePlan is the outcome of validating a write set and planning its
// ancestors.
type TypeTreePlan struct {
	// Writes are the rows to persist: the input set normalised, with every parent
	// resolved to the spelling the registry holds, and a write that proposes no
	// parent inheriting the stored edge.
	Writes []TypeNode
	// Ancestors are the catalogue rows to insert so the writes' parents resolve,
	// ancestors first and deduplicated across the set. Empty when the project
	// already holds every parent.
	Ancestors []ProjectedAncestor
}

// ProjectedNames lists the ancestor spellings in plan order. It is the shape the
// install result and the registry's batch result report (projected_types), so a
// caller can name the types it did not declare.
func (p TypeTreePlan) ProjectedNames() []string {
	out := make([]string, 0, len(p.Ancestors))
	for _, ancestor := range p.Ancestors {
		out = append(out, ancestor.Name)
	}
	return out
}

// PlanTypeTree validates writes over the project's live types and the shipped
// catalogue, and plans the catalogue ancestors they need.
//
// existing is the project's live registry as the resolver sees it (names and
// parents as stored, properties as declared); catalogue is the shipped vocabulary
// the same way. A parent that resolves only in the catalogue is accepted, and the
// chain that materialises it is returned in Ancestors (design D5). A parent that
// resolves nowhere is refused, because a write must not store an edge the resolver
// cannot walk.
func PlanTypeTree(existing, catalogue, writes []TypeNode) (TypeTreePlan, error) {
	return planTypeTree(existing, catalogue, writes, nil)
}

// planTypeTree is PlanTypeTree for a caller that keeps some names' stored
// definitions instead of writing them: a preserved name is still proved as a
// write — its parent must resolve and the tree must stay acyclic — but its
// definition is left out of the property check, because re-validating a stored
// definition nothing writes would let a pre-existing conflict refuse a change
// that touches no row (the pack install's skip action, #1325).
func planTypeTree(existing, catalogue, writes []TypeNode, preserved map[string]bool) (TypeTreePlan, error) {
	normalised, err := validateTypeTree(existing, catalogue, writes, preserved)
	if err != nil {
		return TypeTreePlan{}, err
	}
	plan := TypeTreePlan{Writes: normalised}
	if len(normalised) == 0 {
		return plan, nil
	}

	cat := indexTypes(catalogue)
	catSpellings := spellings(catalogue)

	// The names this call will own once its caller commits are "held" for the
	// projection: a parent the same set declares is a row the caller writes, so
	// projecting it would insert the catalogue's copy first and then collide with
	// the caller's own insert.
	held := spellings(existing)
	for _, w := range normalised {
		held[strings.ToLower(w.Name)] = w.Name
	}

	seen := make(map[string]bool, len(normalised))
	for _, w := range normalised {
		if strings.TrimSpace(w.Parent) == "" {
			// No edge to project: the reserved root declares none, and an update
			// that preserved a parentless stored row proposes none.
			continue
		}
		resolved, ancestors, err := resolveParentChain(w.Parent, held, catSpellings, cat)
		if err != nil {
			return TypeTreePlan{}, err
		}
		if resolved == "" {
			// ValidateTypeTree accepted the parent, so it resolved in the live tree
			// or the catalogue; reaching here means the two reads disagreed.
			return TypeTreePlan{}, fmt.Errorf(
				"type %q declares parent %q, which resolves in neither the project nor the catalogue",
				w.Name, w.Parent)
		}
		for _, ancestor := range ancestors {
			if seen[ancestor.Name] {
				continue
			}
			seen[ancestor.Name] = true
			plan.Ancestors = append(plan.Ancestors, ancestor)
			held[strings.ToLower(ancestor.Name)] = ancestor.Name
		}
	}
	return plan, nil
}

// WriteProjectedAncestors inserts the catalogue rows a plan needs. The row is the
// catalogue's own: source 'catalog', projected true, the view's definition and the
// planned parent, so the projected chain is itself a tree the resolver can walk.
// ON CONFLICT DO NOTHING keeps a row the project already holds untouched — a live
// type is never overwritten by a projection (D5) — and makes a second plan over the
// same ancestor harmless.
func WriteProjectedAncestors(ctx context.Context, q bun.IDB, projectID string, view CatalogueView, ancestors []ProjectedAncestor) error {
	for _, ancestor := range ancestors {
		def, ok := view.Definition(ancestor.Name)
		if !ok {
			return fmt.Errorf("the shipped catalogue has no definition for %q, so its projection cannot be written", ancestor.Name)
		}
		if _, err := q.NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_version, json_schema, parent_type, projected, enabled)
			VALUES (?, ?, 'catalog', 1, ?, ?, true, true)
			ON CONFLICT DO NOTHING
		`, projectID, ancestor.Name, string(def), nullableParent(ancestor.Parent)).Exec(ctx); err != nil {
			return fmt.Errorf("project catalogue ancestor %q: %w", ancestor.Name, err)
		}
	}
	return nil
}

// resolveParentChain is the one walk of the catalogue chain above a parent. It
// returns the spelling the edge must store ("" when the parent resolves nowhere),
// and the catalogue rows that must be materialised, ancestors first (the last
// element is the resolved parent itself when it had no row).
//
// The reserved root is never projected: it is implicit (design D3), and a
// materialised root row would be a second root the reconciliation refuses. A
// parent the project already holds needs no projection — its live spelling is
// returned, so the edge is walked by the exact-spelling resolver.
func resolveParentChain(parent string, held, catSpellings map[string]string, cat map[string]TypeNode) (string, []ProjectedAncestor, error) {
	parent = strings.TrimSpace(parent)
	if parent == "" {
		return "", nil, nil
	}

	resolved, ok := ResolveTypeName(parent, held, catSpellings)
	if !ok {
		return "", nil, nil
	}
	if resolved == RootTypeName {
		return resolved, nil, nil
	}
	if _, installed := held[strings.ToLower(resolved)]; installed {
		return resolved, nil, nil
	}

	var chain []ProjectedAncestor
	seen := make(map[string]bool, MaxTypeTreeDepth)
	cur := resolved
	for hops := 0; cur != ""; hops++ {
		if hops >= MaxTypeTreeDepth {
			return "", nil, fmt.Errorf(
				"catalogue parent chain for %q is deeper than %d; the shipped catalogue is not a tree",
				parent, MaxTypeTreeDepth)
		}
		if cur == RootTypeName {
			break
		}
		if _, installed := held[strings.ToLower(cur)]; installed {
			break
		}
		node, ok := cat[strings.ToLower(cur)]
		if !ok {
			return "", nil, fmt.Errorf(
				"parent %q resolves to %q, which is neither a live type nor a catalogue type",
				parent, cur)
		}
		spelling := strings.TrimSpace(node.Name)
		if seen[spelling] {
			return "", nil, fmt.Errorf("catalogue parent chain for %q is a cycle at %q", parent, spelling)
		}
		seen[spelling] = true

		row := ProjectedAncestor{Name: spelling, Parent: RootTypeName}
		next := ""
		if declared := strings.TrimSpace(node.Parent); declared != "" {
			if ancestor, ok := ResolveTypeName(declared, held, catSpellings); ok {
				row.Parent = ancestor
				next = ancestor
			}
		}
		chain = append(chain, row)
		cur = next
	}

	// chain is nearest-first; rows must be written ancestors-first so each row's
	// parent is already there when a reader walks the stored edge.
	ancestors := make([]ProjectedAncestor, 0, len(chain))
	for i := len(chain) - 1; i >= 0; i-- {
		ancestors = append(ancestors, chain[i])
	}
	return resolved, ancestors, nil
}

// nullableParent renders an empty parent as SQL NULL: the reserved root declares
// none, and an empty string in the column is a value the reconciliation would have
// to clear.
func nullableParent(parent string) any {
	if strings.TrimSpace(parent) == "" {
		return nil
	}
	return parent
}

// parentPtr returns a pointer to a copy of parent, so an action can distinguish
// "store this parent" from nil ("leave the stored edge alone").
func parentPtr(parent string) *string {
	p := parent
	return &p
}
