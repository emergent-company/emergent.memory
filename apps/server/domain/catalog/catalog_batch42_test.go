package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch42Types is batch 42: the CreditCard alias migration (1.35.0).
// File: finance.yaml.
var batch42Types = []string{"CreditCard"}

var batch42Parents = map[string]string{
	"CreditCard": "PaymentCard",
}

// batch42SchemaParents records the schema.org rdfs:subClassOf parents.
var batch42SchemaParents = map[string][]string{
	"CreditCard": {"LoanOrCredit", "PaymentCard"},
}

// batch42Flattened records the multi-parent branch the catalogue drops. Both
// upstream parents are FinancialProduct descendants, so anchoring at PaymentCard
// keeps the same FinancialProduct -> Service -> Thing chain and edges.
var batch42Flattened = map[string][]string{
	"CreditCard": {"LoanOrCredit"},
}

var batch42Aliases = map[string]string{
	"credit card":         "CreditCard",
	"credit card account": "CreditCard",
	"revolving credit":    "CreditCard",
}

var batch42Categories = map[string]string{
	"CreditCard": "finance",
}

var batch42Projections = map[string][]string{
	"CreditCard": {"PaymentCard", "FinancialProduct", "Service", "Thing"},
}

func TestBatch42Upstream(t *testing.T) {
	assertBatchUpstream(t, batch42Types, batch42Parents, batch42SchemaParents,
		batch42Flattened, nil)
}

func TestBatch42TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch42Types, batch42Parents, batch42Categories,
		map[string]int{"finance": 1})
}

func TestBatch42ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch42Projections)
}

func TestBatch42IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch42Types)
}

func TestBatch42AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch42Types, batch42Aliases)
	assertAliasMigrated(t, "PaymentCard", []string{"payment card", "debit card"},
		"CreditCard", "credit card")
	for query, want := range map[string]string{
		"payment card": "PaymentCard",
		"debit card":   "PaymentCard",
	} {
		got := ResolveTypes(loadCat(t), query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

func TestBatch42ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch42NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch42Types)
}

func TestBatch42CardProperties(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "CreditCard")
	require.True(t, ok)
	for _, field := range []string{
		"name", "network", "last_four", "expiry_date", "credit_limit",
		"interest_rate", "issuer_name", "currency",
	} {
		require.Contains(t, d.Type.Properties, field, "CreditCard must declare %s", field)
	}
	require.NotContains(t, d.Type.Properties, "card_type",
		"CreditCard must not repeat PaymentCard's card_type; card is a credential token")
	require.ElementsMatch(t, []string{"name"}, d.Type.Required)
}

// Measured on pack 1.34.0 (701 types, 133,224 pre-dedup / 129,448 deduped pairs):
// CreditCard is a Service descendant through PaymentCard, so the batch expands
// provided_by by one source x 155 Person/Organization descendants: +155 pre-dedup
// and +155 deduped, to 133,379 / 129,603 (88.9% of the 150,000-pair budget).
func TestBatch42Relationships(t *testing.T) {
	assertHasRelationshipPair(t, "provided_by", "CreditCard", "Organization")
	assertNoNewRelationshipForBatch(t, batch42Types, map[string]bool{
		"provided_by": true,
	})
	assertBatchPairBudget(t, 129_603, 133_379)
}

func TestBatch42BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
