package schemas

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// MaxTypeTreeDepth bounds a parent walk, matching catalog.maxAncestorDepth. A
// chain longer than this is refused rather than silently truncated, because a
// truncated chain is a wrong answer that reads as a valid one.
const MaxTypeTreeDepth = 32

// ResolveTypeName returns the spelling the registry holds for name, and whether it
// resolves at all. It is the one place the *edge* resolution order is written down,
// because two callers depend on it agreeing. (A caller that only asks "is there a
// live row for this name" — schemaregistry.liveType, used by the reconciliation's
// assertion — answers the live-row and exact-root lookups only, not the
// case-variant-of-root fold; a change to those two lookups has to be mirrored
// there.)
//
//   - a live row's spelling wins, since the project's row is what stands for the
//     type (the registry's uniqueness is case-insensitive, the resolver's identity
//     is not, so an edge must be stored with the live spelling to be walked);
//   - the reserved root is matched by exact spelling first, and a case variant of
//     it resolves to the root when no live row matches — the root is implicit, and
//     a project row spelled differently from it is a type of its own (D3, D8);
//   - otherwise the catalogue's spelling, which the write projects (D5).
//
// live and catalogue map a folded name to that set's spelling. A caller that
// persists an edge must persist what this returns, or it stores an edge the
// resolver walks past.
func ResolveTypeName(name string, live, catalogue map[string]string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}
	if name == RootTypeName {
		return RootTypeName, true
	}
	folded := strings.ToLower(name)
	if spelling, ok := live[folded]; ok {
		return spelling, true
	}
	if strings.EqualFold(name, RootTypeName) {
		return RootTypeName, true
	}
	if spelling, ok := catalogue[folded]; ok {
		return spelling, true
	}
	return "", false
}

// TypeNode is one object type as the tree resolver sees it: a name, the parent
// it declares (empty when it declares none) and its own property declarations.
type TypeNode struct {
	Name       string
	Parent     string
	Properties map[string]json.RawMessage
	Required   []string
}

// EffectiveSchema is the resolved schema of one type: its own declarations
// merged over every ancestor's, and the union of the required lists.
type EffectiveSchema struct {
	// Ancestors is nearest-first and includes the terminal name (the reserved
	// root, or a parent the set does not define).
	Ancestors  []string
	Properties map[string]json.RawMessage
	Required   []string
}

// TypeTreeResolver resolves parent, ancestors, descendants and the effective
// property set over an in-memory set of types. It is the one place that answers
// those questions (design D2, D10): the parent edge is stored, everything else
// is derived.
//
// A type that declares no parent is treated as a child of the reserved root,
// matching the reconciliation's adoption rule and the legacy read path. A
// parent the set does not define is a terminal ancestor (as catalog.Detail
// does): reads must not fail for a type whose ancestor is not installed.
type TypeTreeResolver struct {
	nodes    map[string]TypeNode
	children map[string][]string
	order    []string
}

// NewTypeTreeResolver validates a set of types and returns its resolver. It
// refuses a duplicate name, a root that declares a parent, a cycle and a chain
// past MaxTypeTreeDepth. It does not refuse an unknown parent: that is a legal
// read state until the ancestor projection lands.
func NewTypeTreeResolver(nodes []TypeNode) (*TypeTreeResolver, error) {
	resolver := &TypeTreeResolver{
		nodes:    make(map[string]TypeNode, len(nodes)),
		children: make(map[string][]string, len(nodes)),
	}
	for _, n := range nodes {
		name := n.Name
		if name == "" {
			return nil, errors.New("type tree: a type has an empty name")
		}
		if _, ok := resolver.nodes[name]; ok {
			return nil, fmt.Errorf("type tree: duplicate type %q", name)
		}
		if name == RootTypeName && n.Parent != "" {
			return nil, fmt.Errorf("type tree: reserved root %q declares parent %q", name, n.Parent)
		}
		resolver.nodes[name] = n
		resolver.order = append(resolver.order, name)
	}

	for _, name := range resolver.order {
		parent := resolver.resolvedParent(name)
		resolver.children[parent] = append(resolver.children[parent], name)
	}
	for parent := range resolver.children {
		sort.Strings(resolver.children[parent])
	}

	for _, name := range resolver.order {
		if _, err := resolver.walk(name); err != nil {
			return nil, err
		}
	}
	return resolver, nil
}

