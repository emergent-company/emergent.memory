package discoveryjobs

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestDedupeDiscoveredRelationshipsCollapsesInversePair pins the within-run fix
// for #1797: (A part_of B) and (B part_of A) are distinct triples but one pack
// entry, so the less confident orientation is dropped and the drop is reported.
func TestDedupeDiscoveredRelationshipsCollapsesInversePair(t *testing.T) {
	deduped, warnings := dedupeDiscoveredRelationships([]DiscoveredRelationship{
		{SourceType: "Component", TargetType: "Product", RelationType: "part_of", Confidence: 0.4},
		{SourceType: "Product", TargetType: "Component", RelationType: "part_of", Confidence: 0.9},
	})

	require.Len(t, deduped, 1)
	require.Equal(t, "Product", deduped[0].SourceType, "the higher-confidence orientation wins")
	require.Equal(t, "Component", deduped[0].TargetType)
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], `relationship "part_of" proposed in both directions`)
	require.Contains(t, warnings[0], "dropped Component -> Product")
	require.Contains(t, warnings[0], "kept Product -> Component")
}

// TestDedupeDiscoveredRelationshipsTieKeepsLexicographicOrientation pins the
// deterministic tie-break: equal confidence must not let the group answer order
// decide which direction a pack declares.
func TestDedupeDiscoveredRelationshipsTieKeepsLexicographicOrientation(t *testing.T) {
	first, _ := dedupeDiscoveredRelationships([]DiscoveredRelationship{
		{SourceType: "Component", TargetType: "Product", RelationType: "part_of", Confidence: 0.7},
		{SourceType: "Product", TargetType: "Component", RelationType: "part_of", Confidence: 0.7},
	})
	second, _ := dedupeDiscoveredRelationships([]DiscoveredRelationship{
		{SourceType: "Product", TargetType: "Component", RelationType: "part_of", Confidence: 0.7},
		{SourceType: "Component", TargetType: "Product", RelationType: "part_of", Confidence: 0.7},
	})

	require.Len(t, first, 1)
	require.Len(t, second, 1)
	require.Equal(t, first[0].SourceType, second[0].SourceType)
	require.Equal(t, first[0].TargetType, second[0].TargetType)
}

// TestDedupeDiscoveredRelationshipsKeepsDistinctNames pins that only the two
// orientations of one name collapse: a named inverse (has_part) is a different
// relationship and stays.
func TestDedupeDiscoveredRelationshipsKeepsDistinctNames(t *testing.T) {
	deduped, warnings := dedupeDiscoveredRelationships([]DiscoveredRelationship{
		{SourceType: "Component", TargetType: "Product", RelationType: "part_of"},
		{SourceType: "Product", TargetType: "Component", RelationType: "has_part"},
	})

	require.Len(t, deduped, 2)
	require.Empty(t, warnings)
}

// TestReconcileCollapsesInversePairIntoOneDirectionalType pins the symptom the
// issue reported: the pack entry must not union the two orientations into source
// and target sets that overlap, and the dropped orientation must reach the job
// warning.
func TestReconcileCollapsesInversePairIntoOneDirectionalType(t *testing.T) {
	svc := &Service{log: quietLogger()}

	reconciled := svc.reconcileDiscoveredSchema(nil, nil, []DiscoveredType{
		{TypeName: "Component"},
		{TypeName: "Product"},
	}, []DiscoveredRelationship{
		{SourceType: "Component", TargetType: "Product", RelationType: "part_of", Confidence: 0.9},
		{SourceType: "Product", TargetType: "Component", RelationType: "part_of", Confidence: 0.4},
	})

	raw, ok := reconciled.RelationshipTypeSchemas["part_of"].(map[string]any)
	require.True(t, ok, "part_of missing from %+v", reconciled.RelationshipTypeSchemas)
	require.Equal(t, []string{"Component"}, endpointNames(raw["sourceTypes"]))
	require.Equal(t, []string{"Product"}, endpointNames(raw["targetTypes"]))
	require.Len(t, reconciled.Relationships, 1)
	require.Equal(t, "Component", reconciled.Relationships[0].SourceType)
	require.Len(t, reconciled.Warnings, 1)
	require.Contains(t, reconciled.Warnings[0], "proposed in both directions")
}

