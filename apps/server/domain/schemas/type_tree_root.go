package schemas

// The reserved root's declarations, which the compiled set deliberately does
// not carry.
//
// #1515 stopped the catalogue install declaring the root (design D3: it is
// reserved by name and implicit, so it has no registry row). The projection
// still carries the root — every ancestor chain resolves through it — but the
// pack now declares only the types below it, and a compiled type's effective
// set is built from the pack's declarations alone. Every catalogue type
// therefore resolved as if the root declared nothing while Parent and Ancestors
// still named it: across the shipped 172 types, 171 lost `identifier` and
// `same_as`, 62 lost `description`, 35 lost `url` and 11 lost `name` —
// including the required half, so an Offer's effective required list went from
// [price name] to [price]. `ResolvedProperties`/`ResolvedRequired` is the
// public effective set (the object form renders it, and the write path will
// validate against it), so that is a live regression, not a cosmetic one.
//
// The merge below restores exactly what the pack used to carry, without putting
// the root back into the compiled set: the shipped catalogue's root declaration
// is merged as the farthest ancestor, at the position the ancestry the response
// reports already gives it. It is merged only for a type whose compiled
// ancestry belongs to the catalogue's tree, and that is a conjunction: the chain
// ends at the reserved root, and either the type's own name is a catalogue
// spelling or an ancestor below the root is. Otherwise — the chain ends anywhere
// other than the reserved root, or neither the type's own name nor an ancestor
// below the root is a catalogue spelling — the type keeps the pre-#1515
// resolution and an unrelated tree gains nothing.

import (
	"encoding/json"
	"strings"
	"sync"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// catalogueRootDefinition is the shipped catalogue's declaration of the reserved
// root as the inheritance merge reads it, plus the catalogue's spellings, which
// decide whether a compiled type's ancestry belongs to the catalogue's tree.
type catalogueRootDefinition struct {
	// node is the root's own declaration: its properties and its required list.
	// It has no parent — the root is the top of every chain.
	node TypeNode
	// spelling maps lower(type name) to the catalogue's spelling, the same
	// vocabulary the projection and the reconciliation compare against.
	spelling map[string]string
}

var (
	catalogueRootOnce sync.Once
	catalogueRootDef  catalogueRootDefinition
	catalogueRootOK   bool
)

// shippedCatalogueRoot decodes the root's declaration once for the process: the
// catalogue is embedded and validated at load, so it cannot change under a
// running server, and a compile never pays for it twice. It is built through
// NewCatalogueView so the declaration merged here is the same registry-shaped
// definition a projected root row would store, rather than a second reading of
// the data.
func shippedCatalogueRoot() (catalogueRootDefinition, bool) {
	catalogueRootOnce.Do(func() {
		cat, err := catalog.Load()
		if err != nil {
			// A broken embedded catalogue is a broken server, but the read path
			// must not fail here: without the root declaration a compile behaves
			// exactly as it did before this merge.
			return
		}
		view := NewCatalogueView(cat)
		definition, ok := view.Definition(RootTypeName)
		if !ok {
			return
		}
		catalogueRootDef = catalogueRootDefinition{
			node:     TypeNodeFromDefinition(RootTypeName, definition),
			spelling: view.Spelling,
		}
		catalogueRootOK = true
	})
	return catalogueRootDef, catalogueRootOK
}

// compiledTypeRoot returns the root declaration a compiled set may inherit. A
// set that declares the root itself keeps its own declaration, exactly as
// before: that is what a pre-#1515 pack carried, and the registry's own root row
// (whose definition the reconciliation already holds against the catalogue's)
// must not be overridden by a second copy of it.
func compiledTypeRoot(resolver *TypeTreeResolver) (catalogueRootDefinition, bool) {
	for _, name := range resolver.order {
		if strings.EqualFold(strings.TrimSpace(name), RootTypeName) {
			return catalogueRootDefinition{}, false
		}
	}
	return shippedCatalogueRoot()
}

// resolveCompiledType resolves one compiled type's effective schema: the
// resolver's merge over the set, plus the shipped root's declaration when the
// ancestry the resolver reports ends at a root the set does not define.
func resolveCompiledType(resolver *TypeTreeResolver, root catalogueRootDefinition, rootOK bool, name string) (EffectiveSchema, error) {
	eff, err := resolver.Effective(name)
	if err != nil {
		return EffectiveSchema{}, err
	}
	if rootOK && inheritsCatalogueRoot(name, eff.Ancestors, root.spelling) {
		mergeRootDeclaration(&eff, root.node)
	}
	return eff, nil
}

// inheritsCatalogueRoot reports whether name's compiled ancestry belongs to the
// shipped catalogue's tree and therefore carries the root declaration the set
// does not: the reported chain ends at the root, and the type is one the
// catalogue defines or descends through one.
//
// The first condition keeps the merge consistent with what the response says: a
// chain that ends anywhere other than the reserved root inherits nothing (a
// terminal ancestor the set does not define contributes no properties), so
// merging the root there would describe a parent the type does not have. The
// second is what keeps an unrelated tree untouched — a project-only name with no
// catalogue ancestor is adopted by the root by name, but the root's catalogue
// declarations were never its to inherit, and the pre-#1515 compiled set never
// gave them to it. A catalogue name is the other side of the same test, and it
// grants only with the chain's end: as the type itself, or as any ancestor below
// the root.
func inheritsCatalogueRoot(name string, ancestors []string, spelling map[string]string) bool {
	if len(ancestors) == 0 || !strings.EqualFold(ancestors[len(ancestors)-1], RootTypeName) {
		return false
	}
	if _, ok := spelling[strings.ToLower(strings.TrimSpace(name))]; ok {
		return true
	}
	for _, ancestor := range ancestors {
		if strings.EqualFold(ancestor, RootTypeName) {
			// The root is the grant itself, not an anchor: every chain ends
			// there, so counting it as a catalogue ancestor would grant the
			// declaration to every type under the root.
			continue
		}
		if _, ok := spelling[strings.ToLower(strings.TrimSpace(ancestor))]; ok {
			return true
		}
	}
	return false
}

// mergeRootDeclaration adds the root's declarations as the farthest ancestor,
// which is the position the ancestry reports: a property the chain already
// declares keeps the nearest declaration, and a required name the chain already
// carries is not repeated.
func mergeRootDeclaration(eff *EffectiveSchema, root TypeNode) {
	if eff.Properties == nil && len(root.Properties) > 0 {
		eff.Properties = make(map[string]json.RawMessage, len(root.Properties))
	}
	for key, raw := range root.Properties {
		if _, declared := eff.Properties[key]; declared {
			continue
		}
		eff.Properties[key] = raw
	}

	seen := make(map[string]bool, len(eff.Required))
	for _, name := range eff.Required {
		seen[name] = true
	}
	for _, name := range root.Required {
		if seen[name] {
			continue
		}
		seen[name] = true
		eff.Required = append(eff.Required, name)
	}
}
