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

// ValidateCreateTypeName is the name rule for a create: ValidateTypeName plus the
// refusal of the reserved root (design D3).
//
// The root is implicit in every project and cannot be created: it resolves as a
// parent and as a terminal ancestor without a registry row and its core is built in, so a create naming it
// would write a root row that the compiled types, the extraction allowlist and the
// Schema page would present as an installed type — the state #1510/#1515 removed
// from the catalogue path and #1528 refused at the pack-definition and
// pack-install gates. The schema-registry create path is the sibling those gates
// do not cover, so the refusal lives here, where every create path applies it,
// rather than only in the handler that happens to be reachable today.
//
// Referencing the root as a parent stays accepted: only a create that names it is
// refused. A project that already holds a pre-#1515 root row is no exemption on
// this path either — that row is reconciled by a pack re-install (#1528), not by
// creating the root again.
func ValidateCreateTypeName(name string) error {
	if err := ValidateTypeName(name); err != nil {
		return err
	}
	if !strings.EqualFold(name, RootTypeName) {
		return nil
	}
	return fmt.Errorf(
		"type name %q is the reserved root %q; the root is implicit and cannot be created — it resolves as a parent and as a terminal ancestor without a registry row and its general-object core is built in. Create a type under the root instead: a create that names no parent is a child of %q",
		name, RootTypeName, RootTypeName)
}
