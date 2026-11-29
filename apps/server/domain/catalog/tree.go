package catalog

import (
	"fmt"
	"strings"
)

// validateTree refuses a dataset whose types do not form a well-formed forest of
// single-parent edges: every parent must name another type in the same dataset,
// and walking parent edges from any type must terminate.
//
// It is called by load(), not by Load(). load() is what fixtures and the shipped
// data both go through, so a test fixture is held to exactly the rule a data edit
// is: a fixture that would be refused here cannot pass a test the real dataset
// would fail. Load() still adds validateRoot() on top, because a root other than
// the reserved Thing is a property of the data this build ships.
//
// Names are made unique before this runs — a duplicate is refused in load(),
// because only the loader knows which files a name came from.
func validateTree(types []Type) error {
	byName := make(map[string]Type, len(types))
	for _, t := range types {
		byName[t.Name] = t
	}

	// Pass 1: a dangling parent is a broken reference, not a cycle, so name it
	// before walking edges. Walking first would report an unresolvable edge as a
	// silently truncated path.
	for _, t := range types {
		parent := strings.TrimSpace(t.Parent)
		if parent == "" {
			continue
		}
		if _, ok := byName[parent]; !ok {
			return fmt.Errorf("catalog: type %q names parent %q, which is not defined in the catalog", t.Name, parent)
		}
	}

	// Pass 2: walk each type up to the root, iteratively. A type is marked
	// settled once its whole chain is known good, so every type is walked once
	// across the validation — O(n) even on a dataset that contains a cycle, and
	// nothing recurses, so a cycle cannot exhaust the stack.
	const (
		unvisited = iota
		onPath
		settled
	)
	state := make(map[string]int, len(types))
	path := make([]string, 0, len(types))
	for _, t := range types {
		if state[t.Name] != unvisited {
			continue
		}
		path = path[:0]
		cur := t.Name
		for cur != "" && state[cur] == unvisited {
			state[cur] = onPath
			path = append(path, cur)
			cur = strings.TrimSpace(byName[cur].Parent)
		}
		if cur != "" && state[cur] == onPath {
			// cur closed a loop through the tail of path. Name the cycle in
			// child→parent order, ending with the type it returns to.
			start := 0
			for i, name := range path {
				if name == cur {
					start = i
					break
				}
			}
			cycle := append(append([]string{}, path[start:]...), cur)
			return fmt.Errorf("catalog: type hierarchy contains a cycle: %s", strings.Join(cycle, " -> "))
		}
		for _, name := range path {
			state[name] = settled
		}
	}
	return nil
}
