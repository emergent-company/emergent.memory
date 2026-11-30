package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch15Types is the batch-15 expansion: the anatomy vocabulary under
// AnatomicalStructure, the dosage and coding types under MedicalIntangible, and
// the lifestyle, guideline and study types under MedicalEntity, MedicalGuideline
// and MedicalStudy.
var batch15Types = []string{
	// anatomy
	"Vessel", "Artery", "Vein", "LymphaticVessel", "Bone", "BrainStructure",
	"Joint", "Ligament", "Muscle", "Nerve", "SuperficialAnatomy",
	// dosage and coding
	"MedicalIntangible", "DoseSchedule", "MaximumDoseSchedule",
	"RecommendedDoseSchedule", "ReportedDoseSchedule", "DrugCost",
	"DrugLegalStatus", "DrugStrength", "DDxElement", "MedicalConditionStage",
	"MedicalCode",
	// lifestyle and studies
	"LifestyleModification", "PhysicalActivity", "Diet", "ExercisePlan",
	"InfectiousDisease", "MedicalGuidelineContraindication",
	"MedicalGuidelineRecommendation", "MedicalObservationalStudy",
	"MedicalTrial", "MedicalRiskCalculator",
}

// batch15Parents pins the declared catalogue parent of every batch-15 type. The
// table is authoritative: three types are anchored at one of several schema.org
// parents (see batch15SchemaParents), and the other 29 repeat their single
// schema.org parent exactly.
var batch15Parents = map[string]string{
	"Vessel":                           "AnatomicalStructure",
	"Artery":                           "Vessel",
	"Vein":                             "Vessel",
	"LymphaticVessel":                  "Vessel",
	"Bone":                             "AnatomicalStructure",
	"BrainStructure":                   "AnatomicalStructure",
	"Joint":                            "AnatomicalStructure",
	"Ligament":                         "AnatomicalStructure",
	"Muscle":                           "AnatomicalStructure",
	"Nerve":                            "AnatomicalStructure",
	"SuperficialAnatomy":               "MedicalEntity",
	"MedicalIntangible":                "MedicalEntity",
	"DoseSchedule":                     "MedicalIntangible",
	"MaximumDoseSchedule":              "DoseSchedule",
	"RecommendedDoseSchedule":          "DoseSchedule",
	"ReportedDoseSchedule":             "DoseSchedule",
	"DrugCost":                         "MedicalEntity",
	"DrugLegalStatus":                  "MedicalIntangible",
	"DrugStrength":                     "MedicalIntangible",
	"DDxElement":                       "MedicalIntangible",
	"MedicalConditionStage":            "MedicalIntangible",
	"MedicalCode":                      "MedicalIntangible",
	"LifestyleModification":            "MedicalEntity",
	"PhysicalActivity":                 "LifestyleModification",
	"Diet":                             "LifestyleModification",
	"ExercisePlan":                     "PhysicalActivity",
	"InfectiousDisease":                "MedicalCondition",
	"MedicalGuidelineContraindication": "MedicalGuideline",
	"MedicalGuidelineRecommendation":   "MedicalGuideline",
	"MedicalObservationalStudy":        "MedicalStudy",
	"MedicalTrial":                     "MedicalStudy",
	"MedicalRiskCalculator":            "MedicalRiskEstimator",
}

