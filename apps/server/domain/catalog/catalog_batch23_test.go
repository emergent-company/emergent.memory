package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch23Types is the batch-23 expansion: the remaining places of civic and
// residential life. Three of them are the children the government branch never
// had, three are accommodation or destination leaves, and the rest are the civic
// structures a town is made of.
var batch23Types = []string{
	// place.yaml — civic structures
	"BoatTerminal", "Cemetery", "Crematorium", "PublicToilet", "TaxiStand",
	// place.yaml — government buildings
	"DefenceEstablishment", "LegislativeBuilding",
	// place.yaml — residential places and administrative areas
	"ApartmentComplex", "GatedResidenceCommunity", "SingleFamilyResidence",
	"LandmarksOrHistoricalBuildings", "SchoolDistrict",
	// place.yaml — accommodation and destinations
	"CampingPitch", "Suite", "TouristDestination",
}

// batch23Parents pins each new type's catalogue anchor. Two classes are anchored
// above their upstream parent because that parent is not a catalogue type:
// ApartmentComplex and GatedResidenceCommunity are both schema.org Residence,
// which this catalogue has never carried (House is the nearest installed
// residence), so they land on Place. Everything else anchors at its own upstream
// parent.
var batch23Parents = map[string]string{
	"BoatTerminal":                   "CivicStructure",
	"Cemetery":                       "CivicStructure",
	"Crematorium":                    "CivicStructure",
	"PublicToilet":                   "CivicStructure",
	"TaxiStand":                      "CivicStructure",
	"DefenceEstablishment":           "GovernmentBuilding",
	"LegislativeBuilding":            "GovernmentBuilding",
	"ApartmentComplex":               "Place",
	"GatedResidenceCommunity":        "Place",
	"SingleFamilyResidence":          "House",
	"LandmarksOrHistoricalBuildings": "Place",
	"SchoolDistrict":                 "AdministrativeArea",
	"CampingPitch":                   "Accommodation",
	"Suite":                          "Accommodation",
	"TouristDestination":             "Place",
}

// batch23SchemaParents is every rdfs:subClassOf each new type has in schema.org,
// transcribed from the vocabulary snapshot (schemaorg-current.jsonld, @id
// schema:<Name>) rather than read from this catalogue. All fifteen have exactly
// one, so nothing here is a multi-parent flattening.
var batch23SchemaParents = map[string][]string{
	"BoatTerminal":                   {"CivicStructure"},
	"Cemetery":                       {"CivicStructure"},
	"Crematorium":                    {"CivicStructure"},
	"PublicToilet":                   {"CivicStructure"},
	"TaxiStand":                      {"CivicStructure"},
	"DefenceEstablishment":           {"GovernmentBuilding"},
	"LegislativeBuilding":            {"GovernmentBuilding"},
	"ApartmentComplex":               {"Residence"},
	"GatedResidenceCommunity":        {"Residence"},
	"SingleFamilyResidence":          {"House"},
	"LandmarksOrHistoricalBuildings": {"Place"},
	"SchoolDistrict":                 {"AdministrativeArea"},
	"CampingPitch":                   {"Accommodation"},
	"Suite":                          {"Accommodation"},
	"TouristDestination":             {"Place"},
}

// batch23Aliases is every alias the batch introduces, mapped to its canonical
// type. No word here moves: unlike batch 22, none of these names is already an
// exact field of an installed type, which is why the four places the plan holds
// back (CityHall, HotelRoom, MeetingRoom, RVPark) are not in this batch.
var batch23Aliases = map[string]string{
	"apartment building":  "ApartmentComplex",
	"apartment block":     "ApartmentComplex",
	"residential complex": "ApartmentComplex",
	"ferry terminal":      "BoatTerminal",
	"passenger terminal":  "BoatTerminal",
	"ferry port":          "BoatTerminal",
	"campsite pitch":      "CampingPitch",
	"tent pitch":          "CampingPitch",
	"graveyard":           "Cemetery",
	"burial ground":       "Cemetery",
	"crematory":           "Crematorium",
	"military base":       "DefenceEstablishment",
	"army base":           "DefenceEstablishment",
	"naval base":          "DefenceEstablishment",
	"garrison":            "DefenceEstablishment",
	"gated community":     "GatedResidenceCommunity",
	"historical landmark": "LandmarksOrHistoricalBuildings",
	"historic building":   "LandmarksOrHistoricalBuildings",
	"heritage building":   "LandmarksOrHistoricalBuildings",
	"monument":            "LandmarksOrHistoricalBuildings",
	"parliament building": "LegislativeBuilding",
	"capitol building":    "LegislativeBuilding",
	"legislature":         "LegislativeBuilding",
	"restroom":            "PublicToilet",
	"public restroom":     "PublicToilet",
	"washroom":            "PublicToilet",
	"school board":        "SchoolDistrict",
	"single family home":  "SingleFamilyResidence",
	"single family house": "SingleFamilyResidence",
	"detached house":      "SingleFamilyResidence",
	"hotel suite":         "Suite",
	"guest suite":         "Suite",
	"taxi rank":           "TaxiStand",
	"cab stand":           "TaxiStand",
	"holiday destination": "TouristDestination",
}

