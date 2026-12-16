package schemas

import (
	"encoding/json"
	"testing"
)

// TestCompiledRootTypeSchema pins the implicit root descriptor shared by the
// REST compiled-types response and the MCP schema-compiled-types tool: the
// catalogue's Thing declaration with its validated core properties, while the
// root itself stays out of installed object types.
func TestCompiledRootTypeSchema(t *testing.T) {
	root := CompiledRootTypeSchema()
	if root == nil {
		t.Fatal("CompiledRootTypeSchema returned nil")
	}
	if root.Name != RootTypeName {
		t.Errorf("root name = %q, want %q", root.Name, RootTypeName)
	}
	if len(root.Required) != 1 || root.Required[0] != "name" {
		t.Errorf("root required = %v, want [name]", root.Required)
	}
	var props map[string]any
	if err := json.Unmarshal(root.Properties, &props); err != nil {
		t.Fatalf("root properties are not valid JSON: %v", err)
	}
	for _, key := range []string{"name", "description", "url", "same_as", "identifier"} {
		if _, ok := props[key]; !ok {
			t.Errorf("root core property %q missing from %v", key, props)
		}
	}
}