// batch15SchemaParents is schema.org's rdfs:subClassOf set for each batch-15
// class, read mechanically from schemaorg-current.jsonld rather than by eye. It
// exists so the flattening can be checked instead of asserted: every catalogue
// parent must be a member of its schema.org set, and exactly the three documented
// types have more than one member.
var batch15SchemaParents = map[string][]string{
	"Vessel":                           {"AnatomicalStructure"},
	"Artery":                           {"Vessel"},
	"Vein":                             {"Vessel"},
	"LymphaticVessel":                  {"Vessel"},
	"Bone":                             {"AnatomicalStructure"},
	"BrainStructure":                   {"AnatomicalStructure"},
	"Joint":                            {"AnatomicalStructure"},
	"Ligament":                         {"AnatomicalStructure"},
	"Muscle":                           {"AnatomicalStructure"},
	"Nerve":                            {"AnatomicalStructure"},
	"SuperficialAnatomy":               {"MedicalEntity"},
	"MedicalIntangible":                {"MedicalEntity"},
	"DoseSchedule":                     {"MedicalIntangible"},
	"MaximumDoseSchedule":              {"DoseSchedule"},
	"RecommendedDoseSchedule":          {"DoseSchedule"},
	"ReportedDoseSchedule":             {"DoseSchedule"},
	"DrugCost":                         {"MedicalEntity"},
	"DrugLegalStatus":                  {"MedicalIntangible"},
	"DrugStrength":                     {"MedicalIntangible"},
	"DDxElement":                       {"MedicalIntangible"},
	"MedicalConditionStage":            {"MedicalIntangible"},
	"MedicalCode":                      {"CategoryCode", "MedicalIntangible"},
	"LifestyleModification":            {"MedicalEntity"},
	"PhysicalActivity":                 {"LifestyleModification"},
	"Diet":                             {"CreativeWork", "LifestyleModification"},
	"ExercisePlan":                     {"CreativeWork", "PhysicalActivity"},
	"InfectiousDisease":                {"MedicalCondition"},
	"MedicalGuidelineContraindication": {"MedicalGuideline"},
	"MedicalGuidelineRecommendation":   {"MedicalGuideline"},
	"MedicalObservationalStudy":        {"MedicalStudy"},
	"MedicalTrial":                     {"MedicalStudy"},
	"MedicalRiskCalculator":            {"MedicalRiskEstimator"},
}

// batch15Aliases is the discovery spelling each type absorbs. The two words that
// already had an owner are migrated in the data, not duplicated, and both
// directions are pinned in TestBatch15AliasOwnership.
var batch15Aliases = map[string][]string{
	"Vessel":                           {"blood vessel", "vascular structure"},
	"Artery":                           {"arterial vessel", "arterial branch"},
	"Vein":                             {"venous vessel", "vena"},
	"LymphaticVessel":                  {"lymph vessel", "lymphatic duct"},
	"Bone":                             {"skeletal bone", "osseous structure"},
	"BrainStructure":                   {"brain region", "brain area"},
	"Joint":                            {"articulation", "articular joint"},
	"Ligament":                         {"ligamentous structure", "ligament band"},
	"Muscle":                           {"muscle tissue", "musculature"},
	"Nerve":                            {"nerve tissue", "neural structure"},
	"SuperficialAnatomy":               {"surface anatomy", "superficial structure"},
	"MedicalIntangible":                {"medical concept", "clinical concept"},
	"DoseSchedule":                     {"dosage schedule", "dosing schedule", "dose regimen"},
	"MaximumDoseSchedule":              {"maximum dose", "max dose"},
	"RecommendedDoseSchedule":          {"recommended dose", "recommended dosage"},
	"ReportedDoseSchedule":             {"reported dose", "reported dosage"},
	"DrugCost":                         {"drug price", "medication cost", "drug pricing"},
	"DrugLegalStatus":                  {"legal status", "controlled substance schedule"},
	"DrugStrength":                     {"dosage strength", "concentration"},
	"DDxElement":                       {"differential diagnosis", "ddx"},
	"MedicalConditionStage":            {"disease stage", "condition stage", "stage grouping"},
	"MedicalCode":                      {"billing code", "classification code", "diagnosis code"},
	"LifestyleModification":            {"lifestyle change", "lifestyle intervention"},
	"PhysicalActivity":                 {"exercise", "physical exercise", "activity"},
	"Diet":                             {"dietary pattern", "nutrition plan", "diet plan"},
	"ExercisePlan":                     {"exercise program", "workout plan", "training plan"},
	"InfectiousDisease":                {"infection", "communicable disease", "infectious condition"},
	"MedicalGuidelineContraindication": {"guideline contraindication", "contraindicated by guideline"},
	"MedicalGuidelineRecommendation":   {"guideline recommendation", "clinical recommendation"},
	"MedicalObservationalStudy":        {"observational study", "cohort study", "epidemiological study"},
	"MedicalTrial":                     {"clinical trial", "trial", "interventional study"},
	"MedicalRiskCalculator":            {"risk calculator", "risk calculation tool"},
}

