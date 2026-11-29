package schemas

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestValidateTypeNameReservesArchiveMarker proves the marker the hierarchy
// migration appends to a retired spelling cannot be declared by a user.
func TestValidateTypeNameReservesArchiveMarker(t *testing.T) {
	for _, name := range []string{"Person", "person", "Person_A", "A B"} {
		if err := ValidateTypeName(name); err != nil {
			t.Errorf("ValidateTypeName(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range []string{"Person~superseded-aaaaaaaa", "~", "A~B"} {
		if err := ValidateTypeName(name); err == nil {
			t.Errorf("ValidateTypeName(%q) = nil, want the archive-marker refusal", name)
		}
	}
}

// TestValidatePackDefinitionsRefusesArchiveMarker covers the pack/MCP install
// path: a pack that declares an archived-looking type name is refused before any
// registry row is written, so the database CHECK is a backstop rather than the
// only guard.
func TestValidatePackDefinitionsRefusesArchiveMarker(t *testing.T) {
	obj := json.RawMessage(`[{"name":"Person~superseded-aaaaaaaa","properties":{"x":{"type":"string"}}}]`)
	err := ValidatePackDefinitions(obj, nil)
	if err == nil {
		t.Fatal("ValidatePackDefinitions accepted a type name carrying the archive marker")
	}
	if !strings.Contains(err.Error(), "reserved") || !strings.Contains(err.Error(), "Person~superseded-aaaaaaaa") {
		t.Fatalf("refusal %q does not name the marker rule and the offending type", err)
	}

	ok := json.RawMessage(`[{"name":"Person","properties":{"x":{"type":"string"}}}]`)
	if err := ValidatePackDefinitions(ok, nil); err != nil {
		t.Fatalf("ValidatePackDefinitions refused an ordinary name: %v", err)
	}
}
