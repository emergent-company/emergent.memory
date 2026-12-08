package discoveryjobs

import (
	"context"
	"encoding/json"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

func testObjectSchema(properties ...string) map[string]any {
	props := make(map[string]any, len(properties))
	for _, name := range properties {
		props[name] = map[string]any{"type": "string"}
	}
	return map[string]any{"type": "object", "properties": props}
}

func typeNames(types []DiscoveredType) []string {
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = t.TypeName
	}
	sort.Strings(names)
	return names
}

func schemaKeys(schemas JSONMap) []string {
	keys := make([]string, 0, len(schemas))
	for key := range schemas {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func TestReconcileDiscoveredSchemaCollapsesCasePluralAndSynonyms(t *testing.T) {
	svc := &Service{}
	current := &DiscoveredSchemaSnapshot{ObjectTypeSchemas: JSONMap{
		"Organization": testObjectSchema("name"),
		"Organisation": testObjectSchema("registrationNumber"),
	}}
	types := []DiscoveredType{
		{TypeName: "Organisations", Properties: map[string]any{"name": map[string]any{"type": "string"}}},
		{TypeName: "Places", Properties: map[string]any{"address": map[string]any{"type": "string"}}},
		{TypeName: "Location", Properties: map[string]any{"latitude": map[string]any{"type": "number"}}},
	}

	got := svc.reconcileDiscoveredSchema([]RegisteredType{{Name: "Organization"}}, current, types, nil)

	require.Equal(t, []string{"Organization", "Place"}, typeNames(got.Types))
	require.Equal(t, []string{"Organization", "Place"}, schemaKeys(got.ObjectTypeSchemas))

	org := got.ObjectTypeSchemas["Organization"].(map[string]any)
	properties := org["properties"].(map[string]any)
	for _, property := range []string{"name", "registrationNumber"} {
		require.Containsf(t, properties, property, "merged Organization must keep %s", property)
	}

	place := got.ObjectTypeSchemas["Place"].(map[string]any)
	placeProperties := place["properties"].(map[string]any)
	require.Contains(t, placeProperties, "address")
	require.Contains(t, placeProperties, "latitude")
}

func TestReconcileDiscoveredSchemaConvergesAcrossRuns(t *testing.T) {
	svc := &Service{}
	firstTypes := []DiscoveredType{
		{TypeName: "Organization", Properties: map[string]any{"name": map[string]any{"type": "string"}}, Frequency: 2},
		{TypeName: "Person", Properties: map[string]any{"email": map[string]any{"type": "string"}}, Frequency: 1},
	}
	first := svc.reconcileDiscoveredSchema(nil, nil, firstTypes, nil)
	require.Equal(t, []string{"Organization", "Person"}, schemaKeys(first.ObjectTypeSchemas))

	// Simulate the second run over the same corpus with the spelling drift that
	// used to append a whole new schema version.
	current := &DiscoveredSchemaSnapshot{
		ObjectTypeSchemas:       first.ObjectTypeSchemas,
		RelationshipTypeSchemas: first.RelationshipTypeSchemas,
		UIConfigs:               first.UIConfigs,
	}
	secondTypes := []DiscoveredType{
		{TypeName: "Organizations", Properties: map[string]any{"name": map[string]any{"type": "string"}}, Frequency: 2},
		{TypeName: "people", Properties: map[string]any{"email": map[string]any{"type": "string"}}, Frequency: 1},
	}
	second := svc.reconcileDiscoveredSchema(nil, current, secondTypes, nil)

	require.Equal(t, schemaKeys(first.ObjectTypeSchemas), schemaKeys(second.ObjectTypeSchemas),
		"repeat discovery over the same type set must not change the discovered type set")
	require.Equal(t, []string{"Organization", "Person"}, typeNames(second.Types))
}

func TestReconcileDiscoveredSchemaCapturesGenuinelyNewType(t *testing.T) {
	svc := &Service{}
	first := svc.reconcileDiscoveredSchema(nil, nil, []DiscoveredType{
		{TypeName: "Organization", Properties: map[string]any{"name": map[string]any{"type": "string"}}},
	}, nil)
	current := &DiscoveredSchemaSnapshot{ObjectTypeSchemas: first.ObjectTypeSchemas}
	second := svc.reconcileDiscoveredSchema(nil, current, []DiscoveredType{
		{TypeName: "Organization", Properties: map[string]any{"name": map[string]any{"type": "string"}}},
		{TypeName: "Gadget", Properties: map[string]any{"serial": map[string]any{"type": "string"}}},
	}, nil)

	require.Equal(t, []string{"Gadget", "Organization"}, schemaKeys(second.ObjectTypeSchemas))
	require.Contains(t, typeNames(second.Types), "Gadget")
}

func TestReconcileDiscoveredSchemaKeepsExistingRelationshipTypes(t *testing.T) {
	svc := &Service{}
	current := &DiscoveredSchemaSnapshot{
		RelationshipTypeSchemas: JSONMap{
			"works_at": map[string]any{
				"sourceTypes": []any{"Person"},
				"targetTypes": []any{"Organisation"},
			},
		},
	}
	got := svc.reconcileDiscoveredSchema([]RegisteredType{{Name: "Organization"}}, current, nil, nil)

	definition := got.RelationshipTypeSchemas["works_at"].(map[string]any)
	require.Equal(t, []any{"Organization"}, definition["targetTypes"])
}

func TestMergeDiscoveredTypesUnionsRequiredProperties(t *testing.T) {
	merged := mergeDiscoveredTypes([]DiscoveredType{
		{
			TypeName:           "Person",
			Confidence:         0.4,
			Properties:         map[string]any{"name": map[string]any{"type": "string"}},
			RequiredProperties: []string{"name", "missing"},
			Frequency:          1,
		},
		{
			TypeName:           "People",
			Confidence:         0.9,
			Description:        "a human",
			Properties:         map[string]any{"email": map[string]any{"type": "string"}},
			RequiredProperties: []string{"email"},
			Frequency:          3,
		},
	})

	require.Len(t, merged, 1)
	require.Equal(t, "People", merged[0].TypeName, "highest-confidence member supplies the name")
	require.Equal(t, "a human", merged[0].Description)
	require.Equal(t, []string{"email", "name"}, merged[0].RequiredProperties,
		"required fields survive when a merged property defines them; undefined ones are dropped")
	require.Equal(t, 4, merged[0].Frequency)
}

func TestDedupeDiscoveredRelationshipsKeepsHighestConfidence(t *testing.T) {
	deduped, _ := dedupeDiscoveredRelationships([]DiscoveredRelationship{
		{SourceType: "Person", TargetType: "Organization", RelationType: "works_at", Confidence: 0.4},
		{SourceType: "person", TargetType: "Organization", RelationType: "works_at", Confidence: 0.9},
	})

	require.Len(t, deduped, 1)
	require.Equal(t, float32(0.9), deduped[0].Confidence)
}

// TestReconcileComposesClassifierAndNormaliser pins the two reuse branches
// together, in the order a run applies them: the classifier (called from
// runDiscovery at service.go:1442) renames a semantically-similar type onto a
// name the project already holds, and reconcileDiscoveredSchema then collapses a
// spelling-only variant in the same batch. Each branch is tested alone
// (TestMergeSemanticallySimilarTypes, TestReconcileDiscoveredSchemaCollapses*);
// what no test asserted was that one batch carrying both kinds resolves both,
// which is what a real corpus looks like.
func TestReconcileComposesClassifierAndNormaliser(t *testing.T) {
	svc := &Service{
		typeSimilarity: &fakeTypeSimilarity{mapping: map[string]string{"Company": "Organization"}},
		log:            quietLogger(),
	}
	registered := []RegisteredType{{
		Name:       "Organization",
		Definition: json.RawMessage(`{"type":"object","required":["name"],"properties":{"name":{"type":"string"}}}`),
	}}
	types := []DiscoveredType{
		{TypeName: "Company", Properties: map[string]any{"name": map[string]any{"type": "string"}}},
		{TypeName: "Films", Properties: map[string]any{"title": map[string]any{"type": "string"}}},
	}

	merged := svc.mergeSemanticallySimilarTypes(context.Background(), types, registeredTypeNames(registered), nil)
	reconciled := svc.reconcileDiscoveredSchema(registered, nil, merged, nil)

	require.Equal(t, []string{"Film", "Organization"}, typeNames(reconciled.Types),
		"the classifier match and the plural collapse both land in one type set")
	require.Equal(t, []string{"Film", "Organization"}, schemaKeys(reconciled.ObjectTypeSchemas),
		"and the written pack is keyed by the same two names")

	org := reconciled.ObjectTypeSchemas["Organization"].(map[string]any)
	require.Contains(t, org["properties"], "name",
		"the type the classifier merged onto keeps its payload under the reused name")
	require.Empty(t, reconciled.Extensions,
		"a proposal the registered declaration already covers is a reuse, not a redefinition")
	film := reconciled.ObjectTypeSchemas["Film"].(map[string]any)
	require.Contains(t, film["properties"], "title",
		"the spelling-only variant keeps its payload under the singular name")
}

// TestReconcileDiscoveredSchemaDropsInheritedConflictEndToEnd pins the whole path
// a real run takes: discovered types (with the parent the catalogue assigned) →
// the pack definitions → the inherited-declaration reconciliation. The three
// ancestor sources are covered in one pack, because all three refused install
// before it existed: an ancestor in the pack, one the pack does not carry but the
// catalogue does (the install projects it), and one registered by the project.
func TestReconcileDiscoveredSchemaDropsInheritedConflictEndToEnd(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{
		{Name: "Product", Parent: "Thing", Properties: map[string]any{"part_of": map[string]any{"type": "array"}}},
		{Name: "Thing", Properties: map[string]any{
			"identifier": map[string]any{"type": "array"},
			"name":       map[string]any{"type": "string"},
		}},
	}, nil)
	registered := []RegisteredType{
		{
			Name:       "BaseType",
			Definition: json.RawMessage(`{"type":"object","properties":{"code":{"type":"string"}}}`),
		},
		{
			// A registered row whose own parent is a catalogue type, and whose
			// definition carries no `parent` key — the shape the registry stores,
			// where the edge lives in the parent_type column. Its effective
			// schema inherits Thing's identifier: array.
			Name:       "Widget",
			Parent:     "Thing",
			Definition: json.RawMessage(`{"type":"object","properties":{}}`),
		},
	}

	types := []DiscoveredType{
		{TypeName: "Product", Parent: "Thing", Properties: map[string]any{
			"part_of": map[string]any{"type": "array"},
		}},
		// In-pack ancestor: Product declares part_of as an array.
		{TypeName: "Component", Parent: "Product", Properties: map[string]any{
			"part_of": map[string]any{"type": "string"},
			"mass":    map[string]any{"type": "number"},
		}},
		// Catalogue ancestor the pack does not carry: Thing declares identifier
		// as an array.
		{TypeName: "Gadget", Parent: "Thing", Properties: map[string]any{
			"identifier": map[string]any{"type": "string"},
		}},
		// Registered ancestor the pack does not carry: BaseType declares code as
		// a string.
		{TypeName: "Sub", Parent: "BaseType", Properties: map[string]any{
			"code": map[string]any{"type": "number"},
		}},
		// A registered ancestor two hops up: Widget's definition is silent about
		// its edge, so only the row's parent_type column leads on to Thing.
		{TypeName: "Gizmo", Parent: "Widget", Properties: map[string]any{
			"identifier": map[string]any{"type": "string"},
			"serial":     map[string]any{"type": "string"},
		}},
	}

	got := svc.reconcileDiscoveredSchema(registered, nil, types, nil)

	component := got.ObjectTypeSchemas["Component"].(map[string]any)
	componentProps := component["properties"].(map[string]any)
	if _, still := componentProps["part_of"]; still {
		t.Error("Component kept a part_of that contradicts the in-pack ancestor")
	}
	require.Contains(t, componentProps, "mass", "an own property is not inherited and must stay")

	gadget := got.ObjectTypeSchemas["Gadget"].(map[string]any)
	if _, still := gadget["properties"].(map[string]any)["identifier"]; still {
		t.Error("Gadget kept an identifier that contradicts the catalogue ancestor")
	}

	sub := got.ObjectTypeSchemas["Sub"].(map[string]any)
	if _, still := sub["properties"].(map[string]any)["code"]; still {
		t.Error("Sub kept a code that contradicts the registered ancestor")
	}

	gizmo := got.ObjectTypeSchemas["Gizmo"].(map[string]any)
	gizmoProps := gizmo["properties"].(map[string]any)
	if _, still := gizmoProps["identifier"]; still {
		t.Error("Gizmo kept an identifier that contradicts Thing, the parent of its registered ancestor")
	}
	require.Contains(t, gizmoProps, "serial", "an own property is not inherited and must stay")

	product := got.ObjectTypeSchemas["Product"].(map[string]any)
	require.Contains(t, product["properties"], "part_of",
		"the ancestor went through the pack as a definition of its own, so it is not touched")
}
