package schemas

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// ValidateTypeTree checks the six invariants of design D7 over the set a write
// would leave behind, and refuses the whole write when one of them fails.
//
// It is deliberately pure: it takes the project's live types, the shipped
// catalogue, and the proposed writes, and returns a validation error naming the
// offending types. Nothing here touches the database, so the registry handler,
// the pack install, the discovery apply and the manifest import all run the same
// rules (D7), and a test can exercise them without a project.
//
// It returns the write set to persist, normalised. Each Parent is replaced with
// the spelling the registry holds for that parent — a live row's, else the
// catalogue's — and a write that proposes no parent inherits the stored edge. The
// normalisation is the point, not a convenience: a caller that persisted the
// declared spelling of a case-variant parent would store an edge the resolver
// walks past (the registry is case-insensitive, the resolver is exact), and D5
// would project the catalogue's spelling beside an edge that names another.
//
// The returned set is the rows to write and nothing else. A write that changes an
// existing row's spelling resolves other rows' edges to the new spelling so the
// checks here see one tree, but those rows are not in the return value: a caller
// that persists a case-only rename has to re-point them itself, or leave the
// stored spelling alone.
//
// existing is the project's live registry as the resolver sees it: names as
// stored, parents as stored (empty when none), properties as declared.
// catalogue is the shipped catalogue the same way; a parent found only there is
// accepted because the write projects it, and its own ancestor chain and
// definitions are added to the set the cycle, depth and property checks read
// (D5).
//
// A write whose Parent is empty proposes no parent, not "clear the parent": an
// update that omits the field preserves the stored edge, and a create defaults to
// the reserved root (D7). The caller resolves the create default before
// validating, so a non-root write that arrives with no parent and no stored
// parent is a second root and is refused.
//
// The cycle, depth and root-shape checks are answered by TypeTreeResolver over the
// post-write set rather than by a second walk here: one implementation of the walk
// is what keeps a write the validator accepts from being a tree the read path
// resolves differently (D10). They are scoped to the written type, its ancestors
// and its descendants — the part of the tree a write can change — so a row that is
// already broken somewhere else in the project is the reconciliation's finding and
// does not refuse every write in the project.
func ValidateTypeTree(existing, catalogue, writes []TypeNode) ([]TypeNode, error) {
	return validateTypeTree(existing, catalogue, writes, nil)
}

// validateTypeTree is ValidateTypeTree with the names whose stored definition the
// caller keeps (see planTypeTree). Their edges are proved like any other write's;
// their definitions are not.
func validateTypeTree(existing, catalogue, writes []TypeNode, preserved map[string]bool) ([]TypeNode, error) {
	if len(writes) == 0 {
		return nil, nil
	}

	live := indexTypes(existing)
	cat := indexTypes(catalogue)
	catSpellings := spellings(catalogue)

	// The names this request will store. A written spelling wins over the stored
	// one, so a parent that names a type the same request rewrites resolves to the
	// spelling that request persists instead of to a row it replaces.
	lookup := spellings(existing)
	for _, w := range writes {
		if name := strings.TrimSpace(w.Name); name != "" {
			lookup[strings.ToLower(name)] = name
		}
	}

	// Checks 1, 2 and the root half of 4, write by write, producing the set to
	// persist. One type written twice is refused when the parents differ; with the
	// same parent the last definition wins (D10's precedence), and the caller stores
	// that one row.
	normalised := make([]TypeNode, 0, len(writes))
	seen := make(map[string]int, len(writes))
	for _, w := range writes {
		w.Name = strings.TrimSpace(w.Name)
		if w.Name == "" {
			return nil, apperror.NewValidation("a type write has an empty name")
		}
		parent, err := treeParentForWrite(w, live, lookup, catSpellings)
		if err != nil {
			return nil, err
		}
		w.Parent = parent

		key := strings.ToLower(w.Name)
		if at, ok := seen[key]; ok {
			if normalised[at].Parent != parent {
				return nil, apperror.NewValidationf(
					"type %q is written twice with different parents (%q and %q)",
					normalised[at].Name, normalised[at].Parent, parent)
			}
			// Same parent: the last definition wins, which is the precedence the
			// compiled view and the install path apply to one name (D10), so a write
			// set fed through here cannot disagree with the definition an install of
			// the same set would keep.
			normalised[at] = w
			continue
		}
		seen[key] = len(normalised)
		normalised = append(normalised, w)
	}

	// The tree the resolver will see after the write: the written set over the
	// stored rows, plus the catalogue closure of every ancestor the project does
	// not hold.
	set := postWriteTree(live, normalised, lookup, catSpellings, cat)
	children := childIndex(set)

	// Checks 3, 4 and 5 over the part of that tree the write can change, and check
	// 6 against the ancestor set the resolver computes for it.
	for _, w := range normalised {
		resolver, err := NewTypeTreeResolver(treeNeighbourhood(set, children, w.Name))
		if err != nil {
			return nil, apperror.NewValidationf("type %q cannot be written: %v", w.Name, err)
		}
		if err := writePropertyConflict(resolver, set, w, preserved); err != nil {
			return nil, err
		}
	}

	return normalised, nil
}

