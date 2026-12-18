package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch30Types is batch 30: leisure, community and local-service businesses.
var batch30Types = []string{
	"BowlingAlley", "GolfCourse", "MovieTheater", "PublicSwimmingPool",
	"SkiResort", "SportsActivityLocation", "SportsClub", "TennisComplex",
	"ExerciseGym", "InternetCafe", "AdultEntertainment", "AnimalShelter",
	"ArchiveOrganization", "DryCleaningOrLaundry", "RecyclingCenter",
	"SelfStorage", "ShoppingCenter", "RadioStation", "TelevisionStation",
	"TouristInformationCenter",
}

var batch30Parents = map[string]string{
	"BowlingAlley":             "SportsActivityLocation",
	"GolfCourse":               "SportsActivityLocation",
	"MovieTheater":             "EntertainmentBusiness",
	"PublicSwimmingPool":       "SportsActivityLocation",
	"SkiResort":                "Resort",
	"SportsActivityLocation":   "LocalBusiness",
	"SportsClub":               "SportsActivityLocation",
	"TennisComplex":            "SportsActivityLocation",
	"ExerciseGym":              "SportsActivityLocation",
	"InternetCafe":             "LocalBusiness",
	"AdultEntertainment":       "EntertainmentBusiness",
	"AnimalShelter":            "LocalBusiness",
	"ArchiveOrganization":      "LocalBusiness",
	"DryCleaningOrLaundry":     "LocalBusiness",
	"RecyclingCenter":          "LocalBusiness",
	"SelfStorage":              "LocalBusiness",
	"ShoppingCenter":           "LocalBusiness",
	"RadioStation":             "LocalBusiness",
	"TelevisionStation":        "LocalBusiness",
	"TouristInformationCenter": "LocalBusiness",
}

var batch30SchemaParents = map[string][]string{
	"BowlingAlley":             {"SportsActivityLocation"},
	"GolfCourse":               {"SportsActivityLocation"},
	"MovieTheater":             {"CivicStructure", "EntertainmentBusiness"},
	"PublicSwimmingPool":       {"SportsActivityLocation"},
	"SkiResort":                {"Resort", "SportsActivityLocation"},
	"SportsActivityLocation":   {"LocalBusiness"},
	"SportsClub":               {"SportsActivityLocation"},
	"TennisComplex":            {"SportsActivityLocation"},
	"ExerciseGym":              {"SportsActivityLocation"},
	"InternetCafe":             {"LocalBusiness"},
	"AdultEntertainment":       {"EntertainmentBusiness"},
	"AnimalShelter":            {"LocalBusiness"},
	"ArchiveOrganization":      {"LocalBusiness"},
	"DryCleaningOrLaundry":     {"LocalBusiness"},
	"RecyclingCenter":          {"LocalBusiness"},
	"SelfStorage":              {"LocalBusiness"},
	"ShoppingCenter":           {"LocalBusiness"},
	"RadioStation":             {"LocalBusiness"},
	"TelevisionStation":        {"LocalBusiness"},
	"TouristInformationCenter": {"LocalBusiness"},
}

var batch30FlattenedFrom = map[string][]string{
	"SkiResort":    {"SportsActivityLocation"},
	"MovieTheater": {"CivicStructure"},
}