// batch23Categories pins the browse facet each row lands in. The civic and
// residential places browse under place like the parents they hang off; the two
// government buildings browse under government like GovernmentBuilding; the
// accommodation leaf, the suite and the destination browse under travel, which
// is what Accommodation already uses.
var batch23Categories = map[string]string{
	"BoatTerminal":                   "place",
	"Cemetery":                       "place",
	"Crematorium":                    "place",
	"PublicToilet":                   "place",
	"TaxiStand":                      "place",
	"DefenceEstablishment":           "government",
	"LegislativeBuilding":            "government",
	"ApartmentComplex":               "place",
	"GatedResidenceCommunity":        "place",
	"SingleFamilyResidence":          "place",
	"LandmarksOrHistoricalBuildings": "place",
	"SchoolDistrict":                 "place",
	"CampingPitch":                   "travel",
	"Suite":                          "travel",
	"TouristDestination":             "travel",
}

// TestBatch23SingleParentUpstream holds the batch to the vocabulary: every new
// type has exactly one schema.org parent, and where that parent is a catalogue
// type the anchor is the parent itself.
func TestBatch23SingleParentUpstream(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch23Types, 15)

	for _, name := range batch23Types {
		schemaParents := batch23SchemaParents[name]
		require.NotEmpty(t, schemaParents, "%s has no recorded schema.org parent", name)
		require.Len(t, schemaParents, 1,
			"%s is multi-parent upstream (%v); report it instead of flattening it quietly",
			name, schemaParents)

		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, batch23Parents[name], d.Type.Parent,
			"%s must be anchored at %s", name, batch23Parents[name])

		// An anchor may be the upstream parent itself or, when that parent is not
		// a catalogue type, the nearest installed ancestor above it. Anything else
		// is a reparenting this batch did not declare.
		if upstream := schemaParents[0]; upstream == d.Type.Parent {
			continue
		}
		for _, ancestor := range d.Ancestors {
			if ancestor == schemaParents[0] {
				t.Errorf("%s is anchored at %s above its installed upstream parent %s",
					name, d.Type.Parent, schemaParents[0])
			}
		}
	}
}

// TestBatch23TypesAndFacets holds every new type to the browse shape the UI reads.
func TestBatch23TypesAndFacets(t *testing.T) {
	cat := loadCat(t)

	names := make(map[string]bool, len(cat.Types))
	lowerNames := make(map[string]bool, len(cat.Types))
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
		lowerNames[strings.ToLower(ty.Name)] = true
		byName[ty.Name] = ty
	}

	facets := map[string]int{}
	for _, name := range batch23Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-23 type %s", name)

		require.Equal(t, batch23Parents[name], ty.Parent, "%s parent", name)
		require.True(t, names[ty.Parent], "type %s has unresolved parent %s", name, ty.Parent)

		require.Equal(t, batch23Categories[name], ty.Category, "%s category", name)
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
			require.False(t, lowerNames[strings.ToLower(alias)] && !strings.EqualFold(alias, name),
				"%s alias %q is also another type's name; that word needs a migration", name, alias)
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

	// Batch 23 is the first batch that lands in three facets, because it is the
	// first to widen the government and travel branches at the same time.
	require.Equal(t, map[string]int{"place": 10, "government": 2, "travel": 3}, facets,
		"batch-23 facet contribution")

	got := List(cat, ListFilter{Category: "government", Limit: maxListLimit})
	require.GreaterOrEqual(t, len(got.Types), 2, "government facet lost batch-23 types")
	for _, name := range []string{"DefenceEstablishment", "LegislativeBuilding"} {
		require.True(t, hasSummary(got.Types, name), "government facet is missing %s", name)
	}
}

