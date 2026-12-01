package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch11Types is the batch-11 expansion: the clinical entities schema.org hangs
// off MedicalEntity — signs and symptoms, causes and risk, indications and
// guidelines, the procedure and therapy branches, and the concrete tests.
var batch11Types = []string{
	// signs and symptoms
	"MedicalSignOrSymptom", "MedicalSign", "MedicalSymptom", "VitalSign",
	// cause, risk and guidance
	"MedicalCause", "MedicalRiskFactor", "MedicalRiskEstimator", "MedicalRiskScore",
	"MedicalContraindication", "MedicalGuideline",
	// indications
	"MedicalIndication", "TreatmentIndication", "PreventionIndication", "ApprovedIndication",
	// procedures and therapies
	"DiagnosticProcedure", "TherapeuticProcedure", "SurgicalProcedure", "PalliativeProcedure",
	"MedicalTherapy", "PhysicalTherapy", "OccupationalTherapy", "RadiationTherapy",
	"PsychologicalTreatment",
	// tests
	"BloodTest", "ImagingTest", "PathologyTest", "MedicalTestPanel",
}

// batch11Parents pins the declared parent of every batch-11 type. The sign and
// test types have a single schema.org parent each, so their entries repeat
// upstream rather than choosing between parents. One type in the batch is
// multi-parent upstream: PalliativeProcedure is also a MedicalTherapy and anchors
// at MedicalProcedure, so the therapy branch is the one not carried.
var batch11Parents = map[string]string{
	"MedicalSignOrSymptom":    "MedicalCondition",
	"MedicalSign":             "MedicalSignOrSymptom",
	"MedicalSymptom":          "MedicalSignOrSymptom",
	"VitalSign":               "MedicalSign",
	"MedicalCause":            "MedicalEntity",
	"MedicalRiskFactor":       "MedicalEntity",
	"MedicalRiskEstimator":    "MedicalEntity",
	"MedicalRiskScore":        "MedicalRiskEstimator",
	"MedicalContraindication": "MedicalEntity",
	"MedicalGuideline":        "MedicalEntity",
	"MedicalIndication":       "MedicalEntity",
	"TreatmentIndication":     "MedicalIndication",
	"PreventionIndication":    "MedicalIndication",
	"ApprovedIndication":      "MedicalIndication",
	"DiagnosticProcedure":     "MedicalProcedure",
	"TherapeuticProcedure":    "MedicalProcedure",
	"SurgicalProcedure":       "MedicalProcedure",
	"PalliativeProcedure":     "MedicalProcedure",
	"MedicalTherapy":          "TherapeuticProcedure",
	"PhysicalTherapy":         "MedicalTherapy",
	"OccupationalTherapy":     "MedicalTherapy",
	"RadiationTherapy":        "MedicalTherapy",
	"PsychologicalTreatment":  "TherapeuticProcedure",
	"BloodTest":               "MedicalTest",
	"ImagingTest":             "MedicalTest",
	"PathologyTest":           "MedicalTest",
	"MedicalTestPanel":        "MedicalTest",
}

// batch11Aliases is the discovery spelling each type absorbs. Every one is owned
// by exactly one type: the two words that already had an owner are migrated below,
// not duplicated. Batch 15 later moved "risk calculator" from MedicalRiskEstimator
// to MedicalRiskCalculator, so it is deliberately absent from this list.
var batch11Aliases = map[string][]string{
	"MedicalSignOrSymptom":    {"sign or symptom", "clinical finding"},
	"MedicalSign":             {"objective sign"},
	"MedicalSymptom":          {"symptom"},
	"MedicalCause":            {"causative agent", "disease cause"},
	"MedicalRiskFactor":       {"risk factor", "clinical risk factor"},
	"MedicalRiskEstimator":    {"risk estimator"},
	"MedicalRiskScore":        {"clinical risk score", "risk score"},
	"MedicalContraindication": {"contraindication"},
	"MedicalIndication":       {"clinical indication", "indication"},
	"TreatmentIndication":     {"therapeutic indication"},
	"PreventionIndication":    {"preventive indication"},
	"ApprovedIndication":      {"approved use"},
	"MedicalGuideline":        {"clinical guideline", "guideline"},
	"DiagnosticProcedure":     {"diagnostic workup"},
	"TherapeuticProcedure":    {"therapeutic intervention"},
	"SurgicalProcedure":       {"surgery"},
	"PalliativeProcedure":     {"palliative care"},
	"MedicalTherapy":          {"therapy"},
	"PhysicalTherapy":         {"physiotherapy", "rehabilitation therapy"},
	"OccupationalTherapy":     {"occupational rehabilitation"},
	"RadiationTherapy":        {"radiotherapy", "radiation oncology"},
	"PsychologicalTreatment":  {"psychotherapy", "counseling"},
	"BloodTest":               {"blood work"},
	"ImagingTest":             {"medical imaging", "diagnostic imaging"},
	"PathologyTest":           {"histopathology", "tissue pathology"},
	"MedicalTestPanel":        {"test panel", "lab panel"},
	"VitalSign":               {"vitals"},
}

