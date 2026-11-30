package catalog

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch8Types is the batch-8 expansion: the structural roots schema.org needs
// before the engineering and energy types can hang where schema.org puts them,
// plus the energy, engineering and compliance vocabulary itself.
var batch8Types = []string{
	// structural roots and near-roots (core.yaml)
	"Intangible", "StructuredValue", "Quantity", "BioChemEntity", "ResearchProject",
	// energy and materials (energy.yaml)
	"Energy", "ChemicalSubstance", "Material", "EnergyCarrier",
	// engineering (engineering.yaml)
	"PropertyValueSpecification", "QuantitativeValue", "EngineSpecification", "Observation",
	"System", "Component", "Process", "FailureMode",
	// compliance (compliance.yaml)
	"Certification", "Legislation", "Standard",
}

// batch8Extensions are the batch-8 types schema.org does not define. Each is a
// deliberate catalogue extension recorded here so the split stays visible: a
// future batch must not claim these are schema.org classes.
var batch8Extensions = []string{
	"System", "Component", "Material", "EnergyCarrier", "Process", "FailureMode", "Standard",
}

func TestBatch8TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch8Types, 20)
	for _, want := range batch8Types {
		require.True(t, hasType(cat.Types, want), "missing batch-8 type %s", want)
	}

	// Every declared parent must resolve to a catalog type.
	names := map[string]bool{}
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for _, ty := range cat.Types {
		if ty.Parent != "" {
			require.True(t, names[ty.Parent], "type %s has unresolved parent %s", ty.Name, ty.Parent)
		}
	}

	got := List(cat, ListFilter{Limit: maxListLimit})
	cats := map[string]bool{}
	for _, c := range got.Categories {
		cats[c.Key] = true
	}
	for _, want := range []string{"energy", "engineering", "compliance"} {
		require.True(t, cats[want], "missing category facet %s", want)
	}
}

// TestBatch8ProjectionChains pins the parent hops batch 8 adds, so a projection
// of a leaf carries every intermediate ancestor up to Thing.
func TestBatch8ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"Energy":                     {"Quantity", "Intangible", "Thing"},
		"ChemicalSubstance":          {"BioChemEntity", "Thing"},
		"Material":                   {"Product", "Thing"},
		"EnergyCarrier":              {"Product", "Thing"},
		"PropertyValueSpecification": {"Intangible", "Thing"},
		"QuantitativeValue":          {"StructuredValue", "Intangible", "Thing"},
		"EngineSpecification":        {"StructuredValue", "Intangible", "Thing"},
		"Observation":                {"Intangible", "Thing"},
		"System":                     {"Thing"},
		"Component":                  {"Product", "Thing"},
		"Process":                    {"Thing"},
		"FailureMode":                {"Thing"},
		"Certification":              {"CreativeWork", "Thing"},
		"Legislation":                {"CreativeWork", "Thing"},
		"Standard":                   {"CreativeWork", "Thing"},
		"ResearchProject":            {"Project", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch8AliasesResolve pins the discovered spellings each new type absorbs.
// Discovery proposes the word on the left; the catalogue must resolve it to the
// canonical type, or the same concept installs twice under two names.
func TestBatch8AliasesResolve(t *testing.T) {
	cat := loadCat(t)
	cases := map[string]string{
		"design parameter":    "PropertyValueSpecification",
		"operating parameter": "PropertyValueSpecification",
		"measurement":         "Observation",
		"metric":              "Observation",
		"working fluid":       "ChemicalSubstance",
		"compound":            "ChemicalSubstance",
		"storage medium":      "Material",
		"fuel":                "EnergyCarrier",
		"feedstock":           "EnergyCarrier",
		"subsystem":           "System",
		"part":                "Component",
		"industrial process":  "Process",
		"failure mode":        "FailureMode",
		"certificate":         "Certification",
		"regulation":          "Legislation",
		"technical standard":  "Standard",
		"research programme":  "ResearchProject",
		"thermal energy":      "Energy",
	}
	for q, want := range cases {
		got := ResolveTypes(cat, q, 5)
		require.NotEmpty(t, got, "no match for %q", q)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", q, got[0].Name, want)
	}
}

// TestBatch8ChemistryStaysSeparate pins the deliberate split between the medical
// Substance type (schema.org Substance sits under MedicalEntity) and the
// engineering ChemicalSubstance (Thing > BioChemEntity > ChemicalSubstance). A
// future batch that re-parents one onto the other is changing every project's
// projection, not tidying a name.
func TestBatch8ChemistryStaysSeparate(t *testing.T) {
	cat := loadCat(t)
	for name, wantParent := range map[string]string{
		"Substance":         "MedicalEntity",
		"ChemicalSubstance": "BioChemEntity",
	} {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantParent, d.Type.Parent, "%s must stay anchored at %s", name, wantParent)
	}
}

