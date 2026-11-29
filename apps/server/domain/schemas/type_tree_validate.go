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
// existing is the project's live registry as the resolver sees it: names as
// stored, parents as stored (empty when none), properties as declared.
// catalogue is the shipped catalogue the same way; a parent found only there is
// accepted because the write projects it, and its own ancestor chain and
// definitions are added to the set the cycle, depth and property checks read
// (D5).
//
// A write whose Parent is empty proposes no parent, not "clear the parent": an
// update that omits the field preserves the stored edge, and a create defaults to
// the reserved root (D7). The caller resolves those defaults before validating,
// so a non-root write that arrives with no parent and no stored parent is a
// second root and is refused.
//
// The cycle, depth and root-shape checks are answered by TypeTreeResolver over the
// post-write set rather than by a second walk here: one implementation of the walk
// is what keeps a write the validator accepts from being a tree the read path
// resolves differently (D10).
func ValidateTypeTree(existing, catalogue, writes []TypeNode) error {
	if len(writes) == 0 {
		return nil
	}

	live := indexTypes(existing)
	cat := indexTypes(catalogue)

	// Check 1: one parent per type. A write set that carries the same type twice
	// cannot say which parent wins, so it is refused rather than resolved by
	// order. Two writes that agree are redundant, not contradictory.
	proposed := make(map[string]TypeNode, len(writes))
	for _, w := range writes {
		key := strings.ToLower(w.Name)
		if key == "" {
			return apperror.NewValidation("a type write has an empty name")
		}
		if prev, ok := proposed[key]; ok && strings.TrimSpace(prev.Parent) != strings.TrimSpace(w.Parent) {
			return apperror.NewValidationf(
				"type %q is written twice with different parents (%q and %q)",
				prev.Name, prev.Parent, w.Parent)
		}
		proposed[key] = w
	}

	// The set the write leaves behind: live rows, overlaid with the writes. A
	// write that proposes no parent keeps the stored edge rather than clearing it
	// (D7), so the overlay must carry the stored parent forward — otherwise an
	// ordinary update would read as a second root.
	post := make(map[string]TypeNode, len(live)+len(proposed))
	for k, n := range live {
		post[k] = n
	}
	for k, n := range proposed {
		if strings.TrimSpace(n.Parent) == "" {
			if stored, ok := live[k]; ok {
				n.Parent = stored.Parent
			}
		}
		post[k] = n
	}

	for _, w := range writes {
		declared := strings.TrimSpace(w.Parent)

		// Check 4 (continued): the reserved root is the one type with no parent,
		// so a write to it may not declare one.
		if w.Name == RootTypeName {
			if declared != "" {
				return apperror.NewValidationf(
					"the reserved root %q may not declare a parent (%q)", w.Name, declared)
			}
			continue
		}

		// Check 4: a type other than the reserved root may not be left without a
		// parent. The caller defaults a create to the root and preserves a stored
		// edge on update, so reaching this means a write proposed no parent for a
		// type that has none — a second root.
		if declared == "" {
			if post[strings.ToLower(w.Name)].parentSpelling() == "" {
				return apperror.NewValidationf(
					"type %q has no parent; only the reserved root %q may have none",
					w.Name, RootTypeName)
			}
			continue
		}

		// Check 2: the parent resolves in the post-write registry, or in the
		// catalogue (which the write projects), or the row is refused.
		if resolveTreeName(declared, post, cat) == "" {
			return apperror.NewValidationf(
				"type %q declares parent %q, which is neither a live type in the project nor a catalogue type",
				w.Name, declared)
		}
	}

	// Checks 3, 5 and 4 (exactly one root) over the whole post-write set, so a
	// re-parent that pushes an existing subtree past the depth bound is refused
	// even when the written type's own chain is short.
	written := make([]string, 0, len(proposed))
	for key := range proposed {
		written = append(written, key)
	}
	sort.Strings(written)
	resolver, err := NewTypeTreeResolver(treeNodes(post, cat, written))
	if err != nil {
		return apperror.NewValidationf("%v", err)
	}

	// Check 6: an own property may override an ancestor's only with the same type
	// and format (D9). The ancestor set is the resolver's, so it includes the
	// whole catalogue closure the write projects and a nearer declaration wins
	// exactly as it does at read time.
	for _, w := range writes {
		if len(w.Properties) == 0 {
			continue
		}
		declared := strings.TrimSpace(w.Parent)
		if declared == "" || w.Name == RootTypeName {
			continue
		}
		parent := resolveTreeName(declared, post, cat)
		eff, err := resolver.Effective(parent)
		if err != nil {
			return apperror.NewValidationf("%v", err)
		}
		if err := checkPropertyCompatibility(w, eff.Properties); err != nil {
			return err
		}
	}

	return nil
}