// writePropertyConflict is check 6 for one write: the refusal when the write's
// declared properties contradict an inherited one.
//
// The resolver is the one built for the write's neighbourhood, so the caller
// that also proves the neighbourhood's shape (validateTypeTree) builds it once
// and shares it. A preserved row is skipped even here: the caller keeps its
// stored definition (the pack install's skip writes nothing), so its definition
// is not this call's to re-validate.
func writePropertyConflict(resolver *TypeTreeResolver, set map[string]TypeNode, w TypeNode, preserved map[string]bool) error {
	if preserved[strings.ToLower(w.Name)] {
		return nil
	}
	if len(w.Properties) == 0 || w.Parent == "" {
		return nil
	}
	if _, known := set[w.Parent]; !known {
		// A stored parent that resolves nowhere is a dangling edge: the read path
		// treats it as a terminal ancestor (D10), so there is nothing to inherit,
		// and the reconciliation reports the edge. Refusing here would make the
		// row un-updatable until that pass runs, which is how a property fix and a
		// repair end up blocked by each other.
		return nil
	}
	effective, err := resolver.Effective(w.Parent)
	if err != nil {
		return apperror.NewValidationf("type %q cannot be written: %v", w.Name, err)
	}
	return checkPropertyCompatibility(w, effective.Properties)
}

// treeParentForWrite normalises the parent a write proposes and applies check 2
// (the parent resolves) and check 4 (only the reserved root has none).
//
// An empty parent on an update means "keep the stored edge"; on a create the
// caller has already defaulted it to the root, so an empty parent with no stored
// row is the second-root case in D7's list.
func treeParentForWrite(w TypeNode, live map[string]TypeNode, lookup, catSpellings map[string]string) (string, error) {
	declared := strings.TrimSpace(w.Parent)

	if w.Name == RootTypeName {
		if declared != "" {
			return "", apperror.NewValidationf(
				"the reserved root %q may not declare a parent (%q)", w.Name, declared)
		}
		return "", nil
	}

	if declared == "" {
		stored, ok := live[strings.ToLower(w.Name)]
		if !ok || strings.TrimSpace(stored.Parent) == "" {
			return "", apperror.NewValidationf(
				"type %q has no parent; only the reserved root %q may have none",
				w.Name, RootTypeName)
		}
		// The update keeps the stored edge; it is normalised like a declared one, so
		// the checks run over the tree the read path will walk.
		return resolvedEdge(stored.Parent, w.Name, lookup, catSpellings), nil
	}

	resolved, ok := ResolveTypeName(declared, lookup, catSpellings)
	if !ok {
		return "", apperror.NewValidationf(
			"type %q declares parent %q, which is neither a live type in the project nor a catalogue type",
			w.Name, declared)
	}
	return resolved, nil
}

