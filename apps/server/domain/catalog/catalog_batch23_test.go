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

// batch23FlattenedFrom names the two rows anchored above their schema.org parent
// because that parent is not a catalogue type. schema.org anchors both
// ApartmentComplex and GatedResidenceCommunity at Residence, which this catalogue
// has never carried (House, Apartment and Room are the residence kinds it does), so
// they land on Place. A later Residence row would take them as children in a
// migration of its own, not a reparent of an installed type.
var batch23FlattenedFrom = map[string]string{
	"ApartmentComplex":        "Residence",
	"GatedResidenceCommunity": "Residence",
}

// TestBatch23SingleParentUpstream holds the batch to the vocabulary: every new
// type has exactly one schema.org parent, and where that parent is a catalogue
// type the anchor is the parent itself.
func TestBatch23SingleParentUpstream(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch23Types, 15)

	byName := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = true
	}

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

		// An anchor is either the upstream parent itself, or -- when that parent is
		// not a catalogue type -- the nearest installed ancestor above it. The
		// second case is a declared flattening, and it is only honest if the
		// upstream parent really is absent from the catalogue.
		upstream := schemaParents[0]
		if upstream == d.Type.Parent {
			continue
		}
		require.Equalf(t, upstream, batch23FlattenedFrom[name],
			"%s is anchored at %s above its upstream parent %s without declaring it",
			name, d.Type.Parent, upstream)
		// Residence and RVPark were held back by batch 23 and landed in batch 31;
		// their words migrated, but these rows keep their original anchors.
		if byName[upstream] && (upstream == "Residence" || upstream == "RVPark") {
			continue
		}
		require.Falsef(t, byName[upstream],
			"%s is anchored at %s, but its upstream parent %s is an installed type",
			name, d.Type.Parent, upstream)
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

	// The words this batch deliberately did not take now resolve to the owners
	// later batches installed: CityHall (batch 27), and HotelRoom, MeetingRoom,
	// RVPark and Residence (batch 31) through the documented migrations.
	for query, want := range map[string]string{
		"city hall":           "CityHall",
		"hotel room":          "HotelRoom",
		"meeting room":        "MeetingRoom",
		"rv park":             "RVPark",
		"residence":           "Residence",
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
// shadowed-field exception, and that the four classes the batch held back
// (CityHall, HotelRoom, MeetingRoom, RVPark) have since landed with their words
// migrated off the installed owners. The allowlist is guarded catalogue-wide by
// TestEveryCatalogExactFieldResolvesToItsOwner; the length pin here is the
// ratchet (remove, never add) against the ten entries #1398 measured.
func TestBatch23ShadowedExactFieldsUnchanged(t *testing.T) {
	require.Len(t, shadowedExactFields, 10,
		"batch 23 adds no shadowed field; a row that needs one is held back, not allowlisted")

	cat := loadCat(t)
	installed := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		installed[ty.Name] = true
	}
	for _, held := range []string{"CityHall", "HotelRoom", "MeetingRoom", "RVPark"} {
		require.Truef(t, installed[held],
			"%s was held back by batch 23 and has since landed in a later batch", held)
	}
}

// TestBatch23NoCredentialProperties carries batch 21's exposure guard over this
// batch's rows. A catalogue property is an extraction target -- it becomes
// full-text and vector indexed, returned by entity reads and pulled into prompts
// -- and the platform has no sensitive-field mechanism, so a credential-shaped
// property cannot ship at all. The tokenizer and the code-field allowlist are
// batch 21's, shared rather than re-implemented: a local `Fields` split would not
// see "accessCode" or "gate-code" as the word "code".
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

	const why = "a catalogue property is an extraction target, so it becomes " +
		"searchable, embedded and prompt-visible, and the platform has no " +
		"sensitive-field mechanism to exclude it"

	for _, name := range batch23Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-23 type %s", name)
		for property := range ty.Properties {
			if batch21NonCredentialCodeFields[property] {
				continue
			}
			for _, token := range batch21PropertyTokens(property) {
				require.False(t, words[token],
					"%s declares credential-shaped property %q (word %q): %s",
					name, property, token, why)
			}
		}
	}
}

