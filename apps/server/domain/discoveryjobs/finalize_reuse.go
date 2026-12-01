package discoveryjobs

import (
	"context"
	"log/slog"

	"github.com/emergent-company/emergent.memory/pkg/typehygiene"
)

// includedTypesToDiscovered projects a finalize request's types onto the
// discovered shape the extraction-prompt builders consume. The parent edge is
// part of that shape: a finalized pack keeps the catalogue edge (the pack itself
// is built with it), so the prompt input must carry the same tree rather than a
// flat list of names (#1665).
func includedTypesToDiscovered(types []IncludedType) []DiscoveredType {
	out := make([]DiscoveredType, len(types))
	for i, t := range types {
		out[i] = DiscoveredType{
			TypeName:           t.TypeName,
			Parent:             t.Parent,
			Description:        t.Description,
			Properties:         t.Properties,
			RequiredProperties: t.RequiredProperties,
			ExampleInstances:   t.ExampleInstances,
			Frequency:          t.Frequency,
		}
	}
	return out
}

// resolveIncludedTypes converges a finalize request's types and relationship
// endpoints onto the names the project already uses, in the same
// reuse-then-parent order the auto apply path runs (#1620):
//
//  1. semantic classifier (mergeSemanticallySimilarTypes) — best effort, the
//     same TypeSimilarity the discovery run injects;
//  2. spelling/plural/synonym resolver over the project's registered types and
//     its current discovered pack, with duplicates merged into one type;
//  3. catalogue parent derivation (deriveIncludedParents).
//
// Finalize used to run only the parent branch. A caller — an MCP client
// assembling the request from a model's output, a third-party client, a human
// picking names by hand — that named a type spelled or pluralised differently
// from the project's existing type installed a *second* type ("Companies"
// beside "Company"), and the pack installs with pending_review=false, so no
// review step ever catches it. Running the same branches the run's reconcile
// runs makes finalize reuse an existing type instead of duplicating it.
//
// The classifier branch is deliberately not skipped here even though finalize
// is an explicit selection: the run would have collapsed the same near-duplicate
// and the caller has no way to express "install the duplicate anyway". It is
// nil-safe (no classifier wired keeps spelling-only convergence) and its failure
// is logged and ignored, so a classifier outage cannot fail a finalize.
func (s *Service) resolveIncludedTypes(
	ctx context.Context,
	registered []string,
	current *DiscoveredSchemaSnapshot,
	types []IncludedType,
	relationships []IncludedRelationship,
) ([]IncludedType, []IncludedRelationship) {
	if len(types) == 0 && len(relationships) == 0 {
		return types, relationships
	}

	discovered := includedTypesToDiscovered(types)

	// Branch 1: the semantic merge the discovery run runs before it reconciles.
	discovered = s.mergeSemanticallySimilarTypes(ctx, discovered, registered, current)

	// Branch 2: the spelling resolver, built exactly as reconcileDiscoveredSchema
	// builds it — registered names first, then the current pack's names, so a
	// reviewed name always wins over a variant this request invents.
	resolver := typehygiene.NewResolver()
	for _, name := range registered {
		resolver.Add(name)
	}
	if current != nil {
		for _, name := range sortedMapKeys(current.ObjectTypeSchemas) {
			resolver.ResolveOrAdd(name)
		}
	}
	for i := range discovered {
		original := discovered[i].TypeName
		discovered[i].TypeName = resolver.ResolveOrAdd(original)
		if s.log != nil && discovered[i].TypeName != original {
			s.log.Debug("finalize: reused an existing project type name",
				slog.String("requested", original),
				slog.String("canonical", discovered[i].TypeName))
		}
	}
	// Several request entries can now share one canonical name ("Companies" and
	// "Company"); merge each group into one type rather than letting the pack
	// keep whichever key was written last.
	discovered = mergeDiscoveredTypes(discovered)

	resolved := make([]IncludedType, len(discovered))
	for i, t := range discovered {
		resolved[i] = IncludedType{
			TypeName:           t.TypeName,
			Parent:             t.Parent,
			Description:        t.Description,
			Properties:         t.Properties,
			RequiredProperties: t.RequiredProperties,
			ExampleInstances:   t.ExampleInstances,
			Frequency:          t.Frequency,
		}
	}

	// Branch 3: the catalogue's parent edge, the branch finalize already ran.
	resolved = s.deriveIncludedParents(resolved, registered)

	// A relationship endpoint the caller named with the same drift must land on
	// the canonical type too, or the installed pack would reference a type it no
	// longer declares.
	resolvedRelationships := make([]IncludedRelationship, len(relationships))
	for i, rel := range relationships {
		rel.SourceType = resolver.ResolveOrAdd(rel.SourceType)
		rel.TargetType = resolver.ResolveOrAdd(rel.TargetType)
		resolvedRelationships[i] = rel
	}

	return resolved, resolvedRelationships
}
