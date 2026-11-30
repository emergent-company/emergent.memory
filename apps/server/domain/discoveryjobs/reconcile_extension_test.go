package discoveryjobs

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// organizationRegistered is the project's reviewed declaration used by the
// extension tests: the project owns Organization with name and email, and
// requires name.
func organizationRegistered() []RegisteredType {
	return []RegisteredType{{
		Name: "Organization",
		Definition: json.RawMessage(
			`{"type":"object","required":["name"],"properties":{"name":{"type":"string"},"email":{"type":"string"}}}`),
	}}
}

// TestReconcileDiscoveredSchemaReportsRedefinitionAsExtension is the unit test
// task 5.4 asks for: a proposal whose name a registered type owns with a
// different definition is not written as a second type, the pack carries the
// registered definition, and the run reports a candidate extension naming that
// type (spec "A redefinition is reported, not written").
func TestReconcileDiscoveredSchemaReportsRedefinitionAsExtension(t *testing.T) {
	svc := &Service{log: quietLogger()}
	registered := organizationRegistered()

	got := svc.reconcileDiscoveredSchema(registered, nil, []DiscoveredType{{
		TypeName: "Organisations",
		Properties: map[string]any{
			"name":    map[string]any{"type": "string"},
			"founded": map[string]any{"type": "number"},
		},
		RequiredProperties: []string{"name"},
		Confidence:         0.8,
	}}, nil)

	require.Equal(t, []string{"Organization"}, typeNames(got.Types),
		"the plural spelling must not become a second type")
	require.Equal(t, []string{"Organization"}, schemaKeys(got.ObjectTypeSchemas),
		"the pack must keep one entry, under the registered name")

	organization := got.ObjectTypeSchemas["Organization"].(map[string]any)
	properties := asPropertyMap(organization["properties"])
	require.NotContains(t, properties, "founded",
		"the redefining property must not be written into the registered type")
	require.Contains(t, properties, "name", "the pack carries the registered definition")
	require.Contains(t, properties, "email",
		"the pack carries the whole registered definition, not just the proposal's intersection")

	require.Len(t, got.Extensions, 1, "the redefinition must be reported once")
	extension := got.Extensions[0]
	require.Equal(t, "Organization", extension.ExtendsType, "the extension names the existing type")
	require.Equal(t, "Organisations", extension.ProposedName, "the proposal keeps its own spelling")
	require.Equal(t, []string{"founded"}, extension.AddedProperties)
	require.Contains(t, extension.ProposedProperties, "founded")
	require.Equal(t, float32(0.8), extension.Confidence)
}

// TestReconcileDiscoveredSchemaReusesCompatibleDefinition pins the other half of
// the scenario: a proposal the declaration already covers is a reuse. No
// extension is reported and the pack carries the registered definition, so
// applying it refreshes the type instead of narrowing it to the proposal.
func TestReconcileDiscoveredSchemaReusesCompatibleDefinition(t *testing.T) {
	svc := &Service{log: quietLogger()}
	registered := organizationRegistered()

	got := svc.reconcileDiscoveredSchema(registered, nil, []DiscoveredType{{
		TypeName:           "Organization",
		Properties:         map[string]any{"name": map[string]any{"type": "string"}},
		RequiredProperties: []string{"name"},
	}}, nil)

	require.Empty(t, got.Extensions, "a compatible proposal is a reuse, not a redefinition")
	require.Equal(t, []string{"Organization"}, schemaKeys(got.ObjectTypeSchemas))

	organization := got.ObjectTypeSchemas["Organization"].(map[string]any)
	properties := asPropertyMap(organization["properties"])
	require.Contains(t, properties, "name")
	require.Contains(t, properties, "email",
		"the pack carries the registered definition rather than the proposal's narrower one")
	require.Equal(t, []any{"name"}, organization["required"],
		"the registered required list is carried, not unioned with the proposal's")
}