// TestBatch8ExtensionsAnchor pins where the seven extensions sit and what they
// therefore inherit, so a later re-anchor is a deliberate edit rather than a
// silent change to every project's edge set.
func TestBatch8ExtensionsAnchor(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch8Extensions, 7)
	for name, wantParent := range map[string]string{
		"System":        "Thing",
		"Process":       "Thing",
		"FailureMode":   "Thing",
		"Component":     "Product",
		"Material":      "Product",
		"EnergyCarrier": "Product",
		"Standard":      "CreativeWork",
	} {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantParent, d.Type.Parent, "%s parent", name)
	}

	// Root-anchored extensions must not inherit CreativeWork or Product edges.
	for _, name := range []string{"System", "Process", "FailureMode"} {
		for _, edge := range []struct{ name, source, target string }{
			{"authored_by", name, "Person"},
			{"content_location", name, "Place"},
			{"made_by", name, "Organization"},
			{"has_offer", name, "Offer"},
		} {
			require.False(t, hasPair(cat.Relationships, edge.name, edge.source, edge.target),
				"%s is root-anchored and must not inherit the %s edge", name, edge.name)
		}
	}

	// A Product-anchored extension does inherit Product edges, and a CreativeWork
	// one inherits authorship; if this fails the anchors above changed meaning.
	require.True(t, hasPair(cat.Relationships, "has_offer", "Component", "Offer"))
	require.True(t, hasPair(cat.Relationships, "authored_by", "Standard", "Organization"))
	require.True(t, hasPair(cat.Relationships, "authored_by", "Certification", "Person"))
}

// TestBatch8Relationships pins the edges the batch adds, including the ones that
// arrive through ancestry expansion on Product.
func TestBatch8Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		{"has_component", "System", "Component"},
		{"part_of_system", "Component", "System"},
		{"specified_by", "System", "PropertyValueSpecification"},
		{"specified_by", "Product", "PropertyValueSpecification"},
		{"specified_by", "Component", "PropertyValueSpecification"},
		{"made_of", "Product", "Material"},
		{"made_of", "Component", "Material"},
		{"uses_carrier", "System", "EnergyCarrier"},
		{"governed_by", "System", "Legislation"},
		{"governed_by", "Component", "Standard"},
		{"observed_on", "Observation", "System"},
		{"observed_on", "Observation", "Component"},
		{"failure_mode_of", "FailureMode", "System"},
		{"failure_mode_of", "FailureMode", "Component"},
		{"has_certification", "Organization", "Certification"},
		{"has_certification", "Component", "Certification"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}
}

// TestBatch8IconsRenderable guards the bug in #1353 for the new types.
func TestBatch8IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch8Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-8 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestShippedIconsRenderable is the whole-catalogue ratchet for #1353: the
// per-batch tests only covered the types that batch added, so six shipped types
// still carried icon names the UI cannot draw and rendered as a generic box.
func TestShippedIconsRenderable(t *testing.T) {
	cat := loadCat(t)
	require.NotEmpty(t, cat.Types)
	for _, ty := range cat.Types {
		icon, _ := ty.UI["icon"].(string)
		require.NotEmpty(t, icon, "%s has no ui.icon", ty.Name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", ty.Name, icon)
	}
}

// TestBatch8AliasMigration pins the alias batch 8 moves between types, following
// the batch-6 rule: a word that names the general concept moves to the concrete
// type that now owns it. The medical Substance keeps "substance"; the generic
// chemistry type takes the compound family.
func TestBatch8AliasMigration(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "Substance")
	require.True(t, ok)
	require.NotContains(t, d.Type.Labels, "chemical compound",
		"the compound alias belongs to ChemicalSubstance, not the medical Substance")
	require.Contains(t, d.Type.Labels, "substance")
}
