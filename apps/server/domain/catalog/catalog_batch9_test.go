package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch9Types is the batch-9 expansion: the civic spaces, venues and transport
// stops schema.org anchors at CivicStructure, plus Waterfall under BodyOfWater.
var batch9Types = []string{
	"Museum", "Park", "Zoo", "Aquarium", "StadiumOrArena", "EventVenue",
	"MusicVenue", "PerformingArtsTheater", "TrainStation", "BusStation",
	"BusStop", "SubwayStation", "ParkingFacility", "Playground",
	"PlaceOfWorship", "Beach", "Bridge", "Waterfall",
}

// batch9Aliases is every alias the batch absorbs, mapped to its canonical type.
// ResolveTypes must return the canonical name first, or discovery installs the
// same concept twice under two names.
var batch9Aliases = map[string]string{
	"museum":             "Museum",
	"art museum":         "Museum",
	"park":               "Park",
	"public park":        "Park",
	"zoo":                "Zoo",
	"zoological park":    "Zoo",
	"aquarium":           "Aquarium",
	"public aquarium":    "Aquarium",
	"stadium":            "StadiumOrArena",
	"arena":              "StadiumOrArena",
	"event venue":        "EventVenue",
	"convention center":  "EventVenue",
	"music venue":        "MusicVenue",
	"concert venue":      "MusicVenue",
	"theater":            "PerformingArtsTheater",
	"theatre":            "PerformingArtsTheater",
	"train station":      "TrainStation",
	"railway station":    "TrainStation",
	"bus station":        "BusStation",
	"bus terminal":       "BusStation",
	"bus stop":           "BusStop",
	"bus shelter":        "BusStop",
	"subway station":     "SubwayStation",
	"metro station":      "SubwayStation",
	"parking lot":        "ParkingFacility",
	"parking garage":     "ParkingFacility",
	"playground":         "Playground",
	"play area":          "Playground",
	"place of worship":   "PlaceOfWorship",
	"religious building": "PlaceOfWorship",
	"beach":              "Beach",
	"seaside":            "Beach",
	"waterfall":          "Waterfall",
	"falls":              "Waterfall",
	"bridge":             "Bridge",
	"overpass":           "Bridge",
}

func TestBatch9TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch9Types, 18)
	for _, want := range batch9Types {
		require.True(t, hasType(cat.Types, want), "missing batch-9 type %s", want)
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

	// Every new type carries the full browse shape: label, one-sentence
	// description, category, aliases, icon, palette colour, properties and
	// required name.
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch9Types {
		ty := byName[name]
		require.NotEmpty(t, ty.Label, "%s has no label", name)
		desc := strings.TrimSpace(ty.Description)
		require.NotEmpty(t, desc, "%s has no description", name)
		require.True(t, strings.HasSuffix(desc, "."), "%s description must end in '.': %q", name, desc)
		require.NotContains(t, desc, ". ", "%s description must be one sentence: %q", name, desc)
		require.Equal(t, "place", ty.Category, "%s category", name)
		require.NotEmpty(t, ty.Labels, "%s has no aliases", name)
		require.Contains(t, ty.Properties, "name", "%s must declare a name property", name)
		require.Equal(t, []string{"name"}, ty.Required, "%s required", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok && icon != "", "%s has no ui.icon", name)
		color, ok := ty.UI["color"].(string)
		require.True(t, ok && IsTypePaletteColor(color), "%s ui.color %q is not in TypePalette", name, color)
	}

	// The category facet counts every place type and includes the whole batch.
	got := List(cat, ListFilter{Category: "place", Limit: maxListLimit})
	var placeFacet *CategoryCount
	for i := range got.Categories {
		if got.Categories[i].Key == "place" {
			placeFacet = &got.Categories[i]
			break
		}
	}
	require.NotNil(t, placeFacet, "missing category facet place")
	require.Equal(t, len(got.Types), placeFacet.Count, "place facet must count the filtered set")
	require.GreaterOrEqual(t, placeFacet.Count, len(batch9Types))
	for _, name := range batch9Types {
		require.True(t, hasSummary(got.Types, name), "place facet is missing %s", name)
	}
}

// TestBatch9ProjectionChains pins the parent hops the batch adds, so a leaf
// projection carries every intermediate ancestor up to Thing.
func TestBatch9ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"Museum":         {"CivicStructure", "Place", "Thing"},
		"TrainStation":   {"CivicStructure", "Place", "Thing"},
		"MusicVenue":     {"CivicStructure", "Place", "Thing"},
		"PlaceOfWorship": {"CivicStructure", "Place", "Thing"},
		"Bridge":         {"CivicStructure", "Place", "Thing"},
		"Waterfall":      {"BodyOfWater", "Landform", "Place", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch9AliasOwnership pins every alias the batch absorbs. No alias is
// stolen here: the batch's own spellings were free, and the one collision found
// while drafting (Place already owns "venue") is pinned in the other direction,
// so a future edit that adds it to EventVenue fails instead of shadowing Place.
func TestBatch9AliasOwnership(t *testing.T) {
	cat := loadCat(t)
	for query, want := range batch9Aliases {
		got := ResolveTypes(cat, query, 5)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}

	// "venue" stays with Place; EventVenue uses "event venue" and
	// "convention center" instead.
	place, ok := Detail(cat, "Place")
	require.True(t, ok)
	require.Contains(t, place.Type.Labels, "venue", "Place keeps the venue alias")
	venue, ok := Detail(cat, "EventVenue")
	require.True(t, ok)
	require.NotContains(t, venue.Type.Labels, "venue",
		"venue is owned by Place; EventVenue must not shadow it")
	got := ResolveTypes(cat, "venue", 5)
	require.NotEmpty(t, got)
	require.Equal(t, "Place", got[0].Name, "venue must still resolve to Place")
}

// TestBatch9IconsRenderable guards the bug in #1353 for the new types.
func TestBatch9IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch9Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-9 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch9RelationshipExpansion pins the edges the batch gains through
// ancestry expansion. No relationship is declared by the batch: every pair
// below is a consequence of the new types sitting under Place and CivicStructure.
// The batch adds 18 Place-descendant types, which grows the Place cross-product
// by 2,826 deduplicated pairs (measured 7,541 -> 10,367 against origin/dev
// b843d1ad3), well inside maxAncestryPairs.
func TestBatch9RelationshipExpansion(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// contained_in_place: Place -> Place, expanded to the new leaves.
		{"contained_in_place", "TrainStation", "Museum"},
		{"contained_in_place", "Beach", "Park"},
		{"contained_in_place", "Bridge", "Waterfall"},
		// content_location: CreativeWork -> Place.
		{"content_location", "Movie", "Beach"},
		{"content_location", "Book", "Museum"},
		// located_at: Event / LocalBusiness -> Place.
		{"located_at", "MusicEvent", "MusicVenue"},
		{"located_at", "Restaurant", "Museum"},
		// home_location: Person -> Place.
		{"home_location", "Person", "Museum"},
		// trip_origin / trip_destination: Trip -> Place.
		{"trip_origin", "Trip", "TrainStation"},
		{"trip_destination", "Trip", "Waterfall"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}
}