// organizationFacetsRegistered is organizationRegistered plus the facets a
// redefinition can differ in without touching a property's top-level `type`: an
// enum, a format, a numeric bound, a shared key defined by `$ref` (no `type` at
// all), and a type-level `additionalProperties`.
func organizationFacetsRegistered() []RegisteredType {
	return []RegisteredType{{
		Name: "Organization",
		Definition: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{` +
			`"name":{"type":"string"},` +
			`"email":{"type":"string","format":"email"},` +
			`"status":{"type":"string","enum":["active","inactive"]},` +
			`"founded":{"type":"number","minimum":1800},` +
			`"owner":{"$ref":"#/definitions/Agent"}}}`),
	}}
}

// TestReconcileDiscoveredSchemaExtensionCoversEachDifference pins every shape a
// redefinition can take under the rule extensionFor documents, and the two shapes
// that are deliberately NOT a redefinition: a proposal that only omits part of the
// declaration (a subset), and a compatible reuse.
func TestReconcileDiscoveredSchemaExtensionCoversEachDifference(t *testing.T) {
	cases := []struct {
		name             string
		registered       []RegisteredType
		proposed         DiscoveredType
		wantAdded        []string
		wantChanged      []string
		wantMissingReq   []string
		wantExtensionSet bool
	}{
		{
			name: "added property",
			proposed: DiscoveredType{
				TypeName:   "Organization",
				Properties: map[string]any{"name": map[string]any{"type": "string"}, "founded": map[string]any{"type": "number"}},
			},
			wantAdded:        []string{"founded"},
			wantExtensionSet: true,
		},
		{
			name: "shared property retyped",
			proposed: DiscoveredType{
				TypeName:   "Organization",
				Properties: map[string]any{"name": map[string]any{"type": "number"}},
			},
			wantChanged:      []string{"name"},
			wantExtensionSet: true,
		},
		{
			name:       "shared property with a narrower enum",
			registered: organizationFacetsRegistered(),
			proposed: DiscoveredType{
				TypeName:   "Organization",
				Properties: map[string]any{"status": map[string]any{"type": "string", "enum": []any{"active"}}},
			},
			wantChanged:      []string{"status"},
			wantExtensionSet: true,
		},
		{
			name:       "shared property with a different format",
			registered: organizationFacetsRegistered(),
			proposed: DiscoveredType{
				TypeName:   "Organization",
				Properties: map[string]any{"email": map[string]any{"type": "string", "format": "uri"}},
			},
			wantChanged:      []string{"email"},
			wantExtensionSet: true,
		},
		{
			name:       "shared property with a different bound",
			registered: organizationFacetsRegistered(),
			proposed: DiscoveredType{
				TypeName:   "Organization",
				Properties: map[string]any{"founded": map[string]any{"type": "number", "minimum": 1900.0}},
			},
			wantChanged:      []string{"founded"},
			wantExtensionSet: true,
		},
		{
			name:       "shared property with no comparable type",
			registered: organizationFacetsRegistered(),
			proposed: DiscoveredType{
				TypeName:   "Organization",
				Properties: map[string]any{"owner": map[string]any{"$ref": "#/definitions/Person"}},
			},
			wantChanged:      []string{"owner"},
			wantExtensionSet: true,
		},
		{
			name: "annotation-only difference on a shared property",
			proposed: DiscoveredType{
				TypeName:   "Organization",
				Properties: map[string]any{"name": map[string]any{"type": "string", "description": "display name"}},
			},
			wantChanged:      []string{"name"},
			wantExtensionSet: true,
		},
		{
			name: "required entry the declaration lacks",
			proposed: DiscoveredType{
				TypeName:           "Organization",
				Properties:         map[string]any{"email": map[string]any{"type": "string"}},
				RequiredProperties: []string{"email"},
			},
			wantMissingReq:   []string{"email"},
			wantExtensionSet: true,
		},
		{
			name: "proposal omits a declared property (a subset, not a redefinition)",
			proposed: DiscoveredType{
				TypeName:   "Organization",
				Properties: map[string]any{"name": map[string]any{"type": "string"}},
			},
			wantExtensionSet: false,
		},
		{
			name: "proposal narrows required (a subset, not a redefinition)",
			proposed: DiscoveredType{
				TypeName:           "Organization",
				Properties:         map[string]any{"name": map[string]any{"type": "string"}, "email": map[string]any{"type": "string"}},
				RequiredProperties: nil,
			},
			wantExtensionSet: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{log: quietLogger()}
			registered := tc.registered
			if registered == nil {
				registered = organizationRegistered()
			}
			got := svc.reconcileDiscoveredSchema(registered, nil, []DiscoveredType{tc.proposed}, nil)

			if !tc.wantExtensionSet {
				require.Empty(t, got.Extensions)
				return
			}
			require.Len(t, got.Extensions, 1)
			extension := got.Extensions[0]
			require.Equal(t, "Organization", extension.ExtendsType)
			require.Equal(t, tc.wantAdded, extension.AddedProperties)
			require.Equal(t, tc.wantChanged, extension.ChangedProperties)
			require.Equal(t, tc.wantMissingReq, extension.MissingRequired)
		})
	}
}

// TestExtensionForComparesTypeLevelKeys pins the branch the pack path cannot
// exercise today (typesToObjectSchemas emits only type/required/properties/
// parent): a type-level key the proposal declares differently is a redefinition,
// while `parent` is not — discovery does not own the edge, and a proposal that
// gains a catalogue parent must not be reported as a redefinition of the type.
func TestExtensionForComparesTypeLevelKeys(t *testing.T) {
	declared := JSONMap{
		"type":       "object",
		"properties": map[string]any{"name": map[string]any{"type": "string"}},
	}
	proposed := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"parent":               "CreativeWork",
		"properties":           map[string]any{"name": map[string]any{"type": "string"}},
	}

	extension, different := extensionFor("Organization", proposed, declared, DiscoveredType{TypeName: "Organization"})
	require.True(t, different)
	require.Equal(t, []string{"additionalProperties"}, extension.ChangedDefinition,
		"a type-level key is compared; parent is not")

	compatible := map[string]any{
		"type":       "object",
		"parent":     "CreativeWork",
		"properties": map[string]any{"name": map[string]any{"type": "string"}},
	}
	_, different = extensionFor("Organization", compatible, declared, DiscoveredType{TypeName: "Organization"})
	require.False(t, different, "the parent edge alone is not a redefinition")
}

// TestReconcileDiscoveredSchemaJudgesARegisteredNameHoweverItGotThere pins that
// reconcile has no ownership carve-out: it never asks where a row came from, only
// whether its name is registered, so a name discovery itself installed is judged
// against the same declaration. The provenance half — that such a row is
// discovery-owned and that a compatible pack entry still refreshes it rather than
// being preserved or curated — is the DB-backed
// TestReconcileKeepsRegisteredDefinitionAndApplyIsANoOp, which installs through
// the apply and so exercises schema_id.
func TestReconcileDiscoveredSchemaJudgesARegisteredNameHoweverItGotThere(t *testing.T) {
	svc := &Service{log: quietLogger()}
	registered := []RegisteredType{{
		Name: "Gadget",
		// The definition a discovery run itself installed earlier.
		Definition: json.RawMessage(`{"type":"object","properties":{"serial":{"type":"string"}}}`),
	}}

	got := svc.reconcileDiscoveredSchema(registered, nil, []DiscoveredType{{
		TypeName:   "Gadget",
		Properties: map[string]any{"serial": map[string]any{"type": "string"}, "warranty": map[string]any{"type": "string"}},
	}}, nil)

	require.Len(t, got.Extensions, 1)
	require.Equal(t, "Gadget", got.Extensions[0].ExtendsType)
	require.Equal(t, []string{"warranty"}, got.Extensions[0].AddedProperties)

	packed := asPropertyMap(got.ObjectTypeSchemas["Gadget"].(map[string]any)["properties"])
	require.NotContains(t, packed, "warranty")
	require.Contains(t, packed, "serial")
}

// TestReconcileDiscoveredSchemaCarriesRegisteredDefinitionVerbatim pins that the
// pack entry for a registered type is the row's declared definition, unchanged.
// discoveryOwnedTypes compares the pack declaration with the row's json_schema by
// exact jsonb equality, so a rewritten entry would read as a project edit and file
// the refresh as curated, never rewritten (task 5.4).
func TestReconcileDiscoveredSchemaCarriesRegisteredDefinitionVerbatim(t *testing.T) {
	svc := &Service{log: quietLogger()}
	raw := `{"type":"object","properties":{"name":{"type":"string"}},"parent":"Organization"}`
	registered := []RegisteredType{
		{Name: "Organization", Parent: "Thing", Definition: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`)},
		{Name: "Company", Parent: "Organization", Definition: json.RawMessage(raw)},
	}

	got := svc.reconcileDiscoveredSchema(registered, nil, []DiscoveredType{
		{TypeName: "Organization", Properties: map[string]any{"name": map[string]any{"type": "string"}}},
		{TypeName: "Company", Properties: map[string]any{"name": map[string]any{"type": "string"}}},
	}, nil)

	require.Empty(t, got.Extensions)
	organization := got.ObjectTypeSchemas["Organization"].(map[string]any)
	require.NotContains(t, organization, "parent",
		"no key is injected: the row's declaration does not carry one")
	company := got.ObjectTypeSchemas["Company"].(map[string]any)
	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(raw), &want))
	require.Equal(t, want, company,
		"the pack carries the registered declaration key for key, so apply is a no-op refresh")
}

