package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// batch28Types is batch 28: health and care businesses. All ten are new; none
// reparents an existing type.
var batch28Types = []string{
	"MedicalBusiness", "MedicalClinic", "Dentist", "Pharmacy", "Optician",
	"PhysiciansOffice", "IndividualPhysician", "CovidTestingFacility",
	"DiagnosticLab", "VeterinaryCare",
}

var batch28Parents = map[string]string{
	"MedicalBusiness":      "LocalBusiness",
	"MedicalClinic":        "MedicalBusiness",
	"Dentist":              "MedicalBusiness",
	"Pharmacy":             "MedicalBusiness",
	"Optician":             "MedicalBusiness",
	"PhysiciansOffice":     "Physician",
	"IndividualPhysician":  "Physician",
	"CovidTestingFacility": "MedicalClinic",
	"DiagnosticLab":        "MedicalOrganization",
	"VeterinaryCare":       "MedicalOrganization",
}

var batch28SchemaParents = map[string][]string{
	"MedicalBusiness":      {"LocalBusiness"},
	"MedicalClinic":        {"MedicalBusiness", "MedicalOrganization"},
	"Dentist":              {"LocalBusiness", "MedicalBusiness", "MedicalOrganization"},
	"Pharmacy":             {"MedicalBusiness", "MedicalOrganization"},
	"Optician":             {"MedicalBusiness"},
	"PhysiciansOffice":     {"Physician"},
	"IndividualPhysician":  {"Physician"},
	"CovidTestingFacility": {"MedicalClinic"},
	"DiagnosticLab":        {"MedicalOrganization"},
	"VeterinaryCare":       {"MedicalOrganization"},
}

// batch28FlattenedFrom records every dropped schema.org parent: MedicalClinic,
// Dentist and Pharmacy anchor at MedicalBusiness, dropping MedicalOrganization
// (and Dentist also drops LocalBusiness).
var batch28FlattenedFrom = map[string][]string{
	"MedicalClinic": {"MedicalOrganization"},
	"Dentist":       {"LocalBusiness", "MedicalOrganization"},
	"Pharmacy":      {"MedicalOrganization"},
}

var batch28Aliases = map[string]string{
	"medical business":       "MedicalBusiness",
	"medical practice":       "MedicalBusiness",
	"healthcare business":    "MedicalBusiness",
	"health business":        "MedicalBusiness",
	"medical clinic":         "MedicalClinic",
	"health clinic":          "MedicalClinic",
	"outpatient clinic":      "MedicalClinic",
	"walk-in clinic":         "MedicalClinic",
	"dentist":                "Dentist",
	"dental clinic":          "Dentist",
	"dental practice":        "Dentist",
	"dental office":          "Dentist",
	"pharmacy":               "Pharmacy",
	"drugstore":              "Pharmacy",
	"chemist":                "Pharmacy",
	"apothecary":             "Pharmacy",
	"optician":               "Optician",
	"optical shop":           "Optician",
	"opticians":              "Optician",
	"physician's office":     "PhysiciansOffice",
	"doctor's office":        "PhysiciansOffice",
	"medical office":         "PhysiciansOffice",
	"doctors office":         "PhysiciansOffice",
	"individual physician":   "IndividualPhysician",
	"private practitioner":   "IndividualPhysician",
	"family doctor":          "IndividualPhysician",
	"general practitioner":   "IndividualPhysician",
	"covid testing facility": "CovidTestingFacility",
	"covid testing site":     "CovidTestingFacility",
	"covid test center":      "CovidTestingFacility",
	"testing facility":       "CovidTestingFacility",
	"diagnostic lab":         "DiagnosticLab",
	"diagnostic laboratory":  "DiagnosticLab",
	"medical lab":            "DiagnosticLab",
	"medical laboratory":     "DiagnosticLab",
	"veterinary care":        "VeterinaryCare",
	"veterinarian":           "VeterinaryCare",
	"vet clinic":             "VeterinaryCare",
	"animal clinic":          "VeterinaryCare",
}

