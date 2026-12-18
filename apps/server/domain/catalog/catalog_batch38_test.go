package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch38Types is batch 38: distribution, metric and quantity values (1.31.0).
// File: commerce.yaml, finance.yaml, structured.yaml.
var batch38Types = []string{
	"QuantitativeValueDistribution", "MonetaryAmountDistribution", "InteractionCounter",
	"StatisticalPopulation", "TypeAndQuantityNode",
}

var batch38Parents = map[string]string{
	"InteractionCounter":            "StructuredValue",
	"MonetaryAmountDistribution":    "QuantitativeValueDistribution",
	"QuantitativeValueDistribution": "StructuredValue",
	"StatisticalPopulation":         "Intangible",
	"TypeAndQuantityNode":           "StructuredValue",
}

// batch38SchemaParents records the schema.org rdfs:subClassOf parents.
var batch38SchemaParents = map[string][]string{
	"InteractionCounter":            {"StructuredValue"},
	"MonetaryAmountDistribution":    {"QuantitativeValueDistribution"},
	"QuantitativeValueDistribution": {"StructuredValue"},
	"StatisticalPopulation":         {"Intangible"},
	"TypeAndQuantityNode":           {"StructuredValue"},
}

var batch38Aliases = map[string]string{
	"engagement count":                "InteractionCounter",
	"engagement metric":               "InteractionCounter",
	"interaction count":               "InteractionCounter",
	"interaction counter":             "InteractionCounter",
	"monetary amount distribution":    "MonetaryAmountDistribution",
	"pay distribution":                "MonetaryAmountDistribution",
	"population group":                "StatisticalPopulation",
	"quantitative value distribution": "QuantitativeValueDistribution",
	"quantity node":                   "TypeAndQuantityNode",
	"salary distribution":             "MonetaryAmountDistribution",
	"statistical distribution":        "QuantitativeValueDistribution",
	"statistical population":          "StatisticalPopulation",
	"study population":                "StatisticalPopulation",
	"type and quantity":               "TypeAndQuantityNode",
	"type and quantity node":          "TypeAndQuantityNode",
	"value distribution":              "QuantitativeValueDistribution",
}

var batch38Categories = map[string]string{
	"InteractionCounter":            "web",
	"MonetaryAmountDistribution":    "finance",
	"QuantitativeValueDistribution": "knowledge",
	"StatisticalPopulation":         "knowledge",
	"TypeAndQuantityNode":           "commerce",
}

var batch38Projections = map[string][]string{
	"QuantitativeValueDistribution": {"StructuredValue", "Intangible", "Thing"},
	"MonetaryAmountDistribution":    {"QuantitativeValueDistribution", "StructuredValue", "Intangible", "Thing"},
	"InteractionCounter":            {"StructuredValue", "Intangible", "Thing"},
	"StatisticalPopulation":         {"Intangible", "Thing"},
	"TypeAndQuantityNode":           {"StructuredValue", "Intangible", "Thing"},
}

func TestBatch38Upstream(t *testing.T) {
	assertBatchUpstream(t, batch38Types, batch38Parents, batch38SchemaParents, nil, nil)
}

func TestBatch38TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch38Types, batch38Parents, batch38Categories,
		map[string]int{"commerce": 1, "finance": 1, "knowledge": 2, "web": 1})
}

func TestBatch38ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch38Projections)
}

func TestBatch38IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch38Types)
}

func TestBatch38AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch38Types, batch38Aliases)
}

func TestBatch38ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch38NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch38Types)
}

// Batch 38 adds Intangible/StructuredValue descendants that no declared
// relationship branch names, so the chained 701-type tip keeps pack 1.27.0's
// pair count: 133,224 pre-dedup / 129,448 deduped pairs (88.8% of the
// 150,000-pair budget).
func TestBatch38Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch38Types, map[string]bool{})
	assertBatchPairBudget(t, 129_448, 133_224)
}

func TestBatch38BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
