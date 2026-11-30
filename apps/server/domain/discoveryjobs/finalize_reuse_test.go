package discoveryjobs

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// stubTypeSimilarity is a TypeSimilarity with fixed answers, so the finalize
// reuse test can pin the classifier branch without a model call.
type stubTypeSimilarity map[string]string

func (s stubTypeSimilarity) Resolve(context.Context, []DiscoveredType, []ExistingType) (map[string]string, error) {
	return s, nil
}

// TestFinalizeReusesProjectTypeForPluralSpelling is the regression test the issue
// asks for: a manual finalize naming "Companies" against a project that holds
// "Company" must install one type, not a second one beside it. The auto apply
// path converges this through the spelling resolver in reconcileDiscoveredSchema;
// finalize used to run only the catalogue-parent branch, so the duplicate
// installed with pending_review=false and no review step ever saw it (#1620).
func TestFinalizeReusesProjectTypeForPluralSpelling(t *testing.T) {
	svc := &Service{log: quietLogger()}

	types, rels := svc.resolveIncludedTypes(context.Background(), []RegisteredType{{Name: "Company"}}, nil, []IncludedType{
		{
			TypeName:    "Companies",
			Description: "An employer.",
			Properties:  map[string]any{"name": map[string]any{"type": "string"}},
		},
	}, nil)

	require.Len(t, types, 1, "a plural spelling of an existing type must not install a second type")
	require.Equal(t, "Company", types[0].TypeName)
	require.Equal(t, "An employer.", types[0].Description)
	require.Empty(t, rels)

	objects, uis := svc.buildIncludedTypeSchemas(types)
	require.Equal(t, []string{"Company"}, schemaKeys(objects),
		"the pack must declare the project's own type name")
	require.Contains(t, uis, "Company")
}

// TestFinalizeMergesRequestEntriesThatCollapse pins the duplicate-merge half of
// the reuse branch: a request that sends both "Companies" and "Company" must
// produce one definition carrying both property sets, not whichever entry was
// written last.
func TestFinalizeMergesRequestEntriesThatCollapse(t *testing.T) {
	svc := &Service{log: quietLogger()}

	types, _ := svc.resolveIncludedTypes(context.Background(), []RegisteredType{{Name: "Company"}}, nil, []IncludedType{
		{TypeName: "Companies", Properties: map[string]any{"name": map[string]any{"type": "string"}}},
		{TypeName: "Company", Description: "An employer.", Properties: map[string]any{"registrationNumber": map[string]any{"type": "string"}}},
	}, nil)

	require.Len(t, types, 1)
	require.Equal(t, "Company", types[0].TypeName)

	objects, _ := svc.buildIncludedTypeSchemas(types)
	definition := objects["Company"].(map[string]any)
	properties := definition["properties"].(map[string]any)
	require.Contains(t, properties, "name")
	require.Contains(t, properties, "registrationNumber")
}

// TestFinalizeRunsTheSemanticClassifierBranch pins that finalize routes through
// the same classifier the discovery run does. "Firm" survives the spelling
// resolver on purpose: only the classifier can place it, so the assertion fails
// if the classifier branch is dropped from the finalize path again.
func TestFinalizeRunsTheSemanticClassifierBranch(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTypeSimilarity(stubTypeSimilarity{"Firm": "Company"})

	types, _ := svc.resolveIncludedTypes(context.Background(), []RegisteredType{{Name: "Company"}}, nil, []IncludedType{
		{TypeName: "Firm", Description: "A business."},
	}, nil)

	require.Len(t, types, 1)
	require.Equal(t, "Company", types[0].TypeName,
		"a classifier match must be reused at finalize just as the run reuses it")
}

// TestFinalizeAppliesCatalogParentAfterReuse pins the order of the last two
// branches: the name is converged first, then the catalogue parent is derived
// for the name that will actually be installed.
func TestFinalizeAppliesCatalogParentAfterReuse(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{
		{Name: "Organization", Parent: "Thing"},
		{Name: "Company", Parent: "Organization"},
	}, nil)

	types, _ := svc.resolveIncludedTypes(context.Background(), nil, nil, []IncludedType{
		{TypeName: "Companies", Description: "An employer."},
	}, nil)

	require.Len(t, types, 1)
	require.Equal(t, "Company", types[0].TypeName)
	require.Equal(t, "Organization", types[0].Parent)

	objects, _ := svc.buildIncludedTypeSchemas(types)
	company := objects["Company"].(map[string]any)
	require.Equal(t, "Organization", company["parent"])
}

// TestFinalizeReuseResolvesRelationshipEndpoints pins that an edge naming the
// pre-reuse spelling does not survive into the pack: an installed pack must not
// reference a type it no longer declares.
func TestFinalizeReuseResolvesRelationshipEndpoints(t *testing.T) {
	svc := &Service{log: quietLogger()}

	types, rels := svc.resolveIncludedTypes(context.Background(), []RegisteredType{{Name: "Company"}, {Name: "Person"}}, nil, []IncludedType{
		{TypeName: "Companies"},
	}, []IncludedRelationship{
		{SourceType: "Companies", TargetType: "People", RelationType: "employs"},
	})

	require.Equal(t, []string{"Company"}, typeNamesOfIncluded(types))
	require.Len(t, rels, 1)
	require.Equal(t, "Company", rels[0].SourceType)
	require.Equal(t, "Person", rels[0].TargetType)
}

// TestFinalizeReuseKeepsGenuinelyNewType pins that the reuse branch is reuse, not
// a blanket collapse: a type the project does not hold keeps the caller's name.
func TestFinalizeReuseKeepsGenuinelyNewType(t *testing.T) {
	svc := &Service{log: quietLogger()}

	types, _ := svc.resolveIncludedTypes(context.Background(), []RegisteredType{{Name: "Company"}}, nil, []IncludedType{
		{TypeName: "Gadget", Properties: map[string]any{"serial": map[string]any{"type": "string"}}},
	}, nil)

	require.Len(t, types, 1)
	require.Equal(t, "Gadget", types[0].TypeName)
}

// TestFinalizeReuseWithNoProjectTypesIsIdentity pins the empty-project case: a
// first finalize has nothing to reuse, so every name the caller sent is kept
// (only the display singularisation typehygiene always applies may differ).
func TestFinalizeReuseWithNoProjectTypesIsIdentity(t *testing.T) {
	svc := &Service{log: quietLogger()}

	types, rels := svc.resolveIncludedTypes(context.Background(), nil, nil, []IncludedType{
		{TypeName: "Gadget"},
		{TypeName: "Person"},
	}, []IncludedRelationship{
		{SourceType: "Gadget", TargetType: "Person", RelationType: "owned_by"},
	})

	require.Equal(t, []string{"Gadget", "Person"}, typeNamesOfIncluded(types))
	require.Len(t, rels, 1)
}

func typeNamesOfIncluded(types []IncludedType) []string {
	names := make([]string, len(types))
	for i, t := range types {
		names[i] = t.TypeName
	}
	return names
}
