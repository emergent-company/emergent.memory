package discoveryjobs

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestFinalizeRequestOmittingParentKeepsCatalogEdge pins the finalize path
// against a caller that sends no `parent`. The discovery run's reconcile fills
// the edge from the catalogue (TestApplyCatalogParents), but finalize builds the
// pack from the request alone; a request assembled by a model or a third-party
// client omits the optional field and used to install a flat pack with no
// refusal and no report. The catalogue is the authority for a discovered type's
// edge, so the derivation has to happen here too (#1405).
func TestFinalizeRequestOmittingParentKeepsCatalogEdge(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{
		{Name: "CreativeWork", Parent: "Thing"},
		{Name: "Movie", Parent: "CreativeWork", Tags: []string{"film"}},
	}, nil)

	derived := svc.deriveIncludedParents([]IncludedType{
		{TypeName: "Movie", Description: "A film."}, // parent omitted by the caller
		{TypeName: "Person"},                        // not in the catalogue
	}, nil)

	objects, uis := svc.buildIncludedTypeSchemas(derived)

	movie, ok := objects["Movie"].(map[string]any)
	require.True(t, ok, "Movie must still be built into the pack: %+v", objects)
	require.Equal(t, "CreativeWork", movie["parent"],
		"a request without parent must not install Movie as a root")
	require.Contains(t, uis, "Movie")

	person, ok := objects["Person"].(map[string]any)
	require.True(t, ok, "Person must still be built into the pack: %+v", objects)
	require.NotContains(t, person, "parent",
		"a type the catalogue cannot place must stay a root")
}

// TestFinalizeCallerParentIsAnOverride pins the other half of the remedy: the
// derivation fills a gap, it does not replace what the caller supplied.
func TestFinalizeCallerParentIsAnOverride(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{{Name: "Movie", Parent: "CreativeWork"}}, nil)

	derived := svc.deriveIncludedParents([]IncludedType{
		{TypeName: "Movie", Parent: "ProjectThing"},
	}, nil)

	require.Len(t, derived, 1)
	require.Equal(t, "ProjectThing", derived[0].Parent,
		"a caller-supplied parent must survive the derivation")
}

// TestFinalizeDerivationLeavesInstalledTypesAlone pins the applyCatalogParents
// contract at the finalize layer: a type the project already holds keeps the
// edge the project shaped, even when the request omits it.
func TestFinalizeDerivationLeavesInstalledTypesAlone(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{{Name: "Movie", Parent: "CreativeWork"}}, nil)

	derived := svc.deriveIncludedParents([]IncludedType{{TypeName: "Movie"}}, []string{"Movie"})

	require.Len(t, derived, 1)
	require.Empty(t, derived[0].Parent,
		"an installed type must not be re-parented by finalize")
}

// TestFinalizeDerivationPreservesRequestFields pins that the derivation is a
// parent fill-in, not a projection: every other field a caller sent reaches the
// pack the same way it did before.
func TestFinalizeDerivationPreservesRequestFields(t *testing.T) {
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{{Name: "Movie", Parent: "CreativeWork", Tags: []string{"film"}}}, nil)

	derived := svc.deriveIncludedParents([]IncludedType{{
		TypeName:           "Film", // alias of Movie
		Description:        "A film.",
		Properties:         map[string]any{"title": map[string]any{"type": "string"}},
		RequiredProperties: []string{"title"},
		Frequency:          3,
	}}, nil)

	require.Len(t, derived, 1)
	require.Equal(t, "CreativeWork", derived[0].Parent, "the catalogue alias must resolve")
	require.Equal(t, "Film", derived[0].TypeName)
	require.Equal(t, "A film.", derived[0].Description)
	require.Equal(t, []string{"title"}, derived[0].RequiredProperties)
	require.Equal(t, 3, derived[0].Frequency)

	objects, _ := svc.buildIncludedTypeSchemas(derived)
	film, ok := objects["Film"].(map[string]any)
	require.True(t, ok, "Film must be built into the pack: %+v", objects)
	require.Equal(t, "CreativeWork", film["parent"])
	require.Equal(t, []string{"title"}, film["required"])
}