// resolvedParent returns the parent a name is walked through: its declared
// parent, or the reserved root when it declares none.
func (r *TypeTreeResolver) resolvedParent(name string) string {
	if p := r.nodes[name].Parent; p != "" {
		return p
	}
	return RootTypeName
}

// Parent returns the declared parent, empty when the type declares none.
func (r *TypeTreeResolver) Parent(name string) string {
	return r.nodes[name].Parent
}

// walk returns the ancestor chain nearest-first and detects cycles and
// over-deep chains. A name that is not in the set terminates the walk.
func (r *TypeTreeResolver) walk(name string) ([]string, error) {
	if name == RootTypeName {
		return nil, nil
	}
	var ancestors []string
	seen := map[string]bool{name: true}
	cur := r.resolvedParent(name)
	for hops := 0; cur != ""; hops++ {
		if hops >= MaxTypeTreeDepth {
			return nil, fmt.Errorf("type tree: ancestor chain of %q is deeper than %d", name, MaxTypeTreeDepth)
		}
		if seen[cur] {
			return nil, fmt.Errorf("type tree: cycle through %q at %q", name, cur)
		}
		seen[cur] = true
		ancestors = append(ancestors, cur)
		if _, ok := r.nodes[cur]; !ok || cur == RootTypeName {
			break
		}
		cur = r.resolvedParent(cur)
	}
	return ancestors, nil
}

// Ancestors returns the ancestor chain of name, nearest-first, ending at the
// reserved root or at a parent the set does not define. It returns nil for a
// type that is itself the root.
func (r *TypeTreeResolver) Ancestors(name string) ([]string, error) {
	if _, ok := r.nodes[name]; !ok {
		return nil, fmt.Errorf("type tree: unknown type %q", name)
	}
	if name == RootTypeName {
		return nil, nil
	}
	return r.walk(name)
}

// Descendants returns every type whose ancestor chain contains name, sorted by
// name. A type is not its own descendant.
func (r *TypeTreeResolver) Descendants(name string) []string {
	var out []string
	seen := map[string]bool{name: true}
	queue := append([]string(nil), r.children[name]...)
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if seen[current] {
			continue
		}
		seen[current] = true
		out = append(out, current)
		queue = append(queue, r.children[current]...)
	}
	sort.Strings(out)
	return out
}

// Effective resolves name's schema: ancestors' declarations merged farthest
// first so the nearest declaration wins, and the required union in the same
// order. A parent the set does not define contributes nothing.
func (r *TypeTreeResolver) Effective(name string) (EffectiveSchema, error) {
	if _, ok := r.nodes[name]; !ok {
		return EffectiveSchema{}, fmt.Errorf("type tree: unknown type %q", name)
	}
	ancestors, err := r.Ancestors(name)
	if err != nil {
		return EffectiveSchema{}, err
	}

	eff := EffectiveSchema{
		Ancestors:  ancestors,
		Properties: map[string]json.RawMessage{},
	}
	addProperties := func(n TypeNode) {
		for key, raw := range n.Properties {
			eff.Properties[key] = raw
		}
	}

	// Farthest ancestor first, so nearer declarations overwrite theirs.
	for i := len(ancestors) - 1; i >= 0; i-- {
		if node, ok := r.nodes[ancestors[i]]; ok {
			addProperties(node)
		}
	}
	addProperties(r.nodes[name])

	// Required is the union: the type's own list first (design D9's
	// own.required ∪ parent.effectiveRequired), then its ancestors nearest-first.
	seenRequired := map[string]bool{}
	addRequired := func(reqs []string) {
		for _, req := range reqs {
			if !seenRequired[req] {
				seenRequired[req] = true
				eff.Required = append(eff.Required, req)
			}
		}
	}
	addRequired(r.nodes[name].Required)
	for _, ancestor := range ancestors {
		if node, ok := r.nodes[ancestor]; ok {
			addRequired(node.Required)
		}
	}
	return eff, nil
}

// compileTypeNodes builds resolver nodes from compiled types. A shadowed type
// keeps only its winner (compilePack already marks the earlier declaration
// Shadowed), because the tree must have one answer per name.
func compileTypeNodes(types []ObjectTypeSchema) []TypeNode {
	nodes := make([]TypeNode, 0, len(types))
	for i := range types {
		if types[i].Shadowed {
			continue
		}
		nodes = append(nodes, TypeNode{
			Name:       types[i].Name,
			Parent:     types[i].Parent,
			Properties: parsePropertyMap(types[i].Properties),
			Required:   types[i].Required,
		})
	}
	return nodes
}

