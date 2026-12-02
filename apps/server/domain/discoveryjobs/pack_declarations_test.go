package discoveryjobs

import (
	"encoding/json"
	"strings"
	"testing"
)

// packDef builds a pack definition the way typesToObjectSchemas does: an object
// schema with an optional parent and a property map.
func packDef(parent string, props map[string]any) map[string]any {
	def := map[string]any{"type": "object", "properties": props}
	if parent != "" {
		def["parent"] = parent
	}
	return def
}

// TestReconcileInheritedDeclarationsDropsNarrowedChild pins the shape a real
// discovery run produced: a "Component" whose own `part_of` is a string, under a
// "Product" that declares it as an array. The install gate refuses that pack, so
// the child's declaration must be dropped and the property inherited.
func TestReconcileInheritedDeclarationsDropsNarrowedChild(t *testing.T) {
	svc := &Service{log: quietLogger()}
	objects := JSONMap{
		"Product": packDef("Thing", map[string]any{
			"part_of":        map[string]any{"type": "array"},
			"price":          map[string]any{"type": "string"},
			"specifications": map[string]any{"type": "object"},
		}),
		"Component": packDef("Product", map[string]any{
			"part_of": map[string]any{"type": "string"},
			"mass":    map[string]any{"type": "number"},
		}),
		"IndividualProduct": packDef("Product", map[string]any{
			"specifications": map[string]any{"type": "string"},
		}),
		"Material": packDef("Product", map[string]any{
			"price": map[string]any{"type": "number", "description": "price per kg"},
		}),
	}

	dropped := svc.reconcileInheritedDeclarations(objects, nil)

	if want := 3; len(dropped) != want {
		t.Fatalf("dropped %d declarations, want %d: %v", len(dropped), want, dropped)
	}
	for _, name := range []string{"Component", "IndividualProduct", "Material"} {
		props := definitionProperties(objects[name])
		for _, prop := range []string{"part_of", "specifications", "price"} {
			if _, still := props[prop]; still {
				t.Fatalf("%s still declares %q after reconciliation", name, prop)
			}
		}
	}
	// A property only the child declares is not inherited, so it stays.
	if _, ok := definitionProperties(objects["Component"])["mass"]; !ok {
		t.Fatalf("Component lost its own mass property")
	}
}

// TestReconcileInheritedDeclarationsKeepsCompatibleOverrides proves a child that
// only narrows a description (or adds an enum) keeps its declaration: the gate
// compares type and format only.
func TestReconcileInheritedDeclarationsKeepsCompatibleOverrides(t *testing.T) {
	svc := &Service{log: quietLogger()}
	objects := JSONMap{
		"Product": packDef("", map[string]any{
			"status":  map[string]any{"type": "string"},
			"part_of": map[string]any{"type": "array"},
		}),
		"Component": packDef("Product", map[string]any{
			"status":  map[string]any{"type": "string", "description": "component lifecycle state"},
			"part_of": map[string]any{"type": "array", "description": "parent assemblies"},
		}),
	}

	if dropped := svc.reconcileInheritedDeclarations(objects, nil); len(dropped) != 0 {
		t.Fatalf("dropped %v, want nothing", dropped)
	}
	if _, ok := definitionProperties(objects["Component"])["status"]; !ok {
		t.Fatalf("a compatible override was dropped")
	}
}

// TestReconcileInheritedDeclarationsLeavesRegisteredTypes pins the boundary: a
// registered type's definition belongs to the project, so discovery carries it
// verbatim rather than editing it to make the pack installable.
func TestReconcileInheritedDeclarationsLeavesRegisteredTypes(t *testing.T) {
	svc := &Service{log: quietLogger()}
	registered := registeredAncestryFrom([]RegisteredType{
		{Name: "Component", Parent: "Product", Definition: json.RawMessage(`{"type":"object"}`)},
	})
	objects := JSONMap{
		"Product":   packDef("", map[string]any{"part_of": map[string]any{"type": "array"}}),
		"Component": packDef("Product", map[string]any{"part_of": map[string]any{"type": "string"}}),
	}

	if dropped := svc.reconcileInheritedDeclarations(objects, registered); len(dropped) != 0 {
		t.Fatalf("dropped a registered type's declaration: %v", dropped)
	}
	if _, ok := definitionProperties(objects["Component"])["part_of"]; !ok {
		t.Fatalf("a registered type's declaration was edited")
	}
}

// TestReconcileInheritedDeclarationsWalksTheChain proves the check follows the
// whole ancestor chain, not just the direct parent, and survives a cycle.
func TestReconcileInheritedDeclarationsWalksTheChain(t *testing.T) {
	svc := &Service{log: quietLogger()}
	objects := JSONMap{
		"Base":  packDef("", map[string]any{"identifier": map[string]any{"type": "string"}}),
		"Mid":   packDef("Base", map[string]any{"label": map[string]any{"type": "string"}}),
		"Leaf":  packDef("Mid", map[string]any{"identifier": map[string]any{"type": "number"}}),
		"Cycle": packDef("Cycle", map[string]any{"identifier": map[string]any{"type": "boolean"}}),
	}

	dropped := svc.reconcileInheritedDeclarations(objects, nil)

	if len(dropped) != 1 || !strings.Contains(dropped[0], "Leaf.identifier") {
		t.Fatalf("dropped %v, want Leaf.identifier only", dropped)
	}
	if _, ok := definitionProperties(objects["Cycle"])["identifier"]; !ok {
		t.Fatalf("a self-parented type was modified")
	}
}
