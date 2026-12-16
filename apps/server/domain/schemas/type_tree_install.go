package schemas

// The pack install path's tree gate (design D7, plan tasks 3.3 and 3.4).
//
// Every way a pack reaches a project — the catalog install, the generic
// POST /api/schemas/projects/:projectId/assign, a blueprint apply (builtin or
// imported manifest) and the MCP schema-assign tool — funnels through
// AssignPackWithTypes, which is where this gate runs. RestoreTypeRegistryTx shares
// the row writer but not the gate: it re-installs definitions the project already
// held, so its rows keep the parent the from-pack declares without re-proving a
// tree a migration may still be mid-repair on. It is still a registry writer, so
// the rollback transaction takes LockTypeTree before it runs (#1431).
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
	"errors"
	"fmt"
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
	// live maps a folded type name to the spelling the project already holds, so
	// a caller that materialises rows itself can tell an install from an update
	// without a second read of the registry.
	live map[string]string
	// projectedRows marks the live names that are projections rather than
	// declarations (design D5), so a caller that writes its own rows can take one
	// over instead of treating it as a type the project already holds (task 4.8).
	projectedRows map[string]bool
	// writes are the normalised nodes the plan proved, which a caller that writes
	// its own rows iterates instead of re-deriving them from the declarations.
	writes []TypeNode
}