var batch30Aliases = map[string]string{
	"sports activity location":   "SportsActivityLocation",
	"sports venue":               "SportsActivityLocation",
	"sports facility":            "SportsActivityLocation",
	"athletic facility":          "SportsActivityLocation",
	"bowling alley":              "BowlingAlley",
	"bowling center":             "BowlingAlley",
	"bowling lane":               "BowlingAlley",
	"golf course":                "GolfCourse",
	"golf club":                  "GolfCourse",
	"links":                      "GolfCourse",
	"public swimming pool":       "PublicSwimmingPool",
	"public pool":                "PublicSwimmingPool",
	"swimming pool":              "PublicSwimmingPool",
	"aquatic center":             "PublicSwimmingPool",
	"ski resort":                 "SkiResort",
	"ski slope":                  "SkiResort",
	"ski area":                   "SkiResort",
	"ski centre":                 "SkiResort",
	"sports club":                "SportsClub",
	"athletic club":              "SportsClub",
	"sports society":             "SportsClub",
	"tennis complex":             "TennisComplex",
	"tennis club":                "TennisComplex",
	"tennis courts":              "TennisComplex",
	"tennis center":              "TennisComplex",
	"exercise gym":               "ExerciseGym",
	"exercise studio":            "ExerciseGym",
	"workout gym":                "ExerciseGym",
	"fitness gym":                "ExerciseGym",
	"movie theater":              "MovieTheater",
	"cinema":                     "MovieTheater",
	"movie theatre":              "MovieTheater",
	"picture house":              "MovieTheater",
	"internet cafe":              "InternetCafe",
	"internet café":              "InternetCafe",
	"cybercafe":                  "InternetCafe",
	"cyber cafe":                 "InternetCafe",
	"adult entertainment":        "AdultEntertainment",
	"adult club":                 "AdultEntertainment",
	"strip club":                 "AdultEntertainment",
	"adult venue":                "AdultEntertainment",
	"tourist information center": "TouristInformationCenter",
	"tourist information centre": "TouristInformationCenter",
	"visitor center":             "TouristInformationCenter",
	"visitor information center": "TouristInformationCenter",
	"animal shelter":             "AnimalShelter",
	"animal rescue":              "AnimalShelter",
	"pet shelter":                "AnimalShelter",
	"pound":                      "AnimalShelter",
	"archive organization":       "ArchiveOrganization",
	"archive":                    "ArchiveOrganization",
	"archives":                   "ArchiveOrganization",
	"archival institution":       "ArchiveOrganization",
	"dry cleaning":               "DryCleaningOrLaundry",
	"laundry service":            "DryCleaningOrLaundry",
	"dry cleaner":                "DryCleaningOrLaundry",
	"laundromat":                 "DryCleaningOrLaundry",
	"recycling center":           "RecyclingCenter",
	"recycling centre":           "RecyclingCenter",
	"recycling facility":         "RecyclingCenter",
	"recycling depot":            "RecyclingCenter",
	"self storage":               "SelfStorage",
	"self-storage facility":      "SelfStorage",
	"storage facility":           "SelfStorage",
	"storage unit":               "SelfStorage",
	"shopping center":            "ShoppingCenter",
	"shopping centre":            "ShoppingCenter",
	"shopping mall":              "ShoppingCenter",
	"mall":                       "ShoppingCenter",
	"radio station":              "RadioStation",
	"radio network":              "RadioStation",
	"radio service":              "RadioStation",
	"television station":         "TelevisionStation",
	"tv station":                 "TelevisionStation",
	"television broadcaster":     "TelevisionStation",
	"tv broadcaster":             "TelevisionStation",
}

var batch30Categories = map[string]string{
	"BowlingAlley":             "place",
	"GolfCourse":               "place",
	"MovieTheater":             "commerce",
	"PublicSwimmingPool":       "place",
	"SkiResort":                "travel",
	"SportsActivityLocation":   "place",
	"SportsClub":               "organization",
	"TennisComplex":            "place",
	"ExerciseGym":              "health",
	"InternetCafe":             "commerce",
	"AdultEntertainment":       "commerce",
	"AnimalShelter":            "organization",
	"ArchiveOrganization":      "organization",
	"DryCleaningOrLaundry":     "commerce",
	"RecyclingCenter":          "organization",
	"SelfStorage":              "commerce",
	"ShoppingCenter":           "commerce",
	"RadioStation":             "media",
	"TelevisionStation":        "media",
	"TouristInformationCenter": "travel",
}

