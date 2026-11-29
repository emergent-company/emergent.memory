package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch7Types is the batch-7 expansion: the medical entities schema.org derives
// from MedicalEntity, the knowledge-anchored Technology type, and the performing
// and membership organizations.
var batch7Types = []string{
	"DrugClass", "Substance", "DietarySupplement", "MedicalDevice",
	"MedicalTest", "MedicalStudy", "AnatomicalStructure", "AnatomicalSystem",
	"Technology",
	"NewsMediaOrganization", "PerformingGroup", "TheaterGroup", "DanceGroup",
	"WorkersUnion", "Consortium",
}

func TestBatch7TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch7Types, 15)
	for _, want := range batch7Types {
		require.True(t, hasType(cat.Types, want), "missing batch-7 type %s", want)
	}

	// Every declared parent must resolve to a catalog type.
	names := map[string]bool{}
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for _, ty := range cat.Types {
		if ty.Parent != "" {
			require.True(t, names[ty.Parent], "type %s has unresolved parent %s", ty.Name, ty.Parent)
		}
	}

	got := List(cat, ListFilter{Limit: maxListLimit})
	cats := map[string]bool{}
	for _, c := range got.Categories {
		cats[c.Key] = true
	}
	for _, want := range []string{"health", "organization", "knowledge"} {
		require.True(t, cats[want], "missing category facet %s", want)
	}
}

// TestBatch7ProjectionChains pins the parent hops batch 7 adds, so a projection
// of a leaf carries every intermediate ancestor up to Thing.
func TestBatch7ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"TheaterGroup": {"PerformingGroup", "Organization", "Thing"},
		"DanceGroup":   {"PerformingGroup", "Organization", "Thing"},
		"MedicalStudy": {"MedicalEntity", "Thing"},
		"Technology":   {"Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch7TechnologyAnchorsAtThing pins the documented deviation: Technology is
// not a schema.org type and is root-anchored like Project and Trip, so it inherits
// no CreativeWork edge (authored_by, content_location) and no Product edge
// (made_by, has_offer).
func TestBatch7TechnologyAnchorsAtThing(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "Technology")
	require.True(t, ok)
	require.Equal(t, "Thing", d.Type.Parent)
	require.Equal(t, []string{"Thing"}, d.Ancestors)

	// The anchor is only meaningful if the types it is being compared to are
	// anchored the same way.
	for _, peer := range []string{"Project", "Trip"} {
		p, ok := Detail(cat, peer)
		require.True(t, ok, "detail of %s", peer)
		require.Equal(t, "Thing", p.Type.Parent, "%s must stay root-anchored", peer)
	}

	for _, edge := range []struct{ name, source, target string }{
		{"authored_by", "Technology", "Person"},
		{"content_location", "Technology", "Place"},
		{"made_by", "Technology", "Organization"},
		{"has_offer", "Technology", "Offer"},
		{"has_brand", "Technology", "Brand"},
	} {
		require.False(t, hasPair(cat.Relationships, edge.name, edge.source, edge.target),
			"Technology must not inherit the %s edge", edge.name)
	}
}

// TestBatch7IconsRenderable guards the bug in #1353, where a type shipped with an
// icon name outside the closed UI sets and rendered as a generic box.
func TestBatch7IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch7Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-7 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}

	// Technology uses the Lucide cog because the Tabler set is curated and has
	// no cog: the same word in the other family renders as a box.
	require.True(t, schemaicon.IsRenderable("lucide--cog"))
	require.False(t, schemaicon.IsRenderable("tabler--cog"))
}
