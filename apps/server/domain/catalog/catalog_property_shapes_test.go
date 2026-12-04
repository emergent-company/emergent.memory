package catalog

import (
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPropertyNamesUseOneShapePerConcept pins the fix for #1810. The built-in
// pack used to spell the same free-text relationship two ways: a bare noun
// (`provider`) on some types and a `_name` suffix (`provider_name`) on others.
// The object form and the UI read properties by name, so the same concept
// exposed two different fields and a form generator or property filter missed
// half the pack.
//
// A free-text name now always takes the `_name` shape. The guard walks every
// declared property and fails when one concept is answered by both shapes
// anywhere in the catalogue, so a batch that adds a bare `provider` beside the
// existing `provider_name` trips it. A concept that only ever appears in one
// shape is not this test's business: the pack may legitimately carry a bare
// noun whose value is an identifier rather than a free-text name.
func TestPropertyNamesUseOneShapePerConcept(t *testing.T) {
	cat := loadCat(t)

	bare := make(map[string][]string)     // concept -> "Type.property"
	suffixed := make(map[string][]string) // concept -> "Type.property"
	for _, ty := range cat.Types {
		for property := range ty.Properties {
			use := ty.Name + "." + property
			if concept, ok := strings.CutSuffix(property, "_name"); ok {
				suffixed[concept] = append(suffixed[concept], use)
				continue
			}
			bare[property] = append(bare[property], use)
		}
	}

	var drifted []string
	for concept, suffixedUses := range suffixed {
		bareUses, ok := bare[concept]
		if !ok {
			continue
		}
		sort.Strings(bareUses)
		sort.Strings(suffixedUses)
		drifted = append(drifted, concept+" ships both shapes: "+
			strings.Join(bareUses, ", ")+" ("+concept+") and "+
			strings.Join(suffixedUses, ", ")+" ("+concept+"_name)")
	}
	sort.Strings(drifted)

	require.Empty(t, drifted,
		"one concept must not ship two property shapes:\n%s", strings.Join(drifted, "\n"))
}

// TestFreeTextFieldPropertiesUseNameSuffix pins the direction this catalogue
// took: every free-text relationship property is spelled `<concept>_name`.
// The generic guard above would also accept a consistent bare-noun pack, but
// these types carried the bare shape before #1810 and must not drift back.
func TestFreeTextFieldPropertiesUseNameSuffix(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	want := map[string]string{
		"BroadcastService":               "provider_name",
		"CableOrSatelliteService":        "provider_name",
		"MemberProgram":                  "provider_name",
		"EducationalOccupationalProgram": "provider_name",
		"Equipment":                      "manufacturer_name",
		"Device":                         "manufacturer_name",
		"Component":                      "manufacturer_name",
		"MedicalDevice":                  "manufacturer_name",
		"ComicSeries":                    "publisher_name",
		"DataCatalog":                    "publisher_name",
		"SheetMusic":                     "composer_name",
		"ResearchProject":                "funder_name",
		"StorageSystem":                  "technology_name",
		"PerformanceRole":                "performer_name",
	}
	for name, property := range want {
		ty, ok := byName[name]
		require.True(t, ok, "missing type %s", name)
		require.Contains(t, ty.Properties, property,
			"%s must spell its free-text relationship %q", name, property)
	}
}