var batch30Projections = map[string][]string{
	"BowlingAlley":             {"SportsActivityLocation", "LocalBusiness", "Organization", "Thing"},
	"GolfCourse":               {"SportsActivityLocation", "LocalBusiness", "Organization", "Thing"},
	"MovieTheater":             {"EntertainmentBusiness", "LocalBusiness", "Organization", "Thing"},
	"PublicSwimmingPool":       {"SportsActivityLocation", "LocalBusiness", "Organization", "Thing"},
	"SkiResort":                {"Resort", "Accommodation", "Place", "Thing"},
	"SportsActivityLocation":   {"LocalBusiness", "Organization", "Thing"},
	"SportsClub":               {"SportsActivityLocation", "LocalBusiness", "Organization", "Thing"},
	"TennisComplex":            {"SportsActivityLocation", "LocalBusiness", "Organization", "Thing"},
	"ExerciseGym":              {"SportsActivityLocation", "LocalBusiness", "Organization", "Thing"},
	"InternetCafe":             {"LocalBusiness", "Organization", "Thing"},
	"AdultEntertainment":       {"EntertainmentBusiness", "LocalBusiness", "Organization", "Thing"},
	"AnimalShelter":            {"LocalBusiness", "Organization", "Thing"},
	"ArchiveOrganization":      {"LocalBusiness", "Organization", "Thing"},
	"DryCleaningOrLaundry":     {"LocalBusiness", "Organization", "Thing"},
	"RecyclingCenter":          {"LocalBusiness", "Organization", "Thing"},
	"SelfStorage":              {"LocalBusiness", "Organization", "Thing"},
	"ShoppingCenter":           {"LocalBusiness", "Organization", "Thing"},
	"RadioStation":             {"LocalBusiness", "Organization", "Thing"},
	"TelevisionStation":        {"LocalBusiness", "Organization", "Thing"},
	"TouristInformationCenter": {"LocalBusiness", "Organization", "Thing"},
}

func TestBatch30UpstreamAndFlattening(t *testing.T) {
	assertBatchUpstream(t, batch30Types, batch30Parents, batch30SchemaParents,
		batch30FlattenedFrom, nil)
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	require.Equal(t, "Accommodation", byName["Resort"].Parent)
	require.Equal(t, "LocalBusiness", byName["EntertainmentBusiness"].Parent)
	require.Equal(t, "LocalBusiness", byName["SportsActivityLocation"].Parent)
}

func TestBatch30TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch30Types, batch30Parents, batch30Categories,
		map[string]int{"commerce": 6, "health": 1, "media": 2, "organization": 4, "place": 5, "travel": 2})
}

func TestBatch30ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch30Projections)
}

func TestBatch30IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch30Types)
}

func TestBatch30AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch30Types, batch30Aliases)
	assertAliasMigrated(t, "SportsTeam",
		[]string{"sports team", "athletic team", "squad"}, "SportsClub", "sports club")
	for query, want := range map[string]string{
		"sports team":   "SportsTeam",
		"athletic team": "SportsTeam",
		"squad":         "SportsTeam",
	} {
		got := ResolveTypes(loadCat(t), query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s", query, got[0].Name)
	}
}

func TestBatch30ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch30NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch30Types)
}

// Measured on pack 1.22.0 (597 types, 108,016 pre-dedup / 104,744 deduped pairs):
// batch 30 moves the tip to 617 types and 126,356 / 122,628 (+18,340 pre-dedup,
// +17,884 deduped), 84.2% of the 150,000-pair ancestry budget.
func TestBatch30Relationships(t *testing.T) {
	for _, pair := range []struct{ name, source, target string }{
		{"located_at", "BowlingAlley", "Library"},
		{"located_at", "ExerciseGym", "SkiResort"},
		{"contained_in_place", "SkiResort", "Cemetery"},
		{"content_location", "Movie", "SkiResort"},
		{"trip_destination", "Trip", "SkiResort"},
		{"founder", "MovieTheater", "Person"},
		{"parent_organization", "SportsClub", "SportsActivityLocation"},
		{"authored_by", "CreativeWork", "MovieTheater"},
		{"works_for", "Person", "InternetCafe"},
		{"member_of", "Person", "SportsClub"},
		{"made_by", "Product", "AnimalShelter"},
		{"produces", "RadioStation", "Product"},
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
	assertNoNewRelationshipForBatch(t, batch30Types, expanding)
	assertBatchPairBudget(t, 122_628, 126_356)
}

func TestBatch30BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