// applyTypeInheritance fills Ancestors, ResolvedProperties and ResolvedRequired
// on each non-shadowed compiled type. Parent stays exactly what the pack
// declared, so a caller can still tell "declared no parent" from "declared the
// root".
//
// The merge is the compiled set's own declarations plus, for a type whose
// ancestry belongs to the shipped catalogue's tree, the root's declaration the
// set no longer carries (see type_tree_root.go): #1515 stopped the catalogue
// install declaring the root, so without it every catalogue type would resolve
// as if the root declared nothing while Ancestors still named it.
func applyTypeInheritance(resolver *TypeTreeResolver, types []ObjectTypeSchema) error {
	resolved, err := resolveTypeSet(resolver, types)
	if err != nil {
		return err
	}
	for i := range types {
		if types[i].Shadowed {
			continue
		}
		eff, ok := resolved[types[i].Name]
		if !ok {
			continue
		}
		types[i].Ancestors = eff.Ancestors
		types[i].ResolvedRequired = eff.Required
		if len(eff.Properties) == 0 {
			types[i].ResolvedProperties = nil
			continue
		}
		raw, err := json.Marshal(eff.Properties)
		if err != nil {
			return err
		}
		types[i].ResolvedProperties = raw
	}
	return nil
}

// ResolveTypeSet is the exported form of the resolution the compiled read
// applies: for each non-shadowed declaration it returns the ancestors and the
// effective property and required sets, merged child-first over every ancestor.
//
// It exists so a second read of the same declared set — the extraction schema
// provider — resolves through this resolver instead of re-deriving the walk
// (design D10). applyTypeInheritance is defined in terms of the same loop, so
// the two cannot answer differently: the only difference is the shape they
// hand the answer back in.
//
// A set that declares the reserved root keeps its own root declaration; a set
// that does not inherits the shipped catalogue root's declaration for a type
// whose ancestry belongs to the catalogue's tree, exactly as the compiled read
// does.
func ResolveTypeSet(types []ObjectTypeSchema) (map[string]EffectiveSchema, error) {
	resolver, err := NewTypeTreeResolver(compileTypeNodes(types))
	if err != nil {
		return nil, err
	}
	return resolveTypeSet(resolver, types)
}

// resolveTypeSet is the one walk both read paths take: applyTypeInheritance
// fills the compiled fields from it and ResolveTypeSet returns it as-is.
func resolveTypeSet(resolver *TypeTreeResolver, types []ObjectTypeSchema) (map[string]EffectiveSchema, error) {
	root, rootOK := compiledTypeRoot(resolver)
	resolved := make(map[string]EffectiveSchema, len(types))
	for i := range types {
		if types[i].Shadowed {
			continue
		}
		eff, err := resolveCompiledType(resolver, root, rootOK, types[i].Name)
		if err != nil {
			return nil, err
		}
		resolved[types[i].Name] = eff
	}
	return resolved, nil
}

// TypeParityDiff is one type whose resolved property set differs from its own
// declarations. Inherited lists the keys the resolver adds — an ancestor's, or
// the shipped root's for a catalogue type whose set does not declare it — and
// Missing lists own keys the resolved set dropped.
//
// Missing is unreachable by construction — applyTypeInheritance starts from the
// type's own declarations and lets an ancestor fill only a key the child has not
// declared — and it is kept as an assertion: a future change to the precedence
// rule that drops a local declaration shows up as a parity failure instead of a
// silently thinner schema.
type TypeParityDiff struct {
	Name      string
	Inherited []string
	Missing   []string
}

