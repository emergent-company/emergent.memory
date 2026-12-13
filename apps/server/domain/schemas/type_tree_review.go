package schemas

// A pending pack's tree answer, proved by running the install's own preview and
// writing nothing (task 5.5).
//
// The discovery review page shows a reviewer, per type: where the type sits (its
// parent and ancestor chain), whether installing it creates a type or refreshes
// one the project already holds, which ancestors the install will materialise
// because the project does not have them, and — the state that must block the
// install — a parent that resolves nowhere.
//
// The answer is not a second reading of the tree. ReviewPackTypes runs the same
// preview the install runs — plannedInstallDeclarations, planTypeActions,
// effectiveInstallDefinitions and planInstallTypeTree (design D10) — over the
// definitions the install would write, with the request the install page sends.
// Only then does describePackTree turn the resulting plan into the page's view,
// through postWriteTree and NewTypeTreeResolver, the same walk the validator
// takes. The page therefore cannot describe a tree the install does not build.
//
// It lives in this package, not in domain/discoveryjobs, because it needs the
// tree code, the catalogue and the pack read; the candidate rows it is rendered
// beside live in discoveryjobs, which imports this package (the reverse would be
// a cycle).

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/typeretirement"
)

// PackTreeType is one pack declaration as the review page reads it.
type PackTreeType struct {
	// Name is the spelling the pack declares.
	Name string
	// Parent is the normalised parent the install would store ("" for the
	// reserved root, which stores none).
	Parent string
	// Ancestors is the resolved ancestor chain, nearest-first, excluding the
	// reserved root.
	Ancestors []string
	// ProjectedAncestors is the subset of Ancestors the project does not hold and
	// the pack does not declare, so the install materialises them from the
	// catalogue (design D5).
	ProjectedAncestors []string
	// Reused reports that the project already holds this name as a declaration,
	// so the install refreshes it (replace/merge/skip) rather than creating it. A
	// row the project holds only as a structural projection is not a declaration
	// and does not count as reused: the install takes the row over (task 4.8).
	Reused bool
	// Action is the per-type decision the install would make for this name:
	// install, replace, merge, skip or retired.
	Action string
}

// PackTreeBlockedType is one declaration the install gate refuses on its own: a
// parent that resolves nowhere, or a property it redeclares with a definition an
// ancestor it inherits from contradicts (D9).
type PackTreeBlockedType struct {
	TypeName string
	// Reason is the gate's own message, so the page shows what the install would
	// say rather than a second wording of the rule.
	Reason string
}

// PackTypeReview is the tree answer for one pending pack.
type PackTypeReview struct {
	// PackID and PackName identify the pack the answer is about, so a handler
	// that reads it once does not have to pass them alongside.
	PackID   string
	PackName string
	// Types is one entry per declaration the install would write, in
	// declaration order.
	Types []PackTreeType
	// Blocked is one entry per declaration the gate refuses on its own — a
	// parent that resolves nowhere, or a property redeclared with a definition
	// its ancestor contradicts — with the gate's message. Empty for a provable
	// pack.
	Blocked []PackTreeBlockedType
	// Refusal is the whole-set refusal when no one declaration is at fault (a
	// cycle, an over-deep chain, a reserved-root declaration). An incompatible
	// property redeclaration is attributed to the type that declares it (Blocked)
	// instead: the whole pack used to be refused without saying which type to fix.
	// Empty when the set is provable.
	Refusal string
	// Retired lists declaration names the project has retired, which the install
	// does not re-materialise (#1327). They are reported, not silently dropped.
	Retired []string
	// Projected lists the catalogue ancestors the install materialises, ancestors
	// first, whether or not a given type's own chain names them.
	Projected []string
}

// Installable reports whether the install page may enable its button.
func (r *PackTypeReview) Installable() bool {
	return r != nil && len(r.Blocked) == 0 && r.Refusal == ""
}

