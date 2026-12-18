package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch29Types is batch 29: professional, financial and online organizations.
var batch29Types = []string{
	"AccountingService", "Attorney", "LegalService", "Notary", "InsuranceAgency",
	"BankOrCreditUnion", "AutomatedTeller", "RealEstateAgent", "OnlineBusiness",
	"OnlineMarketplace", "OnlineStore", "Cooperative", "FundingAgency",
	"FundingScheme", "ResearchOrganization", "PoliticalParty", "LibrarySystem",
	"SearchRescueOrganization", "SportsOrganization",
}

var batch29Parents = map[string]string{
	"AccountingService":        "FinancialService",
	"Attorney":                 "LegalService",
	"LegalService":             "LocalBusiness",
	"Notary":                   "LegalService",
	"InsuranceAgency":          "FinancialService",
	"BankOrCreditUnion":        "FinancialService",
	"AutomatedTeller":          "FinancialService",
	"RealEstateAgent":          "LocalBusiness",
	"OnlineBusiness":           "Organization",
	"OnlineMarketplace":        "OnlineStore",
	"OnlineStore":              "OnlineBusiness",
	"Cooperative":              "Organization",
	"FundingAgency":            "Project",
	"FundingScheme":            "Organization",
	"ResearchOrganization":     "Organization",
	"PoliticalParty":           "Organization",
	"LibrarySystem":            "Organization",
	"SearchRescueOrganization": "Organization",
	"SportsOrganization":       "Organization",
}

var batch29SchemaParents = map[string][]string{
	"AccountingService":        {"FinancialService"},
	"Attorney":                 {"LegalService"},
	"LegalService":             {"LocalBusiness"},
	"Notary":                   {"LegalService"},
	"InsuranceAgency":          {"FinancialService"},
	"BankOrCreditUnion":        {"FinancialService"},
	"AutomatedTeller":          {"FinancialService"},
	"RealEstateAgent":          {"LocalBusiness"},
	"OnlineBusiness":           {"Organization"},
	"OnlineMarketplace":        {"OnlineStore"},
	"OnlineStore":              {"OnlineBusiness"},
	"Cooperative":              {"Organization"},
	"FundingAgency":            {"Project"},
	"FundingScheme":            {"Organization"},
	"ResearchOrganization":     {"Organization"},
	"PoliticalParty":           {"Organization"},
	"LibrarySystem":            {"Organization"},
	"SearchRescueOrganization": {"Organization"},
	"SportsOrganization":       {"Organization"},
}

var batch29Aliases = map[string]string{
	"accounting service":             "AccountingService",
	"accountancy":                    "AccountingService",
	"accountant":                     "AccountingService",
	"bookkeeping service":            "AccountingService",
	"attorney":                       "Attorney",
	"lawyer":                         "Attorney",
	"legal counsel":                  "Attorney",
	"solicitor":                      "Attorney",
	"legal service":                  "LegalService",
	"legal services":                 "LegalService",
	"legal practice":                 "LegalService",
	"legal consultancy":              "LegalService",
	"notary":                         "Notary",
	"notary public":                  "Notary",
	"public notary":                  "Notary",
	"insurance agency":               "InsuranceAgency",
	"insurance broker":               "InsuranceAgency",
	"insurance agent":                "InsuranceAgency",
	"bank":                           "BankOrCreditUnion",
	"credit union":                   "BankOrCreditUnion",
	"bank or credit union":           "BankOrCreditUnion",
	"retail bank":                    "BankOrCreditUnion",
	"automated teller":               "AutomatedTeller",
	"atm":                            "AutomatedTeller",
	"cash machine":                   "AutomatedTeller",
	"cashpoint":                      "AutomatedTeller",
	"real estate agent":              "RealEstateAgent",
	"realtor":                        "RealEstateAgent",
	"estate agent":                   "RealEstateAgent",
	"property agent":                 "RealEstateAgent",
	"online business":                "OnlineBusiness",
	"e-commerce business":            "OnlineBusiness",
	"internet business":              "OnlineBusiness",
	"online company":                 "OnlineBusiness",
	"online store":                   "OnlineStore",
	"e-commerce site":                "OnlineStore",
	"ecommerce store":                "OnlineStore",
	"web store":                      "OnlineStore",
	"online marketplace":             "OnlineMarketplace",
	"e-commerce marketplace":         "OnlineMarketplace",
	"marketplace platform":           "OnlineMarketplace",
	"online market":                  "OnlineMarketplace",
	"cooperative":                    "Cooperative",
	"co-op":                          "Cooperative",
	"cooperative organization":       "Cooperative",
	"worker cooperative":             "Cooperative",
	"funding agency":                 "FundingAgency",
	"grant agency":                   "FundingAgency",
	"funding body":                   "FundingAgency",
	"grantmaker":                     "FundingAgency",
	"funding scheme":                 "FundingScheme",
	"grant program":                  "FundingScheme",
	"funding program":                "FundingScheme",
	"grant scheme":                   "FundingScheme",
	"research organization":          "ResearchOrganization",
	"research institute":             "ResearchOrganization",
	"research centre":                "ResearchOrganization",
	"research center":                "ResearchOrganization",
	"political party":                "PoliticalParty",
	"political movement":             "PoliticalParty",
	"political organization":         "PoliticalParty",
	"library system":                 "LibrarySystem",
	"public library system":          "LibrarySystem",
	"library network":                "LibrarySystem",
	"library consortium":             "LibrarySystem",
	"search and rescue organization": "SearchRescueOrganization",
	"search and rescue":              "SearchRescueOrganization",
	"rescue organization":            "SearchRescueOrganization",
	"sar organization":               "SearchRescueOrganization",
	"sports organization":            "SportsOrganization",
	"sports association":             "SportsOrganization",
	"sports governing body":          "SportsOrganization",
	"sports federation":              "SportsOrganization",
}

