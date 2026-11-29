package schemas

import (
	"fmt"
	"strings"

	"github.com/emergent-company/emergent.memory/pkg/typeretirement"
)

// TypeNameArchiveMarker is reserved from declared object-type names.
//
// The object-type hierarchy migration retires a duplicate type in place instead
// of deleting it: the losing row is renamed to "<name><marker>superseded-<id>"
// and kept so its definition history survives. That format only stays
// unambiguous if a declared name cannot contain the marker, so a live type can
// never be mistaken for an archived spelling by name alone. The database
// enforces the same rule with a CHECK on kb.project_object_schema_registry;
// this is the validation half, so a create reports a bad request instead of a
// constraint violation surfacing as a server error.
//
// The marker and the full archive infix live in pkg/typeretirement so the
// writers, the registry reads and every pack-JSON reader share one definition.
const TypeNameArchiveMarker = typeretirement.Marker

// ValidateTypeName reports why a declared object-type name is not allowed.
// A nil return means the name is acceptable to the type model.
func ValidateTypeName(name string) error {
	if strings.Contains(name, TypeNameArchiveMarker) {
		return fmt.Errorf("type name %q contains %q, which is reserved for archived type spellings", name, TypeNameArchiveMarker)
	}
	// A padded name is not the name it looks like. The registry's uniqueness is
	// folded, not trimmed, so "Movie" and " Movie" are two live rows; and every
	// reader that resolves a parent trims the value first, so a child declared
	// under " Movie" names a type no row matches. Refusing the spelling at the
	// boundary keeps one name for one type.
	if trimmed := strings.TrimSpace(name); trimmed != name {
		return fmt.Errorf("type name %q has leading or trailing whitespace (it is %q without it)", name, trimmed)
	}
	return nil
}
