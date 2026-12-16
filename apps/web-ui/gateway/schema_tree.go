package main

import (
	"sort"
	"strings"
)

// --- object-type tree (Schema page) ---

// objectTypeNode is one object type in the Schema page's tree. MissingParent is
// set when the type declares a parent that is not in the compiled set (and is
// not the reserved root), so the node attaches to the header and the page can
// say why rather than let the type disappear. Cycle is set on the one member of
// a parent cycle the tree promotes to the top level; CycleParent is the member
// it declared as its parent, so the page can name the cycle rather than claim
// the parent is missing.
type objectTypeNode struct {
	Type          CompiledType
	Children      []*objectTypeNode
	MissingParent string
	Cycle         bool
	CycleParent   string
}

// objectTypeTree is the Schema page's object-type hierarchy. RootName is the
// reserved root derived from the data (never a literal): the terminal element of
// a type's resolved ancestor chain. It is empty when no compiled type carries a
// chain, in which case the header falls back to a generic label.
type objectTypeTree struct {
	// Root is the implicit reserved root descriptor from the compiled-types
	// response when the server sends one. Nil for an older server or a test
	// fixture that only carries ancestor chains, in which case RootName is
	// derived from the data.
	Root     *CompiledType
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

// rootTypeName derives the reserved root's name from the compiled data, and
// returns "" when the data does not corroborate one.
//
// The server's contract is that a type declaring no parent is a child of the
// root, so such a type's chain necessarily ends at the root; that is the strong
// signal and the normal case, and every unparented type must agree on it. A tree
// with no unparented type (a discovery-applied or projected chain) is accepted
// only when every chain ends at the same terminal and a projected row names that
// terminal as its declared parent — catalogue ancestors chain up to the root. A
// terminal that merely appears as an unknown parent is indistinguishable from
// the root in the compiled payload (both are names the set does not define), so
// it is not claimed: the header falls back to a generic label instead of
// asserting a root the data cannot prove.
//
// The gateway cannot import the server's root constant, and this file is outside
// scripts/preflight/type-root-literal.sh's apps/server scan, so the
// literal-free derivation here is verified by inspection, not by that gate.
func rootTypeName(types []CompiledType) string {
	if term := rootFromUnparented(types); term != "" {
		return term
	}
	terminal, ok := commonTerminal(types)
	if !ok {
		return ""
	}
	for _, t := range types {
		if t.Projected && t.Parent == terminal {
			// A projected catalogue ancestor names the root as its parent.
			return terminal
		}
	}
	return ""
}

// rootFromUnparented returns the root named by the types that declare no parent,
// or "" when there are none or they disagree (the payload would then contradict
// the server's contract, so no name is claimed).
func rootFromUnparented(types []CompiledType) string {
	root := ""
	for _, t := range types {
		if t.Parent != "" || len(t.Ancestors) == 0 {
			continue
		}
		term := t.Ancestors[len(t.Ancestors)-1]
		if term == "" {
			return ""
		}
		if root != "" && term != root {
			return ""
		}
		root = term
	}
	return root
}

// commonTerminal returns the single terminal element shared by every non-empty
// ancestor chain, or ok=false when chains disagree or none carry a chain.
func commonTerminal(types []CompiledType) (string, bool) {
	terminal, seen := "", false
	for _, t := range types {
		if len(t.Ancestors) == 0 {
			continue
		}
		term := t.Ancestors[len(t.Ancestors)-1]
		if term == "" {
			return "", false
		}
		if !seen {
			terminal, seen = term, true
			continue
		}
		if term != terminal {
			return "", false
		}
	}
	return terminal, seen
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
	return buildObjectTypeTreeWithRoot(nil, types)
}

// buildObjectTypeTreeWithRoot assembles the tree preferring the compiled
// root descriptor: when the server sends one, its name is the root whether or
// not ancestor chains are populated, so Thing is always visible as the root.
func buildObjectTypeTreeWithRoot(root *CompiledType, types []CompiledType) objectTypeTree {
	rootName := ""
	if root != nil && root.Name != "" {
		rootName = root.Name
	} else {
		rootName = rootTypeName(types)
	}
	tree := objectTypeTree{Root: root, RootName: rootName}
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
	// placed. When a pass makes no progress, break one cycle by promoting its
	// lexicographically smallest member to the top level (deterministically, so
	// the same data always produces the same tree), then attach again. A cycle
	// is a persisted state the reconciler refuses to create but can find, and it
	// must not be reported as a missing parent that is in fact present.
	for {
		progress := false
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
		if progress {
			continue
		}
		if !breakCycle(nodes, order, placed, &tree) {
			break
		}
	}
	// Anything still unplaced names a parent the compiled set does not define.
	// Promote it to the top level so the type is still reachable, and record the
	// missing parent for the page to explain.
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

// breakCycle finds one cycle among the unplaced nodes and promotes its
// lexicographically smallest member to the top level, so the rest of the cycle
// (and anything hanging off it) can attach on the next pass. It returns false
// when no unplaced node sits on a cycle, leaving the remaining nodes to be
// classified as missing-parent.
func breakCycle(nodes map[string]*objectTypeNode, order []string, placed map[string]bool, tree *objectTypeTree) bool {
	for _, start := range order {
		if placed[start] {
			continue
		}
		path := []string{}
		index := map[string]int{}
		cur := start
		for !placed[cur] {
			if at, ok := index[cur]; ok {
				cycle := path[at:]
				head := cycle[0]
				for _, name := range cycle[1:] {
					if name < head {
						head = name
					}
				}
				n := nodes[head]
				n.Cycle = true
				n.CycleParent = n.Type.Parent
				tree.Roots = append(tree.Roots, n)
				placed[head] = true
				return true
			}
			index[cur] = len(path)
			path = append(path, cur)
			parent, ok := nodes[nodes[cur].Type.Parent]
			if !ok {
				break
			}
			cur = parent.Type.Name
		}
	}
	return false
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
// distinguishable. A projected ancestor is still a legal parent (it exists in
// the compiled tree) but is not installed, so its option says so.
func parentOptionLabel(t CompiledType) string {
	label := compiledTypeLabel(t)
	if t.Name != label {
		label += " (" + t.Name + ")"
	}
	if len(t.Ancestors) > 0 {
		chain := make([]string, 0, len(t.Ancestors))
		for i := len(t.Ancestors) - 1; i >= 0; i-- {
			chain = append(chain, t.Ancestors[i])
		}
		label += " — " + strings.Join(chain, " > ")
	}
	if t.Projected {
		label += " · ancestor only"
	}
	return label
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