// refuseShadowedParentConflict enforces the cross-pack shadow rule (task 3.4): a
// pack may only shadow a name another pack owns when both declarations agree on
// the parent. A disagreeing shadow would leave the project resolving a type the
// stored tree places somewhere else, and a later tree write would validate one
// answer while the read paths served another.
//
// It takes the plan as an argument because the refusal must be made over the
// plan that will be written: the preview plan before the dry-run return, and the
// locked, in-transaction plan before any row is touched.
func refuseShadowedParentConflict(packName string, actions []typeAction, plan *installTreePlan) error {
	for _, a := range actions {
		if a.action != "skip" {
			continue
		}
		planned := plan.parentOf(a.name)
		if sameParent(a.ownedParent, planned) {
			continue
		}
		ownerName := ""
		if a.shadowed != nil {
			ownerName = strings.TrimSpace(a.shadowed.RegistryOwnerPack)
		}
		// A registry row whose schema_id is NULL is the project's own type, not a
		// pack's: naming `pack ""` in the refusal would report a bug with no
		// subject (#1325).
		provider := fmt.Sprintf("pack %q", ownerName)
		if ownerName == "" {
			provider = "the project's own type"
		}
		ownedParent := fmt.Sprintf("%q", a.ownedParent)
		if strings.TrimSpace(a.ownedParent) == "" {
			ownedParent = fmt.Sprintf("none (implicitly %q)", RootTypeName)
		}
		return apperror.NewBadRequest(fmt.Sprintf(
			"type %q is already provided by %s with parent %s; pack %q declares parent %q — installing it would shadow the type under a different parent, so the project would resolve one tree and store another. Install it with merge to take the type over, or declare the same parent",
			a.name, provider, ownedParent, packName, planned))
	}
	return nil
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

// isLive reports whether the project already holds name, folding case the way
// the registry's uniqueness does.
func (p *installTreePlan) isLive(name string) bool {
	if p == nil || p.live == nil {
		return false
	}
	_, ok := p.live[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// isProjected reports whether the row the project holds for name is a structural
// projection rather than a declaration, folding case like isLive.
func (p *installTreePlan) isProjected(name string) bool {
	if p == nil || p.projectedRows == nil {
		return false
	}
	return p.projectedRows[strings.ToLower(strings.TrimSpace(name))]
}

// LockTypeTree serializes one project's type-tree writes for the life of q's
// transaction. The key is hashtext(project_id) — deliberately the same one the
// registry's create, update, batch and retire paths take, and the one the
// ancestry reconciliation takes per project — so a write path that reads the live
// tree, validates against it and then inserts cannot interleave with a concurrent
// registry write and commit a tree neither proved alone.
//
// The invariant is the whole set of writers, not one helper: every transaction
// that writes kb.project_object_schema_registry MUST take this lock before it
// reads or writes a row — including the rollback's RestoreTypeRegistryTx, which
// deletes and re-installs rows inside the service's rollback transaction. The
// install's locked re-read is only as strong as that set: a writer that skips the
// lock can rewrite the rows an install just re-read, which is the stale-registry
// race #1327 and #1345 closed (#1431). A new registry writer must call this
// function, not spell the key itself.
//
// A caller that also holds a project-scoped lock of its own must take that lock
// first and this one second, never the reverse: this function blocks, so a
// reversed pair between two callers is a deadlock.
func LockTypeTree(ctx context.Context, q bun.IDB, projectID string) error {
	if _, err := q.NewRaw(`SELECT pg_advisory_xact_lock(hashtext(?))`, projectID).Exec(ctx); err != nil {
		return fmt.Errorf("take the type-tree advisory lock for project %s: %w", projectID, err)
	}
	return nil
}

// PackType is one type a pack contributes, as the tree gate normalised it.
type PackType struct {
	// Name is the spelling the pack declares, which is the spelling a new row
	// must store.
	Name string
	// Parent is the normalised parent the row stores ("" for the reserved root,
	// which stores none).
	Parent string
	// Definition is the pack's stored definition for Name, so the caller writes
	// the declaration it validated rather than a re-serialised tree node.
	Definition json.RawMessage
	// Installed reports that the project already holds this name (folded). A
	// caller that only installs writes no row — an install never retypes or
	// re-parents a registered type, so the stored edge stands — unless Projected
	// is also set, in which case there is no declaration to preserve and the
	// caller writes the pack's definition over the projection (task 4.8). A caller
	// that refreshes the stored definition (the discovery apply) overwrites
	// json_schema, ui_config and schema_id and still keeps parent_type.
	Installed bool
	// Projected reports that the held row is a structural projection rather than
	// a declaration (design D5): the project holds the name, but only because a
	// descendant's ancestor chain needed it. A caller that explicitly declares
	// the type writes the declaration over that row and clears the flag (task
	// 4.8); Projected is false for a name the project does not hold.
	Projected bool
}

// PackTypePlan is what a caller materialising a pack's types itself must know
// after the tree gate ran: the rows to write, which names it must leave alone,
// and the ancestors the gate already projected.
type PackTypePlan struct {
	// Types is one entry per distinct type (folded) the pack declares, in
	// declaration order, with the parent each row stores (for an installed name,
	// the edge its stored row keeps).
	Types []PackType
	// Projected lists the catalogue ancestors the gate materialised, ancestors
	// first, so the caller can report them.
	Projected []string
}

// TypeTreeRefusal reports that the tree a write proposed could not be proved —
// an unresolvable parent, a second root, a cycle, an over-deep chain, an
// incompatible property override or an unstorable name. It is a decision about
// the request, not a storage failure: a caller that records one (the discovery
// apply) reports it instead of retrying it, while a database error stays an
// error so a transient failure is never recorded as a permanent refusal.
type TypeTreeRefusal struct {
	Err error
}

func (e *TypeTreeRefusal) Error() string { return e.Err.Error() }

// Unwrap exposes the apperror the refusal carries, so a handler that renders it
// still sees the offending type names.
func (e *TypeTreeRefusal) Unwrap() error { return e.Err }

// asTreeRefusal separates a refused tree from a failed read: an apperror the
// server reports as its own failure (5xx) is storage, everything else is the
// request's tree.
func asTreeRefusal(err error) error {
	if appErr, ok := errors.AsType[*apperror.Error](err); ok && appErr.HTTPStatus >= 500 {
		return err
	}
	return &TypeTreeRefusal{Err: err}
}

// PreparePackTypeTree is the tree gate for a write path that installs a pack's
// registry rows itself: the create-schema batch and the discovery apply. It runs
// the same planInstallTypeTree the pack install path runs (design D10), writes
// the catalogue ancestors a declared parent needs (D5), and reports the parent
// each new row stores — so a caller that inserts its own rows cannot bypass the
// validation or disagree about an edge.
//
// declarations are the pack's definitions as stored, and they are also the
// effective set: this path installs the definitions it was given. A caller whose
// install merges or skips definitions must pass them as effective, as
// AssignPackWithTypes does, so the tree proved is the tree it writes.
//
// A name the project already holds keeps the parent its row stores: the
// discovery apply refreshes a materialised type's definition but never
// re-parents it (a re-parent is an explicit registry write, D14), so the
// refreshed definition is proved against the edge the row will still have.
//
// A refused tree is a *TypeTreeRefusal; a read or write failure is returned as
// the error it is.
//
// q must be a transaction: the tree lock and the reads must cover the caller's
// insert, and WriteProjectedAncestors writes through q.
func PreparePackTypeTree(ctx context.Context, q bun.IDB, projectID string, declarations map[string]json.RawMessage) (*PackTypePlan, error) {
	plan, err := preparePackTypePlan(ctx, q, projectID, declarations)
	if err != nil {
		return nil, err
	}
	if err := writeProjectedAncestors(ctx, q, projectID, plan); err != nil {
		return nil, err
	}
	out := &PackTypePlan{
		Types:     make([]PackType, 0, len(plan.parents)),
		Projected: plan.projectedNames(),
	}
	for _, node := range plan.writes {
		out.Types = append(out.Types, PackType{
			Name:       node.Name,
			Parent:     node.Parent,
			Definition: declarations[node.Name],
			Installed:  plan.isLive(node.Name),
			Projected:  plan.isProjected(node.Name),
		})
	}
	return out, nil
}

// ValidatePackTypeTree is the tree gate for a write path that installs a pack's
// declarations without writing registry rows of its own: the discovery finalize
// creates the pack and assigns it to the project, and the compiled read walks the
// pack's own declarations rather than the registry. It proves exactly what
// PreparePackTypeTree proves — the same planInstallTypeTree walk the discovery
// apply and the pack install run (design D7/D10) — and writes nothing, because
// this caller has no rows to write and must not materialise catalogue ancestors
// for a pack it does not install into the registry.
//
// q must be a transaction: the tree lock and the reads must cover the caller's
// insert, so a concurrent registry write cannot commit a tree this check did not
// see.
//
// A refused tree is a *TypeTreeRefusal; a read or lock failure is returned as the
// error it is.
func ValidatePackTypeTree(ctx context.Context, q bun.IDB, projectID string, declarations map[string]json.RawMessage) error {
	_, err := preparePackTypePlan(ctx, q, projectID, declarations)
	return err
}

// preparePackTypePlan is the validation half PreparePackTypeTree and
// ValidatePackTypeTree share: it normalises the declarations, takes the
// per-project tree lock and proves the pack's tree. The caller that installs
// registry rows writes the plan's projected ancestors; the caller that writes
// only the pack keeps the plan private.
func preparePackTypePlan(ctx context.Context, q bun.IDB, projectID string, declarations map[string]json.RawMessage) (*installTreePlan, error) {
	// Refuse a spelling the row writer cannot store faithfully before taking the
	// lock: the validator trims a name, so a padded declaration would be validated
	// as one name and stored under another, and its definition lookup would miss.
	for name := range declarations {
		if err := ValidateTypeName(name); err != nil {
			return nil, &TypeTreeRefusal{Err: apperror.NewBadRequest(err.Error())}
		}
	}
	if err := LockTypeTree(ctx, q, projectID); err != nil {
		return nil, err
	}
	// This path installs every declaration it was given: nothing is preserved, so
	// the whole set's definitions are proved. A held row keeps the edge it
	// stores, because this caller refreshes its definition rather than replacing
	// its tree state.
	plan, err := planInstallTypeTree(ctx, q, projectID, declarations, declarations, nil, true)
	if err != nil {
		return nil, asTreeRefusal(err)
	}
	return plan, nil
}

// planInstallTypeTree validates the pack's declarations against the project's
// live tree and returns the parent each row stores plus the catalogue ancestors
// that must be materialised.
//
// declarations are the pack's definitions as stored; effective overrides them per
// type with the definition this install actually writes (the merged schema for a
// merge, the kept row for a skip), because that is what the tree must be proved
// against. preserved names the types this install writes no row for (a skip): their
// declared edge is proved, their definition is not re-validated (#1325). The edge
// always comes from the declaration: a stored row's json_schema carries no parent,
// and a merge takes the declared parent over.
//
// A type the pack declares with no parent is a child of the reserved root (D7's
// create default), which is what the reconciliation would adopt it to anyway; a
// type the project already holds keeps its stored edge, and a declared parent must
// resolve in the live tree, in the catalogue, or in this pack's own declarations.
//
// keepStoredEdges makes a live row keep its stored parent even when the
// declaration names another one. The discovery apply sets it: it refreshes a
// materialised definition but the project's tree is not the pack's to rewrite
// (D14), so the definition must be proved against the edge the row will still
// hold. The pack install path clears it, because an install may take a merged
// type over and adopt the declared parent.
func planInstallTypeTree(ctx context.Context, q bun.IDB, projectID string, declarations, effective map[string]json.RawMessage, preserved map[string]bool, keepStoredEdges bool) (*installTreePlan, error) {
	state, err := LoadTypeTreeState(ctx, q, projectID)
	if err != nil {
		return nil, apperror.NewDatabase("read the project's object types", err)
	}
	// Refuse a declaration of the reserved root before planning it (#1528): the
	// root is implicit and cannot be installed (design D3), so installing the
	// declaration would write a root registry row. A project that already holds
	// a root row keeps it — a re-install naming the root reconciles that row
	// instead of materialising a new one.
	if err := refuseReservedRootInstall(declarations, state); err != nil {
		return nil, err
	}
	cat, err := catalog.Load()
	if err != nil {
		// The shipped catalogue is embedded and validated at build time; a load
		// failure is a broken server, not a bad request.
		return nil, apperror.NewInternal("load the shipped object-type catalogue", err)
	}
	view := NewCatalogueView(cat)

	writes := packTypeWrites(state, declarations, effective, keepStoredEdges)

	// Validate and project through the one implementation every write path shares
	// (PlanTypeTree, design D10): the returned writes are the pack's declarations
	// normalised to the spellings the registry holds, and the ancestors are the
	// catalogue chain a declared parent needs, with this pack's own names held so a
	// type it declares is never projected as its own ancestor.
	plan, err := planTypeTree(state.Nodes, view.TypeNodes(), writes, preserved)
	if err != nil {
		return nil, err
	}

	install := &installTreePlan{
		catalogue:     view,
		parents:       make(map[string]string, len(plan.Writes)),
		projected:     plan.Ancestors,
		live:          state.Live,
		projectedRows: state.projected,
		writes:        plan.Writes,
	}
	for _, node := range plan.Writes {
		install.parents[strings.ToLower(node.Name)] = node.Parent
	}
	return install, nil
}

// packTypeWrites is the write set a pack install proves: one node per
// declaration, in sorted name order, whose parent the validator normalises.
//
// The parent comes from the declaration, never from the effective definition: a
// merge takes the declared parent over, and a definition stored on a row carries
// no parent at all. The properties come from whichever definition this install
// actually writes (the merged schema, the kept row, or the declaration).
//
// A declaration with no parent is the create default, a child of the reserved
// root (D7), unless the project holds a row for the name that already carries an
// edge — an upgrade must not flatten a tree the project has shaped. keepStoredEdges
// makes a held row keep its stored edge even when the declaration names another
// one, which is what the discovery apply does (D14); the pack install clears it,
// because an install may take a merged type over and adopt the declared parent.
//
// It is a function rather than a loop inside planInstallTypeTree so the review
// read (task 5.5) builds its view over the same write set the install proves.
func packTypeWrites(state TypeTreeState, declarations, effective map[string]json.RawMessage, keepStoredEdges bool) []TypeNode {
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
		// A caller that keeps a live row's edge proves the definition it
		// refreshes against the parent the row will still have, not a parent
		// the pack declared and this call discards (D14).
		if keepStoredEdges {
			if stored, live := state.ParentOf(node.Name); live {
				// The row keeps the edge it has, including none: a row installed
				// before the hierarchy has parent_type NULL, and its stored state
				// is "no edge", not the pack's declaration. Taking the declaration
				// here would prove the definition against a parent the row will
				// never have and project that ancestor for nothing, so an
				// edge-less row is resolved the way the create default resolves
				// it — a child of the reserved root (D7).
				node.Parent = strings.TrimSpace(stored)
				if node.Parent == "" && node.Name != RootTypeName {
					node.Parent = RootTypeName
				}
			}
		}
		writes = append(writes, node)
	}
	return writes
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
