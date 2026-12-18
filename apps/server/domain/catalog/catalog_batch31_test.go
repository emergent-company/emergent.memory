package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch31Types is batch 31: lodging and residence types. LodgingBusiness and
// VacationRental fill the lodging branch; HotelRoom and MeetingRoom sit under
// Room; RVPark under CivicStructure; Residence directly under Place. No existing
// accommodation type is reparented.
var batch31Types = []string{
	"LodgingBusiness", "VacationRental", "HotelRoom", "MeetingRoom", "RVPark", "Residence",
}

var batch31Parents = map[string]string{
	"LodgingBusiness": "LocalBusiness",
	"VacationRental":  "LodgingBusiness",
	"HotelRoom":       "Room",
	"MeetingRoom":     "Room",
	"RVPark":          "CivicStructure",
	"Residence":       "Place",
}

var batch31SchemaParents = map[string][]string{
	"LodgingBusiness": {"LocalBusiness"},
	"VacationRental":  {"LodgingBusiness"},
	"HotelRoom":       {"Room"},
	"MeetingRoom":     {"Room"},
	"RVPark":          {"CivicStructure"},
	"Residence":       {"Place"},
}

var batch31Aliases = map[string]string{
	"lodging business":          "LodgingBusiness",
	"lodging company":           "LodgingBusiness",
	"lodging operator":          "LodgingBusiness",
	"vacation rental":           "VacationRental",
	"holiday rental":            "VacationRental",
	"short term rental":         "VacationRental",
	"vacation home":             "VacationRental",
	"hotel room":                "HotelRoom",
	"guest room":                "HotelRoom",
	"hotel accommodation":       "HotelRoom",
	"meeting room":              "MeetingRoom",
	"boardroom":                 "MeetingRoom",
	"meeting space":             "MeetingRoom",
	"rv park":                   "RVPark",
	"caravan park":              "RVPark",
	"recreational vehicle park": "RVPark",
	"trailer park":              "RVPark",
	"residence":                 "Residence",
	"residential place":         "Residence",
	"place of residence":        "Residence",
}

var batch31Categories = map[string]string{
	"LodgingBusiness": "travel",
	"VacationRental":  "travel",
	"HotelRoom":       "travel",
	"MeetingRoom":     "travel",
	"RVPark":          "travel",
	"Residence":       "place",
}

var batch31Projections = map[string][]string{
	"LodgingBusiness": {"LocalBusiness", "Organization", "Thing"},
	"VacationRental":  {"LodgingBusiness", "LocalBusiness", "Organization", "Thing"},
	"HotelRoom":       {"Room", "Accommodation", "Place", "Thing"},
	"MeetingRoom":     {"Room", "Accommodation", "Place", "Thing"},
	"RVPark":          {"CivicStructure", "Place", "Thing"},
	"Residence":       {"Place", "Thing"},
}

func TestBatch31Upstream(t *testing.T) {
	assertBatchUpstream(t, batch31Types, batch31Parents, batch31SchemaParents, nil, nil)
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	// Existing lodging/accommodation types are not reparented.
	require.Equal(t, "Accommodation", byName["Room"].Parent)
	require.Equal(t, "Place", byName["Accommodation"].Parent)
	require.Equal(t, "Accommodation", byName["Resort"].Parent)
	require.Equal(t, "Accommodation", byName["Campground"].Parent)
	require.Equal(t, "Accommodation", byName["House"].Parent)
}

func TestBatch31TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch31Types, batch31Parents, batch31Categories,
		map[string]int{"travel": 5, "place": 1})
}

func TestBatch31ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch31Projections)
}

func TestBatch31IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch31Types)
}

func TestBatch31AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch31Types, batch31Aliases)
	assertAliasMigrated(t, "Room", []string{"room", "conference room", "office"},
		"HotelRoom", "hotel room")
	got := ResolveTypes(loadCat(t), "meeting room", 3)
	require.NotEmpty(t, got)
	require.Equal(t, "MeetingRoom", got[0].Name)
	assertAliasMigrated(t, "Campground",
		[]string{"campground", "campsite", "camping ground"},
		"RVPark", "rv park")
	assertAliasMigrated(t, "House",
		[]string{"house", "home", "dwelling", "villa"},
		"Residence", "residence")
}

func TestBatch31ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch31NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch31Types)
}

// Measured on pack 1.23.0 (617 types, 126,356 pre-dedup / 122,628 deduped pairs):
// batch 31 moves the tip to 623 types and 130,270 / 126,494 (+3,914 pre-dedup,
// +3,866 deduped), 86.8% of the 150,000-pair ancestry budget.
func TestBatch31Relationships(t *testing.T) {
	for _, pair := range []struct{ name, source, target string }{
		{"located_at", "LodgingBusiness", "Cemetery"},
		{"trip_destination", "Trip", "HotelRoom"},
		{"trip_origin", "Trip", "RVPark"},
		{"home_location", "Person", "Residence"},
		{"content_location", "CreativeWork", "Residence"},
		{"founder", "LodgingBusiness", "Person"},
		{"parent_organization", "VacationRental", "LodgingBusiness"},
		{"authored_by", "CreativeWork", "LodgingBusiness"},
		{"works_for", "Person", "LodgingBusiness"},
		{"member_of", "Person", "LodgingBusiness"},
		{"made_by", "Product", "LodgingBusiness"},
	} {
		assertHasRelationshipPair(t, pair.name, pair.source, pair.target)
	}

	expanding := map[string]bool{
		"authored_by":         true,
		"founder":             true,
		"parent_organization": true,
		"located_at":          true,
		"organized_by":        true,
		"provided_by":         true,
		"made_by":             true,
		"offered_by":          true,
		"has_certification":   true,
		"works_for":           true,
		"member_of":           true,
		"produced_by":         true,
		"performed_by":        true,
		"grant_to":            true,
		"employed_at":         true,
		"placed_by":           true,
		"funding_round_of":    true,
		"produces":            true,
		"has_project":         true,
		"uses_technology":     true,
		"works_on":            true,
		"funded_by":           true,
		"trip_origin":         true,
		"trip_destination":    true,
		"contained_in_place":  true,
		"home_location":       true,
		"content_location":    true,
	}
	assertNoNewRelationshipForBatch(t, batch31Types, expanding)
	assertBatchPairBudget(t, 126_494, 130_270)
}

func TestBatch31BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
