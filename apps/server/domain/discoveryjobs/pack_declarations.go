package discoveryjobs

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemas"
)

// reconcileInheritedDeclarations drops a type's own declaration of a property
// that an ancestor declares with a different type or format.
//
// Discovery assigns the catalogue parent *after* the model has written the type's
// properties, so a child can narrow or widen an inherited one — a discovered
// "Component" with `part_of: string` under a "Product" whose catalogue definition
// declares `part_of: array`. The install tree gate refuses that pack as a whole
// (D9: `type "Component" redeclares property "part_of" as type=string, but its
// ancestor declares it as type=array`), and nothing in the pack build reconciled
// the two, so a run's entire result could not be installed.
//
// The ancestor's declaration wins. Dropping the child's key leaves the property
// inherited, which is the same effective definition without the contradiction,
// and it is the only direction available: the ancestor's declaration comes from
// the catalogue (or from the project's own registered type), and rewriting that
// to match a model guess would rewrite canonical data.
//
// The ancestor is looked up in the three places the install gate resolves it
// from: the pack itself, then the project's registered types, then the shipped
// catalogue. A parent outside the pack is normal — the pack carries only the
// types this run proposed, while a type can be parented on a catalogue type the
// install projection materialises, or on a project type registered earlier. Both
// of those have a definition the gate will compare against, so both must be
// compared here or the pack refuses to install after this ran clean. A parent
// that is none of the three carries no declaration and the walk stops there.
//
// registered holds the project's own rows, which are not this run's to change:
// those definitions are carried verbatim even when they conflict, so a refusal
// names the project's row instead of a silent edit. Being authoritative stops the
// walk from *editing* one, not from reading it — a pack type can be parented on a
// project type registered earlier, and the gate compares it against that row's
// *effective* schema, i.e. including what the row itself inherits.
//
// The row's declared edge is not in its definition. A registry row stores the
// parent in `parent_type` and the definition in `json_schema`, and the definition
// carries no `parent` key (schemas/type_tree_install.go says so where it renders a
// registered row). Reading the hop out of the definition would therefore always
// end the walk at the first registered ancestor, and a contradiction two hops up
// — a registered Product whose own parent is a catalogue Thing — would reach
// install unreconciled. The ancestry index below keeps the column's edge.
func (s *Service) reconcileInheritedDeclarations(objects JSONMap, registered registeredAncestry) []string {
	if len(objects) < 2 {
		return nil
	}
	folded := make(map[string]string, len(objects))
	for name := range objects {
		folded[strings.ToLower(strings.TrimSpace(name))] = name
	}
	catalogue := s.catalogueAncestry()

	var dropped []string
	for _, name := range sortedMapKeys(objects) {
		if _, isAuthoritative := registered[strings.ToLower(strings.TrimSpace(name))]; isAuthoritative {
			continue
		}
		def := objects[name]
		props := definitionProperties(def)
		if len(props) == 0 {
			continue
		}
		visited := make(map[string]bool, 4)
		for ancestor, hops := definitionParent(def), 0; ancestor != "" && hops <= schemas.MaxTypeTreeDepth; hops++ {
			key := strings.ToLower(strings.TrimSpace(ancestor))
			if key == "" || visited[key] {
				break
			}
			visited[key] = true

			var ancestorProps map[string]any
			if packName, inPack := folded[key]; inPack {
				ancestorDef := objects[packName]
				ancestorProps = definitionProperties(ancestorDef)
				ancestor = definitionParent(ancestorDef)
			} else if row, isRegistered := registered[key]; isRegistered {
				// The row holds a JSONMap, not a plain map: convert it so the
				// shared definition readers see the shape they assert on. Its edge
				// comes from the separate column, never from the definition.
				ancestorProps = definitionProperties(map[string]any(row.definition))
				ancestor = row.parent
			} else if catType, inCatalogue := catalogue[key]; inCatalogue {
				ancestorProps = catType.Properties
				ancestor = catType.Parent
			} else {
				break
			}

			label := ancestorName(key, catalogue, folded, registered)
			for prop, decl := range props {
				ancestorDecl, ok := ancestorProps[prop]
				if !ok || declarationsAgree(decl, ancestorDecl) {
					continue
				}
				delete(props, prop)
				dropped = append(dropped, fmt.Sprintf("%s.%s (ancestor %s)", name, prop, label))
			}
		}
	}
	if len(dropped) > 0 && s.log != nil {
		s.log.Info("dropped child declarations that contradict an inherited property",
			"count", len(dropped),
			"dropped", strings.Join(dropped, ", "),
		)
	}
	return dropped
}

