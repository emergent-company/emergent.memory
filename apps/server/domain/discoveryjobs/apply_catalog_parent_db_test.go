package discoveryjobs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/schemas"
)

// TestCatalogParentSurvivesBuildInstallAndTheCompiledTypesRead is plan task
// 5.1's end-to-end half. The code half (the catalogue filling DiscoveredType.Parent
// and reconcile writing it into the pack) is pinned by TestApplyCatalogParents and
// TestReconcileWritesCatalogParent; what no test asserted was the chain those two
// halves exist to serve: the parent the catalogue supplied at build time reaching
// the types the server actually serves.
//
// The earlier tree tests read the registry rows the install writes, which is a
// different surface: a parent can survive into the row and still be lost from the
// compiled view, because compilePack reads "parent" back out of the pack definition
// and the resolver builds the chain from the compiled set. This drives the real
// build (catalogue parent, then reconcile), the real install (the same auto-apply a
// completed job runs), and the real read (GetCompiledTypesByProject).
func TestCatalogParentSurvivesBuildInstallAndTheCompiledTypesRead(t *testing.T) {
	h := newTreeHarness(t, "catalog_parent_compiled")

	// Build. The model never chooses a parent: a discovered "Movie" arrives bare and
	// the catalogue's own edge is what applyCatalogParents fills in. The taxonomy is
	// the shape prod ships — the parent is a type the project does not hold, so the
	// install has to project it.
	svc := &Service{log: quietLogger()}
	svc.SetTaxonomy([]ExistingType{
		{Name: "CreativeWork", Parent: "Thing"},
		{Name: "Movie", Parent: "CreativeWork", Tags: []string{"film"}},
	}, nil)

	built := svc.applyCatalogParents([]DiscoveredType{
		{TypeName: "Movie", Confidence: 0.9, Frequency: 2},
	}, nil)
	require.Len(t, built, 1)
	require.Equal(t, "CreativeWork", built[0].Parent,
		"the catalogue must supply the parent the model did not")

	pack := svc.reconcileDiscoveredSchema(nil, nil, built, nil)
	movieDefinition, ok := pack.ObjectTypeSchemas["Movie"].(map[string]any)
	require.True(t, ok, "reconcile must emit the Movie definition: %+v", pack.ObjectTypeSchemas)
	require.Equal(t, "CreativeWork", movieDefinition["parent"],
		"the pack definition is the only place install reads a declared edge from")

	// Install: the same auto-apply path a completed discovery job runs.
	packID := h.pendingPack(t, pack.ObjectTypeSchemas)
	h.apply(t, packID, "Movie")

	rows := h.registryRows(t)
	movie, ok := rows["Movie"]
	require.True(t, ok, "the accepted type must be registered")
	require.NotNil(t, movie.ParentType)
	require.Equal(t, "CreativeWork", *movie.ParentType)

	// Read: what GET /types serves, and the half this task exists to pin.
	compiled, err := schemas.NewRepository(h.db, quietLogger()).
		GetCompiledTypesByProject(h.ctx, h.projectID.String())
	require.NoError(t, err)

	var served, creativeWork *schemas.ObjectTypeSchema
	for i := range compiled.ObjectTypes {
		switch compiled.ObjectTypes[i].Name {
		case "Movie":
			served = &compiled.ObjectTypes[i]
		case "CreativeWork":
			creativeWork = &compiled.ObjectTypes[i]
		}
	}
	require.NotNil(t, served, "Movie must be among the compiled types")
	require.Equal(t, "CreativeWork", served.Parent,
		"the declared parent must survive build -> install -> the compiled read")
	require.Equal(t, []string{"CreativeWork", "Thing"}, served.Ancestors,
		"the chain now walks through the projected ancestor to the reserved root, nearest-first")
	require.False(t, served.Projected,
		"a requested type is never marked projected")

	// Task 4.7: the ancestor the install materialised from the catalogue is a
	// live projected row with no pack to declare it, and the compiled read now
	// serves it as its own entry, marked so a client can tell it from a type the
	// project asked for. The chain Movie -> CreativeWork -> Thing is only
	// resolvable because this entry is in the set.
	require.NotNil(t, creativeWork,
		"the projected ancestor must have a compiled entry, or the chain cannot resolve through it")
	require.True(t, creativeWork.Projected,
		"the ancestor was added for Movie's chain, so its entry is projected")
	require.Equal(t, "Thing", creativeWork.Parent,
		"the projected row carries the catalogue edge it was materialised with")
}
