package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch34Types is batch 34: commercial structured values, lists and price,
// shipping, warranty, rating and property-value types.
var batch34Types = []string{
	"MonetaryAmount", "PriceSpecification", "UnitPriceSpecification",
	"CompoundPriceSpecification", "WarrantyPromise", "Rating", "ServiceChannel",
	"ServicePeriod", "PropertyValue", "LocationFeatureSpecification", "ItemList",
	"ListItem", "BreadcrumbList", "OfferShippingDetails", "ShippingConditions",
	"ShippingDeliveryTime",
}

var batch34Parents = map[string]string{
	"MonetaryAmount":               "StructuredValue",
	"PriceSpecification":           "StructuredValue",
	"UnitPriceSpecification":       "PriceSpecification",
	"CompoundPriceSpecification":   "PriceSpecification",
	"WarrantyPromise":              "StructuredValue",
	"Rating":                       "Intangible",
	"ServiceChannel":               "Intangible",
	"ServicePeriod":                "StructuredValue",
	"PropertyValue":                "StructuredValue",
	"LocationFeatureSpecification": "PropertyValue",
	"ItemList":                     "Intangible",
	"ListItem":                     "Intangible",
	"BreadcrumbList":               "ItemList",
	"OfferShippingDetails":         "StructuredValue",
	"ShippingConditions":           "StructuredValue",
	"ShippingDeliveryTime":         "StructuredValue",
}

// batch34SchemaParents records schema.org rdfs:subClassOf parents. WarrantyPromise
// also carries a non-schema.org FIBO parent (d-agr-ctr:MutualContractualAgreement);
// the catalogue anchors at its schema.org parent StructuredValue.
var batch34SchemaParents = map[string][]string{
	"MonetaryAmount":               {"StructuredValue"},
	"PriceSpecification":           {"StructuredValue"},
	"UnitPriceSpecification":       {"PriceSpecification"},
	"CompoundPriceSpecification":   {"PriceSpecification"},
	"WarrantyPromise":              {"StructuredValue"},
	"Rating":                       {"Intangible"},
	"ServiceChannel":               {"Intangible"},
	"ServicePeriod":                {"StructuredValue"},
	"PropertyValue":                {"StructuredValue"},
	"LocationFeatureSpecification": {"PropertyValue"},
	"ItemList":                     {"Intangible"},
	"ListItem":                     {"Intangible"},
	"BreadcrumbList":               {"ItemList"},
	"OfferShippingDetails":         {"StructuredValue"},
	"ShippingConditions":           {"StructuredValue"},
	"ShippingDeliveryTime":         {"StructuredValue"},
}

var batch34Aliases = map[string]string{
	"monetary amount":                "MonetaryAmount",
	"money amount":                   "MonetaryAmount",
	"price amount":                   "MonetaryAmount",
	"price specification":            "PriceSpecification",
	"price spec":                     "PriceSpecification",
	"pricing specification":          "PriceSpecification",
	"unit price specification":       "UnitPriceSpecification",
	"unit price":                     "UnitPriceSpecification",
	"unit pricing":                   "UnitPriceSpecification",
	"compound price specification":   "CompoundPriceSpecification",
	"compound price":                 "CompoundPriceSpecification",
	"component pricing":              "CompoundPriceSpecification",
	"warranty promise":               "WarrantyPromise",
	"warranty":                       "WarrantyPromise",
	"guarantee":                      "WarrantyPromise",
	"extended warranty":              "WarrantyPromise",
	"rating":                         "Rating",
	"star rating":                    "Rating",
	"service channel":                "ServiceChannel",
	"service access channel":         "ServiceChannel",
	"support channel":                "ServiceChannel",
	"service period":                 "ServicePeriod",
	"service window":                 "ServicePeriod",
	"handling period":                "ServicePeriod",
	"property value":                 "PropertyValue",
	"property-value pair":            "PropertyValue",
	"attribute value":                "PropertyValue",
	"location feature specification": "LocationFeatureSpecification",
	"location feature":               "LocationFeatureSpecification",
	"feature specification":          "LocationFeatureSpecification",
	"location amenity":               "LocationFeatureSpecification",
	"item list":                      "ItemList",
	"list of items":                  "ItemList",
	"list item":                      "ListItem",
	"list entry":                     "ListItem",
	"breadcrumb list":                "BreadcrumbList",
	"breadcrumbs":                    "BreadcrumbList",
	"breadcrumb trail":               "BreadcrumbList",
	"offer shipping details":         "OfferShippingDetails",
	"shipping details":               "OfferShippingDetails",
	"shipping information":           "OfferShippingDetails",
	"delivery details":               "OfferShippingDetails",
	"shipping conditions":            "ShippingConditions",
	"shipping condition":             "ShippingConditions",
	"delivery conditions":            "ShippingConditions",
	"shipping terms":                 "ShippingConditions",
	"shipping delivery time":         "ShippingDeliveryTime",
	"delivery time":                  "ShippingDeliveryTime",
	"shipping time":                  "ShippingDeliveryTime",
	"transit time":                   "ShippingDeliveryTime",
}

