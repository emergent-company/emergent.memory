package catalog

import "fmt"

// Projection is the endpoint-gated subset of the catalog for a set of type
// names. Relationships are active only when BOTH endpoints are requested;
// Deferred holds the rest (activate them later by re-projecting with the
// missing type added). Projected ancestors are endpoints, not requested
// activations, so they never activate an edge — see Project. Unknown names
// requested and Problems in the catalog itself are reported rather than
// silently dropped.
//
// Types is the closure: the requested types the catalog defines plus, for each
// of them, the ancestors the request did not name (Project adds them so every
// projected type's parent edge resolves). Both lists are in the catalog's own
// order, so Projected is the ancestor subsequence of Types and an install sees
// one deterministic order whatever order the caller named its types in.
type Projection struct {
	Types         []Type
	Relationships []Relationship
	Deferred      []Relationship
	Unknown       []string
	Problems      []string
	// Projected names the ancestors the closure added — the entries of Types the
	// caller did not request — so an install can report them separately from the
	// types it was asked for. It is in catalogue declaration order: deterministic
	// and the ancestor subsequence of Types, but not topologically sorted (an
	// ancestor can precede its own parent). It is empty when every requested
	// type's chain is already requested.
	Projected []string
}

// Project returns the projection for the requested type names. It is also the
// reconcile operation: call it with installed ∪ newly-requested types.
//
// A requested type's ancestors that are not themselves requested are included in
// Types up to and including the root, and named in Projected. An ancestor that
// IS requested is not duplicated and is not projected: the caller already asked
// for it. The relationship gate reads the requested set only, never the closure,
// so projecting an ancestor cannot activate an edge whose other endpoint was not
// requested.
func Project(cat *Catalog, requested []string) Projection {
	var proj Projection
	if cat == nil {
		return proj
	}
	byName := make(map[string]Type, len(cat.Types))
	for _, t := range cat.Types {
		byName[t.Name] = t
	}

	chosen := make(map[string]bool, len(requested))
	seenUnknown := make(map[string]bool)
	for _, name := range requested {
		if _, ok := byName[name]; !ok {
			if !seenUnknown[name] {
				seenUnknown[name] = true
				proj.Unknown = append(proj.Unknown, name)
			}
			continue
		}
		chosen[name] = true
	}

	// The closure set: an ancestor is projected only when the caller did not
	// request it. An unknown requested name contributes no walk — it has no
	// definition to start from — so Unknown keeps its meaning and order.
	projected := make(map[string]bool)
	for _, name := range requested {
		if !chosen[name] {
			continue
		}
		for _, ancestor := range ancestorsInCatalog(byName, name) {
			if chosen[ancestor] || projected[ancestor] {
				continue
			}
			projected[ancestor] = true
		}
	}

	for _, t := range cat.Types {
		if chosen[t.Name] || projected[t.Name] {
			proj.Types = append(proj.Types, t)
		}
	}
	named := make(map[string]bool, len(projected))
	for _, t := range cat.Types {
		if !projected[t.Name] || named[t.Name] {
			continue
		}
		named[t.Name] = true
		proj.Projected = append(proj.Projected, t.Name)
	}

	seenEdge := make(map[string]bool)
	for _, r := range cat.Relationships {
		pairs, err := expandPairs(r)
		if err != nil {
			proj.Problems = append(proj.Problems, err.Error())
			continue
		}
		for _, pair := range pairs {
			_, sourceKnown := byName[pair.SourceType]
			_, targetKnown := byName[pair.TargetType]
			if !sourceKnown || !targetKnown {
				proj.Problems = append(proj.Problems, fmt.Sprintf(
					"relationship %q references a type not in the catalog: %s -> %s",
					pair.Name, pair.SourceType, pair.TargetType))
				continue
			}
			key := relationshipKey(pair)
			if seenEdge[key] {
				continue
			}
			seenEdge[key] = true
			if chosen[pair.SourceType] && chosen[pair.TargetType] {
				proj.Relationships = append(proj.Relationships, pair)
			} else {
				proj.Deferred = append(proj.Deferred, pair)
			}
		}
	}
	return proj
}

// TypeDetail is one type with its hierarchy and the candidate relationships
// touching it (taxonomy browsing / a type picker).
type TypeDetail struct {
	Type                 Type           `json:"type"`
	Ancestors            []string       `json:"ancestors"`
	Children             []string       `json:"children"`
	RelatedRelationships []Relationship `json:"relatedRelationships"`
}

const maxAncestorDepth = 32

// ancestorsInCatalog returns the catalog-defined ancestors of name, nearest
// first, up to and including the root. It stops at the first parent the catalog
// does not define: a dangling edge is a catalog defect load() refuses, and there
// is no definition here to put in a projection. The walk is bounded the way
// Detail's is — Catalog's fields are exported, so a hand-built catalog can be
// cyclic and Project must not assume its input came from load (see
// TestProjectClosureCycleGuard).
func ancestorsInCatalog(byName map[string]Type, name string) []string {
	t, ok := byName[name]
	if !ok {
		return nil
	}
	var out []string
	seen := map[string]bool{name: true}
	for cur := t.Parent; cur != "" && len(out) < maxAncestorDepth; {
		if seen[cur] {
			break
		}
		parent, ok := byName[cur]
		if !ok {
			break
		}
		seen[cur] = true
		out = append(out, parent.Name)
		cur = parent.Parent
	}
	return out
}

// Detail returns the detail for a catalog type by name. ok is false when the
// name is not in the catalog.
func Detail(cat *Catalog, name string) (*TypeDetail, bool) {
	if cat == nil {
		return nil, false
	}
	byName := make(map[string]Type, len(cat.Types))
	for _, t := range cat.Types {
		byName[t.Name] = t
	}
	t, ok := byName[name]
	if !ok {
		return nil, false
	}

	detail := &TypeDetail{Type: t}
	for _, other := range cat.Types {
		if other.Parent == name {
			detail.Children = append(detail.Children, other.Name)
		}
	}

	seen := map[string]bool{name: true}
	cur := t.Parent
	// The bound stays although load() now refuses a cyclic dataset: Catalog's
	// fields are exported, so a hand-built catalog (TestDetailCycleGuard) is
	// constructible and Detail cannot assume its input was loaded.
	for depth := 0; cur != "" && depth < maxAncestorDepth; depth++ {
		if seen[cur] {
			break
		}
		seen[cur] = true
		if parent, ok := byName[cur]; ok {
			detail.Ancestors = append(detail.Ancestors, parent.Name)
			cur = parent.Parent
			continue
		}
		detail.Ancestors = append(detail.Ancestors, cur)
		break
	}

	seenRel := make(map[string]bool)
	for _, r := range cat.Relationships {
		if r.SourceType != name && r.TargetType != name {
			continue
		}
		key := relationshipKey(r)
		if seenRel[key] {
			continue
		}
		seenRel[key] = true
		detail.RelatedRelationships = append(detail.RelatedRelationships, r)
	}
	return detail, true
}