// ReviewPackTypes proves a pending pack's install against the project's live tree
// and reports what the review page shows. It writes nothing: the plan it uses is
// the install's own dry-run preview.
//
// The review request is the page's install request — the pack, no merge — so the
// per-type actions are the ones the button will perform. A review that asked for
// a different merge set would describe a different install.
func (r *Repository) ReviewPackTypes(ctx context.Context, projectID, packID string) (*PackTypeReview, error) {
	if _, err := uuid.Parse(packID); err != nil {
		return nil, apperror.NewNotFound("schema pack", packID)
	}

	var pack GraphMemorySchema
	// A pack is either the project's own (a discovery result) or a shared
	// builtin, whose project_id is NULL. Both are readable for a project; another
	// project's pack is not.
	if err := r.db.NewSelect().
		Model(&pack).
		Where("id = ?", packID).
		Where("(project_id = ? OR project_id IS NULL)", projectID).
		Scan(ctx); err != nil {
		return nil, apperror.NewNotFound("schema pack", packID)
	}

	review := &PackTypeReview{
		PackID:   pack.ID,
		PackName: pack.Name,
		Types:    []PackTreeType{},
		Blocked:  []PackTreeBlockedType{},
		Retired:  []string{},
	}

	// The install refuses a stored pack whose declarations the write path would
	// not accept, before anything else. Report that as the whole-set refusal:
	// there is no per-type tree to describe.
	if err := refuseInvalidTypeDeclarations(pack.ObjectTypeSchemas); err != nil {
		review.Refusal = refusalMessage(err)
		return review, nil
	}

	objectTypes := parseObjectTypeSchemasToMap(pack.ObjectTypeSchemas)
	retiredNames, err := typeretirement.HiddenNames(ctx, r.db, projectID)
	if err != nil {
		return nil, apperror.NewDatabase("read retired type names", err)
	}
	for _, name := range sortedKeys(objectTypes) {
		if archived, isRetired := retiredNames[strings.ToLower(name)]; isRetired {
			review.Retired = append(review.Retired, strings.TrimSpace(archived))
		}
	}

	declarations := plannedInstallDeclarations(objectTypes, retiredNames)
	if len(declarations) == 0 {
		return review, nil
	}

	// The per-type actions are the install's; the request carries no merge, which
	// is what POST /schema/packs/:id/install sends.
	req := &AssignPackRequest{SchemaID: pack.ID}
	actions, err := r.planTypeActions(ctx, r.db, projectID, &pack, objectTypes, retiredNames, req)
	if err != nil {
		return nil, err
	}

	effective, preserved := effectiveInstallDefinitions(actions)
	plan, err := planInstallTypeTree(ctx, r.db, projectID, declarations, effective, preserved, false)
	if err != nil {
		// The gate refused. Attribute it to the declarations whose own parent
		// does not resolve or whose own properties contradict an ancestor, and
		// leave a refusal that is not one type's fault (a cycle, an over-deep
		// chain, a reserved-root declaration) as the whole-set refusal.
		state, readErr := LoadTypeTreeState(ctx, r.db, projectID)
		if readErr != nil {
			return nil, apperror.NewDatabase("read the project's object types", readErr)
		}
		view, viewErr := catalogueView()
		if viewErr != nil {
			return nil, viewErr
		}
		review.Blocked = blockedDeclarations(declarations, effective, preserved, state, view)
		if len(review.Blocked) == 0 {
			review.Refusal = refusalMessage(err)
		}
		return review, nil
	}

	state, err := LoadTypeTreeState(ctx, r.db, projectID)
	if err != nil {
		return nil, apperror.NewDatabase("read the project's object types", err)
	}
	view, err := catalogueView()
	if err != nil {
		return nil, err
	}
	review.Types = describePackTree(state, view, plan, actions)
	review.Projected = plan.projectedNames()
	return review, nil
}

// describePackTree turns a proved install plan into the page's view: each type's
// stored parent, its ancestor chain, the ancestors the install projects, whether
// it refreshes a project declaration and the action the install takes.
//
// It is pure, so a unit test can pin the page's answer without a project, and it
// walks the tree through postWriteTree and NewTypeTreeResolver — the same walk
// validateTypeTree uses — so a chain the page shows is the chain the resolver
// steps through.
func describePackTree(state TypeTreeState, view CatalogueView, plan *installTreePlan, actions []typeAction) []PackTreeType {
	if plan == nil {
		return []PackTreeType{}
	}

	actionOf := make(map[string]string, len(actions))
	for _, a := range actions {
		actionOf[strings.ToLower(strings.TrimSpace(a.name))] = a.action
	}

	catalogue := view.TypeNodes()
	cat := indexTypes(catalogue)
	lookup := spellings(state.Nodes)
	for _, node := range plan.writes {
		lookup[strings.ToLower(node.Name)] = node.Name
	}

	set := postWriteTree(indexTypes(state.Nodes), plan.writes, lookup, view.Spelling, cat)
	children := childIndex(set)

	// The names the project holds once the install commits: the live rows plus
	// this pack's declarations. Anything else in a chain is a catalogue ancestor
	// the install materialises — the test resolveParentChain applies.
	held := spellings(state.Nodes)
	for _, node := range plan.writes {
		held[strings.ToLower(node.Name)] = node.Name
	}

	out := make([]PackTreeType, 0, len(plan.writes))
	for _, node := range plan.writes {
		entry := PackTreeType{
			Name:               node.Name,
			Parent:             node.Parent,
			Ancestors:          []string{},
			ProjectedAncestors: []string{},
			Reused:             plan.isLive(node.Name) && !plan.isProjected(node.Name),
			Action:             actionOf[strings.ToLower(node.Name)],
		}
		if resolver, err := NewTypeTreeResolver(treeNeighbourhood(set, children, node.Name)); err == nil {
			if chain, err := resolver.Ancestors(node.Name); err == nil {
				for _, ancestor := range chain {
					if ancestor == RootTypeName {
						continue
					}
					entry.Ancestors = append(entry.Ancestors, ancestor)
					if _, isHeld := held[strings.ToLower(ancestor)]; !isHeld {
						entry.ProjectedAncestors = append(entry.ProjectedAncestors, ancestor)
					}
				}
			}
		}
		out = append(out, entry)
	}
	return out
}

