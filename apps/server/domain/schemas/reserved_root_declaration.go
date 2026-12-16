package schemas

// The reserved root is implicit in every project and its general-object core is
// built in rather than project-installed (design D3). It resolves as a parent and as a terminal ancestor whether or not a
// registry row exists, so a pack that declares it would materialise a root row
// that the compiled types, the extraction allowlist, the Schema page and
// discovery's existing-type list would present as an installed type — the state
// #1510/#1515 removed from the catalogue path, reached through user input this
// time (#1528).
//
// The refusal lives in two places because they know different things:
//
//   - the pack-definition guard (validateSchemaDefinitions) refuses a pack that
//     names the root when the pack is written, so the author fixes it at the
//     earliest point. This covers CreatePack, UpdatePack and the MCP
//     create-schema tool, which inserts registry rows itself but runs the same
//     guard;
//   - the install tree gate (refuseReservedRootInstall) refuses a stored pack
//     that predates the guard, unless the project already holds a root row. That
//     row was installed before the catalogue stopped declaring the root (#1515),
//     and a re-install naming it must reconcile it rather than fail.
//
// Referencing the root as a parent is expected and stays accepted: only a
// declaration is refused.

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/schemanorm"
)

// reservedRootDeclarationProblems names every declared spelling that resolves to
// the reserved root, in declaration order (array format) or sorted order (map
// format), so the shared pack-definition guard reports one problem per offending
// declaration and the author can fix them all in one pass.
func reservedRootDeclarationProblems(objectTypeSchemas json.RawMessage) []string {
	var problems []string
	seen := make(map[string]bool)
	for _, name := range schemanorm.DeclaredTypeNames(objectTypeSchemas) {
		trimmed := strings.TrimSpace(name)
		if !strings.EqualFold(trimmed, RootTypeName) || seen[strings.ToLower(trimmed)] {
			continue
		}
		seen[strings.ToLower(trimmed)] = true
		problems = append(problems, fmt.Sprintf(
			"objectTypeSchemas declare the reserved root %q; the root is implicit and cannot be installed — it resolves as a parent and as a terminal ancestor without a registry row, and its general-object core is built in, so a pack must not install it. Remove %q from the pack's object types",
			trimmed, trimmed))
	}
	return problems
}

// refuseReservedRootInstall is the install-path gate for the type names a stored
// pack declares. A pack row can predate the write-time guard (a builtin raw
// insert, or a row created before this rule existed), so the install re-checks
// the set it is about to materialise.
//
// A declaration of the reserved root is refused (design D3): the root is
// implicit, so installing the declaration would write a root registry row. The
// one exemption is a project that already holds a root row: it was installed
// before the catalogue stopped declaring the root (#1515), and a re-install of a
// pack that names it reconciles that row instead of materialising a new one, so
// refusing would strand the project on an unfixable pack.
func refuseReservedRootInstall(declarations map[string]json.RawMessage, state TypeTreeState) error {
	names := make([]string, 0, len(declarations))
	for name := range declarations {
		names = append(names, name)
	}
	sort.Strings(names)

	declared := ""
	for _, name := range names {
		if trimmed := strings.TrimSpace(name); strings.EqualFold(trimmed, RootTypeName) {
			declared = trimmed
			break
		}
	}
	if declared == "" {
		return nil
	}
	if _, live := state.Live[strings.ToLower(RootTypeName)]; live {
		return nil
	}
	return apperror.NewBadRequest(fmt.Sprintf(
		"the pack declares the reserved root %q; the root is implicit and cannot be installed — it resolves as a parent and as a terminal ancestor without a registry row, so installing a declaration of it would write a root row the compiled types, the extraction allowlist and the Schema page would present as an installed type. Remove %q from the pack's object types",
		RootTypeName, declared))
}
