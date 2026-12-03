package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch20Types is the batch-20 expansion: the investment and deposit shapes, the
// payment and currency services, the two incentive kinds, a media subscription,
// merchant return terms, the two offer directions, demand, the food and web
// services, a game server and an energy-consumption record.
var batch20Types = []string{
	// finance.yaml — money held and lent
	"InvestmentOrDeposit", "BrokerageAccount", "DepositAccount", "MortgageLoan",
	"CurrencyConversionService",
	// finance.yaml — how it is paid
	"PaymentMethod", "PaymentService", "FinancialIncentive", "MonetaryGrant",
	"HealthInsurancePlan",
	// commerce.yaml — subscriptions, return terms, offers and demand
	"MediaSubscription", "MerchantReturnPolicy",
	"MerchantReturnPolicySeasonalOverride", "OfferForLease", "OfferForPurchase",
	"Demand",
	// food.yaml, software.yaml, energy.yaml
	"FoodService", "GameServer", "WebAPI", "EnergyConsumptionDetails",
}

// batch20Parents pins each new type's anchor. Two classes are multi-parent
// upstream and each is documented in TestBatch20Flattenings:
//
//	DepositAccount -> BankAccount      (upstream: BankAccount + InvestmentOrDeposit)
//	PaymentService -> FinancialProduct (upstream: FinancialProduct + PaymentMethod)
//
// DepositAccount's flattening costs nothing: BankAccount and InvestmentOrDeposit
// are both FinancialProduct descendants here, so the dropped branch carries the
// same FinancialProduct -> Service -> Thing chain the anchor does. PaymentService is the batch's only lossy flattening -- PaymentMethod
// is Intangible in this catalogue, so anchoring there would trade the Service
// chain (and provided_by) for the Intangible one -- and it is anchored at the
// branch that carries the edges, exactly as batch 18 anchored SequentialArt at
// Book rather than VisualArtwork.
//
// CreditCard is not in the batch: it is multi-parent upstream (LoanOrCredit +
// PaymentCard) *and* its name is the phrase PaymentCard already answers to, so a
// type by that name takes the generic "credit card" query away from the installed
// owner. It is recorded as held in docs/plans/schemaorg-catalog-remaining.md,
// like EmailMessage in batch 18.
var batch20Parents = map[string]string{
	"InvestmentOrDeposit":                  "FinancialProduct",
	"BrokerageAccount":                     "InvestmentOrDeposit",
	"DepositAccount":                       "BankAccount",
	"MortgageLoan":                         "LoanOrCredit",
	"MediaSubscription":                    "Intangible",
	"CurrencyConversionService":            "FinancialProduct",
	"PaymentMethod":                        "Intangible",
	"PaymentService":                       "FinancialProduct",
	"FinancialIncentive":                   "Intangible",
	"MonetaryGrant":                        "Grant",
	"HealthInsurancePlan":                  "Intangible",
	"MerchantReturnPolicy":                 "Intangible",
	"MerchantReturnPolicySeasonalOverride": "Intangible",
	"OfferForLease":                        "Offer",
	"OfferForPurchase":                     "Offer",
	"Demand":                               "Intangible",
	"FoodService":                          "Service",
	"GameServer":                           "Intangible",
	"WebAPI":                               "Service",
	"EnergyConsumptionDetails":             "Intangible",
}

