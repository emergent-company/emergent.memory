package catalog

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// batch32Types is batch 32: the remaining Work/CreativeWork leaves plus the
// vehicle, product-collection and region types (Car, ProductCollection,
// DefinedRegion).
var batch32Types = []string{
	"Atlas", "EmailMessage", "Game", "Guide", "Painting", "Newspaper",
	"Car", "ProductCollection", "DefinedRegion",
}

var batch32Parents = map[string]string{
	"Atlas":             "CreativeWork",
	"EmailMessage":      "Message",
	"Game":              "CreativeWork",
	"Guide":             "CreativeWork",
	"Painting":          "CreativeWork",
	"Newspaper":         "Periodical",
	"Car":               "Vehicle",
	"ProductCollection": "Product",
	"DefinedRegion":     "Place",
}

var batch32SchemaParents = map[string][]string{
	"Atlas":             {"CreativeWork"},
	"EmailMessage":      {"Message"},
	"Game":              {"CreativeWork"},
	"Guide":             {"CreativeWork"},
	"Painting":          {"CreativeWork"},
	"Newspaper":         {"Periodical"},
	"Car":               {"Vehicle"},
	"ProductCollection": {"Collection", "Product"},
	"DefinedRegion":     {"Place", "StructuredValue"},
}

var batch32FlattenedFrom = map[string][]string{
	"ProductCollection": {"Collection"},
	"DefinedRegion":     {"StructuredValue"},
}

var batch32Aliases = map[string]string{
	"atlas":               "Atlas",
	"book of maps":        "Atlas",
	"map collection":      "Atlas",
	"email message":       "EmailMessage",
	"email":               "EmailMessage",
	"e-mail":              "EmailMessage",
	"electronic mail":     "EmailMessage",
	"game":                "Game",
	"board game":          "Game",
	"tabletop game":       "Game",
	"role-playing game":   "Game",
	"guide":               "Guide",
	"buying guide":        "Guide",
	"product guide":       "Guide",
	"painting":            "Painting",
	"oil painting":        "Painting",
	"watercolour":         "Painting",
	"canvas painting":     "Painting",
	"newspaper":           "Newspaper",
	"daily newspaper":     "Newspaper",
	"print newspaper":     "Newspaper",
	"news publication":    "Newspaper",
	"car":                 "Car",
	"automobile":          "Car",
	"passenger car":       "Car",
	"motor car":           "Car",
	"product collection":  "ProductCollection",
	"product family":      "ProductCollection",
	"defined region":      "DefinedRegion",
	"geographical region": "DefinedRegion",
	"geographic area":     "DefinedRegion",
}

var batch32Categories = map[string]string{
	"Atlas":             "creative",
	"EmailMessage":      "creative",
	"Game":              "creative",
	"Guide":             "creative",
	"Painting":          "creative",
	"Newspaper":         "creative",
	"Car":               "transport",
	"ProductCollection": "commerce",
	"DefinedRegion":     "place",
}

var batch32Projections = map[string][]string{
	"Atlas":             {"CreativeWork", "Thing"},
	"EmailMessage":      {"Message", "CreativeWork", "Thing"},
	"Game":              {"CreativeWork", "Thing"},
	"Guide":             {"CreativeWork", "Thing"},
	"Painting":          {"CreativeWork", "Thing"},
	"Newspaper":         {"Periodical", "CreativeWorkSeries", "CreativeWork", "Thing"},
	"Car":               {"Vehicle", "Product", "Thing"},
	"ProductCollection": {"Product", "Thing"},
	"DefinedRegion":     {"Place", "Thing"},
}

func TestBatch32UpstreamAndFlattening(t *testing.T) {
	assertBatchUpstream(t, batch32Types, batch32Parents, batch32SchemaParents,
		batch32FlattenedFrom, nil)
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	require.Equal(t, "Thing", byName["Product"].Parent)
	require.Equal(t, "Product", byName["Vehicle"].Parent)
	require.Equal(t, "CreativeWorkSeries", byName["Periodical"].Parent)
	require.Equal(t, "Intangible", byName["StructuredValue"].Parent)
}

func TestBatch32TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch32Types, batch32Parents, batch32Categories,
		map[string]int{"creative": 6, "commerce": 1, "place": 1, "transport": 1})
}

