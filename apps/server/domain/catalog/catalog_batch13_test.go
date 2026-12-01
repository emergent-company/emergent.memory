package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch13Types is the batch-13 expansion: the food and drink establishments
// schema.org hangs off FoodEstablishment, the retail store family under Store,
// and the entertainment venues under EntertainmentBusiness — the high-street
// businesses a document names.
var batch13Types = []string{
	"FoodEstablishment",
	"Bakery", "BarOrPub", "Brewery", "CafeOrCoffeeShop", "Distillery",
	"FastFoodRestaurant", "IceCreamShop", "Winery",
	"Store",
	"BookStore", "BikeStore", "ClothingStore", "ConvenienceStore",
	"DepartmentStore", "ElectronicsStore", "Florist", "FurnitureStore",
	"GroceryStore", "HardwareStore", "JewelryStore", "LiquorStore",
	"PetStore", "ShoeStore", "ToyStore",
	"EntertainmentBusiness",
	"ArtGallery", "Casino", "ComedyClub", "NightClub", "AmusementPark",
}

// batch13Parents pins each new type's anchor. LocalBusiness already exists, so
// the batch adds three new intermediates (FoodEstablishment, Store and
// EntertainmentBusiness) and hangs the rest beneath them. Restaurant stays where
// batch 2 put it: reparenting an existing type is a separate migration.
var batch13Parents = map[string]string{
	"FoodEstablishment":     "LocalBusiness",
	"Bakery":                "FoodEstablishment",
	"BarOrPub":              "FoodEstablishment",
	"Brewery":               "FoodEstablishment",
	"CafeOrCoffeeShop":      "FoodEstablishment",
	"Distillery":            "FoodEstablishment",
	"FastFoodRestaurant":    "FoodEstablishment",
	"IceCreamShop":          "FoodEstablishment",
	"Winery":                "FoodEstablishment",
	"Store":                 "LocalBusiness",
	"BookStore":             "Store",
	"BikeStore":             "Store",
	"ClothingStore":         "Store",
	"ConvenienceStore":      "Store",
	"DepartmentStore":       "Store",
	"ElectronicsStore":      "Store",
	"Florist":               "Store",
	"FurnitureStore":        "Store",
	"GroceryStore":          "Store",
	"HardwareStore":         "Store",
	"JewelryStore":          "Store",
	"LiquorStore":           "Store",
	"PetStore":              "Store",
	"ShoeStore":             "Store",
	"ToyStore":              "Store",
	"EntertainmentBusiness": "LocalBusiness",
	"ArtGallery":            "EntertainmentBusiness",
	"Casino":                "EntertainmentBusiness",
	"ComedyClub":            "EntertainmentBusiness",
	"NightClub":             "EntertainmentBusiness",
	"AmusementPark":         "EntertainmentBusiness",
}

// TestBatch13TypesAndFacets holds every new type to the browse shape the UI
// reads and pins the two browse facets the batch spreads across: the nine food
// and drink establishments and the twenty-two retail and entertainment rows.
func TestBatch13TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch13Types, 31)
	require.Len(t, batch13Parents, 31)

	names := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for name, wantParent := range batch13Parents {
		require.True(t, hasType(cat.Types, name), "missing batch-13 type %s", name)
		require.True(t, names[wantParent], "type %s has unresolved parent %s", name, wantParent)
	}

	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	food, commerce := 0, 0
	for _, name := range batch13Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-13 type %s", name)

		require.Equal(t, batch13Parents[name], ty.Parent, "%s parent", name)
		require.NotEmpty(t, ty.Label, "%s has no label", name)

		// Discovery reads the description as prose, so it is one sentence.
		desc := strings.TrimSpace(ty.Description)
		require.True(t, strings.HasSuffix(desc, "."),
			"%s description must end in '.': %q", name, desc)
		require.NotContains(t, desc, ". ",
			"%s description must be one sentence: %q", name, desc)

		// Aliases are the words a document uses; they must not collide with a
		// type name, or the name would win and the alias would be dead.
		require.NotEmpty(t, ty.Labels, "%s has no aliases", name)
		require.LessOrEqual(t, len(ty.Labels), 4, "%s has too many aliases", name)
		for _, alias := range ty.Labels {
			require.Equal(t, strings.ToLower(alias), alias,
				"%s alias %q must be lowercase", name, alias)
			require.False(t, names[alias],
				"%s alias %q is also a type name; that word needs a migration", name, alias)
		}

		icon, _ := ty.UI["icon"].(string)
		require.NotEmpty(t, icon, "%s has no ui.icon", name)
		color, _ := ty.UI["color"].(string)
		require.True(t, IsTypePaletteColor(color),
			"%s ships colour %q outside TypePalette", name, color)

		// No property inheritance: every type repeats its own fields.
		require.NotEmpty(t, ty.Properties, "%s has no properties", name)
		require.Contains(t, ty.Properties, "name", "%s must declare the name property", name)
		require.Equal(t, []string{"name"}, ty.Required, "%s must require exactly name", name)

		switch ty.Category {
		case "food":
			food++
		case "commerce":
			commerce++
		default:
			t.Fatalf("%s has unexpected category %q", name, ty.Category)
		}
	}
	// The browse facet, not the file name: the food and drink establishments are
	// food, the store family and the entertainment venues are commerce.
	require.Equal(t, 9, food)
	require.Equal(t, 22, commerce)

	got := List(cat, ListFilter{Limit: maxListLimit})
	facets := make(map[string]int, len(got.Categories))
	for _, c := range got.Categories {
		facets[c.Key] = c.Count
	}
	require.GreaterOrEqual(t, facets["food"], food, "food facet")
	require.GreaterOrEqual(t, facets["commerce"], commerce, "commerce facet")
}

