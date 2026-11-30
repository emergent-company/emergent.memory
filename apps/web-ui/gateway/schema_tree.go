package main

import (
	"sort"
	"strings"
)

// --- object-type tree (Schema page) ---

// objectTypeNode is one object type in the Schema page's tree. MissingParent is
// set when the type declares a parent that is not in the compiled set (and is
// not the reserved root), so the node is attached to the header and the page can
// say why rather than let the type disappear.
type objectTypeNode struct {
	Type          CompiledType
	Children      []*objectTypeNode
	MissingParent string
}

// objectTypeTree is the Schema page's object-type hierarchy. RootName is the
// reserved root derived from the data (never a literal): the terminal element of
// a type's resolved ancestor chain. It is empty when no compiled type carries a
// chain, in which case the header falls back to a generic label.
type objectTypeTree struct {
	RootName string
	Roots    []*objectTypeNode
}

// headerLabel is the tree header's visible name. The reserved root is shown by
// its own name when the data resolves it, never spelled as a constant.
func (t objectTypeTree) headerLabel() string {
	if t.RootName != "" {
		return t.RootName
	}
	return "Top-level types"
}

// rootTypeName derives the reserved root's name from the compiled data. A type
// that declares no parent is, by the server's contract, a child of the root, so
// its chain's terminal element is the root. When no such type exists (a tree
// whose leaves all declare parents, e.g. a discovery-applied chain) the most
// common terminal wins, with a deterministic tie-break.
//
// The gateway cannot import the server's root constant, and spelling the literal
// here would trip scripts/preflight/type-root-literal.sh, so this derivation is
// the only source of the name.
func rootTypeName(types []CompiledType) string {
	for _, t := range types {
		if t.Parent == "" && len(t.Ancestors) > 0 {
			return t.Ancestors[len(t.Ancestors)-1]
		}
	}
	counts := map[string]int{}
	for _, t := range types {
		if len(t.Ancestors) == 0 {
			continue
		}
		counts[t.Ancestors[len(t.Ancestors)-1]]++
	}
	best, bestCount := "", 0
	for name, count := range counts {
		if count > bestCount || (count == bestCount && name < best) {
			best, bestCount = name, count
		}
	}
	return best
}

// buildObjectTypeTree assembles the parent/child hierarchy from the compiled
// set. Every visible type is placed exactly once: under its declared parent, at
// the tree root when it declares no parent (or names the root), and at the tree
// root with MissingParent set when its parent is not compiled.
//
// A compiled row named like the reserved root is the root itself, not an
// installed type: it is folded into the header (task 9.2) rather than rendered
// as a card. The only way such a row exists is the #1433–#1515 install window,
// and the backfill removes it; folding keeps the page correct either way, and
// nothing is lost because the header represents it.
//
// The server refuses a cycle, but a tree built from persisted data must not lose
// a type to one: any node the attach pass cannot place is promoted to the root
// with its declared parent recorded, rather than dropped.
func buildObjectTypeTree(types []CompiledType) objectTypeTree {
	tree := objectTypeTree{RootName: rootTypeName(types)}
	nodes := make(map[string]*objectTypeNode, len(types))
	order := make([]string, 0, len(types))
	for _, t := range types {
		if t.Shadowed || t.Name == "" || t.Name == tree.RootName {
			continue
		}
		if _, seen := nodes[t.Name]; seen {
			continue
		}
		nodes[t.Name] = &objectTypeNode{Type: t}
		order = append(order, t.Name)
	}

	placed := make(map[string]bool, len(nodes))
	for _, name := range order {
		n := nodes[name]
		if n.Type.Parent == "" || n.Type.Parent == tree.RootName {
			tree.Roots = append(tree.Roots, n)
			placed[name] = true
		}
	}
	// Attach in dependency order: a node can only be a child once its parent is
	// placed, which also makes a cycle self-limiting.
	for progress := true; progress; {
		progress = false
		for _, name := range order {
			if placed[name] {
				continue
			}
			parent := nodes[name].Type.Parent
			p, ok := nodes[parent]
			if !ok || !placed[parent] || p == nodes[name] {
				continue
			}
			p.Children = append(p.Children, nodes[name])
			placed[name] = true
			progress = true
		}
	}
	// Anything still unplaced either names a missing parent or sits in a cycle.
	// Promote it to the root so it is still reachable.
	for _, name := range order {
		if placed[name] {
			continue
		}
		n := nodes[name]
		n.MissingParent = n.Type.Parent
		tree.Roots = append(tree.Roots, n)
		placed[name] = true
	}

	sortObjectTypeNodes(tree.Roots)
	for _, n := range nodes {
		sortObjectTypeNodes(n.Children)
	}
	return tree
}