// TestBatch23ProjectionChains pins the hops the new anchors add, so projecting a
// leaf carries every intermediate ancestor up to Thing.
func TestBatch23ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	civic := []string{"CivicStructure", "Place", "Thing"}
	government := []string{"GovernmentBuilding", "CivicStructure", "Place", "Thing"}
	accommodation := []string{"Accommodation", "Place", "Thing"}
	cases := map[string][]string{
		"BoatTerminal":                   civic,
		"Cemetery":                       civic,
		"Crematorium":                    civic,
		"PublicToilet":                   civic,
		"TaxiStand":                      civic,
		"DefenceEstablishment":           government,
		"LegislativeBuilding":            government,
		"ApartmentComplex":               {"Place", "Thing"},
		"GatedResidenceCommunity":        {"Place", "Thing"},
		"SingleFamilyResidence":          append([]string{"House"}, accommodation...),
		"LandmarksOrHistoricalBuildings": {"Place", "Thing"},
		"SchoolDistrict":                 {"AdministrativeArea", "Place", "Thing"},
		"CampingPitch":                   accommodation,
		"Suite":                          accommodation,
		"TouristDestination":             {"Place", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch23AliasOwnership pins every alias the batch introduces, proves the
// YAML and the list above agree, and proves the batch took no word an installed
// type answers to. Batch 23 needs no migration: the four classes that would
// need one are held back, and this test is what keeps them out.
func TestBatch23AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	inBatch := make(map[string]bool, len(batch23Types))
	for _, name := range batch23Types {
		inBatch[name] = true
	}
	byName := make(map[string]Type, len(cat.Types))
	existing := make(map[string]string)
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
		if inBatch[ty.Name] {
			continue
		}
		for _, alias := range ty.Labels {
			existing[alias] = ty.Name
		}
	}

	declared := make(map[string][]string)
	for alias, name := range batch23Aliases {
		declared[name] = append(declared[name], alias)
	}
	for _, name := range batch23Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-23 type %s", name)
		require.ElementsMatch(t, declared[name], ty.Labels,
			"%s ships aliases %v but the batch test declares %v", name, ty.Labels, declared[name])
	}

	for alias, name := range batch23Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-23 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for alias, want := range batch23Aliases {
		got := ResolveTypes(cat, alias, 3)
		require.NotEmpty(t, got, "no match for %q", alias)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s", alias, got[0].Name, want)
	}

	// The words this batch deliberately did not take still resolve to their
	// installed owners. The first four are the reasons the four held-back classes
	// cannot be imported as they stand.
	for query, want := range map[string]string{
		"city hall":           "GovernmentBuilding",
		"hotel room":          "Room",
		"meeting room":        "Room",
		"rv park":             "Campground",
		"residence":           "House",
		"apartment":           "Apartment",
		"room":                "Room",
		"landmark":            "TouristAttraction",
		"district":            "AdministrativeArea",
		"campground":          "Campground",
		"house":               "House",
		"government building": "GovernmentBuilding",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s; the batch must not take a word an installed type answers to",
			query, got[0].Name, want)
	}
}

// TestBatch23IconsAndPalette guards #1353 for the new types and proves the batch
// reused the palette rather than extending it. TypePalette's length pin lives in
// catalog_batch22_test.go, which owns the "no new shade" assertion for the batch
// that introduced the pin; this test asserts the per-row membership only.
func TestBatch23IconsAndPalette(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch23Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-23 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
		color, ok := ty.UI["color"].(string)
		require.True(t, ok, "%s has no ui.color", name)
		require.True(t, IsTypePaletteColor(color),
			"%s ships colour %q outside TypePalette", name, color)
	}
}

// TestBatch23ShadowedExactFieldsUnchanged proves no row in this batch needed a
// shadowed-field exception: the allowlist is still the ten entries #1398
// measured, and the ratchet (remove, never add) holds.
func TestBatch23ShadowedExactFieldsUnchanged(t *testing.T) {
	require.Len(t, shadowedExactFields, 10,
		"batch 23 adds no shadowed field; a row that needs one is held back, not allowlisted")
}

// TestBatch23NoCredentialProperties carries batch 21's exposure guard over this
// batch's rows. A catalogue property is an extraction target -- it becomes
// full-text and vector indexed, returned by entity reads and pulled into prompts
// -- and the platform has no sensitive-field mechanism, so a credential-shaped
// property cannot ship at all.
func TestBatch23NoCredentialProperties(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	words := make(map[string]bool, len(batch21CredentialWords))
	for _, word := range batch21CredentialWords {
		words[word] = true
	}
	for _, name := range batch23Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-23 type %s", name)
		for field := range ty.Properties {
			for _, token := range strings.Fields(strings.NewReplacer("_", " ").Replace(field)) {
				require.Falsef(t, words[token],
					"%s declares property %q: %q is a credential word and cannot ship",
					name, field, token)
			}
		}
	}
}

// TestBatch23BudgetBound is the closing budget check: the whole catalogue after
// this batch must still fit maxAncestryPairs. It is a bound, not a pinned total,
// so a later batch moves the number without editing this file.
func TestBatch23BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