// TestBatch13ProjectionChains pins the hops the three new anchors add, so
// projecting a leaf carries every intermediate ancestor up to Thing.
func TestBatch13ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"FoodEstablishment":     {"LocalBusiness", "Organization", "Thing"},
		"Bakery":                {"FoodEstablishment", "LocalBusiness", "Organization", "Thing"},
		"Winery":                {"FoodEstablishment", "LocalBusiness", "Organization", "Thing"},
		"Store":                 {"LocalBusiness", "Organization", "Thing"},
		"GroceryStore":          {"Store", "LocalBusiness", "Organization", "Thing"},
		"ToyStore":              {"Store", "LocalBusiness", "Organization", "Thing"},
		"EntertainmentBusiness": {"LocalBusiness", "Organization", "Thing"},
		"Casino":                {"EntertainmentBusiness", "LocalBusiness", "Organization", "Thing"},
		"AmusementPark":         {"EntertainmentBusiness", "LocalBusiness", "Organization", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}

	// Restaurant predates FoodEstablishment (batch 2) and must not move: the
	// deviation is recorded in the sync skill's table.
	d, ok := Detail(cat, "Restaurant")
	require.True(t, ok)
	require.Equal(t, "LocalBusiness", d.Type.Parent)
	require.Equal(t, []string{"LocalBusiness", "Organization", "Thing"}, d.Ancestors)
}

// TestBatch13AliasOwnership pins the one migration the batch forces. Adding a
// type named Store makes the exact type name outrank LocalBusiness's "store"
// alias, so the word moves to its new owner; both directions are asserted so an
// edit that adds it back to LocalBusiness fails here instead of in the allowlist.
func TestBatch13AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	got := ResolveTypes(cat, "store", 3)
	require.NotEmpty(t, got, "no match for store")
	require.Equal(t, "Store", got[0].Name, "store must resolve to Store")

	local, ok := Detail(cat, "LocalBusiness")
	require.True(t, ok)
	require.NotContains(t, local.Type.Labels, "store",
		"store moved to Store; LocalBusiness must not keep the stolen alias")

	// The rest of LocalBusiness's aliases stay where they were.
	for _, alias := range []string{"local_business", "business"} {
		require.Contains(t, local.Type.Labels, alias, "LocalBusiness keeps %q", alias)
	}

	// Representative new aliases resolve to their own types, not to a parent.
	for query, want := range map[string]string{
		"grocery store":       "GroceryStore",
		"supermarket":         "GroceryStore",
		"coffee shop":         "CafeOrCoffeeShop",
		"night club":          "NightClub",
		"art gallery":         "ArtGallery",
		"fast food":           "FastFoodRestaurant",
		"liquor store":        "LiquorStore",
		"department store":    "DepartmentStore",
		"entertainment venue": "EntertainmentBusiness",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

// TestBatch13IconsRenderable guards #1353 for the new types: an icon outside the
// closed UI sets renders as a generic box with no error.
func TestBatch13IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch13Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-13 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch13Relationships pins the edges the batch gains through ancestry
// expansion. The batch declares no relationship of its own: every pair below is a
// consequence of three new LocalBusiness descendants joining the Organization
// and Place cross-products. The 31 rows grow the catalogue by 10,292 pairs
// (measured 12,195 -> 22,487 against origin/dev 79fc6aa7e), well inside
// maxAncestryPairs.
func TestBatch13Relationships(t *testing.T) {
	cat := loadCat(t)
	t.Logf("catalog expanded relationships after batch 13: %d", len(cat.Relationships))

	for _, pair := range []struct{ name, source, target string }{
		// located_at: LocalBusiness -> Place, inherited by every new descendant.
		{"located_at", "Bakery", "Place"},
		{"located_at", "GroceryStore", "Place"},
		{"located_at", "Casino", "Place"},
		// works_for: Person -> Organization, expanded to the new retail targets.
		{"works_for", "Person", "Store"},
		{"works_for", "Person", "GroceryStore"},
		{"works_for", "Person", "Casino"},
		// authored_by: CreativeWork -> Organization, expanded to the new targets.
		{"authored_by", "Book", "Store"},
		{"authored_by", "Article", "EntertainmentBusiness"},
		// parent_organization: Organization -> Organization.
		{"parent_organization", "Store", "Organization"},
		{"parent_organization", "Casino", "Organization"},
		// founder: Organization -> Person / Organization.
		{"founder", "GroceryStore", "Person"},
		{"founder", "Winery", "Organization"},
		// contained_in_place stays on Place: a LocalBusiness is not a place.
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	// The new managers are businesses, not places: they must not inherit Place's
	// contained_in_place edge, which would let a store contain another store.
	for _, source := range []string{"Store", "GroceryStore", "FoodEstablishment", "Bakery"} {
		require.False(t, hasPair(cat.Relationships, "contained_in_place", source, "Place"),
			"%s must not inherit contained_in_place from Place", source)
	}
}
