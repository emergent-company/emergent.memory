package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch35Types is batch 35: audience traits (1.28.0).
// File: structured.yaml.
var batch35Types = []string{
	"PeopleAudience", "ParentAudience", "BusinessAudience", "EducationalAudience", "MedicalAudience",
	"Researcher",
}

var batch35Parents = map[string]string{
	"BusinessAudience":    "Audience",
	"EducationalAudience": "Audience",
	"MedicalAudience":     "PeopleAudience",
	"ParentAudience":      "PeopleAudience",
	"PeopleAudience":      "Audience",
	"Researcher":          "Audience",
}

// batch35SchemaParents records the schema.org rdfs:subClassOf parents.
var batch35SchemaParents = map[string][]string{
	"BusinessAudience":    {"Audience"},
	"EducationalAudience": {"Audience"},
	"MedicalAudience":     {"Audience", "PeopleAudience"},
	"ParentAudience":      {"PeopleAudience"},
	"PeopleAudience":      {"Audience"},
	"Researcher":          {"Audience"},
}

// batch35Flattened records schema.org parents dropped for the single-parent catalogue.
var batch35Flattened = map[string][]string{
	"MedicalAudience": {"Audience"},
}

var batch35Aliases = map[string]string{
	"academic audience":    "Researcher",
	"audience segment":     "PeopleAudience",
	"business audience":    "BusinessAudience",
	"company audience":     "BusinessAudience",
	"corporate audience":   "BusinessAudience",
	"demographic audience": "PeopleAudience",
	"education audience":   "EducationalAudience",
	"educational audience": "EducationalAudience",
	"guardians audience":   "ParentAudience",
	"health audience":      "MedicalAudience",
	"medical audience":     "MedicalAudience",
	"parent audience":      "ParentAudience",
	"parents audience":     "ParentAudience",
	"patient audience":     "MedicalAudience",
	"people audience":      "PeopleAudience",
	"people segment":       "PeopleAudience",
	"research audience":    "Researcher",
	"researcher":           "Researcher",
	"researcher audience":  "Researcher",
	"student audience":     "EducationalAudience",
}

var batch35Categories = map[string]string{
	"BusinessAudience":    "knowledge",
	"EducationalAudience": "knowledge",
	"MedicalAudience":     "health",
	"ParentAudience":      "knowledge",
	"PeopleAudience":      "knowledge",
	"Researcher":          "knowledge",
}

var batch35Projections = map[string][]string{
	"PeopleAudience":      {"Audience", "Intangible", "Thing"},
	"ParentAudience":      {"PeopleAudience", "Audience", "Intangible", "Thing"},
	"BusinessAudience":    {"Audience", "Intangible", "Thing"},
	"EducationalAudience": {"Audience", "Intangible", "Thing"},
	"MedicalAudience":     {"PeopleAudience", "Audience", "Intangible", "Thing"},
	"Researcher":          {"Audience", "Intangible", "Thing"},
}

func TestBatch35Upstream(t *testing.T) {
	assertBatchUpstream(t, batch35Types, batch35Parents, batch35SchemaParents, batch35Flattened, nil)
}

func TestBatch35TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch35Types, batch35Parents, batch35Categories,
		map[string]int{"health": 1, "knowledge": 5})
}

func TestBatch35ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch35Projections)
}

func TestBatch35IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch35Types)
}

func TestBatch35AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch35Types, batch35Aliases)
}

func TestBatch35ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch35NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch35Types)
}

// Batch 35 adds Intangible/StructuredValue descendants that no declared
// relationship branch names, so the chained 701-type tip keeps pack 1.27.0's
// pair count: 133,224 pre-dedup / 129,448 deduped pairs (88.8% of the
// 150,000-pair budget).
func TestBatch35Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch35Types, map[string]bool{})
	assertBatchPairBudget(t, 129_448, 133_224)
}

func TestBatch35BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
