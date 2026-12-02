package discoveryjobs

import (
	"fmt"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/schemas"
)

// reconcileInheritedDeclarations drops a type's own declaration of a property
// that an ancestor in the same pack declares with a different type or format.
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
// authoritative holds the folded names whose definition is not this run's to
// change — a registered type's row. Those are carried verbatim even when they
// conflict, so a refusal names the project's row instead of a silent edit.
//
// Ancestors outside the pack are not reconciled here: the install projection
// materialises a catalogue ancestor's chain, and this pack does not carry its
// declaration to compare against.
func (s *Service) reconcileInheritedDeclarations(objects JSONMap, authoritative map[string]JSONMap) []string {
	if len(objects) < 2 {
		return nil
	}
	folded := make(map[string]string, len(objects))
	for name := range objects {
		folded[strings.ToLower(strings.TrimSpace(name))] = name
	}

	var dropped []string
	for _, name := range sortedMapKeys(objects) {
		if _, isAuthoritative := authoritative[strings.ToLower(strings.TrimSpace(name))]; isAuthoritative {
			continue
		}
		def := objects[name]
		props := definitionProperties(def)
		if len(props) == 0 {
			continue
		}
		for ancestor, hops := definitionParent(def), 0; ancestor != "" && hops <= schemas.MaxTypeTreeDepth; hops++ {
			ancestorName, ok := folded[strings.ToLower(strings.TrimSpace(ancestor))]
			if !ok {
				break
			}
			ancestorDef := objects[ancestorName]
			ancestorProps := definitionProperties(ancestorDef)
			for prop, decl := range props {
				ancestorDecl, ok := ancestorProps[prop]
				if !ok || declarationsAgree(decl, ancestorDecl) {
					continue
				}
				delete(props, prop)
				dropped = append(dropped, fmt.Sprintf("%s.%s (ancestor %s)", name, prop, ancestorName))
			}
			ancestor = definitionParent(ancestorDef)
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
