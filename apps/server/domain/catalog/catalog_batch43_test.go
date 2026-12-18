package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch43Types is batch 43: the generic Series type and its alias migration
// (1.36.0). File: structured.yaml.
var batch43Types = []string{"Series"}

var batch43Parents = map[string]string{
	"Series": "Intangible",
}

// batch43SchemaParents records the schema.org rdfs:subClassOf parent. schema.org
// also declares CreativeWorkSeries and EventSeries under Series, but those
// installed types keep their existing parents in this batch.
var batch43SchemaParents = map[string][]string{
	"Series": {"Intangible"},
}

var batch43Aliases = map[string]string{
	"series":                 "Series",
	"series of items":        "Series",
	"group of related items": "Series",
	"item series":            "Series",
}

var batch43Categories = map[string]string{
	"Series": "knowledge",
}

var batch43Projections = map[string][]string{
	"Series": {"Intangible", "Thing"},
}

func TestBatch43Upstream(t *testing.T) {
	assertBatchUpstream(t, batch43Types, batch43Parents, batch43SchemaParents,
		map[string][]string{}, nil)
}

func TestBatch43TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch43Types, batch43Parents, batch43Categories,
		map[string]int{"knowledge": 1})
}

func TestBatch43ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch43Projections)
}

func TestBatch43IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch43Types)
}

func TestBatch43AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch43Types, batch43Aliases)
	assertAliasMigrated(t, "CreativeWorkSeries",
		[]string{"work series", "creative work series"}, "Series", "series")
	for query, want := range map[string]string{
		"series":               "Series",
		"work series":          "CreativeWorkSeries",
		"creative work series": "CreativeWorkSeries",
		"event series":         "EventSeries",
		"series of events":     "EventSeries",
		"tv series":            "TVSeries",
	} {
		got := ResolveTypes(loadCat(t), query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

func TestBatch43ExistingSeriesParentsUnchanged(t *testing.T) {
	cat := loadCat(t)
	for name, wantParent := range map[string]string{
		"CreativeWorkSeries": "CreativeWork",
		"EventSeries":        "Event",
	} {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantParent, d.Type.Parent, "%s parent must not be reparented", name)
		require.NotContains(t, d.Ancestors, "Series",
			"%s must not gain Series as an ancestor in an additive batch", name)
	}
}

func TestBatch43ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch43NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch43Types)
}

func TestBatch43SeriesProperties(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "Series")
	require.True(t, ok)
	for _, field := range []string{"name", "description", "start_date", "end_date", "url"} {
		require.Contains(t, d.Type.Properties, field, "Series must declare %s", field)
	}
	require.ElementsMatch(t, []string{"name"}, d.Type.Required)
}

// Measured on pack 1.35.0 (702 types, 133,379 pre-dedup / 129,603 deduped
// pairs): Series anchors under Intangible, which no declared relationship
// expands, so batch 43 adds no ancestry pairs and the budget counts stay at
// 133,379 / 129,603 (88.9% of the 150,000-pair budget).
func TestBatch43Relationships(t *testing.T) {
	assertNoNewRelationshipForBatch(t, batch43Types, map[string]bool{})
	assertBatchPairBudget(t, 129_603, 133_379)
}

func TestBatch43BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
