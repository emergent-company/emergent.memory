package schemas

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestValidatePackDefinitionsRefusesTheReservedRootDeclaration covers the
// pack-write half of #1528: a pack that names the reserved root is refused where
// it is written, so it cannot install a root registry row later. The root is
// implicit and cannot be installed (design D3).
func TestValidatePackDefinitionsRefusesTheReservedRootDeclaration(t *testing.T) {
	cases := []struct {
		name    string
		obj     string
		spelled string
	}{
		{"the root alone", `[{"name":"Thing","properties":{}}]`, "Thing"},
		{"the root beside another type", `[{"name":"Thing","properties":{}},{"name":"Movie","parent":"CreativeWork","properties":{"title":{"type":"string"}}}]`, "Thing"},
		{"a case variant of the root", `[{"name":"thing","properties":{}}]`, "thing"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidatePackDefinitions(json.RawMessage(tc.obj), nil)
			if err == nil {
				t.Fatal("ValidatePackDefinitions accepted a declaration of the reserved root")
			}
			for _, want := range []string{"reserved root", "implicit", "cannot be installed", tc.spelled} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not contain %q", err, want)
				}
			}
		})
	}

	// The map storage form is the same declaration set, so the MCP create-schema
	// path (which validates the map form) must refuse it too.
	mapForm := map[string]json.RawMessage{
		"Thing": json.RawMessage(`{"type":"object"}`),
		"Movie": json.RawMessage(`{"type":"object","parent":"CreativeWork"}`),
	}
	if err := ValidatePackDefinitionMap(mapForm, nil); err == nil {
		t.Fatal("ValidatePackDefinitionMap accepted the reserved root in the map form")
	}

	// Referencing the root as a parent stays accepted: only a declaration is
	// refused, and every type below the root names it.
	parentRef := json.RawMessage(`[{"name":"Movie","parent":"Thing","properties":{"title":{"type":"string"}}}]`)
	if err := ValidatePackDefinitions(parentRef, nil); err != nil {
		t.Fatalf("ValidatePackDefinitions refused a pack that only references the root as a parent: %v", err)
	}
}

// TestRefuseReservedRootInstallExemptsAProjectThatHoldsTheRoot covers the
// install-path half of #1528 and its one exemption: a stored pack that predates
// the write-time guard is refused when it would materialise a root row, but a
// project that already carries a root row (installed before the catalogue
// stopped declaring it, #1515) reconciles through a re-install.
func TestRefuseReservedRootInstallExemptsAProjectThatHoldsTheRoot(t *testing.T) {
	declarations := map[string]json.RawMessage{
		"Thing": json.RawMessage(`{"type":"object","properties":{}}`),
		"Movie": json.RawMessage(`{"type":"object","parent":"CreativeWork"}`),
	}

	err := refuseReservedRootInstall(declarations, TypeTreeState{})
	if err == nil {
		t.Fatal("the install gate accepted a root declaration on a project with no root row")
	}
	for _, want := range []string{"reserved root", "implicit", "cannot be installed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not contain %q", err, want)
		}
	}

	staleRoot := TypeTreeState{Live: map[string]string{"thing": RootTypeName}}
	if err := refuseReservedRootInstall(declarations, staleRoot); err != nil {
		t.Fatalf("the install gate refused a re-install on a project that holds the root row: %v", err)
	}

	// A pack that only references the root is always fine.
	referenceOnly := map[string]json.RawMessage{
		"Movie": json.RawMessage(`{"type":"object","parent":"Thing"}`),
	}
	if err := refuseReservedRootInstall(referenceOnly, TypeTreeState{}); err != nil {
		t.Fatalf("the install gate refused a pack that only names the root as a parent: %v", err)
	}
}