// TestReconcileDiscoveredSchemaRepairsACarriedForwardUnion is the test for the
// carried-forward pass. The pending pack is ONE row upserted across runs, so a
// union an earlier (pre-fix) run wrote for a registered name survives every later
// run unless reconcile replaces it. This test passes both a definition-bearing
// registered row and a prior pack that already carries the widened entry, and
// asserts the entry comes back as the declaration, with no extension recorded for
// the repair itself (the run that produced the union reported it).
//
// Mutation-checked: deleting the pass in reconcileDiscoveredSchema fails this
// test, and only this test.
func TestReconcileDiscoveredSchemaRepairsACarriedForwardUnion(t *testing.T) {
	svc := &Service{log: quietLogger()}
	declaration := `{"type":"object","required":["name"],"properties":{"name":{"type":"string"},"email":{"type":"string"}}}`
	registered := []RegisteredType{{Name: "Person", Definition: json.RawMessage(declaration)}}
	// What the pre-fix union wrote: the declaration plus the proposal's property,
	// with `required` unioned too.
	current := &DiscoveredSchemaSnapshot{
		ObjectTypeSchemas: JSONMap{
			"Person": map[string]any{
				"type":     "object",
				"required": []any{"name", "email", "nickname"},
				"properties": map[string]any{
					"name":     map[string]any{"type": "string"},
					"email":    map[string]any{"type": "string"},
					"nickname": map[string]any{"type": "string"},
				},
			},
		},
	}

	got := svc.reconcileDiscoveredSchema(registered, current, nil, nil)

	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(declaration), &want))
	require.Equal(t, want, got.ObjectTypeSchemas["Person"],
		"the carried-forward union must be replaced by the registered declaration")
	require.Empty(t, got.Extensions,
		"repairing a carried-forward entry is not this run's proposal, so it records nothing")
}