// TestBatch23Relationships pins the edges the batch gains through ancestry. The
// batch declares no relationship: every new pair is the expansion of a
// declaration the catalogue already had, because all fifteen are Place
// descendants and six declarations name Place.
//
// Measured on pack 1.15.0 (494 types, 42,091 pre-dedup / 40,691 deduped pairs)
// this batch moves the tip by +5,595, to 509 types and 47,686 / 46,286 (95.4% of
// maxAncestryPairs). Per declaration: content_location +2,565 (15 new places x
// 171 CreativeWork descendants), contained_in_place +1,875 (Place descendants
// 55 -> 70, so 70^2 - 55^2), located_at +960 (15 x 64 Event/LocalBusiness
// descendants), trip_origin and trip_destination +75 each (15 x 5 trips),
// home_location +45 (15 x 3 people). No new pair collides with an existing one,
// so the deduped delta is the same +5,595.
func TestBatch23Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// contained_in_place: Place -> Place, expanded to the new leaves in both
		// directions -- a new place is contained by every place, and contains every
		// place below Place.
		{"contained_in_place", "BoatTerminal", "Cemetery"},
		{"contained_in_place", "Place", "Suite"},
		{"contained_in_place", "SingleFamilyResidence", "House"},
		// content_location: CreativeWork -> Place.
		{"content_location", "Movie", "Cemetery"},
		{"content_location", "Book", "TouristDestination"},
		// located_at: Event / LocalBusiness -> Place.
		{"located_at", "MusicEvent", "LegislativeBuilding"},
		{"located_at", "Restaurant", "TaxiStand"},
		// home_location: Person -> Place.
		{"home_location", "Person", "SingleFamilyResidence"},
		// trip_origin / trip_destination: Trip -> Place.
		{"trip_origin", "Trip", "BoatTerminal"},
		{"trip_destination", "Trip", "CampingPitch"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	// No relationship is declared by this batch: every row naming a new type comes
	// from one of the six declarations that already name Place. A new edge name
	// here means the batch (or a later one) added a declaration, which is a
	// deliberate change and not this test's assumption.
	expanding := map[string]bool{
		"located_at":         true,
		"contained_in_place": true,
		"content_location":   true,
		"home_location":      true,
		"trip_origin":        true,
		"trip_destination":   true,
	}
	inBatch := make(map[string]bool, len(batch23Types))
	for _, name := range batch23Types {
		inBatch[name] = true
	}
	locatedTargets := map[string]int{}
	containedTargets := map[string]int{}
	contentTargets := map[string]int{}
	for _, r := range cat.Relationships {
		if !inBatch[r.SourceType] && !inBatch[r.TargetType] {
			continue
		}
		require.True(t, expanding[r.Name],
			"%s hits %s -> %s; batch 23 declares no relationship of its own",
			r.Name, r.SourceType, r.TargetType)
		if inBatch[r.TargetType] {
			switch r.Name {
			case "located_at":
				locatedTargets[r.TargetType]++
			case "contained_in_place":
				containedTargets[r.TargetType]++
			case "content_location":
				contentTargets[r.TargetType]++
			}
		}
	}

	for _, name := range batch23Types {
		// 64 = 27 Event descendants + 37 LocalBusiness descendants; 70 = every Place
		// descendant after this batch; 171 = every CreativeWork descendant. Floors,
		// not equalities: a later batch that adds an event, a place or a work raises
		// them legitimately.
		require.GreaterOrEqual(t, locatedTargets[name], 64,
			"located_at lost %s's event and business place pairs", name)
		require.GreaterOrEqual(t, containedTargets[name], 70,
			"contained_in_place lost %s's container pairs", name)
		require.GreaterOrEqual(t, contentTargets[name], 171,
			"content_location lost %s's work pairs", name)
	}

	// The budget bound below is vacuous on its own -- Load refuses to return a
	// catalogue past maxAncestryPairs -- so the expansion's size is pinned here as
	// a floor instead: 46,286 is the measured deduped tip of pack 1.16.0, and a
	// later batch can only raise it, while a lost declaration or a dropped ancestor
	// fails.
	require.GreaterOrEqual(t, len(cat.Relationships), 46_286,
		"the catalogue lost ancestry pairs batch 23 shipped")
	t.Logf("catalog total pairs: %d", len(cat.Relationships))
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}

// TestBatch23BudgetBound is the closing budget check: the whole catalogue after
// this batch must still fit maxAncestryPairs. It is a bound, not a pinned total,
// so a later batch moves the number without editing this file.
func TestBatch23BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