func TestBatch11TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch11Types, 27)
	require.Len(t, batch11Parents, len(batch11Types),
		"every batch-11 type must pin its parent")

	for _, want := range batch11Types {
		require.True(t, hasType(cat.Types, want), "missing batch-11 type %s", want)
		d, ok := Detail(cat, want)
		require.True(t, ok, "detail of %s", want)
		require.Equal(t, batch11Parents[want], d.Type.Parent, "parent of %s", want)
	}

	// Every declared parent in the whole catalogue must resolve, not only the
	// batch's: a new type is the likeliest source of a dangling parent.
	names := map[string]bool{}
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for _, ty := range cat.Types {
		if ty.Parent != "" {
			require.True(t, names[ty.Parent], "type %s has unresolved parent %s", ty.Name, ty.Parent)
		}
	}

	// The health facet counts the 16 types the catalogue already had plus the 27
	// this batch adds. Later batches add health types of their own, so this is a
	// floor rather than an equality: batch 15 took the facet to 75.
	res := List(cat, ListFilter{Limit: maxListLimit})
	var health int
	for _, c := range res.Categories {
		if c.Key == "health" {
			health = c.Count
		}
	}
	require.GreaterOrEqual(t, health, 43, "health category facet count")
}

// TestBatch11ProjectionChains pins the hops batch 11 adds, so a projection of a
// leaf carries every intermediate ancestor up to Thing.
func TestBatch11ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"VitalSign":              {"MedicalSign", "MedicalSignOrSymptom", "MedicalCondition", "MedicalEntity", "Thing"},
		"MedicalSign":            {"MedicalSignOrSymptom", "MedicalCondition", "MedicalEntity", "Thing"},
		"MedicalSymptom":         {"MedicalSignOrSymptom", "MedicalCondition", "MedicalEntity", "Thing"},
		"MedicalRiskScore":       {"MedicalRiskEstimator", "MedicalEntity", "Thing"},
		"ApprovedIndication":     {"MedicalIndication", "MedicalEntity", "Thing"},
		"TreatmentIndication":    {"MedicalIndication", "MedicalEntity", "Thing"},
		"PreventionIndication":   {"MedicalIndication", "MedicalEntity", "Thing"},
		"SurgicalProcedure":      {"MedicalProcedure", "MedicalEntity", "Thing"},
		"DiagnosticProcedure":    {"MedicalProcedure", "MedicalEntity", "Thing"},
		"PalliativeProcedure":    {"MedicalProcedure", "MedicalEntity", "Thing"},
		"RadiationTherapy":       {"MedicalTherapy", "TherapeuticProcedure", "MedicalProcedure", "MedicalEntity", "Thing"},
		"PhysicalTherapy":        {"MedicalTherapy", "TherapeuticProcedure", "MedicalProcedure", "MedicalEntity", "Thing"},
		"OccupationalTherapy":    {"MedicalTherapy", "TherapeuticProcedure", "MedicalProcedure", "MedicalEntity", "Thing"},
		"PsychologicalTreatment": {"TherapeuticProcedure", "MedicalProcedure", "MedicalEntity", "Thing"},
		"BloodTest":              {"MedicalTest", "MedicalEntity", "Thing"},
		"ImagingTest":            {"MedicalTest", "MedicalEntity", "Thing"},
		"PathologyTest":          {"MedicalTest", "MedicalEntity", "Thing"},
		"MedicalTestPanel":       {"MedicalTest", "MedicalEntity", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch11Shape holds the browse shape the UI draws from: a label, one
// sentence of description, the health facet, a colour from the declared palette,
// at least one property and the minimal required set.
func TestBatch11Shape(t *testing.T) {
	cat := loadCat(t)
	for _, name := range batch11Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		ty := d.Type

		require.NotEmpty(t, ty.Label, "%s has no label", name)
		require.NotEmpty(t, ty.Description, "%s has no description", name)
		require.True(t, strings.HasSuffix(ty.Description, "."),
			"%s description must be one sentence ending in a period", name)
		require.NotContains(t, strings.TrimSuffix(ty.Description, "."), ". ",
			"%s description must be one sentence, not several", name)
		require.Equal(t, "health", ty.Category, "%s category", name)

		color, ok := ty.UI["color"].(string)
		require.True(t, ok, "%s has no ui.color", name)
		require.True(t, IsTypePaletteColor(color),
			"%s ships colour %q, which is not in TypePalette", name, color)

		require.NotEmpty(t, ty.Properties, "%s has no properties", name)
		require.Contains(t, ty.Properties, "name", "%s must repeat the name property", name)
		require.Equal(t, []string{"name"}, ty.Required, "%s required", name)

		for _, alias := range ty.Labels {
			require.Equal(t, strings.ToLower(alias), alias,
				"%s alias %q must be lowercase", name, alias)
			require.NotEqual(t, strings.ToLower(ty.Name), strings.ReplaceAll(alias, " ", ""),
				"%s repeats its own name as an alias", name)
		}
	}
}

