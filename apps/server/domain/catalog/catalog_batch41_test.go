package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch41Types is batch 41: web, media and rating refinements (1.34.0).
// File: commerce.yaml, media.yaml, web.yaml.
var batch41Types = []string{
	"DataFeedItem", "DigitalDocumentPermission", "SpeakableSpecification",
	"BroadcastFrequencySpecification", "EndorsementRating", "EmployerAggregateRating",
}

var batch41Parents = map[string]string{
	"BroadcastFrequencySpecification": "Intangible",
	"DataFeedItem":                    "Intangible",
	"DigitalDocumentPermission":       "Intangible",
	"EmployerAggregateRating":         "AggregateRating",
	"EndorsementRating":               "Rating",
	"SpeakableSpecification":          "Intangible",
}

// batch41SchemaParents records the schema.org rdfs:subClassOf parents.
var batch41SchemaParents = map[string][]string{
	"BroadcastFrequencySpecification": {"Intangible"},
	"DataFeedItem":                    {"Intangible"},
	"DigitalDocumentPermission":       {"Intangible"},
	"EmployerAggregateRating":         {"AggregateRating"},
	"EndorsementRating":               {"Rating"},
	"SpeakableSpecification":          {"Intangible"},
}

var batch41Aliases = map[string]string{
	"broadcast frequency":               "BroadcastFrequencySpecification",
	"broadcast frequency specification": "BroadcastFrequencySpecification",
	"company rating":                    "EmployerAggregateRating",
	"critic endorsement":                "EndorsementRating",
	"data feed item":                    "DataFeedItem",
	"digital document permission":       "DigitalDocumentPermission",
	"document access permission":        "DigitalDocumentPermission",
	"document permission":               "DigitalDocumentPermission",
	"employer aggregate rating":         "EmployerAggregateRating",
	"employer rating":                   "EmployerAggregateRating",
	"endorsement rating":                "EndorsementRating",
	"endorsement score":                 "EndorsementRating",
	"feed item":                         "DataFeedItem",
	"frequency specification":           "BroadcastFrequencySpecification",
	"speakable content":                 "SpeakableSpecification",
	"speakable section":                 "SpeakableSpecification",
	"speakable specification":           "SpeakableSpecification",
}

var batch41Categories = map[string]string{
	"BroadcastFrequencySpecification": "media",
	"DataFeedItem":                    "web",
	"DigitalDocumentPermission":       "compliance",
	"EmployerAggregateRating":         "commerce",
	"EndorsementRating":               "commerce",
	"SpeakableSpecification":          "web",
}

var batch41Projections = map[string][]string{
	"DataFeedItem":                    {"Intangible", "Thing"},
	"DigitalDocumentPermission":       {"Intangible", "Thing"},
	"SpeakableSpecification":          {"Intangible", "Thing"},
	"BroadcastFrequencySpecification": {"Intangible", "Thing"},
	"EndorsementRating":               {"Rating", "Intangible", "Thing"},
	"EmployerAggregateRating":         {"AggregateRating", "Thing"},
}

func TestBatch41Upstream(t *testing.T) {
	assertBatchUpstream(t, batch41Types, batch41Parents, batch41SchemaParents, nil, nil)
}

func TestBatch41TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch41Types, batch41Parents, batch41Categories,
		map[string]int{"commerce": 2, "compliance": 1, "media": 1, "web": 2})
}

func TestBatch41ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch41Projections)
}

func TestBatch41IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch41Types)
}

func TestBatch41AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch41Types, batch41Aliases)
}

func TestBatch41ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch41NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch41Types)
}

// Batch 41 adds Intangible/StructuredValue descendants that no declared
// relationship branch names, so the chained 701-type tip keeps pack 1.27.0's
// pair count: 133,224 pre-dedup / 129,448 deduped pairs (88.8% of the
// 150,000-pair budget).
func TestBatch41Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch41Types, map[string]bool{})
	assertBatchPairBudget(t, 129_448, 133_224)
}

func TestBatch41BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
