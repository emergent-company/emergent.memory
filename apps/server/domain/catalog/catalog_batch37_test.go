package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch37Types is batch 37: shipping, payment and ownership values (1.30.0).
// File: commerce.yaml, finance.yaml.
var batch37Types = []string{
	"DeliveryChargeSpecification", "PaymentChargeSpecification", "ShippingRateSettings",
	"ShippingService", "OfferCatalog", "OwnershipInfo", "RepaymentSpecification",
	"ExchangeRateSpecification",
}

var batch37Parents = map[string]string{
	"DeliveryChargeSpecification": "PriceSpecification",
	"ExchangeRateSpecification":   "StructuredValue",
	"OfferCatalog":                "ItemList",
	"OwnershipInfo":               "StructuredValue",
	"PaymentChargeSpecification":  "PriceSpecification",
	"RepaymentSpecification":      "StructuredValue",
	"ShippingRateSettings":        "StructuredValue",
	"ShippingService":             "StructuredValue",
}

// batch37SchemaParents records the schema.org rdfs:subClassOf parents.
var batch37SchemaParents = map[string][]string{
	"DeliveryChargeSpecification": {"PriceSpecification"},
	"ExchangeRateSpecification":   {"StructuredValue"},
	"OfferCatalog":                {"ItemList"},
	"OwnershipInfo":               {"StructuredValue"},
	"PaymentChargeSpecification":  {"PriceSpecification"},
	"RepaymentSpecification":      {"StructuredValue"},
	"ShippingRateSettings":        {"StructuredValue"},
	"ShippingService":             {"StructuredValue"},
}

var batch37Aliases = map[string]string{
	"currency exchange rate":        "ExchangeRateSpecification",
	"delivery charge":               "DeliveryChargeSpecification",
	"delivery charge specification": "DeliveryChargeSpecification",
	"delivery fee":                  "DeliveryChargeSpecification",
	"exchange rate":                 "ExchangeRateSpecification",
	"exchange rate specification":   "ExchangeRateSpecification",
	"loan repayment":                "RepaymentSpecification",
	"offer catalog":                 "OfferCatalog",
	"offers catalog":                "OfferCatalog",
	"ownership info":                "OwnershipInfo",
	"ownership information":         "OwnershipInfo",
	"ownership record":              "OwnershipInfo",
	"payment charge":                "PaymentChargeSpecification",
	"payment charge specification":  "PaymentChargeSpecification",
	"payment fee":                   "PaymentChargeSpecification",
	"payment surcharge":             "PaymentChargeSpecification",
	"product catalog":               "OfferCatalog",
	"repayment specification":       "RepaymentSpecification",
	"repayment terms":               "RepaymentSpecification",
	"shipping charge":               "DeliveryChargeSpecification",
	"shipping criteria":             "ShippingService",
	"shipping policy":               "ShippingService",
	"shipping rate":                 "ShippingRateSettings",
	"shipping rate settings":        "ShippingRateSettings",
	"shipping rates":                "ShippingRateSettings",
	"shipping service":              "ShippingService",
}

var batch37Categories = map[string]string{
	"DeliveryChargeSpecification": "commerce",
	"ExchangeRateSpecification":   "finance",
	"OfferCatalog":                "commerce",
	"OwnershipInfo":               "commerce",
	"PaymentChargeSpecification":  "commerce",
	"RepaymentSpecification":      "finance",
	"ShippingRateSettings":        "commerce",
	"ShippingService":             "commerce",
}

var batch37Projections = map[string][]string{
	"DeliveryChargeSpecification": {"PriceSpecification", "StructuredValue", "Intangible", "Thing"},
	"PaymentChargeSpecification":  {"PriceSpecification", "StructuredValue", "Intangible", "Thing"},
	"ShippingRateSettings":        {"StructuredValue", "Intangible", "Thing"},
	"ShippingService":             {"StructuredValue", "Intangible", "Thing"},
	"OfferCatalog":                {"ItemList", "Intangible", "Thing"},
	"OwnershipInfo":               {"StructuredValue", "Intangible", "Thing"},
	"RepaymentSpecification":      {"StructuredValue", "Intangible", "Thing"},
	"ExchangeRateSpecification":   {"StructuredValue", "Intangible", "Thing"},
}

func TestBatch37Upstream(t *testing.T) {
	assertBatchUpstream(t, batch37Types, batch37Parents, batch37SchemaParents, nil, nil)
}

func TestBatch37TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch37Types, batch37Parents, batch37Categories,
		map[string]int{"commerce": 6, "finance": 2})
}

func TestBatch37ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch37Projections)
}

func TestBatch37IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch37Types)
}

func TestBatch37AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch37Types, batch37Aliases)
}

func TestBatch37ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch37NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch37Types)
}

// Batch 37 adds Intangible/StructuredValue descendants that no declared
// relationship branch names, so the chained 701-type tip keeps pack 1.27.0's
// pair count: 133,224 pre-dedup / 129,448 deduped pairs (88.8% of the
// 150,000-pair budget).
func TestBatch37Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch37Types, map[string]bool{})
	assertBatchPairBudget(t, 129_448, 133_224)
}

func TestBatch37BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