// parentSpelling returns the parent a node declares, trimmed.
func (n TypeNode) parentSpelling() string {
	return strings.TrimSpace(n.Parent)
}

// indexTypes keys nodes by their folded name. The registry's uniqueness is
// case-insensitive, so the validator must be too: a write for "Person" resolves a
// stored "person" instead of looking past it.
func indexTypes(nodes []TypeNode) map[string]TypeNode {
	index := make(map[string]TypeNode, len(nodes))
	for _, n := range nodes {
		index[strings.ToLower(n.Name)] = n
	}
	return index
}

// resolveTreeName returns the spelling a parent name resolves to, or "" when it
// resolves nowhere. Live and proposed spellings win over the catalogue's, because
// a catalogue type the project already holds is that project's row.
func resolveTreeName(name string, post, cat map[string]TypeNode) string {
	key := strings.ToLower(strings.TrimSpace(name))
	if n, ok := post[key]; ok {
		return n.Name
	}
	if n, ok := cat[key]; ok {
		return n.Name
	}
	return ""
}

// treeNodes flattens the post-write set into resolver input and adds the catalogue
// closure of every parent the project does not hold, so a projected ancestor
// contributes its own parent and definition. That closure is what makes a
// multi-hop catalogue chain visible to the cycle, depth and property checks
// instead of ending at the first uninstalled ancestor.
//
// Two normalisations keep a legacy stored state from refusing every write: a row
// that spells the reserved root in another case is given no parent (the read path
// resolves it that way), and the reserved root itself is treated as parentless
// even if a stored edge says otherwise — the reconciliation repairs that, and a
// write is not the place to fail for it.
func treeNodes(post, cat map[string]TypeNode, written []string) []TypeNode {
	rootKey := strings.ToLower(RootTypeName)
	out := make([]TypeNode, 0, len(post)+len(cat))
	seen := make(map[string]bool, len(post)+len(cat))

	// The written types come first, in a stable order, so a refusal names the
	// type the request is about rather than whichever row the resolver happened to
	// reach first: the resolver reports the first offending node in its input
	// order, and a written type is always the interesting one when it is at fault.
	rest := make([]string, 0, len(post))
	for key := range post {
		rest = append(rest, key)
	}
	sort.Strings(rest)
	ordered := append(append([]string{}, written...), rest...)
	for _, key := range ordered {
		n, ok := post[key]
		if !ok || seen[key] {
			continue
		}
		if key == rootKey {
			n.Parent = ""
		}
		out = append(out, n)
		seen[key] = true
	}

	var add func(name string, depth int)
	add = func(name string, depth int) {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" || seen[key] || depth > MaxTypeTreeDepth+1 {
			return
		}
		n, ok := cat[key]
		if !ok {
			return
		}
		if key == rootKey {
			n.Parent = ""
		}
		seen[key] = true
		out = append(out, n)
		add(n.Parent, depth+1)
	}
	for _, n := range post {
		if _, ok := seen[strings.ToLower(strings.TrimSpace(n.parentSpelling()))]; !ok {
			add(n.parentSpelling(), 0)
		}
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