var batch28Categories = map[string]string{
	"MedicalBusiness":      "health",
	"MedicalClinic":        "health",
	"Dentist":              "health",
	"Pharmacy":             "health",
	"Optician":             "health",
	"PhysiciansOffice":     "health",
	"IndividualPhysician":  "health",
	"CovidTestingFacility": "health",
	"DiagnosticLab":        "health",
	"VeterinaryCare":       "health",
}

var batch28Projections = map[string][]string{
	"MedicalBusiness":      {"LocalBusiness", "Organization", "Thing"},
	"MedicalClinic":        {"MedicalBusiness", "LocalBusiness", "Organization", "Thing"},
	"Dentist":              {"MedicalBusiness", "LocalBusiness", "Organization", "Thing"},
	"Pharmacy":             {"MedicalBusiness", "LocalBusiness", "Organization", "Thing"},
	"Optician":             {"MedicalBusiness", "LocalBusiness", "Organization", "Thing"},
	"PhysiciansOffice":     {"Physician", "Person", "Thing"},
	"IndividualPhysician":  {"Physician", "Person", "Thing"},
	"CovidTestingFacility": {"MedicalClinic", "MedicalBusiness", "LocalBusiness", "Organization", "Thing"},
	"DiagnosticLab":        {"MedicalOrganization", "Organization", "Thing"},
	"VeterinaryCare":       {"MedicalOrganization", "Organization", "Thing"},
}

func TestBatch28UpstreamAndFlattening(t *testing.T) {
	assertBatchUpstream(t, batch28Types, batch28Parents, batch28SchemaParents,
		batch28FlattenedFrom, nil)
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	require.Equal(t, "Organization", byName["MedicalOrganization"].Parent)
	require.Equal(t, "LocalBusiness", byName["MedicalBusiness"].Parent)
	require.Equal(t, "Person", byName["Physician"].Parent)
}

func TestBatch28TypesAndFacets(t *testing.T) {
	assertBatchTypesAndFacets(t, batch28Types, batch28Parents, batch28Categories,
		map[string]int{"health": 10})
}

func TestBatch28ProjectionChains(t *testing.T) {
	assertBatchProjections(t, batch28Projections)
}

func TestBatch28IconsAndPalette(t *testing.T) {
	assertBatchIconsAndPalette(t, batch28Types)
}

func TestBatch28AliasOwnership(t *testing.T) {
	assertBatchAliases(t, batch28Types, batch28Aliases)
}

func TestBatch28ShadowedExactFieldsUnchanged(t *testing.T) {
	assertBatchShadowedExactFieldsUnchanged(t)
}

func TestBatch28NoCredentialProperties(t *testing.T) {
	assertBatchNoCredentialProperties(t, batch28Types)
}

// Measured on pack 1.20.0 (568 types, 85,347 pre-dedup / 82,747 deduped pairs):
// batch 28 moves the tip to 578 types and 93,067 / 90,227 (+7,720 pre-dedup,
// +7,480 deduped), 62.0% of the 150,000-pair ancestry budget.
func TestBatch28Relationships(t *testing.T) {
	for _, pair := range []struct{ name, source, target string }{
		{"located_at", "MedicalClinic", "Cemetery"},
		{"founder", "MedicalBusiness", "Person"},
		{"parent_organization", "MedicalClinic", "MedicalBusiness"},
		{"authored_by", "CreativeWork", "MedicalBusiness"},
		{"authored_by", "CreativeWork", "PhysiciansOffice"},
		{"works_for", "Person", "Pharmacy"},
		{"member_of", "Person", "DiagnosticLab"},
		{"made_by", "Product", "VeterinaryCare"},
		{"treats", "PhysiciansOffice", "Patient"},
		{"prescribed", "IndividualPhysician", "Drug"},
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
		"trip_origin":         true,
		"trip_destination":    true,
		"contained_in_place":  true,
		"home_location":       true,
		"content_location":    true,
		"directed_by":         true,
		"featured_actor":      true,
		"owned_by":            true,
		"holds_policy":        true,
		"spouse":              true,
		"parent":              true,
		"sibling":             true,
		"knows":               true,
		"colleague":           true,
		"works_on":            true,
		"treats":              true,
		"prescribed":          true,
	}
	assertNoNewRelationshipForBatch(t, batch28Types, expanding)
	assertBatchPairBudget(t, 90_227, 93_067)
}

func TestBatch28BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
