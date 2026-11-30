package agents

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/mcp"
	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// TypeTreeReader expands an object-type allowlist against a project's resolved
// type tree. It is implemented by *schemas.Repository.
//
// The executor depends on this narrow interface, not on the schemas service, for
// the same reason it depends on interfaces for its other optional
// collaborators: the agents package owns no tree logic and a unit test can
// supply a fake without a database. A nil reader simply disables expansion and
// leaves an allowlist with today's exact-name meaning.
type TypeTreeReader interface {
	ExpandObjectTypeScope(ctx context.Context, projectID string, names []string) ([]string, error)
}

// SetTypeTreeReader installs the project type-tree reader used to expand an
// agent's object-type allowlist to its descendants at scope derivation.
func (ae *AgentExecutor) SetTypeTreeReader(r TypeTreeReader) {
	ae.typeTree = r
}

// resolveTypeScope derives the per-agent-run graph type allowlist from the
// definition's config. It returns nil when the definition is nil or configures
// no allowlist, which the tool layer treats as "all types" (backwards
// compatible). It is the single derivation point shared by every execution
// surface, so trigger, A2A, chat, /v1/chat/completions and resume enforce the
// identical scope (issue #1695).
//
// Each allowed object type is expanded to itself plus its descendants in the
// project's live tree before the scope is built, so naming a parent allows its
// children and every downstream tool keeps its exact-membership test (design
// D11). Expansion is down-only and an unknown name is kept verbatim; the
// relationship allowlist is not expanded (it is not part of the object tree).
//
// A stored definition that still names the reserved root is treated as
// UNRESTRICTED on the object axis — that is what the root literally means —
// rather than silently narrowed to a single type. Saving such a definition is
// refused (ValidateObjectTypesAllowlist), so the stored value is a legacy row:
// the run warns so the definition is discoverable for migration, and the
// definition read path has always returned the raw objectTypes, while the next
// save refuses it until it is cleared.
func (ae *AgentExecutor) resolveTypeScope(ctx context.Context, projectID string, def *AgentDefinition) *mcp.TypeScope {
	if def == nil {
		return nil
	}

	objectTypes := def.ObjectTypes()
	if hasReservedRootObjectType(objectTypes) {
		if ae.log != nil {
			ae.log.Warn("agent definition objectTypes names the reserved root; running with unrestricted object types (clear objectTypes to migrate)",
				slog.String("agent_definition_id", def.ID),
				slog.String("project_id", projectID),
			)
		}
		objectTypes = nil
	} else {
		objectTypes = ae.expandObjectTypes(ctx, projectID, def, objectTypes)
	}

	return mcp.NewTypeScope(objectTypes, def.RelationshipTypes())
}

// expandObjectTypes replaces an object-type allowlist with the flat set of exact
// names the run may touch. A read failure degrades to the declared exact names,
// never to an unrestricted scope: a tree the executor cannot read must not widen
// the boundary a definition asked for.
func (ae *AgentExecutor) expandObjectTypes(ctx context.Context, projectID string, def *AgentDefinition, names []string) []string {
	if len(names) == 0 || ae.typeTree == nil {
		return names
	}
	expanded, err := ae.typeTree.ExpandObjectTypeScope(ctx, projectID, names)
	if err != nil {
		if ae.log != nil {
			ae.log.Warn("failed to expand agent object types to their descendants; using the declared names only",
				slog.String("agent_definition_id", def.ID),
				slog.String("project_id", projectID),
				slog.String("error", err.Error()),
			)
		}
		return names
	}
	if len(expanded) == 0 {
		return names
	}
	return expanded
}

// hasReservedRootObjectType reports whether an object-type allowlist names the
// reserved root. The comparison is exact-spelling (modulo surrounding space) on
// purpose: a project may hold a live type whose spelling differs from the root
// only in case (design D3/D8, task 2.10), and such a row is a type of its own.
// Folding case here would silently turn that allowed project type into
// "unrestricted" — and the expansion side applies the matching rule, so a
// case-variant of the root is never resolved to the root.
func hasReservedRootObjectType(types []string) bool {
	for _, t := range types {
		if strings.TrimSpace(t) == schemas.RootTypeName {
			return true
		}
	}
	return false
}

// ValidateObjectTypesAllowlist refuses the reserved root as an object-type
// allowlist entry at definition save. The root expands to every type, i.e.
// "unrestricted", which an empty allowlist already expresses; storing it would
// add a second spelling of the default and make every run expand the whole tree.
//
// It is the one shared check every definition write path calls (REST create and
// update, the MCP tools, and blueprint apply), so the invariant cannot hold on
// one path and not another.
//
// Matching is exact-spelling (modulo surrounding space). A case variant such as
// "thing" is NOT the root: it may name a live project type adopted by the root,
// and expansion resolves it to that live spelling or treats it as an unknown
// name. Only the exact reserved spelling is refused.
func ValidateObjectTypesAllowlist(types []string) error {
	for _, t := range types {
		if strings.TrimSpace(t) == schemas.RootTypeName {
			return apperror.NewBadRequest(fmt.Sprintf(
				"objectTypes must not contain %q: %q is the reserved root and means all object types, and leaving objectTypes empty already allows all types; remove it to migrate this definition",
				schemas.RootTypeName, schemas.RootTypeName))
		}
	}
	return nil
}