func TestBatch15TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch15Types, 32)
	require.Len(t, batch15Parents, len(batch15Types),
		"every batch-15 type must pin its parent")
	require.Len(t, batch15SchemaParents, len(batch15Types),
		"every batch-15 type must pin its schema.org parent set")

	for _, want := range batch15Types {
		require.True(t, hasType(cat.Types, want), "missing batch-15 type %s", want)
		d, ok := Detail(cat, want)
		require.True(t, ok, "detail of %s", want)
		require.Equal(t, batch15Parents[want], d.Type.Parent, "parent of %s", want)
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

	// The health facet was 43 before this batch and every one of the 32 new types
	// is health, so it is at least 75: a growth of exactly 32. A floor, not an
	// equality, for the same reason batch 11's own pin is a floor -- "no other
	// health type was added" is a cross-batch statement, and the next health
	// batch invalidates it by design. Each of the 32 types pins its own category
	// below, so the floor loses no coverage.
	res := List(cat, ListFilter{Limit: maxListLimit})
	var health int
	for _, c := range res.Categories {
		if c.Key == "health" {
			health = c.Count
		}
	}
	require.GreaterOrEqual(t, health, 75, "health category facet count: 43 before this batch, +32")
}

// TestBatch15ProjectionChains pins the hops batch 15 adds, so a projection of a
// leaf carries every intermediate ancestor up to Thing.
func TestBatch15ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"Artery":              {"Vessel", "AnatomicalStructure", "MedicalEntity", "Thing"},
		"MaximumDoseSchedule": {"DoseSchedule", "MedicalIntangible", "MedicalEntity", "Thing"},
		"ExercisePlan":        {"PhysicalActivity", "LifestyleModification", "MedicalEntity", "Thing"},
		"Diet":                {"LifestyleModification", "MedicalEntity", "Thing"},
		"MedicalCode":         {"MedicalIntangible", "MedicalEntity", "Thing"},
		"InfectiousDisease":   {"MedicalCondition", "MedicalEntity", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch15Flattenings pins the three deliberate anchors and proves nothing
// else in the batch deviates. Three of the 32 classes have more than one
// rdfs:subClassOf in schema.org; each is anchored at one of its real parents, so
// the catalogue parent is a member of the schema.org set and the flattening is
// the documented one. Every other class has exactly one schema.org parent and the
// catalogue repeats it.
func TestBatch15Flattenings(t *testing.T) {
	cat := loadCat(t)

	documented := map[string]string{
		// Diet: also a CreativeWork upstream. Clinical/lifestyle record here, so
		// it must not inherit content_location or authored_by.
		"Diet": "LifestyleModification",
		// ExercisePlan: also a CreativeWork upstream. Anchored on the activity
		// branch so it keeps the MedicalEntity chain.
		"ExercisePlan": "PhysicalActivity",
		// MedicalCode: also a CategoryCode upstream, which is not in the
		// catalogue and is not what a billing code is here.
		"MedicalCode": "MedicalIntangible",
	}

	var multiParent []string
	for _, name := range batch15Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		schemaParents := batch15SchemaParents[name]
		require.Contains(t, schemaParents, d.Type.Parent,
			"%s is anchored at %s, which is not one of its schema.org parents %v",
			name, d.Type.Parent, schemaParents)
		if len(schemaParents) > 1 {
			multiParent = append(multiParent, name)
		}
	}

	require.ElementsMatch(t, []string{"Diet", "ExercisePlan", "MedicalCode"}, multiParent,
		"exactly the three documented types have more than one schema.org parent")

	for name, wantParent := range documented {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantParent, d.Type.Parent,
			"%s must be anchored at %s", name, wantParent)
		require.Greater(t, len(batch15SchemaParents[name]), 1,
			"%s must still have more than one schema.org parent, or this pin is stale", name)
	}
}