// TestReconcileDiscoveredSchemaReusesADeclarationWithoutTopLevelType pins issue
// #1637: a registered row whose stored json_schema omits the top-level `type` is a
// plausible `source='custom'` shape written by an older path. The pack builder
// always emits `"type":"object"`, so before the fix every compatible reuse recorded
// a spurious type-level extension. A missing `type` is now read as `"object"`.
func TestReconcileDiscoveredSchemaReusesADeclarationWithoutTopLevelType(t *testing.T) {
	svc := &Service{log: quietLogger()}
	declaration := `{"required":["name"],"properties":{"name":{"type":"string"},"email":{"type":"string"}}}`
	registered := []RegisteredType{{Name: "Person", Definition: json.RawMessage(declaration)}}

	got := svc.reconcileDiscoveredSchema(registered, nil, []DiscoveredType{{
		TypeName:           "Person",
		Properties:         map[string]any{"name": map[string]any{"type": "string"}},
		RequiredProperties: []string{"name"},
	}}, nil)

	require.Empty(t, got.Extensions,
		"a declaration without a top-level type is not redefined on every reuse")
	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(declaration), &want))
	require.Equal(t, want, got.ObjectTypeSchemas["Person"],
		"the pack carries the row's declaration verbatim, with no type injected")
}

// TestReconcileDiscoveredSchemaStillReportsANonObjectDeclaration pins the other
// side of the missing-`type` rule: only an omitted `type` is read as `"object"`. A
// registered row that declares a different top-level type is still a redefinition,
// which is the one shape the type-level branch can reach in a live run.
func TestReconcileDiscoveredSchemaStillReportsANonObjectDeclaration(t *testing.T) {
	svc := &Service{log: quietLogger()}
	registered := []RegisteredType{{
		Name:       "Tags",
		Definition: json.RawMessage(`{"type":"array","items":{"type":"string"}}`),
	}}

	got := svc.reconcileDiscoveredSchema(registered, nil, []DiscoveredType{{
		TypeName:   "Tags",
		Properties: map[string]any{"name": map[string]any{"type": "string"}},
	}}, nil)

	require.Len(t, got.Extensions, 1, "a differing top-level type is a redefinition")
	require.Equal(t, []string{"type"}, got.Extensions[0].ChangedDefinition)
}

// TestExtensionForTreatsAMissingDeclaredTypeAsObject pins the rule at the unit
// level, and that `type` is the only key read leniently: another type-level key the
// declaration omits is still a change.
func TestExtensionForTreatsAMissingDeclaredTypeAsObject(t *testing.T) {
	declared := JSONMap{
		"properties": map[string]any{"name": map[string]any{"type": "string"}},
	}
	proposed := map[string]any{
		"type":       "object",
		"properties": map[string]any{"name": map[string]any{"type": "string"}},
	}
	_, different := extensionFor("Person", proposed, declared, DiscoveredType{TypeName: "Person"})
	require.False(t, different, "an omitted declared type is compatible with the pack builder's object")

	proposed["title"] = "Person"
	extension, different := extensionFor("Person", proposed, declared, DiscoveredType{TypeName: "Person"})
	require.True(t, different)
	require.Equal(t, []string{"title"}, extension.ChangedDefinition,
		"only the omitted `type` is read leniently")
}
