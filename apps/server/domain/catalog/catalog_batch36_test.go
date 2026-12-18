package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch36Types is batch 36: learning, language and how-to items (1.29.0).
// File: education.yaml, software.yaml, structured.yaml, work.yaml.
var batch36Types = []string{
	"AlignmentObject", "CategoryCode", "ComputerLanguage", "Language",
	"OccupationalExperienceRequirements", "HowToItem", "HowToSupply", "HowToTool",
}

var batch36Parents = map[string]string{
	"AlignmentObject":                    "Intangible",
	"CategoryCode":                       "DefinedTerm",
	"ComputerLanguage":                   "Intangible",
	"HowToItem":                          "ListItem",
	"HowToSupply":                        "HowToItem",
	"HowToTool":                          "HowToItem",
	"Language":                           "Intangible",
	"OccupationalExperienceRequirements": "Intangible",
}

// batch36SchemaParents records the schema.org rdfs:subClassOf parents.
var batch36SchemaParents = map[string][]string{
	"AlignmentObject":                    {"Intangible"},
	"CategoryCode":                       {"DefinedTerm"},
	"ComputerLanguage":                   {"Intangible"},
	"HowToItem":                          {"ListItem"},
	"HowToSupply":                        {"HowToItem"},
	"HowToTool":                          {"HowToItem"},
	"Language":                           {"Intangible"},
	"OccupationalExperienceRequirements": {"Intangible"},
}

var batch36Aliases = map[string]string{
	"alignment object":                     "AlignmentObject",
	"category code":                        "CategoryCode",
	"category taxonomy":                    "CategoryCode",
	"coding language":                      "ComputerLanguage",
	"computer language":                    "ComputerLanguage",
	"curriculum alignment":                 "AlignmentObject",
	"educational alignment":                "AlignmentObject",
	"experience requirements":              "OccupationalExperienceRequirements",
	"how to item":                          "HowToItem",
	"how to supply":                        "HowToSupply",
	"how to tool":                          "HowToTool",
	"how-to item":                          "HowToItem",
	"how-to supply":                        "HowToSupply",
	"how-to tool":                          "HowToTool",
	"howto item":                           "HowToItem",
	"howto supply":                         "HowToSupply",
	"howto tool":                           "HowToTool",
	"human language":                       "Language",
	"language":                             "Language",
	"months of experience":                 "OccupationalExperienceRequirements",
	"natural language":                     "Language",
	"occupational experience requirements": "OccupationalExperienceRequirements",
	"programming language":                 "ComputerLanguage",
	"spoken language":                      "Language",
	"supply item":                          "HowToSupply",
	"taxonomy code":                        "CategoryCode",
	"tool item":                            "HowToTool",
}

var batch36Categories = map[string]string{
	"AlignmentObject":                    "education",
	"CategoryCode":                       "knowledge",
	"ComputerLanguage":                   "software",
	"HowToItem":                          "knowledge",
	"HowToSupply":                        "knowledge",
	"HowToTool":                          "knowledge",
	"Language":                           "knowledge",
	"OccupationalExperienceRequirements": "work",
}

var batch36Projections = map[string][]string{
	"AlignmentObject":                    {"Intangible", "Thing"},
	"CategoryCode":                       {"DefinedTerm", "Intangible", "Thing"},
	"ComputerLanguage":                   {"Intangible", "Thing"},
	"Language":                           {"Intangible", "Thing"},
	"OccupationalExperienceRequirements": {"Intangible", "Thing"},
	"HowToItem":                          {"ListItem", "Intangible", "Thing"},
	"HowToSupply":                        {"HowToItem", "ListItem", "Intangible", "Thing"},
	"HowToTool":                          {"HowToItem", "ListItem", "Intangible", "Thing"},
}

func TestBatch36Upstream(t *testing.T) {
	assertBatchUpstream(t, batch36Types, batch36Parents, batch36SchemaParents, nil, nil)
}

func TestBatch36TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch36Types, batch36Parents, batch36Categories,
		map[string]int{"education": 1, "knowledge": 5, "software": 1, "work": 1})
}

func TestBatch36ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch36Projections)
}

func TestBatch36IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch36Types)
}

func TestBatch36AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch36Types, batch36Aliases)
}

func TestBatch36ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch36NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch36Types)
}

// Batch 36 adds Intangible/StructuredValue descendants that no declared
// relationship branch names, so the chained 701-type tip keeps pack 1.27.0's
// pair count: 133,224 pre-dedup / 129,448 deduped pairs (88.8% of the
// 150,000-pair budget).
func TestBatch36Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch36Types, map[string]bool{})
	assertBatchPairBudget(t, 129_448, 133_224)
}

func TestBatch36BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
