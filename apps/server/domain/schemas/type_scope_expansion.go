package schemas

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// ExpandObjectTypeScope expands a caller's object-type allowlist to itself plus
// every descendant of it in the project's live type tree, and returns the flat,
// de-duplicated, sorted set of exact type names.
//
// It is the one place a scope is expanded (design D11): the agents executor
// derives its per-run TypeScope through it before handing the scope to the tool
// layer, so every MCP tool keeps its exact-membership test and no tool needs to
// know about the tree. It is therefore called once per agent run, never from the
// tool layer.
//
// Semantics:
//   - expansion is down-only: a named type gains its descendants, never its
//     ancestors and never a sibling;
//   - an unknown name is kept verbatim, so a typo keeps today's exact-name
//     behaviour rather than silently becoming "all types";
//   - names are matched against the project's live rows case-insensitively and
//     emitted with the live spelling, which is the spelling the tree resolver
//     and the registry use — EXCEPT that a name differing from the reserved root
//     only by letter case is never resolved to the root (see expandTypeNames);
//   - an empty allowlist stays empty (unrestricted on that axis);
//   - the tree is read on every call, so a type added after a run started is
//     allowed by the next run.
//
// The general rule: expansion may resolve a name to a live type of the same
// spelling modulo case, and must never resolve a name to the reserved root unless
// the name is exactly RootTypeName — and exact RootTypeName is refused at save.
//
// A tree the resolver refuses (a cycle, a duplicate name, a root with a parent)
// is returned as an error; the caller MUST treat that as "no expansion" — the
// declared exact names — and never as an unrestricted scope, because a failed
// read must not widen the boundary.
func (r *Repository) ExpandObjectTypeScope(ctx context.Context, projectID string, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	if r == nil || r.db == nil {
		return names, nil
	}
	state, err := loadTypeTreeShape(ctx, r.db, projectID)
	if err != nil {
		return nil, fmt.Errorf("expand object type scope: %w", err)
	}
	return expandTypeNames(state, names)
}

// expandTypeNames is the pure half of ExpandObjectTypeScope: it applies an
// allowlist to a type tree state the caller already read, so the expansion rules
// can be tested without a database.
func expandTypeNames(state TypeTreeState, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	resolver, err := NewTypeTreeResolver(state.Nodes)
	if err != nil {
		return nil, fmt.Errorf("expand object type scope: %w", err)
	}

	out := make([]string, 0, len(names))
	seen := make(map[string]bool, len(names))
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, name)
	}
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		// A name that differs from the reserved root only by letter case is a
		// project type of its own (or an unknown name), never the root: folding
		// it onto a live "Thing" row would silently make the allowlist mean
		// "every type", which is the widening the root refusal exists to
		// prevent. It resolves only to a live row whose exact spelling is what
		// the caller wrote. Exact RootTypeName is not special-cased here: a
		// stored exact root is treated as unrestricted before expansion, and
		// save refuses it (see agents.ValidateObjectTypesAllowlist).
		if strings.EqualFold(name, RootTypeName) && name != RootTypeName {
			if spelling, live := state.Live[strings.ToLower(name)]; live && spelling == name {
				add(spelling)
				for _, descendant := range resolver.Descendants(spelling) {
					add(descendant)
				}
			} else {
				add(name)
			}
			continue
		}
		spelling, live := state.Live[strings.ToLower(name)]
		if !live {
			// Unknown to the project: keep the caller's spelling verbatim. It
			// matches nothing today, exactly as it did before expansion existed,
			// so a typo cannot accidentally widen the scope to the tree.
			add(name)
			continue
		}
		add(spelling)
		for _, descendant := range resolver.Descendants(spelling) {
			add(descendant)
		}
	}
	sort.Strings(out)
	return out, nil
}
