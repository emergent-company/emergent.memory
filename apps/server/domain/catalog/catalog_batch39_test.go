package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch39Types is batch 39: health, nutrition and insurance plan details (1.32.0).
// File: health.yaml.
var batch39Types = []string{"NutritionInformation", "HealthPlanCostSharingSpecification", "HealthPlanFormulary", "HealthPlanNetwork"}

var batch39Parents = map[string]string{
	"HealthPlanCostSharingSpecification": "Intangible",
	"HealthPlanFormulary":                "Intangible",
	"HealthPlanNetwork":                  "Intangible",
	"NutritionInformation":               "StructuredValue",
}

// batch39SchemaParents records the schema.org rdfs:subClassOf parents.
var batch39SchemaParents = map[string][]string{
	"HealthPlanCostSharingSpecification": {"Intangible"},
	"HealthPlanFormulary":                {"Intangible"},
	"HealthPlanNetwork":                  {"Intangible"},
	"NutritionInformation":               {"StructuredValue"},
}

var batch39Aliases = map[string]string{
	"cost sharing":               "HealthPlanCostSharingSpecification",
	"cost sharing specification": "HealthPlanCostSharingSpecification",
	"drug formulary":             "HealthPlanFormulary",
	"formulary":                  "HealthPlanFormulary",
	"health plan cost sharing":   "HealthPlanCostSharingSpecification",
	"health plan formulary":      "HealthPlanFormulary",
	"health plan network":        "HealthPlanNetwork",
	"insurance network":          "HealthPlanNetwork",
	"nutrition facts":            "NutritionInformation",
	"nutrition information":      "NutritionInformation",
	"nutritional information":    "NutritionInformation",
	"provider network":           "HealthPlanNetwork",
}

var batch39Categories = map[string]string{
	"HealthPlanCostSharingSpecification": "health",
	"HealthPlanFormulary":                "health",
	"HealthPlanNetwork":                  "health",
	"NutritionInformation":               "health",
}

var batch39Projections = map[string][]string{
	"NutritionInformation":               {"StructuredValue", "Intangible", "Thing"},
	"HealthPlanCostSharingSpecification": {"Intangible", "Thing"},
	"HealthPlanFormulary":                {"Intangible", "Thing"},
	"HealthPlanNetwork":                  {"Intangible", "Thing"},
}

func TestBatch39Upstream(t *testing.T) {
	assertBatchUpstream(t, batch39Types, batch39Parents, batch39SchemaParents, nil, nil)
}

func TestBatch39TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch39Types, batch39Parents, batch39Categories,
		map[string]int{"health": 4})
}

func TestBatch39ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch39Projections)
}

func TestBatch39IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch39Types)
}

func TestBatch39AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch39Types, batch39Aliases)
}

func TestBatch39ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch39NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch39Types)
}

// Batch 39 adds Intangible/StructuredValue descendants that no declared
// relationship branch names, so the chained 701-type tip keeps pack 1.27.0's
// pair count: 133,224 pre-dedup / 129,448 deduped pairs (88.8% of the
// 150,000-pair budget).
func TestBatch39Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch39Types, map[string]bool{})
	assertBatchPairBudget(t, 129_448, 133_224)
}

func TestBatch39BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