// batch20SchemaParents is every rdfs:subClassOf each new type has in schema.org,
// read from the vocabulary snapshot rather than from this catalogue.
var batch20SchemaParents = map[string][]string{
	"InvestmentOrDeposit":                  {"FinancialProduct"},
	"BrokerageAccount":                     {"InvestmentOrDeposit"},
	"DepositAccount":                       {"BankAccount", "InvestmentOrDeposit"},
	"MortgageLoan":                         {"LoanOrCredit"},
	"MediaSubscription":                    {"Intangible"},
	"CurrencyConversionService":            {"FinancialProduct"},
	"PaymentMethod":                        {"Intangible"},
	"PaymentService":                       {"FinancialProduct", "PaymentMethod"},
	"FinancialIncentive":                   {"Intangible"},
	"MonetaryGrant":                        {"Grant"},
	"HealthInsurancePlan":                  {"Intangible"},
	"MerchantReturnPolicy":                 {"Intangible"},
	"MerchantReturnPolicySeasonalOverride": {"Intangible"},
	"OfferForLease":                        {"Offer"},
	"OfferForPurchase":                     {"Offer"},
	"Demand":                               {"Intangible"},
	"FoodService":                          {"Service"},
	"GameServer":                           {"Intangible"},
	"WebAPI":                               {"Service"},
	"EnergyConsumptionDetails":             {"Intangible"},
}

// TestBatch20Flattenings holds the batch to the anchor it documents: every new
// type's catalogue parent must be one of its schema.org parents, and the set of
// multi-parent types must be exactly the two the flattening table names.
func TestBatch20Flattenings(t *testing.T) {
	cat := loadCat(t)

	documented := map[string]string{
		// DepositAccount: also an InvestmentOrDeposit upstream, which is itself a
		// FinancialProduct descendant here, so the drop costs no pair.
		"DepositAccount": "BankAccount",
		// PaymentService: also a PaymentMethod upstream. PaymentMethod is
		// Intangible, so this is the one flattening that changes the chain; the
		// Service branch is the one that owns provided_by.
		"PaymentService": "FinancialProduct",
	}

	var multiParent []string
	for _, name := range batch20Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		schemaParents := batch20SchemaParents[name]
		require.NotEmpty(t, schemaParents, "%s has no recorded schema.org parent", name)
		require.Contains(t, schemaParents, d.Type.Parent,
			"%s is anchored at %s, which is not one of its schema.org parents %v",
			name, d.Type.Parent, schemaParents)
		require.Equal(t, batch20Parents[name], d.Type.Parent,
			"%s must be anchored at %s", name, batch20Parents[name])
		if len(schemaParents) > 1 {
			multiParent = append(multiParent, name)
		}
	}

	require.ElementsMatch(t, []string{"DepositAccount", "PaymentService"}, multiParent,
		"exactly the two documented types have more than one schema.org parent")

	for name, wantParent := range documented {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantParent, d.Type.Parent, "%s must be anchored at %s", name, wantParent)
		require.Greater(t, len(batch20SchemaParents[name]), 1,
			"%s must still have more than one schema.org parent, or this pin is stale", name)
	}
}