// postWriteTree is the tree the resolver sees after the write, keyed by exact
// name. A write replaces the stored row it names case-insensitively, because the
// registry holds one live row per folded name.
func postWriteTree(live map[string]TypeNode, writes []TypeNode, lookup, catSpellings map[string]string, cat map[string]TypeNode) map[string]TypeNode {
	set := make(map[string]TypeNode, len(live)+len(writes)+len(cat))
	for _, n := range live {
		n.Name = strings.TrimSpace(n.Name)
		if n.Name == "" {
			continue
		}
		n.Parent = resolvedEdge(n.Parent, n.Name, lookup, catSpellings)
		set[n.Name] = n
	}
	for _, n := range writes {
		if stored, ok := live[strings.ToLower(n.Name)]; ok && stored.Name != n.Name {
			delete(set, stored.Name)
		}
		set[n.Name] = n
	}
	addCatalogueClosure(set, cat, catSpellings)
	return set
}

// resolvedEdge returns the spelling an edge stands for, or the edge unchanged when
// it resolves nowhere: a dangling edge is the reconciliation's finding (it reports
// it), and a write is not the place to invent a target for one.
func resolvedEdge(parent, name string, lookup, catSpellings map[string]string) string {
	parent = strings.TrimSpace(parent)
	if parent == "" || name == RootTypeName {
		return ""
	}
	if resolved, ok := ResolveTypeName(parent, lookup, catSpellings); ok {
		return resolved
	}
	return parent
}

// addCatalogueClosure adds the catalogue's node for every parent the set
// references but does not hold, and then for that node's parent, so a projected
// chain is present in full rather than ending at the first uninstalled ancestor.
// The reserved root is always added when the catalogue has it: it is implicit, and
// a walk that cannot find it cannot count depth or recognise a root.
func addCatalogueClosure(set map[string]TypeNode, cat map[string]TypeNode, catSpellings map[string]string) {
	rootKey := strings.ToLower(RootTypeName)
	if root, ok := cat[rootKey]; ok {
		if _, exists := set[RootTypeName]; !exists {
			root.Name = RootTypeName
			root.Parent = ""
			set[RootTypeName] = root
		}
	}

	queue := make([]string, 0, len(set))
	for name := range set {
		queue = append(queue, name)
	}
	sort.Strings(queue)

	// Bounded: a catalogue whose own chain is a cycle terminates here, and the
	// resolver reports the cycle over the closure this produced.
	for hops := 0; hops <= MaxTypeTreeDepth+1 && len(queue) > 0; hops++ {
		next := make([]string, 0, 4)
		for _, name := range queue {
			parent := strings.TrimSpace(set[name].Parent)
			if parent == "" {
				continue
			}
			if _, ok := set[parent]; ok {
				continue
			}
			key := strings.ToLower(parent)
			if key == rootKey {
				// A case variant of the reserved root with no exact node: the root
				// stands for it, so the edge points at the root's spelling.
				if _, ok := set[RootTypeName]; ok {
					n := set[name]
					n.Parent = RootTypeName
					set[name] = n
				}
				continue
			}
			ancestor, ok := cat[key]
			if !ok {
				continue // dangling: a terminal ancestor, as the read path treats it
			}
			ancestor.Name = catSpellings[key]
			ancestor.Parent = resolvedEdge(ancestor.Parent, ancestor.Name, catSpellings, catSpellings)
			if _, exists := set[ancestor.Name]; exists {
				continue
			}
			set[ancestor.Name] = ancestor
			next = append(next, ancestor.Name)
		}
		queue = next
	}
}

// childIndex maps an exact parent name to its children, sorted. Parents in the set
// are canonical spellings, so no folding is needed or wanted here: a project row
// spelled differently from the root is a distinct type, not the root.
func childIndex(set map[string]TypeNode) map[string][]string {
	children := make(map[string][]string, len(set))
	for name, n := range set {
		parent := strings.TrimSpace(n.Parent)
		if parent == "" || name == RootTypeName {
			continue
		}
		children[parent] = append(children[parent], name)
	}
	for parent := range children {
		sort.Strings(children[parent])
	}
	return children
}

