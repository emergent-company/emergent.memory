package schemas

// The pack install path's tree gate (design D7, plan tasks 3.3 and 3.4).
//
// Every way a pack reaches a project — the catalog install, the generic
// POST /api/schemas/projects/:projectId/assign, a blueprint apply (builtin or
// imported manifest) and the MCP schema-assign tool — funnels through
// AssignPackWithTypes, which is where this gate runs. RestoreTypeRegistryTx shares
// the row writer but not the gate: it re-installs definitions the project already
// held, so its rows keep the parent the from-pack declares without re-proving a
// tree a migration may still be mid-repair on.
//
// The gate reads the project's live rows, then validates and projects through
// schemas.PlanTypeTree — the one implementation the registry create, update and
// batch paths call too (design D10):
//
//   - LoadTypeTreeState reads the project's live rows (inside PlanTypeTree's
//     caller), so the tree proved is the tree the install is about to extend;
//   - ValidateTypeTree proves the six invariants over the effective definitions
//     and returns the write set normalised to the spellings the registry holds;
//   - resolveParentChain projects the catalogue chain a declared parent needs, so
//     an install of Movie under an uninstalled CreativeWork is resolvable by
//     construction (D5).
//
// It refuses before the dry-run return, so a preview never describes a plan the
// install will refuse (#1303).

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// installTreePlan is what a pack install must persist from the tree gate.
type installTreePlan struct {
	catalogue CatalogueView
	// parents maps a folded type name to the parent the installed row stores
	// ("" for the reserved root, which has none).
	parents map[string]string
	// projected are the catalogue ancestors to materialise for a declared parent,
	// ancestors first and deduplicated across the pack's types.
	projected []ProjectedAncestor
}

// parentOf returns the parent the installed row for name stores.
func (p *installTreePlan) parentOf(name string) string {
	if p == nil || p.parents == nil {
		return ""
	}
	return p.parents[strings.ToLower(name)]
}

// projectedNames lists the projected ancestors in plan order.
func (p *installTreePlan) projectedNames() []string {
	if p == nil {
		return nil
	}
	out := make([]string, 0, len(p.projected))
	for _, ancestor := range p.projected {
		out = append(out, ancestor.Name)
	}
	return out
}

// planInstallTypeTree validates the pack's declarations against the project's
// live tree and returns the parent each row stores plus the catalogue ancestors
// that must be materialised.
//
// declarations are the pack's definitions as stored; effective overrides them per
// type with the definition this install actually writes (the merged schema for a
// merge, the kept row for a skip), because that is what the tree must be proved
// against. The edge always comes from the declaration: a stored row's json_schema
// carries no parent, and a merge takes the declared parent over.
//
// A type the pack declares with no parent is a child of the reserved root (D7's
// create default), which is what the reconciliation would adopt it to anyway; a
// type the project already holds keeps its stored edge, and a declared parent must
// resolve in the live tree, in the catalogue, or in this pack's own declarations.
func (r *Repository) planInstallTypeTree(ctx context.Context, q bun.IDB, projectID string, declarations, effective map[string]json.RawMessage) (*installTreePlan, error) {
	state, err := LoadTypeTreeState(ctx, q, projectID)
	if err != nil {
		return nil, apperror.NewDatabase("read the project's object types", err)
	}
	cat, err := catalog.Load()
	if err != nil {
		// The shipped catalogue is embedded and validated at build time; a load
		// failure is a broken server, not a bad request.
		return nil, apperror.NewInternal("load the shipped object-type catalogue", err)
	}
	view := NewCatalogueView(cat)

	names := make([]string, 0, len(declarations))
	for name := range declarations {
		names = append(names, name)
	}
	sort.Strings(names)

	writes := make([]TypeNode, 0, len(names))
	for _, name := range names {
		declaration := TypeNodeFromDefinition(name, declarations[name])
		definition, ok := effective[name]
		if !ok {
			definition = declarations[name]
		}
		node := TypeNodeFromDefinition(name, definition)
		node.Name, node.Parent = declaration.Name, declaration.Parent
		// A declared parent is normalised by the validator. A declaration with no
		// parent is the create default: a child of the reserved root (D7). An
		// existing row keeps its stored edge instead, because an upgrade must not
		// flatten a tree the project has since shaped — unless the stored row has
		// no edge yet (an install that preceded the migration), where the create
		// default is again the only answer that does not refuse an upgrade.
		if node.Name != RootTypeName && node.Parent == "" {
			if stored, live := state.ParentOf(node.Name); !live || stored == "" {
				node.Parent = RootTypeName
			}
		}
		writes = append(writes, node)
	}

	// Validate and project through the one implementation every write path shares
	// (PlanTypeTree, design D10): the returned writes are the pack's declarations
	// normalised to the spellings the registry holds, and the ancestors are the
	// catalogue chain a declared parent needs, with this pack's own names held so a
	// type it declares is never projected as its own ancestor.
	plan, err := PlanTypeTree(state.Nodes, view.TypeNodes(), writes)
	if err != nil {
		return nil, err
	}

	install := &installTreePlan{
		catalogue: view,
		parents:   make(map[string]string, len(plan.Writes)),
		projected: plan.Ancestors,
	}
	for _, node := range plan.Writes {
		install.parents[strings.ToLower(node.Name)] = node.Parent
	}
	return install, nil
}

// writeProjectedAncestors materialises the catalogue ancestors a declared parent
// needs, through the shared projection rule so the install path and the registry
// write path agree on the row (design D5, D10).
func writeProjectedAncestors(ctx context.Context, tx bun.IDB, projectID string, plan *installTreePlan) error {
	if plan == nil {
		return nil
	}
	return WriteProjectedAncestors(ctx, tx, projectID, plan.catalogue, plan.projected)
}

// actionParent is the parent value an action's row writer stores.
func actionParent(a typeAction) string {
	if a.parent == nil {
		return ""
	}
	return *a.parent
}

// sameParent reports whether two declared parents name the same type, the way the
// registry folds: an empty parent and the reserved root are one answer, and case
// does not distinguish them.
func sameParent(a, b string) bool {
	fold := func(parent string) string {
		trimmed := strings.TrimSpace(parent)
		if trimmed == "" {
			return RootTypeName
		}
		return trimmed
	}
	return strings.EqualFold(fold(a), fold(b))
}
