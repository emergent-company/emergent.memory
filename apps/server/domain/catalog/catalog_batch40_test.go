package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch40Types is batch 40: lodging, seating and location details (1.33.0).
// File: event.yaml, place.yaml, travel.yaml.
var batch40Types = []string{"BedDetails", "FloorPlan", "Seat", "PostalCodeRangeSpecification"}

var batch40Parents = map[string]string{
	"BedDetails":                   "Intangible",
	"FloorPlan":                    "Intangible",
	"PostalCodeRangeSpecification": "StructuredValue",
	"Seat":                         "Intangible",
}

// batch40SchemaParents records the schema.org rdfs:subClassOf parents.
var batch40SchemaParents = map[string][]string{
	"BedDetails":                   {"Intangible"},
	"FloorPlan":                    {"Intangible"},
	"PostalCodeRangeSpecification": {"StructuredValue"},
	"Seat":                         {"Intangible"},
}

var batch40Aliases = map[string]string{
	"bed configuration":               "BedDetails",
	"bed details":                     "BedDetails",
	"bed type":                        "BedDetails",
	"bed types":                       "BedDetails",
	"floor plan":                      "FloorPlan",
	"floor plan layout":               "FloorPlan",
	"floorplan":                       "FloorPlan",
	"postal code range":               "PostalCodeRangeSpecification",
	"postal code range specification": "PostalCodeRangeSpecification",
	"reserved seat":                   "Seat",
	"seat":                            "Seat",
	"seating assignment":              "Seat",
	"zip code range":                  "PostalCodeRangeSpecification",
}

var batch40Categories = map[string]string{
	"BedDetails":                   "travel",
	"FloorPlan":                    "place",
	"PostalCodeRangeSpecification": "place",
	"Seat":                         "event",
}

var batch40Projections = map[string][]string{
	"BedDetails":                   {"Intangible", "Thing"},
	"FloorPlan":                    {"Intangible", "Thing"},
	"Seat":                         {"Intangible", "Thing"},
	"PostalCodeRangeSpecification": {"StructuredValue", "Intangible", "Thing"},
}

func TestBatch40Upstream(t *testing.T) {
	assertBatchUpstream(t, batch40Types, batch40Parents, batch40SchemaParents, nil, nil)
}

func TestBatch40TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch40Types, batch40Parents, batch40Categories,
		map[string]int{"event": 1, "place": 2, "travel": 1})
}

func TestBatch40ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch40Projections)
}

func TestBatch40IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch40Types)
}

func TestBatch40AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch40Types, batch40Aliases)
}

func TestBatch40ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch40NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch40Types)
}

// Batch 40 adds Intangible/StructuredValue descendants that no declared
// relationship branch names, so the chained 701-type tip keeps pack 1.27.0's
// pair count: 133,224 pre-dedup / 129,448 deduped pairs (88.8% of the
// 150,000-pair budget).
func TestBatch40Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch40Types, map[string]bool{})
	assertBatchPairBudget(t, 129_448, 133_224)
}

func TestBatch40BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