// TestReconcileReplacesSymmetricPriorRelationshipDefinition pins the cross-run
// half of the note on #1797: a stored pack written by an earlier union can no
// longer say which way the edge runs, so the fresh directional definition
// replaces it instead of inheriting the overlap.
func TestReconcileReplacesSymmetricPriorRelationshipDefinition(t *testing.T) {
	svc := &Service{log: quietLogger()}
	prior := &DiscoveredSchemaSnapshot{
		RelationshipTypeSchemas: JSONMap{
			"part_of": map[string]any{
				"sourceTypes": []any{"Component", "Product"},
				"targetTypes": []any{"Product", "Component"},
				"cardinality": "many_to_many",
				"description": "prior union",
			},
		},
	}

	reconciled := svc.reconcileDiscoveredSchema(nil, prior, nil, []DiscoveredRelationship{
		{SourceType: "Component", TargetType: "Product", RelationType: "part_of", Description: "this run"},
	})

	raw, ok := reconciled.RelationshipTypeSchemas["part_of"].(map[string]any)
	require.True(t, ok, "part_of missing from %+v", reconciled.RelationshipTypeSchemas)
	require.Equal(t, []string{"Component"}, endpointNames(raw["sourceTypes"]))
	require.Equal(t, []string{"Product"}, endpointNames(raw["targetTypes"]))
	require.Equal(t, "this run", raw["description"])
}

// TestReconcileKeepsStoredOrientationAgainstInverseProposal pins the cross-run
// direction rule: the stored pack carries no confidence to compare, so its
// orientation wins, the opposite proposal is dropped from the pack and from the
// job's relationship list, and the disagreement is reported.
func TestReconcileKeepsStoredOrientationAgainstInverseProposal(t *testing.T) {
	svc := &Service{log: quietLogger()}
	prior := &DiscoveredSchemaSnapshot{
		RelationshipTypeSchemas: JSONMap{
			"part_of": map[string]any{
				"sourceTypes": []any{"Component"},
				"targetTypes": []any{"Product"},
				"cardinality": "many_to_one",
				"description": "prior run",
			},
		},
	}

	reconciled := svc.reconcileDiscoveredSchema(nil, prior, nil, []DiscoveredRelationship{
		{SourceType: "Product", TargetType: "Component", RelationType: "part_of", Confidence: 0.95},
	})

	raw, ok := reconciled.RelationshipTypeSchemas["part_of"].(map[string]any)
	require.True(t, ok, "part_of missing from %+v", reconciled.RelationshipTypeSchemas)
	require.Equal(t, []string{"Component"}, endpointNames(raw["sourceTypes"]))
	require.Equal(t, []string{"Product"}, endpointNames(raw["targetTypes"]))
	require.Empty(t, reconciled.Relationships, "the dropped orientation must not stay in the job's relationship list")
	require.Len(t, reconciled.Warnings, 1)
	require.Contains(t, reconciled.Warnings[0], "proposed in the opposite direction (Product -> Component)")
	require.Contains(t, reconciled.Warnings[0], "kept the stored orientation Component -> Product")
}

// TestRelationshipsToSchemasRefusesInverseCollision pins the last line of
// defence: one name reaching relationshipsToSchemas with opposite pairs keeps
// the first orientation instead of widening the type to both directions.
func TestRelationshipsToSchemasRefusesInverseCollision(t *testing.T) {
	svc := &Service{log: quietLogger()}

	schemas, warnings := svc.relationshipsToSchemas([]DiscoveredRelationship{
		{SourceType: "Component", TargetType: "Product", RelationType: "part_of", Description: "first"},
		{SourceType: "Product", TargetType: "Component", RelationType: "part_of", Description: "inverse"},
		{SourceType: "Part", TargetType: "Product", RelationType: "part_of", Description: "same direction"},
	})

	raw, ok := schemas["part_of"].(map[string]any)
	require.True(t, ok, "part_of missing from %+v", schemas)
	require.Equal(t, []string{"Component", "Part"}, endpointNames(raw["sourceTypes"]),
		"the same-direction pair still unions; the inverse does not")
	require.Equal(t, []string{"Product"}, endpointNames(raw["targetTypes"]))
	require.Equal(t, "first", raw["description"])
	require.Len(t, warnings, 1)
	require.Contains(t, warnings[0], "proposed in the opposite direction")
}

// TestReconcileDoesNotUnionOpposingEndpoints is the issue's exact reproducer
// shape: two groups propose the same edge both ways and the installed pack must
// keep one direction, never sourceTypes [Component, Product] with
// targetTypes [Product, Component].
func TestReconcileDoesNotUnionOpposingEndpoints(t *testing.T) {
	svc := &Service{log: quietLogger()}

	reconciled := svc.reconcileDiscoveredSchema(nil, nil, []DiscoveredType{
		{TypeName: "Component"},
		{TypeName: "Product"},
	}, []DiscoveredRelationship{
		{SourceType: "Component", TargetType: "Product", RelationType: "part_of", Confidence: 0.8},
		{SourceType: "Product", TargetType: "Component", RelationType: "part_of", Confidence: 0.6},
	})

	raw := reconciled.RelationshipTypeSchemas["part_of"].(map[string]any)
	sources := endpointNames(raw["sourceTypes"])
	targets := endpointNames(raw["targetTypes"])
	for _, source := range sources {
		for _, target := range targets {
			require.False(t, strings.EqualFold(source, target), "symmetric source/target overlap: %v -> %v", sources, targets)
		}
	}
}