// TypeParityReport compares, for a compiled type set, each type's own property
// declarations with its resolved set. It is the dark-phase parity check: for a
// set with no ancestors the two are equal and the report is empty, and for a
// set with ancestors the only difference is the inherited keys. A Missing entry
// is a resolution bug, not an expected difference.
//
// It resolves through the same path applyTypeInheritance uses, so the keys it
// reports as inherited are exactly the ones the compiled view adds — including
// the reserved root's declaration a catalogue type inherits from a set that no
// longer declares the root.
func TypeParityReport(types []ObjectTypeSchema) ([]TypeParityDiff, error) {
	resolver, err := NewTypeTreeResolver(compileTypeNodes(types))
	if err != nil {
		return nil, err
	}
	root, rootOK := compiledTypeRoot(resolver)
	var report []TypeParityDiff
	for i := range types {
		if types[i].Shadowed {
			continue
		}
		eff, err := resolveCompiledType(resolver, root, rootOK, types[i].Name)
		if err != nil {
			return nil, err
		}
		own := parsePropertyMap(types[i].Properties)
		diff := TypeParityDiff{Name: types[i].Name}
		for key := range eff.Properties {
			if _, ok := own[key]; !ok {
				diff.Inherited = append(diff.Inherited, key)
			}
		}
		for key := range own {
			if _, ok := eff.Properties[key]; !ok {
				diff.Missing = append(diff.Missing, key)
			}
		}
		sort.Strings(diff.Inherited)
		sort.Strings(diff.Missing)
		if len(diff.Inherited) > 0 || len(diff.Missing) > 0 {
			report = append(report, diff)
		}
	}
	sort.Slice(report, func(i, j int) bool { return report[i].Name < report[j].Name })
	return report, nil
}

// parsePropertyMap tolerantly decodes a properties JSON object. A missing, null
// or malformed value yields an empty map: a read path must not fail for a
// definition another writer stored in a shape it does not expect.
func parsePropertyMap(raw json.RawMessage) map[string]json.RawMessage {
	props := map[string]json.RawMessage{}
	if len(raw) == 0 {
		return props
	}
	if err := json.Unmarshal(raw, &props); err != nil || props == nil {
		return map[string]json.RawMessage{}
	}
	return props
}

// typeTreeCache memoises the resolver per project. An entry is valid for one
// (schema generation, type-set fingerprint) pair:
//
//   - the generation is the project's existing schema_generation counter, so a
//     BumpSchemaGeneration invalidates the entry even when the type set is
//     unchanged;
//   - the fingerprint covers everything the resolver's answer depends on (each
//     type's name, parent, required list and property declarations), because
//     that counter is today bumped only by the discovery apply path — a
//     catalogue install, a registry write or a property-only pack update does
//     not move it, and a stale tree would then answer for a type set it never
//     saw.
type typeTreeCache struct {
	mu      sync.Mutex
	entries map[string]typeTreeCacheEntry
	builds  int
}

type typeTreeCacheEntry struct {
	generation  int64
	fingerprint string
	resolver    *TypeTreeResolver
}

// get returns the cached resolver when it was built for this exact generation
// and type set.
func (c *typeTreeCache) get(projectID string, generation int64, fingerprint string) (*TypeTreeResolver, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[projectID]
	if !ok || entry.generation != generation || entry.fingerprint != fingerprint {
		return nil, false
	}
	return entry.resolver, true
}

func (c *typeTreeCache) put(projectID string, generation int64, fingerprint string, resolver *TypeTreeResolver) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]typeTreeCacheEntry)
	}
	c.entries[projectID] = typeTreeCacheEntry{
		generation:  generation,
		fingerprint: fingerprint,
		resolver:    resolver,
	}
	c.builds++
}

// builds counts how many resolvers this cache has stored; tests use it to prove
// a second read in the same generation does not re-walk.
func (c *typeTreeCache) built() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.builds
}

// typeSetFingerprint hashes everything the resolver's answer depends on: each
// type's name, parent, required list and own property declarations. It is
// order-independent (compiled types arrive in assignment order, which is not
// part of the answer).
//
// Properties are in it for a reason a names+parents fingerprint missed: a pack
// update that changes only a property (or its required list) leaves every name
// and parent identical, so a fingerprint without them would keep serving the
// previous resolved set. The schema-generation counter does not save us there
// either — only the discovery apply path bumps it.
func typeSetFingerprint(nodes []TypeNode) string {
	lines := make([]string, 0, len(nodes))
	for _, n := range nodes {
		props := make([]string, 0, len(n.Properties))
		for key, raw := range n.Properties {
			props = append(props, key+"="+string(raw))
		}
		sort.Strings(props)
		lines = append(lines, n.Name+"\x00"+n.Parent+"\x00"+
			strings.Join(n.Required, ",")+"\x00"+strings.Join(props, "\x01"))
	}
	sort.Strings(lines)
	sum := md5.Sum([]byte(fmt.Sprint(lines)))
	return hex.EncodeToString(sum[:])
}