// treeNeighbourhood returns the nodes a write can change: the written type first,
// then its ancestor chain nearest-first, then every type below it. The written type
// leads so a resolver refusal names it when it is the one at fault, and the order
// is otherwise fixed, so the same write refuses the same way on every run.
//
// A break that is not on this type's chain or below it cannot be caused by the
// write, so it is left out; including the whole tree would let one broken row
// elsewhere refuse every write in the project.
func treeNeighbourhood(set map[string]TypeNode, children map[string][]string, name string) []TypeNode {
	out := make([]TypeNode, 0, 8)
	seen := make(map[string]bool, 8)
	add := func(n string) bool {
		if seen[n] {
			return false
		}
		node, ok := set[n]
		if !ok {
			return false
		}
		seen[n] = true
		out = append(out, node)
		return true
	}

	add(name)
	for cur, hops := strings.TrimSpace(set[name].Parent), 0; cur != "" && hops <= MaxTypeTreeDepth+1; hops++ {
		if !add(cur) {
			break
		}
		cur = strings.TrimSpace(set[cur].Parent)
	}

	queue := append([]string(nil), children[name]...)
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if !add(cur) {
			continue
		}
		queue = append(queue, children[cur]...)
	}
	return out
}

// indexTypes keys nodes by their folded name. The registry's uniqueness is
// case-insensitive, so the validator must be too: a write for "Person" finds the
// stored "person" rather than looking past it.
func indexTypes(nodes []TypeNode) map[string]TypeNode {
	index := make(map[string]TypeNode, len(nodes))
	for _, n := range nodes {
		name := strings.TrimSpace(n.Name)
		if name == "" {
			continue
		}
		index[strings.ToLower(name)] = n
	}
	return index
}

// spellings maps a folded name to the spelling the set stores for it.
func spellings(nodes []TypeNode) map[string]string {
	out := make(map[string]string, len(nodes))
	for _, n := range nodes {
		name := strings.TrimSpace(n.Name)
		if name == "" {
			continue
		}
		out[strings.ToLower(name)] = name
	}
	return out
}

// checkPropertyCompatibility refuses a write that redeclares an inherited
// property with a different type or format (D9).
func checkPropertyCompatibility(w TypeNode, inherited map[string]json.RawMessage) error {
	keys := make([]string, 0, len(w.Properties))
	for key := range w.Properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		ancestor, ok := inherited[key]
		if !ok {
			continue
		}
		if DeclarationsCompatible(w.Properties[key], ancestor) {
			continue
		}
		return apperror.NewValidationf(
			"type %q redeclares property %q as %s, but its ancestor declares it as %s",
			w.Name, key, describeDeclaration(w.Properties[key]), describeDeclaration(ancestor))
	}
	return nil
}

// DeclarationsCompatible reports whether two JSON-schema property declarations
// can coexist on one key. They must agree on every field both declare — the
// fields that change what a value may be, `type` and `format` — while a field
// only one of them declares is not a conflict (a child may narrow a description
// or add an enum).
//
// It is exported because the write validator and the collision merge must agree:
// a write this accepts must not be a definition the install path later calls
// incompatible.
func DeclarationsCompatible(a, b json.RawMessage) bool {
	return DeclarationMapsCompatible(decodeDeclaration(a), decodeDeclaration(b))
}

// DeclarationMapsCompatible is DeclarationsCompatible for declarations that are
// already decoded — the form the collision merge holds them in.
func DeclarationMapsCompatible(a, b map[string]any) bool {
	return sameDeclarationField(a, b, "type") && sameDeclarationField(a, b, "format")
}

func decodeDeclaration(raw json.RawMessage) map[string]any {
	var m map[string]any
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

func sameDeclarationField(a, b map[string]any, field string) bool {
	av, aok := a[field]
	bv, bok := b[field]
	if !aok || !bok {
		return true
	}
	return fmt.Sprint(av) == fmt.Sprint(bv)
}

// describeDeclaration renders a declaration for an error message: the fields that
// decide compatibility, or the raw value when it is not an object.
func describeDeclaration(raw json.RawMessage) string {
	m := decodeDeclaration(raw)
	if m == nil {
		if len(raw) == 0 {
			return "an empty declaration"
		}
		return string(raw)
	}
	parts := make([]string, 0, 2)
	for _, field := range []string{"type", "format"} {
		if v, ok := m[field]; ok {
			parts = append(parts, fmt.Sprintf("%s=%v", field, v))
		}
	}
	if len(parts) == 0 {
		return "no type or format"
	}
	return strings.Join(parts, " ")
}