var batch34Categories = map[string]string{
	"MonetaryAmount":               "finance",
	"PriceSpecification":           "commerce",
	"UnitPriceSpecification":       "commerce",
	"CompoundPriceSpecification":   "commerce",
	"WarrantyPromise":              "commerce",
	"Rating":                       "commerce",
	"ServiceChannel":               "commerce",
	"ServicePeriod":                "commerce",
	"PropertyValue":                "knowledge",
	"LocationFeatureSpecification": "place",
	"ItemList":                     "knowledge",
	"ListItem":                     "knowledge",
	"BreadcrumbList":               "web",
	"OfferShippingDetails":         "commerce",
	"ShippingConditions":           "commerce",
	"ShippingDeliveryTime":         "commerce",
}

var batch34Projections = map[string][]string{
	"MonetaryAmount":               {"StructuredValue", "Intangible", "Thing"},
	"PriceSpecification":           {"StructuredValue", "Intangible", "Thing"},
	"UnitPriceSpecification":       {"PriceSpecification", "StructuredValue", "Intangible", "Thing"},
	"CompoundPriceSpecification":   {"PriceSpecification", "StructuredValue", "Intangible", "Thing"},
	"WarrantyPromise":              {"StructuredValue", "Intangible", "Thing"},
	"Rating":                       {"Intangible", "Thing"},
	"ServiceChannel":               {"Intangible", "Thing"},
	"ServicePeriod":                {"StructuredValue", "Intangible", "Thing"},
	"PropertyValue":                {"StructuredValue", "Intangible", "Thing"},
	"LocationFeatureSpecification": {"PropertyValue", "StructuredValue", "Intangible", "Thing"},
	"ItemList":                     {"Intangible", "Thing"},
	"ListItem":                     {"Intangible", "Thing"},
	"BreadcrumbList":               {"ItemList", "Intangible", "Thing"},
	"OfferShippingDetails":         {"StructuredValue", "Intangible", "Thing"},
	"ShippingConditions":           {"StructuredValue", "Intangible", "Thing"},
	"ShippingDeliveryTime":         {"StructuredValue", "Intangible", "Thing"},
}

func TestBatch34Upstream(t *testing.T) {
	assertBatchUpstream(t, batch34Types, batch34Parents, batch34SchemaParents, nil, nil)
}

func TestBatch34TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch34Types, batch34Parents, batch34Categories,
		map[string]int{"commerce": 10, "finance": 1, "knowledge": 3, "place": 1, "web": 1})
}

func TestBatch34ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch34Projections)
}

func TestBatch34IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch34Types)
}

func TestBatch34AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch34Types, batch34Aliases)
}

func TestBatch34ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch34NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch34Types)
}

// Batch 34 adds StructuredValue/Intangible descendants that no declared
// relationship branch names, so the chained 660-type tip keeps the pair count
// from pack 1.25.0: 133,224 pre-dedup / 129,448 deduped pairs (88.8% of the
// 150,000-pair budget).
func TestBatch34Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch34Types, map[string]bool{})
	assertBatchPairBudget(t, 129_448, 133_224)
}

func TestBatch34BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
