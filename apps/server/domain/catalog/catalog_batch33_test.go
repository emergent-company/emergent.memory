package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch33Types is batch 33: the structured-value and intangible types that
// describe contact details, geospatial shapes, audience, occupations, schedules
// and defined terms. It lands in a new structured.yaml file.
var batch33Types = []string{
	"ContactPoint", "PostalAddress", "GeoCoordinates", "GeoShape", "GeoCircle",
	"OpeningHoursSpecification", "VirtualLocation", "EntryPoint", "Audience",
	"Occupation", "Schedule", "DefinedTerm",
}

var batch33Parents = map[string]string{
	"ContactPoint":              "StructuredValue",
	"PostalAddress":             "ContactPoint",
	"GeoCoordinates":            "StructuredValue",
	"GeoShape":                  "StructuredValue",
	"GeoCircle":                 "GeoShape",
	"OpeningHoursSpecification": "StructuredValue",
	"VirtualLocation":           "Intangible",
	"EntryPoint":                "Intangible",
	"Audience":                  "Intangible",
	"Occupation":                "Intangible",
	"Schedule":                  "Intangible",
	"DefinedTerm":               "Intangible",
}

var batch33SchemaParents = map[string][]string{
	"ContactPoint":              {"StructuredValue"},
	"PostalAddress":             {"ContactPoint"},
	"GeoCoordinates":            {"StructuredValue"},
	"GeoShape":                  {"StructuredValue"},
	"GeoCircle":                 {"GeoShape"},
	"OpeningHoursSpecification": {"StructuredValue"},
	"VirtualLocation":           {"Intangible"},
	"EntryPoint":                {"Intangible"},
	"Audience":                  {"Intangible"},
	"Occupation":                {"Intangible"},
	"Schedule":                  {"Intangible"},
	"DefinedTerm":               {"Intangible"},
}

var batch33Aliases = map[string]string{
	"contact point":               "ContactPoint",
	"contact detail":              "ContactPoint",
	"contact info":                "ContactPoint",
	"contact information":         "ContactPoint",
	"postal address":              "PostalAddress",
	"mailing address":             "PostalAddress",
	"street address":              "PostalAddress",
	"geo coordinates":             "GeoCoordinates",
	"geographic coordinates":      "GeoCoordinates",
	"coordinates":                 "GeoCoordinates",
	"latitude longitude":          "GeoCoordinates",
	"geo shape":                   "GeoShape",
	"geographic shape":            "GeoShape",
	"geoshape":                    "GeoShape",
	"geo circle":                  "GeoCircle",
	"geographic circle":           "GeoCircle",
	"geocircle":                   "GeoCircle",
	"opening hours specification": "OpeningHoursSpecification",
	"opening hours":               "OpeningHoursSpecification",
	"business hours":              "OpeningHoursSpecification",
	"operating hours":             "OpeningHoursSpecification",
	"virtual location":            "VirtualLocation",
	"online location":             "VirtualLocation",
	"virtual venue":               "VirtualLocation",
	"entry point":                 "EntryPoint",
	"entrypoint":                  "EntryPoint",
	"audience":                    "Audience",
	"target audience":             "Audience",
	"occupation":                  "Occupation",
	"profession":                  "Occupation",
	"job occupation":              "Occupation",
	"schedule":                    "Schedule",
	"timetable":                   "Schedule",
	"recurring schedule":          "Schedule",
	"defined term":                "DefinedTerm",
	"term definition":             "DefinedTerm",
	"glossary term":               "DefinedTerm",
}

var batch33Categories = map[string]string{
	"ContactPoint":              "knowledge",
	"PostalAddress":             "place",
	"GeoCoordinates":            "place",
	"GeoShape":                  "place",
	"GeoCircle":                 "place",
	"OpeningHoursSpecification": "knowledge",
	"VirtualLocation":           "web",
	"EntryPoint":                "web",
	"Audience":                  "knowledge",
	"Occupation":                "work",
	"Schedule":                  "knowledge",
	"DefinedTerm":               "knowledge",
}

var batch33Projections = map[string][]string{
	"ContactPoint":              {"StructuredValue", "Intangible", "Thing"},
	"PostalAddress":             {"ContactPoint", "StructuredValue", "Intangible", "Thing"},
	"GeoCoordinates":            {"StructuredValue", "Intangible", "Thing"},
	"GeoShape":                  {"StructuredValue", "Intangible", "Thing"},
	"GeoCircle":                 {"GeoShape", "StructuredValue", "Intangible", "Thing"},
	"OpeningHoursSpecification": {"StructuredValue", "Intangible", "Thing"},
	"VirtualLocation":           {"Intangible", "Thing"},
	"EntryPoint":                {"Intangible", "Thing"},
	"Audience":                  {"Intangible", "Thing"},
	"Occupation":                {"Intangible", "Thing"},
	"Schedule":                  {"Intangible", "Thing"},
	"DefinedTerm":               {"Intangible", "Thing"},
}

func TestBatch33Upstream(t *testing.T) {
	assertBatchUpstream(t, batch33Types, batch33Parents, batch33SchemaParents, nil, nil)
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	require.Equal(t, "Intangible", byName["StructuredValue"].Parent)
	require.Equal(t, "Thing", byName["Intangible"].Parent)
}

func TestBatch33TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch33Types, batch33Parents, batch33Categories,
		map[string]int{"knowledge": 5, "place": 4, "web": 2, "work": 1})
}

func TestBatch33ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch33Projections)
}

func TestBatch33IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch33Types)
}

func TestBatch33AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch33Types, batch33Aliases)
}

func TestBatch33ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch33NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch33Types)
}

// Batch 33 adds StructuredValue/Intangible leaves that no declared relationship
// branch names, so the chained 644-type tip has the same pair count as pack
// 1.25.0: 133,224 pre-dedup / 129,448 deduped pairs (88.8% of the 150,000-pair
// budget).
func TestBatch33Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch33Types, map[string]bool{})
	assertBatchPairBudget(t, 129_448, 133_224)
}

func TestBatch33BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