var batch29Categories = map[string]string{
	"AccountingService":        "finance",
	"Attorney":                 "organization",
	"LegalService":             "organization",
	"Notary":                   "organization",
	"InsuranceAgency":          "finance",
	"BankOrCreditUnion":        "finance",
	"AutomatedTeller":          "finance",
	"RealEstateAgent":          "commerce",
	"OnlineBusiness":           "commerce",
	"OnlineMarketplace":        "commerce",
	"OnlineStore":              "commerce",
	"Cooperative":              "organization",
	"FundingAgency":            "organization",
	"FundingScheme":            "organization",
	"ResearchOrganization":     "knowledge",
	"PoliticalParty":           "organization",
	"LibrarySystem":            "organization",
	"SearchRescueOrganization": "organization",
	"SportsOrganization":       "organization",
}

var batch29Projections = map[string][]string{
	"AccountingService":        {"FinancialService", "LocalBusiness", "Organization", "Thing"},
	"Attorney":                 {"LegalService", "LocalBusiness", "Organization", "Thing"},
	"LegalService":             {"LocalBusiness", "Organization", "Thing"},
	"Notary":                   {"LegalService", "LocalBusiness", "Organization", "Thing"},
	"InsuranceAgency":          {"FinancialService", "LocalBusiness", "Organization", "Thing"},
	"BankOrCreditUnion":        {"FinancialService", "LocalBusiness", "Organization", "Thing"},
	"AutomatedTeller":          {"FinancialService", "LocalBusiness", "Organization", "Thing"},
	"RealEstateAgent":          {"LocalBusiness", "Organization", "Thing"},
	"OnlineBusiness":           {"Organization", "Thing"},
	"OnlineMarketplace":        {"OnlineStore", "OnlineBusiness", "Organization", "Thing"},
	"OnlineStore":              {"OnlineBusiness", "Organization", "Thing"},
	"Cooperative":              {"Organization", "Thing"},
	"FundingAgency":            {"Project", "Thing"},
	"FundingScheme":            {"Organization", "Thing"},
	"ResearchOrganization":     {"Organization", "Thing"},
	"PoliticalParty":           {"Organization", "Thing"},
	"LibrarySystem":            {"Organization", "Thing"},
	"SearchRescueOrganization": {"Organization", "Thing"},
	"SportsOrganization":       {"Organization", "Thing"},
}

func TestBatch29Upstream(t *testing.T) {
	assertBatchUpstream(t, batch29Types, batch29Parents, batch29SchemaParents, nil, nil)
}

func TestBatch29TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch29Types, batch29Parents, batch29Categories,
		map[string]int{"commerce": 4, "finance": 4, "knowledge": 1, "organization": 10})
}

func TestBatch29ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch29Projections)
}

func TestBatch29IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch29Types)
}

func TestBatch29AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch29Types, batch29Aliases)
	assertAliasMigrated(t, "FinancialService",
		[]string{"financial service", "financial institution", "insurance company"},
		"BankOrCreditUnion", "bank", "credit union")
	for query, want := range map[string]string{
		"financial service":     "FinancialService",
		"financial institution": "FinancialService",
		"insurance company":     "FinancialService",
	} {
		got := ResolveTypes(loadCat(t), query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s", query, got[0].Name)
	}
}

// TestBatch29AttorneyKept records why Attorney is imported despite schema.org's
// prose comment calling it deprecated: the vocabulary snapshot checked for this
// batch carries neither owl:deprecated nor schema:supersededBy on Attorney, so it
// stays a LegalService child.
func TestBatch29AttorneyKept(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "Attorney")
	require.True(t, ok)
	require.Equal(t, "LegalService", d.Type.Parent)
}

func TestBatch29ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch29NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch29Types)
}

// Measured on pack 1.21.0 (578 types, 93,067 pre-dedup / 90,227 deduped pairs):
// batch 29 moves the tip to 597 types and 108,016 / 104,744 (+14,949 pre-dedup,
// +14,517 deduped), 72.0% of the 150,000-pair ancestry budget.
func TestBatch29Relationships(t *testing.T) {
	for _, pair := range []struct{ name, source, target string }{
		{"located_at", "LegalService", "Cemetery"},
		{"parent_organization", "Attorney", "LegalService"},
		{"founder", "Attorney", "Person"},
		{"authored_by", "CreativeWork", "OnlineMarketplace"},
		{"works_for", "Person", "BankOrCreditUnion"},
		{"member_of", "Person", "Cooperative"},
		{"made_by", "Product", "ResearchOrganization"},
		{"works_on", "Person", "FundingAgency"},
		{"produces", "OnlineStore", "Product"},
	} {
		assertHasRelationshipPair(t, pair.name, pair.source, pair.target)
	}

	expanding := map[string]bool{
		"authored_by":         true,
		"founder":             true,
		"parent_organization": true,
		"located_at":          true,
		"organized_by":        true,
		"provided_by":         true,
		"made_by":             true,
		"offered_by":          true,
		"has_certification":   true,
		"works_for":           true,
		"member_of":           true,
		"produced_by":         true,
		"performed_by":        true,
		"grant_to":            true,
		"employed_at":         true,
		"placed_by":           true,
		"funding_round_of":    true,
		"produces":            true,
		"has_project":         true,
		"uses_technology":     true,
		"works_on":            true,
		"funded_by":           true,
	}
	assertNoNewRelationshipForBatch(t, batch29Types, expanding)
	assertBatchPairBudget(t, 104_744, 108_016)
}

func TestBatch29BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