// blockedDeclarations names the declarations the install gate refuses on their
// own: a parent that resolves nowhere, and a property redeclared with a
// definition an ancestor it inherits from contradicts (D9). It applies
// treeParentForWrite and writePropertyConflict — the functions the gate applies
// — rather than parsing the gate's aggregate error, because the aggregate stops
// at the first bad declaration and a page has to name every one.
//
// The property answer is what closes the whole-set refusal for a pack whose
// ancestor is not in the pack. A discovery child inherits the catalogue chain
// the install projection materialises, so the contradiction is reachable for a
// parent the pack does not carry; before this, the page reported it as one
// sentence about the pack and named no type to fix. The write set here is the
// one planInstallTypeTree proves (packTypeWrites over the effective definitions
// a merge/skip writes), so the type named is the type the gate refuses.
func blockedDeclarations(declarations, effective map[string]json.RawMessage, preserved map[string]bool, state TypeTreeState, view CatalogueView) []PackTreeBlockedType {
	live := indexTypes(state.Nodes)
	lookup := spellings(state.Nodes)
	names := sortedKeys(declarations)
	for _, name := range names {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			lookup[strings.ToLower(trimmed)] = trimmed
		}
	}

	out := []PackTreeBlockedType{}
	for _, name := range names {
		node := TypeNodeFromDefinition(name, declarations[name])
		node.Name = strings.TrimSpace(name)
		// The install's create default, applied before the gate: a declaration
		// with no parent is a child of the reserved root unless the project holds
		// an edge for it (design D7).
		if node.Name != RootTypeName && node.Parent == "" {
			if stored, held := state.ParentOf(node.Name); !held || stored == "" {
				node.Parent = RootTypeName
			}
		}
		if _, err := treeParentForWrite(node, live, lookup, view.Spelling); err != nil {
			out = append(out, PackTreeBlockedType{TypeName: node.Name, Reason: refusalMessage(err)})
		}
	}

	// The property check reads the same tree the gate reads: every declaration's
	// edge normalised the gate's way, over the stored rows plus the catalogue
	// closure. A declaration whose own parent is refused above is left out —
	// there is nothing for it to inherit, and it already has its entry.
	writes := packTypeWrites(state, declarations, effective, false)
	normalised := make([]TypeNode, 0, len(writes))
	for _, w := range writes {
		parent, err := treeParentForWrite(w, live, lookup, view.Spelling)
		if err != nil {
			continue
		}
		w.Parent = parent
		normalised = append(normalised, w)
	}
	if len(normalised) == 0 {
		return out
	}

	cat := indexTypes(view.TypeNodes())
	set := postWriteTree(live, normalised, lookup, view.Spelling, cat)
	children := childIndex(set)
	for _, w := range normalised {
		resolver, err := NewTypeTreeResolver(treeNeighbourhood(set, children, w.Name))
		if err != nil {
			// A neighbourhood the gate refuses for its shape (a cycle, an
			// over-deep chain) is the whole-set refusal, not this declaration's
			// property.
			continue
		}
		if err := writePropertyConflict(resolver, set, w, preserved); err != nil {
			out = append(out, PackTreeBlockedType{TypeName: w.Name, Reason: refusalMessage(err)})
		}
	}
	return out
}

// catalogueView loads the shipped catalogue as the tree code reads it.
func catalogueView() (CatalogueView, error) {
	cat, err := catalog.Load()
	if err != nil {
		return CatalogueView{}, apperror.NewInternal("load the shipped object-type catalogue", err)
	}
	return NewCatalogueView(cat), nil
}

// refusalMessage is an error's user-facing sentence: the message of an apperror
// without its code prefix, or the error's own text.
func refusalMessage(err error) string {
	if appErr, ok := errors.AsType[*apperror.Error](err); ok && appErr.Message != "" {
		return appErr.Message
	}
	return err.Error()
}

// sortedKeys returns a map's keys sorted, so a review names types in the same
// order on every read.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