// batch20Aliases is every alias the batch introduces, mapped to its canonical
// type. "credit card" and "mortgage" are deliberately absent: PaymentCard owns
// the first and LoanOrCredit the second, and a batch may not take a word an
// installed type already answers to. "credit card" is also the phrase that keeps
// CreditCard out of the batch entirely: a type by that name outranks the alias.
var batch20Aliases = map[string]string{
	"investment":                 "InvestmentOrDeposit",
	"deposit":                    "InvestmentOrDeposit",
	"investment product":         "InvestmentOrDeposit",
	"brokerage account":          "BrokerageAccount",
	"brokerage":                  "BrokerageAccount",
	"trading account":            "BrokerageAccount",
	"deposit account":            "DepositAccount",
	"term deposit":               "DepositAccount",
	"time deposit":               "DepositAccount",
	"mortgage loan":              "MortgageLoan",
	"home loan":                  "MortgageLoan",
	"residential mortgage":       "MortgageLoan",
	"currency conversion":        "CurrencyConversionService",
	"foreign exchange":           "CurrencyConversionService",
	"fx service":                 "CurrencyConversionService",
	"payment method":             "PaymentMethod",
	"payment instrument":         "PaymentMethod",
	"means of payment":           "PaymentMethod",
	"payment service":            "PaymentService",
	"payment provider":           "PaymentService",
	"payment processor":          "PaymentService",
	"financial incentive":        "FinancialIncentive",
	"incentive scheme":           "FinancialIncentive",
	"monetary grant":             "MonetaryGrant",
	"cash grant":                 "MonetaryGrant",
	"funding award":              "MonetaryGrant",
	"health insurance plan":      "HealthInsurancePlan",
	"health plan":                "HealthInsurancePlan",
	"medical insurance":          "HealthInsurancePlan",
	"media subscription":         "MediaSubscription",
	"subscription":               "MediaSubscription",
	"content subscription":       "MediaSubscription",
	"return policy":              "MerchantReturnPolicy",
	"merchant return policy":     "MerchantReturnPolicy",
	"returns policy":             "MerchantReturnPolicy",
	"seasonal return policy":     "MerchantReturnPolicySeasonalOverride",
	"seasonal override":          "MerchantReturnPolicySeasonalOverride",
	"holiday return policy":      "MerchantReturnPolicySeasonalOverride",
	"lease offer":                "OfferForLease",
	"offer for lease":            "OfferForLease",
	"rental offer":               "OfferForLease",
	"purchase offer":             "OfferForPurchase",
	"offer for purchase":         "OfferForPurchase",
	"sale offer":                 "OfferForPurchase",
	"demand":                     "Demand",
	"market demand":              "Demand",
	"food service":               "FoodService",
	"catering service":           "FoodService",
	"food provider":              "FoodService",
	"game server":                "GameServer",
	"multiplayer server":         "GameServer",
	"web api":                    "WebAPI",
	"web service":                "WebAPI",
	"http api":                   "WebAPI",
	"energy consumption details": "EnergyConsumptionDetails",
	"energy consumption":         "EnergyConsumptionDetails",
	"energy use":                 "EnergyConsumptionDetails",
}

// batch20Categories pins the browse facet each row lands in.
var batch20Categories = map[string]string{
	"InvestmentOrDeposit":                  "finance",
	"BrokerageAccount":                     "finance",
	"DepositAccount":                       "finance",
	"MortgageLoan":                         "finance",
	"CurrencyConversionService":            "finance",
	"PaymentMethod":                        "finance",
	"PaymentService":                       "finance",
	"FinancialIncentive":                   "finance",
	"MonetaryGrant":                        "finance",
	"HealthInsurancePlan":                  "finance",
	"MediaSubscription":                    "commerce",
	"MerchantReturnPolicy":                 "commerce",
	"MerchantReturnPolicySeasonalOverride": "commerce",
	"OfferForLease":                        "commerce",
	"OfferForPurchase":                     "commerce",
	"Demand":                               "commerce",
	"FoodService":                          "food",
	"GameServer":                           "software",
	"WebAPI":                               "software",
	"EnergyConsumptionDetails":             "energy",
}