// catalogueAncestry indexes the shipped catalogue by folded name. It is the same
// type set discovery already aligns against (the loaded catalogue, or the
// taxonomy view a test wires), so the ancestor's declaration compared here is the
// one the install projection will store.
func (s *Service) catalogueAncestry() map[string]catalog.Type {
	types := s.canonicalTypes()
	if len(types) == 0 {
		return nil
	}
	index := make(map[string]catalog.Type, len(types))
	for _, t := range types {
		name := strings.ToLower(strings.TrimSpace(t.Name))
		if name == "" {
			continue
		}
		index[name] = t
	}
	return index
}

// ancestorName resolves a folded ancestor key back to a spelling for the report:
// the pack's own spelling when it has one, otherwise the project's registered
// spelling, otherwise the catalogue's.
func ancestorName(foldedName string, catalogue map[string]catalog.Type, packNames map[string]string, registered registeredAncestry) string {
	if name, ok := packNames[foldedName]; ok {
		return name
	}
	if row, ok := registered[foldedName]; ok {
		if name := strings.TrimSpace(row.name); name != "" {
			return name
		}
		return foldedName
	}
	if t, ok := catalogue[foldedName]; ok {
		return t.Name
	}
	return foldedName
}

// registeredAncestry is the project's registered types as the reconcile walks
// them: folded name → the row's declared definition and its separate parent edge.
// One map so a caller cannot pass a definition without the edge it inherits
// through, which is the mistake this type exists to prevent.
type registeredAncestry map[string]registeredAncestor

type registeredAncestor struct {
	name       string
	definition JSONMap
	parent     string
}

// registeredAncestryFrom indexes the project's registered types by folded name.
// A row without a definition still carries its edge: discovery compares against
// the properties, and a row that declares none inherits whatever its ancestors
// declare, so the walk must continue through it.
func registeredAncestryFrom(registered []RegisteredType) registeredAncestry {
	index := make(registeredAncestry, len(registered))
	for _, reg := range registered {
		key := strings.ToLower(strings.TrimSpace(reg.Name))
		if key == "" {
			continue
		}
		def := JSONMap{}
		if len(reg.Definition) > 0 {
			if err := json.Unmarshal(reg.Definition, &def); err != nil {
				def = JSONMap{}
			}
		}
		index[key] = registeredAncestor{
			name:       strings.TrimSpace(reg.Name),
			definition: def,
			parent:     strings.TrimSpace(reg.Parent),
		}
	}
	return index
}

// definitionProperties returns the mutable property map of a pack definition, or
// nil when the definition declares none.
func definitionProperties(def any) map[string]any {
	obj, ok := def.(map[string]any)
	if !ok {
		return nil
	}
	props, _ := obj["properties"].(map[string]any)
	return props
}

// definitionParent returns the declared parent of a pack definition.
func definitionParent(def any) string {
	obj, ok := def.(map[string]any)
	if !ok {
		return ""
	}
	parent, _ := obj["parent"].(string)
	return strings.TrimSpace(parent)
}

// declarationsAgree reports whether two property declarations can coexist under
// the install gate's rule: they must agree on `type` and `format` where both
// declare them. A declaration that is not an object is not compared, matching
// the gate, which decodes it to nil and treats that as compatible.
func declarationsAgree(a, b any) bool {
	am, aok := a.(map[string]any)
	bm, bok := b.(map[string]any)
	if !aok || !bok {
		return true
	}
	return schemas.DeclarationMapsCompatible(am, bm)
}
