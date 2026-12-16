package catalog

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// RootTypeName is the single reserved root of every project's object-type tree.
//
// It is the one literal in the server: the type model aliases it
// (schemas.RootTypeName), Load refuses a shipped vocabulary whose root is not
// this name, and scripts/preflight/type-root-literal.sh fails the build when the
// string appears anywhere else outside this package and test files (a small,
// reason-pinned allowlist covers prose).
//
// The root is reserved by name and implicit: it resolves as a parent and as a
// terminal ancestor in every project whether or not it is installed, and it is
// never offered to extraction merely because it is the root (design D3).
const RootTypeName = "Thing"

// IsRootTypeName reports whether name is the reserved root's canonical name at
// the presentation boundary (catalog browse, details and hierarchy output). The
// type model's internal resolution trims and folds case on top of this; browse
// output omits only the exact reserved spelling so a legitimate case variant
// remains a type of its own (design D3/D8).
func IsRootTypeName(name string) bool {
	return strings.TrimSpace(name) == RootTypeName
}

// validateRoot refuses a shipped vocabulary that does not have exactly one
// parentless type, or whose parentless type is not the reserved root. Without
// it a data edit that adds a second root, or renames the root, would surface as
// a type-model bug at read time instead of a failing load.
//
// The rest of the catalogue's structural validation — every parent resolvable,
// no cycle, unique names — runs in load() (see validateTree), so it applies to
// fixtures as well as to the shipped data; a duplicate name is refused there
// because only the loader knows which files a name came from.
func (c *Catalog) validateRoot() error {
	var roots []string
	for _, t := range c.Types {
		if strings.TrimSpace(t.Parent) == "" {
			roots = append(roots, t.Name)
		}
	}
	switch {
	case len(roots) == 0:
		return errors.New("catalog: no parentless type: the tree must have exactly one root")
	case len(roots) > 1:
		sort.Strings(roots)
		return fmt.Errorf("catalog: %d parentless types (%s): the tree must have exactly one root, %q",
			len(roots), strings.Join(roots, ", "), RootTypeName)
	case roots[0] != RootTypeName:
		return fmt.Errorf("catalog: root type is %q, want %q", roots[0], RootTypeName)
	}
	return nil
}