// TestBatch20TypesAndFacets holds every new type to the browse shape the UI reads
// and pins the facet counts the batch produces.
func TestBatch20TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch20Types, 20)

	names := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}

	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	wantCategory := map[string]bool{
		"finance": true, "commerce": true, "food": true, "software": true, "energy": true,
	}
	facets := map[string]int{}
	for _, name := range batch20Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-20 type %s", name)

		require.Equal(t, batch20Parents[name], ty.Parent, "%s parent", name)
		require.True(t, names[ty.Parent], "type %s has unresolved parent %s", name, ty.Parent)

		require.Equal(t, batch20Categories[name], ty.Category, "%s category", name)
		require.True(t, wantCategory[ty.Category], "%s has unexpected category %q", name, ty.Category)

		require.NotEmpty(t, ty.Label, "%s has no label", name)

		desc := strings.TrimSpace(ty.Description)
		require.NotEmpty(t, desc, "%s has no description", name)
		require.True(t, strings.HasSuffix(desc, "."),
			"%s description must end in '.': %q", name, desc)
		require.NotContains(t, desc, ". ",
			"%s description must be one sentence: %q", name, desc)

		require.NotEmpty(t, ty.Labels, "%s has no aliases", name)
		require.LessOrEqual(t, len(ty.Labels), 4, "%s has too many aliases", name)
		for _, alias := range ty.Labels {
			require.Equal(t, strings.ToLower(alias), alias,
				"%s alias %q must be lowercase", name, alias)
			require.False(t, names[alias],
				"%s alias %q is also a type name; that word needs a migration", name, alias)
		}

		icon, _ := ty.UI["icon"].(string)
		require.NotEmpty(t, icon, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
		color, _ := ty.UI["color"].(string)
		require.True(t, IsTypePaletteColor(color),
			"%s ships colour %q outside TypePalette", name, color)

		require.NotEmpty(t, ty.Properties, "%s has no properties", name)
		require.NotEmpty(t, ty.Required, "%s declares no required property", name)
		for _, field := range ty.Required {
			require.Contains(t, ty.Properties, field,
				"%s requires %q but does not declare it", name, field)
		}
		require.Contains(t, ty.Properties, "name", "%s must declare the name property", name)
		require.Equal(t, []string{"name"}, ty.Required, "%s must require exactly name", name)

		facets[ty.Category]++
	}

	// The facet counts these 20 rows produce.
	require.Equal(t, 10, facets["finance"], "finance facet contribution")
	require.Equal(t, 6, facets["commerce"], "commerce facet contribution")
	require.Equal(t, 1, facets["food"], "food facet contribution")
	require.Equal(t, 2, facets["software"], "software facet contribution")
	require.Equal(t, 1, facets["energy"], "energy facet contribution")

	got := List(cat, ListFilter{Limit: maxListLimit})
	catalogue := make(map[string]int, len(got.Categories))
	for _, c := range got.Categories {
		catalogue[c.Key] = c.Count
	}
	for category, want := range facets {
		require.GreaterOrEqual(t, catalogue[category], want,
			"%s facet lost types", category)
	}
}