// TestBatch15AliasOwnership pins both directions of the two alias migrations and
// proves every declared alias resolves to its own type. A new type whose name or
// alias equals an existing field steals that word deterministically, so the
// migration moves the owner rather than adding a second claim.
func TestBatch15AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	got := ResolveTypes(cat, "clinical trial", 3)
	require.NotEmpty(t, got)
	require.Equal(t, "MedicalTrial", got[0].Name,
		"clinical trial must resolve to the interventional study, not the general study")
	study, ok := Detail(cat, "MedicalStudy")
	require.True(t, ok)
	require.NotContains(t, study.Type.Labels, "clinical trial",
		"clinical trial migrated to MedicalTrial and must not stay on MedicalStudy")
	require.Contains(t, study.Type.Labels, "medical study",
		"MedicalStudy must keep the word it still owns")

	got = ResolveTypes(cat, "risk calculator", 3)
	require.NotEmpty(t, got)
	require.Equal(t, "MedicalRiskCalculator", got[0].Name,
		"risk calculator must resolve to the concrete calculator, not the estimator family")
	estimator, ok := Detail(cat, "MedicalRiskEstimator")
	require.True(t, ok)
	require.NotContains(t, estimator.Type.Labels, "risk calculator",
		"risk calculator migrated to MedicalRiskCalculator and must not stay on MedicalRiskEstimator")
	require.Contains(t, estimator.Type.Labels, "risk estimator",
		"MedicalRiskEstimator must keep the word it still owns")

	// Every declared batch-15 alias resolves to its own type.
	for name, aliases := range batch15Aliases {
		require.NotEmpty(t, aliases, "%s declares no aliases", name)
		for _, alias := range aliases {
			got := ResolveTypes(cat, alias, 3)
			require.NotEmpty(t, got, "no match for %q", alias)
			require.Equal(t, name, got[0].Name,
				"alias %q resolved to %s, want %s", alias, got[0].Name, name)
		}
	}
}

// TestBatch15Shape holds the browse shape the UI draws from: a label, one
// sentence of description, the health facet, a colour from the declared palette,
// at least one property and the minimal required set.
func TestBatch15Shape(t *testing.T) {
	cat := loadCat(t)
	for _, name := range batch15Types {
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
		require.NotEmpty(t, batch15Aliases[name], "%s declares no labels", name)
		require.Equal(t, batch15Aliases[name], ty.Labels, "%s aliases", name)
	}
}

// TestBatch15IconsRenderable guards the bug in #1353 for the new types: an icon
// outside the closed UI sets renders as a generic box.
func TestBatch15IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch15Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-15 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch15Relationships pins what this batch's ancestry reaches in the shipped
// data. Batch 15 declares no relationship and no new type is the source or target
// of a declared edge except through MedicalCondition, whose has_condition edge
// from Patient expands onto every condition descendant. InfectiousDisease is the
// only batch-15 type on that branch, so it is the whole +1 pair delta.
func TestBatch15Relationships(t *testing.T) {
	cat := loadCat(t)
	t.Logf("catalogue relationships after batch 15: %d", len(cat.Relationships))

	require.True(t, hasPair(cat.Relationships, "has_condition", "Patient", "InfectiousDisease"),
		"missing ancestry-expanded relationship has_condition Patient -> InfectiousDisease")

	var conditionTargets []string
	for _, name := range batch15Types {
		if hasPair(cat.Relationships, "has_condition", "Patient", name) {
			conditionTargets = append(conditionTargets, name)
		}
	}
	require.Equal(t, []string{"InfectiousDisease"}, conditionTargets,
		"only the MedicalCondition descendant in this batch may gain a has_condition pair")

	// The rest of the batch hangs off branches no shipped relationship names, so
	// landing them must not have brought any edge with it.
	for _, target := range []string{"Artery", "DoseSchedule", "Diet", "MedicalTrial", "MedicalCode"} {
		require.False(t, hasPair(cat.Relationships, "has_condition", "Patient", target),
			"has_condition Patient -> %s must not exist; batch 15 declares no relationship", target)
	}
}