func TestBatch32ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch32Projections)
}

func TestBatch32IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch32Types)
}

func TestBatch32CarProperties(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "Car")
	require.True(t, ok)
	props := d.Type.Properties
	for _, field := range []string{"name", "model", "model_year", "fuel_type"} {
		require.Contains(t, props, field, "Car must declare %s", field)
	}
	require.ElementsMatch(t, []string{"name"}, d.Type.Required)
	fuel, ok := props["fuel_type"].(map[string]any)
	require.True(t, ok, "fuel_type must be a property map")
	raw, err := json.Marshal(fuel["enum"])
	require.NoError(t, err)
	var enum []string
	require.NoError(t, json.Unmarshal(raw, &enum))
	require.Equal(t, []string{"petrol", "diesel", "electric", "hybrid"}, enum)
	// Shared Vehicle fields are not redeclared on Car.
	require.NotContains(t, props, "vin")
	require.NotContains(t, props, "mileage")
}

func TestBatch32AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch32Types, batch32Aliases)
	assertAliasMigrated(t, "Map", []string{"cartographic map"}, "Atlas", "atlas")
	assertAliasMigrated(t, "Message", []string{"chat message"}, "EmailMessage", "email message")
	assertAliasMigrated(t, "VideoGame", []string{"video_game"}, "Game", "game")
	assertAliasMigrated(t, "HowTo", []string{"how_to", "tutorial"}, "Guide", "guide")
	assertAliasMigrated(t, "VisualArtwork", []string{"art", "artwork"}, "Painting", "painting")
	assertAliasMigrated(t, "Periodical", []string{"journal", "magazine", "periodical"}, "Newspaper", "newspaper")
	assertAliasMigrated(t, "Vehicle", []string{"vehicle"}, "Car", "car", "automobile")
	assertAliasMigrated(t, "ProductGroup", []string{"product group", "product line"},
		"ProductCollection", "product family")
}

func TestBatch32ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch32NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch32Types)
}

// Measured on pack 1.24.0 (623 types, 130,270 pre-dedup / 126,494 deduped pairs):
// batch 32 moves the tip to 632 types and 133,224 / 129,448 (+2,954 pre-dedup,
// +2,954 deduped), 88.8% of the 150,000-pair ancestry budget.
func TestBatch32Relationships(t *testing.T) {
	for _, pair := range []struct{ name, source, target string }{
		{"authored_by", "Atlas", "Person"},
		{"reviews", "Review", "Game"},
		{"content_location", "Atlas", "Library"},
		{"in_reply_to", "Comment", "EmailMessage"},
		{"part_of_series", "Game", "CreativeWorkSeries"},
		{"has_offer", "Car", "Offer"},
		{"made_by", "ProductCollection", "Organization"},
		{"has_brand", "Car", "Brand"},
		{"for_item", "OrderItem", "Car"},
		{"owned_by", "Car", "Person"},
		{"insured_by", "Car", "InsurancePolicy"},
		{"trip_destination", "Trip", "DefinedRegion"},
		{"contained_in_place", "DefinedRegion", "Library"},
		{"home_location", "Person", "DefinedRegion"},
		{"located_at", "Event", "DefinedRegion"},
	} {
		assertHasRelationshipPair(t, pair.name, pair.source, pair.target)
	}

	expanding := map[string]bool{
		"authored_by":        true,
		"reviews":            true,
		"content_location":   true,
		"in_reply_to":        true,
		"part_of_series":     true,
		"season_of":          true,
		"issue_of":           true,
		"volume_of":          true,
		"published_in":       true,
		"specified_by":       true,
		"made_of":            true,
		"uses_carrier":       true,
		"governed_by":        true,
		"observed_on":        true,
		"failure_mode_of":    true,
		"has_certification":  true,
		"produces":           true,
		"variant_of":         true,
		"has_offer":          true,
		"made_by":            true,
		"has_brand":          true,
		"for_item":           true,
		"owned_by":           true,
		"insured_by":         true,
		"trip_origin":        true,
		"trip_destination":   true,
		"contained_in_place": true,
		"home_location":      true,
		"located_at":         true,
	}
	assertNoNewRelationshipForBatch(t, batch32Types, expanding)
	assertBatchPairBudget(t, 129_448, 133_224)
}

func TestBatch32BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
