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

// TestReconcileDiscoveredSchemaExtensionCoversEachDifference pins the three
// shapes a redefinition can take, and that a difference confined to description
// is not one.
func TestReconcileDiscoveredSchemaExtensionCoversEachDifference(t *testing.T) {
	cases := []struct {
		name             string
		proposed         DiscoveredType
		wantAdded        []string
		wantMismatched   []string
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
			wantMismatched:   []string{"name"},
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
			name: "description-only difference",
			proposed: DiscoveredType{
				TypeName:    "Organization",
				Description: "a different gloss",
				Properties:  map[string]any{"name": map[string]any{"type": "string", "description": "display name"}},
			},
			wantExtensionSet: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc := &Service{log: quietLogger()}
			got := svc.reconcileDiscoveredSchema(organizationRegistered(), nil, []DiscoveredType{tc.proposed}, nil)

			if !tc.wantExtensionSet {
				require.Empty(t, got.Extensions)
				return
			}
			require.Len(t, got.Extensions, 1)
			extension := got.Extensions[0]
			require.Equal(t, "Organization", extension.ExtendsType)
			require.Equal(t, tc.wantAdded, extension.AddedProperties)
			require.Equal(t, tc.wantMismatched, extension.TypeMismatches)
			require.Equal(t, tc.wantMissingReq, extension.MissingRequired)
		})
	}
}

// TestReconcileDiscoveredSchemaExtensionNoOwnershipCarveOut pins design D4's
// "no ownership carve-out": a type discovery itself installed (it is registered
// now) is judged against its own registered definition, not exempted. The
// previous behaviour — refreshMaterialisedType rewriting the definition from the
// union in the pack — is exactly the silent widening this replaces.
func TestReconcileDiscoveredSchemaExtensionNoOwnershipCarveOut(t *testing.T) {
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
// exact jsonb equality, so a rewritten entry would read as a project edit and turn
// a refresh into a preserved type (task 5.4).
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