// TestBatch20ProjectionChains pins the hops the new anchors add, so projecting a
// leaf carries every intermediate ancestor up to Thing. The DepositAccount case
// is the assertion that its flattening really dropped InvestmentOrDeposit while
// keeping the FinancialProduct chain; the PaymentService case is the assertion
// that the Intangible branch was dropped.
func TestBatch20ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"InvestmentOrDeposit":                  {"FinancialProduct", "Service", "Thing"},
		"BrokerageAccount":                     {"InvestmentOrDeposit", "FinancialProduct", "Service", "Thing"},
		"DepositAccount":                       {"BankAccount", "FinancialProduct", "Service", "Thing"},
		"MortgageLoan":                         {"LoanOrCredit", "FinancialProduct", "Service", "Thing"},
		"MediaSubscription":                    {"Intangible", "Thing"},
		"CurrencyConversionService":            {"FinancialProduct", "Service", "Thing"},
		"PaymentMethod":                        {"Intangible", "Thing"},
		"PaymentService":                       {"FinancialProduct", "Service", "Thing"},
		"FinancialIncentive":                   {"Intangible", "Thing"},
		"MonetaryGrant":                        {"Grant", "Thing"},
		"HealthInsurancePlan":                  {"Intangible", "Thing"},
		"MerchantReturnPolicy":                 {"Intangible", "Thing"},
		"MerchantReturnPolicySeasonalOverride": {"Intangible", "Thing"},
		"OfferForLease":                        {"Offer", "Thing"},
		"OfferForPurchase":                     {"Offer", "Thing"},
		"Demand":                               {"Intangible", "Thing"},
		"FoodService":                          {"Service", "Thing"},
		"GameServer":                           {"Intangible", "Thing"},
		"WebAPI":                               {"Service", "Thing"},
		"EnergyConsumptionDetails":             {"Intangible", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch20AliasOwnership pins the aliases the batch introduces and proves no
// existing type lost a word to it.
func TestBatch20AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	inBatch := make(map[string]bool, len(batch20Types))
	for _, name := range batch20Types {
		inBatch[name] = true
	}
	existing := make(map[string]string)
	for _, ty := range cat.Types {
		if inBatch[ty.Name] {
			continue
		}
		for _, alias := range ty.Labels {
			existing[alias] = ty.Name
		}
	}
	for alias, name := range batch20Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-20 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for query, want := range batch20Aliases {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}

	// The words the existing owners already had are still theirs -- including the
	// two this batch deliberately did not take: PaymentCard owns "credit card"
	// (which is why CreditCard is held, not imported) and LoanOrCredit owns
	// "mortgage".
	for query, want := range map[string]string{
		"credit card": "PaymentCard",
		"mortgage":    "LoanOrCredit",
		"grant":       "Grant",
		"offer":       "Offer",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

// TestBatch20IconsRenderable guards #1353 for the new types.
func TestBatch20IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch20Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-20 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch20Relationships pins the edges the batch gains through ancestry. No
// relationship is declared by the batch: every pair below is a consequence of the
// new types sitting under FinancialProduct/Service, Grant or Offer.
//
// Measured on pack 1.12.2 (425 types, 34,005 pairs) this batch moves the tip by
// +526 pairs, to 445 types and 34,531: provided_by +448 (eight new Service or
// FinancialProduct descendants x 56 providers), grant_to +56 (MonetaryGrant), and
// has_offer +22 (the two offer kinds x 11 offer-accepting types). Against
// batch 19's tip it is +526 as well -- batch 19 adds no type these declarations
// enumerate -- so the chained and standalone figures agree for this batch, unlike
// batch 17 and 18.
func TestBatch20Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// provided_by: Service -> Person / Organization.
		{"provided_by", "BrokerageAccount", "Organization"},
		{"provided_by", "DepositAccount", "Person"},
		{"provided_by", "MortgageLoan", "FinancialService"},
		{"provided_by", "CurrencyConversionService", "FinancialService"},
		{"provided_by", "PaymentService", "FinancialService"},
		{"provided_by", "FoodService", "Restaurant"},
		{"provided_by", "WebAPI", "Organization"},
		// grant_to: Grant -> Person / Organization.
		{"grant_to", "MonetaryGrant", "Person"},
		{"grant_to", "MonetaryGrant", "EducationalOrganization"},
		// has_offer: the offer-accepting types -> Offer.
		{"has_offer", "Product", "OfferForLease"},
		{"has_offer", "Product", "OfferForPurchase"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	perSource := map[string]int{}
	for _, r := range cat.Relationships {
		if r.Name == "provided_by" {
			perSource[r.SourceType]++
		}
	}
	for _, source := range []string{
		"InvestmentOrDeposit", "BrokerageAccount", "DepositAccount", "MortgageLoan",
		"CurrencyConversionService", "PaymentService", "FoodService", "WebAPI",
	} {
		// 56 = every Person and Organization descendant. A floor, not an equality.
		require.GreaterOrEqual(t, perSource[source], 56,
			"provided_by lost %s's provider pairs", source)
	}

	// The types parked on Intangible gain no provider: a payment method, a return
	// policy or a demand is not provided by an organization in this catalogue.
	for _, name := range []string{
		"PaymentMethod", "FinancialIncentive", "HealthInsurancePlan",
		"MediaSubscription", "MerchantReturnPolicy",
		"MerchantReturnPolicySeasonalOverride", "Demand", "GameServer",
		"EnergyConsumptionDetails",
	} {
		require.Zero(t, perSource[name], "%s must not be a provided_by source", name)
	}

	hasOffer := 0
	for _, r := range cat.Relationships {
		if r.Name == "has_offer" && (r.TargetType == "OfferForLease" || r.TargetType == "OfferForPurchase") {
			hasOffer++
		}
	}
	// 11 offer-accepting sources x 2 new offer kinds. A floor, not an equality.
	require.GreaterOrEqual(t, hasOffer, 22, "has_offer lost the new offer kinds")

	t.Logf("catalog total pairs: %d", len(cat.Relationships))
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
