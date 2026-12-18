package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch44Types is batch 44: the remaining concrete deferred schema.org value
// and record shapes (1.37.0). File: structured.yaml.
var batch44Types = []string{
	"ActionAccessSpecification", "CDCPMDRecord", "ConstraintNode",
	"StatisticalVariable", "InstantaneousEvent", "Error",
}

var batch44Parents = map[string]string{
	"ActionAccessSpecification": "Intangible",
	"CDCPMDRecord":              "StructuredValue",
	"ConstraintNode":            "Intangible",
	"StatisticalVariable":       "ConstraintNode",
	"InstantaneousEvent":        "StructuredValue",
	"Error":                     "InstantaneousEvent",
}

// batch44SchemaParents records the schema.org rdfs:subClassOf parents. Error is
// a pending schema.org class with an external sarif:Result parent beside
// InstantaneousEvent; the catalogue anchors it at InstantaneousEvent and records
// the sarif parent as flattened.
var batch44SchemaParents = map[string][]string{
	"ActionAccessSpecification": {"Intangible"},
	"CDCPMDRecord":              {"StructuredValue"},
	"ConstraintNode":            {"Intangible"},
	"StatisticalVariable":       {"ConstraintNode"},
	"InstantaneousEvent":        {"StructuredValue"},
	"Error":                     {"sarif:Result", "InstantaneousEvent"},
}

var batch44Flattened = map[string][]string{
	"Error": {"sarif:Result"},
}

var batch44Aliases = map[string]string{
	"action access specification": "ActionAccessSpecification",
	"action requirement":          "ActionAccessSpecification",
	"action requirements":         "ActionAccessSpecification",
	"access requirements":         "ActionAccessSpecification",
	"cdcpmd record":               "CDCPMDRecord",
	"cdc hospital record":         "CDCPMDRecord",
	"hospital capacity record":    "CDCPMDRecord",
	"cdc reporting record":        "CDCPMDRecord",
	"constraint node":             "ConstraintNode",
	"constraint graph node":       "ConstraintNode",
	"constraint definition":       "ConstraintNode",
	"constraint graph":            "ConstraintNode",
	"statistical variable":        "StatisticalVariable",
	"statistical metric":          "StatisticalVariable",
	"metric definition":           "StatisticalVariable",
	"statistic definition":        "StatisticalVariable",
	"instantaneous event":         "InstantaneousEvent",
	"log entry":                   "InstantaneousEvent",
	"event record":                "InstantaneousEvent",
	"point event":                 "InstantaneousEvent",
	"error":                       "Error",
	"error record":                "Error",
	"error event":                 "Error",
	"exception record":            "Error",
}

var batch44Categories = map[string]string{
	"ActionAccessSpecification": "commerce",
	"CDCPMDRecord":              "health",
	"ConstraintNode":            "knowledge",
	"StatisticalVariable":       "knowledge",
	"InstantaneousEvent":        "software",
	"Error":                     "software",
}

var batch44Projections = map[string][]string{
	"ActionAccessSpecification": {"Intangible", "Thing"},
	"CDCPMDRecord":              {"StructuredValue", "Intangible", "Thing"},
	"ConstraintNode":            {"Intangible", "Thing"},
	"StatisticalVariable":       {"ConstraintNode", "Intangible", "Thing"},
	"InstantaneousEvent":        {"StructuredValue", "Intangible", "Thing"},
	"Error":                     {"InstantaneousEvent", "StructuredValue", "Intangible", "Thing"},
}

func TestBatch44Upstream(t *testing.T) {
	assertBatchUpstream(t, batch44Types, batch44Parents, batch44SchemaParents,
		batch44Flattened, nil)
}

func TestBatch44TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch44Types, batch44Parents, batch44Categories,
		map[string]int{"commerce": 1, "health": 1, "knowledge": 2, "software": 2})
}

func TestBatch44ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch44Projections)
}

func TestBatch44IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch44Types)
}

func TestBatch44AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch44Types, batch44Aliases)
}

func TestBatch44ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch44NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch44Types)
}

func TestBatch44ErrorFlattening(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "Error")
	require.True(t, ok, "detail of Error")
	require.Equal(t, "InstantaneousEvent", d.Type.Parent)
	require.ElementsMatch(t, []string{"InstantaneousEvent", "StructuredValue", "Intangible", "Thing"},
		d.Ancestors)
}

func TestBatch44Properties(t *testing.T) {
	cat := loadCat(t)
	checks := map[string]struct {
		properties []string
		required   []string
	}{
		"ActionAccessSpecification": {
			properties: []string{"name", "description", "availability_start", "availability_end",
				"category", "eligible_region", "ineligible_region", "expects_acceptance_of",
				"requires_subscription"},
			required: []string{"name"},
		},
		"CDCPMDRecord": {
			properties: []string{"name", "description", "collection_date", "date_posted",
				"facility_id", "facility_county", "total_beds", "inpatient_beds",
				"inpatient_beds_occupied", "icu_beds", "icu_beds_occupied", "ventilators",
				"ventilators_in_use", "covid_hospitalized", "covid_hospital_onset",
				"covid_ventilated", "covid_overflow", "covid_overflow_ventilated", "covid_deaths"},
			required: []string{"name"},
		},
		"ConstraintNode": {
			properties: []string{"name", "description", "constraint_property", "num_constraints"},
			required:   []string{"name"},
		},
		"StatisticalVariable": {
			properties: []string{"name", "description", "measured_property", "population_type",
				"measurement_method", "measurement_technique", "measurement_qualifier",
				"measurement_denominator", "stat_type"},
			required: []string{"name"},
		},
		"InstantaneousEvent": {
			properties: []string{"name", "description", "timestamp", "source", "data"},
			required:   []string{"name"},
		},
		"Error": {
			properties: []string{"name", "description", "error_code", "timestamp", "source", "data"},
			required:   []string{"name"},
		},
	}
	for name, want := range checks {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		for _, field := range want.properties {
			require.Contains(t, d.Type.Properties, field, "%s must declare %s", name, field)
		}
		require.ElementsMatch(t, want.required, d.Type.Required)
	}
}

// Measured on pack 1.36.0 (703 types, 133,379 pre-dedup / 129,603 deduped
// pairs): every batch-44 type anchors under Intangible or StructuredValue, which
// no declared relationship expands, so the batch adds no ancestry pairs and the
// budget counts stay at 133,379 / 129,603 (88.9% of the 150,000-pair budget).
func TestBatch44Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch44Types, map[string]bool{})
	assertBatchPairBudget(t, 129_603, 133_379)
}

func TestBatch44BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
