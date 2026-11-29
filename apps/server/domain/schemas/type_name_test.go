package schemas

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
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

// TestRefuseInvalidTypeDeclarationsRefusesPaddedNames covers the install gate
// (#1307): a stored pack can predate the write-time name guard, so
// AssignPackWithTypes validates the declarations it is about to install. A
// padded spelling would otherwise become a second live registry row, and a
// child declared under the unpadded spelling would name a type no row matches.
func TestRefuseInvalidTypeDeclarationsRefusesPaddedNames(t *testing.T) {
	tests := []struct {
		name          string
		objectSchemas string
	}{
		{
			name:          "array format",
			objectSchemas: `[{"name":" Gadget","properties":{}},{"name":"Widget","properties":{}}]`,
		},
		{
			name:          "map format",
			objectSchemas: `{" Gadget":{"properties":{}},"Widget":{"properties":{}}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := refuseInvalidTypeDeclarations(json.RawMessage(tc.objectSchemas))
			if err == nil {
				t.Fatal("the install gate accepted a pack declaring a padded type name")
			}
			for _, want := range []string{"invalid schema definitions", `" Gadget"`, `"Gadget"`, "leading or trailing whitespace"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal %q does not mention %q", err, want)
				}
			}
			if status, _ := apperror.ToHTTPError(err); status != http.StatusBadRequest {
				t.Errorf("refusal status = %d, want 400", status)
			}
		})
	}

	t.Run("clean declarations are accepted", func(t *testing.T) {
		if err := refuseInvalidTypeDeclarations(json.RawMessage(`[{"name":"Gadget"},{"name":"Widget"}]`)); err != nil {
			t.Fatalf("the install gate refused ordinary names: %v", err)
		}
	})

	t.Run("case variants are still refused", func(t *testing.T) {
		if err := refuseInvalidTypeDeclarations(json.RawMessage(`[{"name":"Gadget"},{"name":"gadget"}]`)); err == nil {
			t.Fatal("the install gate accepted a case-variant collision")
		}
	})
}
