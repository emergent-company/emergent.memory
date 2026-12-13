package schemas

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/schemanorm"
)

// Case-variant type declarations inside one pack.
//
// kb.project_object_schema_registry is unique per project among live rows on
// lower(type_name) (uq_object_schema_registry_project_type_lower), so a pack that declares both
// "Person" and "person" has two declarations resolving to one registry row.
// ObjectTypeSchemasToMap folds them into one map entry and the install loop then
// ranges that map: whichever declaration the range reaches last wins, and Go's
// map order is random, so the stored definition flips between runs (#1289).
//
// The registry's precedence rule (D10) is "later declaration wins", which
// ObjectTypeSchemasToMap and ValidateTypeTree already apply to one name. That
// rule cannot make two spellings of one name safe: the stored row names only one
// of them, so the other declaration's definition and every object already stored
// under its spelling would point at a name the registry does not hold. Rather
// than pick one silently, the pack is refused and every colliding spelling is
// named, so the author resolves it.

// caseVariantTypeDeclarations returns the groups of declared spellings that
// collide when case is folded. Each group holds at least two distinct spellings,
// in declaration order (array format) or sorted order (map format, whose order
// JSON does not preserve).
//
// Repeated identical declarations are not a collision: one spelling is one
// registry row, so last-wins is deterministic for it.
func caseVariantTypeDeclarations(objectTypeSchemas json.RawMessage) [][]string {
	names := schemanorm.DeclaredTypeNames(objectTypeSchemas)
	if len(names) < 2 {
		return nil
	}

	order := make([]string, 0, len(names))
	spellingsByFold := make(map[string][]string, len(names))
	for _, name := range names {
		folded := strings.ToLower(name)
		spellings, seen := spellingsByFold[folded]
		if !seen {
			order = append(order, folded)
		}
		if !slices.Contains(spellings, name) {
			spellingsByFold[folded] = append(spellings, name)
		}
	}

	var collisions [][]string
	for _, folded := range order {
		if spellings := spellingsByFold[folded]; len(spellings) > 1 {
			collisions = append(collisions, spellings)
		}
	}
	return collisions
}

// caseVariantDeclarationProblems phrases every collision as one actionable
// validation message, naming each spelling.
func caseVariantDeclarationProblems(objectTypeSchemas json.RawMessage) []string {
	collisions := caseVariantTypeDeclarations(objectTypeSchemas)
	if len(collisions) == 0 {
		return nil
	}
	problems := make([]string, 0, len(collisions))
	for _, spellings := range collisions {
		problems = append(problems, caseVariantDeclarationMessage(spellings))
	}
	return problems
}

// caseVariantDeclarationMessage names the colliding spellings and the rule they
// break. It names every declaration, not just the first two, so a pack with
// three spellings of one name is fixed in one pass.
func caseVariantDeclarationMessage(spellings []string) string {
	quoted := make([]string, len(spellings))
	for i, spelling := range spellings {
		quoted[i] = fmt.Sprintf("%q", spelling)
	}
	return fmt.Sprintf(
		"objectTypeSchemas declare the same type under %s; type names are unique per project ignoring case, so only one spelling can be registered — declare the type under a single spelling",
		joinSpellings(quoted))
}

// joinSpellings renders a list as "A", "A and B", or "A, B and C".
func joinSpellings(quoted []string) string {
	switch len(quoted) {
	case 0:
		return ""
	case 1:
		return quoted[0]
	case 2:
		return quoted[0] + " and " + quoted[1]
	default:
		return strings.Join(quoted[:len(quoted)-1], ", ") + " and " + quoted[len(quoted)-1]
	}
}

// refuseCaseVariantTypeDeclarations is the install-path gate. A stored pack may
// predate the write-time pack-definition guard (a builtin raw insert, or a row
// created before this rule existed), so AssignPackWithTypes runs the same check
// on the pack it is about to install rather than trusting the row.
func refuseCaseVariantTypeDeclarations(objectTypeSchemas json.RawMessage) error {
	problems := caseVariantDeclarationProblems(objectTypeSchemas)
	if len(problems) == 0 {
		return nil
	}
	return apperror.NewBadRequest("invalid schema definitions: " + strings.Join(problems, "; "))
}