// sortObjectTypeNodes orders sibling nodes by display label, then key, so the
// tree is stable between requests.
func sortObjectTypeNodes(nodes []*objectTypeNode) {
	sort.SliceStable(nodes, func(i, j int) bool {
		li := strings.ToLower(compiledTypeLabel(nodes[i].Type))
		lj := strings.ToLower(compiledTypeLabel(nodes[j].Type))
		if li != lj {
			return li < lj
		}
		return nodes[i].Type.Name < nodes[j].Type.Name
	})
}

// --- parent picker (object-type editor) ---

// parentOption is one selectable parent in the object-type editor. Value "" is
// "top level" (no parent), which is why the form posts an explicit parent_set
// marker: an empty selection is a deliberate clear, not an omitted field.
type parentOption struct {
	Value string
	Label string
}

// parentNoneOption is the first option in every picker: clearing the parent.
const parentNoneOption = "(none — top level)"

// parentPickerOptions lists every legal parent for the type being edited: the
// top-level option plus each compiled type except the type itself, the reserved
// root (which is the top-level option, not a parent), and every descendant of
// the edited type. Offering a descendant would ask the server to reject a cycle,
// so the list refuses it up front.
func parentPickerOptions(types []CompiledType, self string) []parentOption {
	root := rootTypeName(types)
	descendants := descendantsOf(types, self)
	opts := []parentOption{{Value: "", Label: parentNoneOption}}
	for _, t := range types {
		if t.Shadowed || t.Name == "" || t.Name == self || t.Name == root {
			continue
		}
		if descendants[t.Name] {
			continue
		}
		opts = append(opts, parentOption{Value: t.Name, Label: parentOptionLabel(t)})
	}
	sort.SliceStable(opts[1:], func(i, j int) bool {
		return strings.ToLower(opts[1+i].Label) < strings.ToLower(opts[1+j].Label)
	})
	return opts
}

// descendantsOf returns every type below self. It follows the declared parent
// edges (which the write path guarantees are acyclic) and also honours a
// resolved ancestor chain that names self, so a payload whose parent edge is
// missing still cannot offer a descendant. self is never in the result.
func descendantsOf(types []CompiledType, self string) map[string]bool {
	out := map[string]bool{}
	children := map[string][]string{}
	for _, t := range types {
		if t.Name == "" || t.Name == self {
			continue
		}
		if t.Parent != "" {
			children[t.Parent] = append(children[t.Parent], t.Name)
		}
		for _, a := range t.Ancestors {
			if a == self {
				// A chain that names self proves descent even when the
				// parent edge is absent from this payload.
				children[self] = append(children[self], t.Name)
				break
			}
		}
	}
	var walk func(string)
	walk = func(name string) {
		for _, child := range children[name] {
			if out[child] {
				continue
			}
			out[child] = true
			walk(child)
		}
	}
	walk(self)
	delete(out, self)
	return out
}

// parentOptionLabel labels a parent option with the type's own ancestor chain
// (root-first) so two types with the same display name in different branches are
// distinguishable.
func parentOptionLabel(t CompiledType) string {
	label := compiledTypeLabel(t)
	if t.Name != label {
		label += " (" + t.Name + ")"
	}
	if len(t.Ancestors) == 0 {
		return label
	}
	chain := make([]string, 0, len(t.Ancestors))
	for i := len(t.Ancestors) - 1; i >= 0; i-- {
		chain = append(chain, t.Ancestors[i])
	}
	return label + " — " + strings.Join(chain, " > ")
}

// parentOptionValues reports whether value is one of options' values.
func parentOptionValues(options []parentOption, value string) bool {
	for _, o := range options {
		if o.Value == value {
			return true
		}
	}
	return false
}