// TestBatch11AliasOwnership pins both directions of the two alias migrations and
// proves every declared alias resolves to its own type. A new type whose name or
// alias equals an existing field steals that word deterministically, so the
// migration has to move the owner, not add a second claim.
func TestBatch11AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	got := ResolveTypes(cat, "surgery", 3)
	require.NotEmpty(t, got)
	require.Equal(t, "SurgicalProcedure", got[0].Name,
		"surgery must resolve to the surgical subtype, not the general procedure")

	surgical, ok := Detail(cat, "SurgicalProcedure")
	require.True(t, ok)
	require.Contains(t, surgical.Type.Labels, "surgery")
	procedure, ok := Detail(cat, "MedicalProcedure")
	require.True(t, ok)
	require.NotContains(t, procedure.Type.Labels, "surgery",
		"surgery migrated to SurgicalProcedure and must not stay on MedicalProcedure")

	got = ResolveTypes(cat, "risk factor", 3)
	require.NotEmpty(t, got)
	require.Equal(t, "MedicalRiskFactor", got[0].Name,
		"risk factor must resolve to the clinical type, not the engineering failure mode")

	riskFactor, ok := Detail(cat, "MedicalRiskFactor")
	require.True(t, ok)
	require.Contains(t, riskFactor.Type.Labels, "risk factor")
	failureMode, ok := Detail(cat, "FailureMode")
	require.True(t, ok)
	require.NotContains(t, failureMode.Type.Labels, "risk factor",
		"risk factor migrated to MedicalRiskFactor and must not stay on FailureMode")

	// Every declared batch-11 alias resolves to its own type.
	for name, aliases := range batch11Aliases {
		for _, alias := range aliases {
			got := ResolveTypes(cat, alias, 3)
			require.NotEmpty(t, got, "no match for %q", alias)
			require.Equal(t, name, got[0].Name,
				"alias %q resolved to %s, want %s", alias, got[0].Name, name)
		}
	}
}

// batch11RenamedLabelWords are the five words batch 11 took out of the label
// field when it renamed each label to mirror its type name. A label is also a
// resolution key, so each word has to survive as an explicit alias on the type
// that owns it: an exact alias outranks the partial match a future type whose
// label merely contains the word would otherwise win.
var batch11RenamedLabelWords = map[string]string{
	"sign or symptom":  "MedicalSignOrSymptom",
	"risk estimator":   "MedicalRiskEstimator",
	"risk score":       "MedicalRiskScore",
	"contraindication": "MedicalContraindication",
	"indication":       "MedicalIndication",
}

func TestBatch11RenamedLabelsKeepExactAlias(t *testing.T) {
	cat := loadCat(t)
	for word, name := range batch11RenamedLabelWords {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Contains(t, d.Type.Labels, word,
			"%s must own %q as an explicit alias, not only as a partial match", name, word)

		got := ResolveTypes(cat, word, 3)
		require.NotEmpty(t, got, "no match for %q", word)
		require.Equal(t, name, got[0].Name,
			"renamed label word %q resolved to %s, want %s", word, got[0].Name, name)
	}
}

// TestBatch11IconsRenderable guards the bug in #1353 for the new types: an icon
// outside the closed UI sets renders as a generic box.
func TestBatch11IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch11Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-11 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch11Relationships pins what this batch's ancestry reaches in the shipped
// data: the patient edge expands onto the four new MedicalCondition descendants,
// and the two types it does not reach stay out. Batch 11 declares no
// relationship, so these four pairs are the whole expanded-pair delta. A future
// batch that declares an edge naming MedicalEntity, MedicalProcedure or
// MedicalTest will legitimately add pairs here; that is a change to update this
// test, not a failure it is meant to prevent.
func TestBatch11Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, target := range []string{
		"MedicalSignOrSymptom", "MedicalSign", "MedicalSymptom", "VitalSign",
	} {
		require.True(t, hasPair(cat.Relationships, "has_condition", "Patient", target),
			"missing ancestry-expanded relationship has_condition Patient -> %s", target)
	}

	// The rest of the batch hangs off branches no shipped relationship names, so
	// landing them must not have brought any edge with it.
	for _, target := range []string{"MedicalRiskFactor", "BloodTest"} {
		require.False(t, hasPair(cat.Relationships, "has_condition", "Patient", target),
			"has_condition Patient -> %s must not exist; batch 11 adds no relationship declarations", target)
	}
}
