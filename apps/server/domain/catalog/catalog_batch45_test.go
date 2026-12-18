package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch45Types is batch 45: the pending biological taxonomy class (1.38.0).
// File: biochem.yaml.
var batch45Types = []string{"Taxon"}

var batch45Parents = map[string]string{
	"Taxon": "Thing",
}

// batch45SchemaParents records the schema.org rdfs:subClassOf parent. Taxon is
// a pending.schema.org class sourced from bioschemas.org with Thing as its only
// schema.org parent, so nothing is flattened.
var batch45SchemaParents = map[string][]string{
	"Taxon": {"Thing"},
}

var batch45Aliases = map[string]string{
	"taxon":            "Taxon",
	"biological taxon": "Taxon",
	"organism taxon":   "Taxon",
	"taxonomic group":  "Taxon",
}

var batch45Categories = map[string]string{
	"Taxon": "health",
}

var batch45Projections = map[string][]string{
	"Taxon": {"Thing"},
}

func TestBatch45Upstream(t *testing.T) {
	assertBatchUpstream(t, batch45Types, batch45Parents, batch45SchemaParents, nil, nil)
}

func TestBatch45TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch45Types, batch45Parents, batch45Categories,
		map[string]int{"health": 1})
}

func TestBatch45ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch45Projections)
}

func TestBatch45IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch45Types)
}

func TestBatch45AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch45Types, batch45Aliases)
}

func TestBatch45ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch45NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch45Types)
}

func TestBatch45Properties(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "Taxon")
	require.True(t, ok, "detail of Taxon")
	for _, field := range []string{
		"name", "description", "parent_taxon", "child_taxon", "taxon_rank",
		"has_defined_term", "url",
	} {
		require.Contains(t, d.Type.Properties, field, "Taxon must declare %s", field)
	}
	require.ElementsMatch(t, []string{"name"}, d.Type.Required)
}

// Measured on pack 1.37.0 (709 types, 133,379 pre-dedup / 129,603 deduped
// pairs): Taxon anchors directly under Thing, which no declared relationship
// expands, so the batch adds no ancestry pairs and the budget counts stay at
// 133,379 / 129,603 (88.9% of the 150,000-pair budget).
func TestBatch45Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch45Types, map[string]bool{})
	assertBatchPairBudget(t, 129_603, 133_379)
}

func TestBatch45BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
