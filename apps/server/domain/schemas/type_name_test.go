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

// TestValidateTypeNameRefusesPaddedNames pins the rule the write path depends on.
// A name is stored exactly as declared but resolved after trimming, so a padded
// declaration is a second spelling of one type on the storage side ("Movie" and
// " Movie" are two live rows, since uniqueness folds case and not space) and an
// unresolvable parent on the read side: a child declared under "Movie" names a
// type the row " Movie" never matches.
func TestValidateTypeNameRefusesPaddedNames(t *testing.T) {
	for _, name := range []string{"Person", "A B", "Person_A", "Thing", "Movie"} {
		if err := ValidateTypeName(name); err != nil {
			t.Errorf("ValidateTypeName(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range []string{" Person", "Person ", "\tPerson", "Person\n", "  ", "\u00a0Person"} {
		if err := ValidateTypeName(name); err == nil {
			t.Errorf("ValidateTypeName(%q) = nil, want the padding refusal", name)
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
