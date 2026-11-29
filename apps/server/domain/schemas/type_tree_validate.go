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
// accepted, because the write projects it (D5).
//
// A write whose Parent is empty proposes no parent, not "clear the parent": an
// update that omits the field preserves the stored edge, and a create defaults to
// the reserved root (D7). The caller resolves those defaults before validating,
// so a non-root write that arrives with no parent and no stored parent is a
// second root and is refused.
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
		if prev, ok := proposed[key]; ok && prev.Parent != w.Parent {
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

	// parentOf is the edge a row will have after the write.
	parentOf := func(key string) string {
		return strings.TrimSpace(post[key].Parent)
	}

	for _, w := range writes {
		key := strings.ToLower(w.Name)
		declared := strings.TrimSpace(w.Parent)

		// Check 4: a type other than the reserved root may not be left without a
		// parent. The caller defaults a create to the root and preserves a stored
		// edge on update, so reaching this means a write proposed no parent for a
		// type that has none — a second root.
		if declared == "" && parentOf(key) == "" && w.Name != RootTypeName {
			return apperror.NewValidationf(
				"type %q has no parent; only the reserved root %q may have none",
				w.Name, RootTypeName)
		}

		// Check 4 (continued): the reserved root is the one type with no parent,
		// so a write to it may not declare one.
		if w.Name == RootTypeName {
			if declared != "" {
				return apperror.NewValidationf(
					"the reserved root %q may not declare a parent (%q)", w.Name, declared)
			}
			continue
		}
		if declared == "" {
			continue
		}

		// Check 2: the parent resolves in the post-write registry, or in the
		// catalogue (which the write projects), or the row is refused.
		resolved := resolveTreeName(declared, post, cat)
		if resolved == "" {
			return apperror.NewValidationf(
				"type %q declares parent %q, which is neither a live type in the project nor a catalogue type",
				w.Name, declared)
		}

		// Check 5: the chain the write creates must fit MaxTypeTreeDepth. It runs
		// before the cycle walk so a too-deep chain reports as too deep, not as a
		// walk that failed to terminate.
		if err := checkTreeDepth(key, resolved, parentOf, post, cat); err != nil {
			return err
		}

		// Check 3: walking up from the new parent must not reach the type being
		// written.
		if err := checkTreeCycle(key, resolved, parentOf, post, cat); err != nil {
			return err
		}

		// Check 6: an own property may override an ancestor's only with the same
		// type and format (D9); an override that changes either is refused when
		// the type is written, not when an object is.
		if err := checkPropertyCompatibility(w, resolved, parentOf, post, cat); err != nil {
			return err
		}
	}

	return nil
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

// checkTreeCycle refuses a write whose parent chain reaches the type being
// written. The walk is bounded by MaxTypeTreeDepth so a pre-existing cycle in the
// stored data reports as a cycle rather than hanging the request.
func checkTreeCycle(key, parent string, parentOf func(string) string, post, cat map[string]TypeNode) error {
	seen := map[string]bool{key: true}
	cur := strings.ToLower(parent)
	for hops := 0; cur != ""; hops++ {
		if hops > MaxTypeTreeDepth {
			return nil // the depth check refuses it; this walk is only for cycles
		}
		if seen[cur] {
			name := key
			if n, ok := post[key]; ok {
				name = n.Name
			}
			return apperror.NewValidationf("type %q would be its own ancestor", name)
		}
		seen[cur] = true
		if cur == strings.ToLower(RootTypeName) {
			return nil
		}
		next := parentOf(cur)
		if next == "" {
			// A name the project or catalogue does not define terminates the walk;
			// check 2 refused an unresolved *parent*, and an unparented ancestor is
			// a legacy state the resolver treats as a child of the root.
			if _, ok := post[cur]; !ok {
				if _, ok := cat[cur]; !ok {
					return nil
				}
			}
			return nil
		}
		cur = strings.ToLower(next)
	}
	return nil
}

// checkTreeDepth refuses a write whose chain to the root is longer than
// MaxTypeTreeDepth. It walks the same edges as the cycle check.
func checkTreeDepth(key, parent string, parentOf func(string) string, post, cat map[string]TypeNode) error {
	depth := 1 // the write's own edge
	cur := strings.ToLower(parent)
	seen := map[string]bool{}
	for cur != "" && cur != strings.ToLower(RootTypeName) {
		if seen[cur] {
			return nil // the cycle check reports it
		}
		seen[cur] = true
		depth++
		if depth > MaxTypeTreeDepth {
			name := key
			if n, ok := post[key]; ok {
				name = n.Name
			}
			return apperror.NewValidationf(
				"type %q would sit more than %d levels below the root", name, MaxTypeTreeDepth)
		}
		next := parentOf(cur)
		if next == "" {
			if _, ok := post[cur]; !ok {
				if _, ok := cat[cur]; !ok {
					return nil
				}
				// A catalogue ancestor with no parent adopts under the root.
				depth++
			}
			cur = ""
			continue
		}
		cur = strings.ToLower(next)
	}
	return nil
}

// checkPropertyCompatibility refuses a write that redeclares an ancestor's
// property with a different type or format (D9). Both declarations are read from
// the same post-write set the resolver will use, so an override accepted here is
// one the read path can honour.
func checkPropertyCompatibility(w TypeNode, parent string, parentOf func(string) string, post, cat map[string]TypeNode) error {
	if len(w.Properties) == 0 {
		return nil
	}
	ancestor, err := effectiveAncestorProperties(parent, parentOf, post, cat)
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(w.Properties))
	for key := range w.Properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		inherited, ok := ancestor[key]
		if !ok {
			continue
		}
		own := w.Properties[key]
		if DeclarationsCompatible(own, inherited) {
			continue
		}
		return apperror.NewValidationf(
			"type %q redeclares property %q as %s, but its ancestor declares it as %s",
			w.Name, key, describeDeclaration(own), describeDeclaration(inherited))
	}
	return nil
}

// effectiveAncestorProperties merges the declared properties of every ancestor of
// parent, nearest first so a nearer declaration wins, exactly as the resolver
// does (D9).
func effectiveAncestorProperties(parent string, parentOf func(string) string, post, cat map[string]TypeNode) (map[string]json.RawMessage, error) {
	merged := map[string]json.RawMessage{}
	cur := strings.ToLower(parent)
	seen := map[string]bool{}
	for hops := 0; cur != ""; hops++ {
		if hops > MaxTypeTreeDepth {
			return nil, apperror.NewValidationf("the parent chain does not terminate within %d steps", MaxTypeTreeDepth)
		}
		if seen[cur] {
			return nil, apperror.NewValidationf("the parent chain of %q contains a cycle", parent)
		}
		seen[cur] = true

		node, ok := post[cur]
		if !ok {
			node, ok = cat[cur]
		}
		if ok {
			for key, decl := range node.Properties {
				if _, exists := merged[key]; !exists {
					merged[key] = decl
				}
			}
		}
		if cur == strings.ToLower(RootTypeName) {
			break
		}
		next := parentOf(cur)
		if next == "" {
			if ok {
				// An installed ancestor with no parent resolves under the root.
				next = RootTypeName
			} else {
				break
			}
		}
		cur = strings.ToLower(next)
	}
	return merged, nil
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
