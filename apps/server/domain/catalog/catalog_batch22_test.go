package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch22Types is the batch-22 expansion: the seven narrower bodies of water and
// the volcano beside BodyOfWater/Landform, then the six places of worship under
// PlaceOfWorship (with the Catholic church nested one level deeper).
var batch22Types = []string{
	// place.yaml — narrower bodies of water and a landform
	"Canal", "LakeBodyOfWater", "OceanBodyOfWater", "Pond", "Reservoir",
	"RiverBodyOfWater", "SeaBodyOfWater", "Volcano",
	// place.yaml — places of worship
	"Church", "CatholicChurch", "BuddhistTemple", "HinduTemple", "Mosque", "Synagogue",
}

// batch22Parents pins each new type's catalogue anchor. Every one of the
// fourteen classes has exactly one rdfs:subClassOf upstream, so nothing in this
// batch is a flattening and no existing type is reparented. CatholicChurch is the
// one same-batch parent: schema.org says Church, and Church lands here too.
var batch22Parents = map[string]string{
	"Canal":            "BodyOfWater",
	"LakeBodyOfWater":  "BodyOfWater",
	"OceanBodyOfWater": "BodyOfWater",
	"Pond":             "BodyOfWater",
	"Reservoir":        "BodyOfWater",
	"RiverBodyOfWater": "BodyOfWater",
	"SeaBodyOfWater":   "BodyOfWater",
	"Volcano":          "Landform",
	"Church":           "PlaceOfWorship",
	"CatholicChurch":   "Church",
	"BuddhistTemple":   "PlaceOfWorship",
	"HinduTemple":      "PlaceOfWorship",
	"Mosque":           "PlaceOfWorship",
	"Synagogue":        "PlaceOfWorship",
}

// batch22SchemaParents is every rdfs:subClassOf each new type has in schema.org,
// transcribed from the vocabulary snapshot (schemaorg-current.jsonld, @id
// schema:<Name>) rather than read from this catalogue. All fourteen have exactly
// one, so the catalogue cannot be flattening any of them -- and the same-batch
// Church parent is what schema.org itself declares.
var batch22SchemaParents = map[string][]string{
	"Canal":            {"BodyOfWater"},
	"LakeBodyOfWater":  {"BodyOfWater"},
	"OceanBodyOfWater": {"BodyOfWater"},
	"Pond":             {"BodyOfWater"},
	"Reservoir":        {"BodyOfWater"},
	"RiverBodyOfWater": {"BodyOfWater"},
	"SeaBodyOfWater":   {"BodyOfWater"},
	"Volcano":          {"Landform"},
	"Church":           {"PlaceOfWorship"},
	"CatholicChurch":   {"Church"},
	"BuddhistTemple":   {"PlaceOfWorship"},
	"HinduTemple":      {"PlaceOfWorship"},
	"Mosque":           {"PlaceOfWorship"},
	"Synagogue":        {"PlaceOfWorship"},
}

// TestBatch22SingleParentUpstream holds the batch to the vocabulary: every new
// type has exactly one schema.org parent, its catalogue anchor is that parent,
// and nothing was flattened or reparented. A class that gained a second
// rdfs:subClassOf upstream shows up here instead of being documented silently.
func TestBatch22SingleParentUpstream(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch22Types, 14)

	for _, name := range batch22Types {
		schemaParents := batch22SchemaParents[name]
		require.NotEmpty(t, schemaParents, "%s has no recorded schema.org parent", name)
		require.Len(t, schemaParents, 1,
			"%s is multi-parent upstream (%v); report it instead of flattening it quietly",
			name, schemaParents)

		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, schemaParents[0], d.Type.Parent,
			"%s must be anchored at its only schema.org parent", name)
		require.Equal(t, batch22Parents[name], d.Type.Parent,
			"%s must be anchored at %s", name, batch22Parents[name])
	}
}

// batch22Aliases is every alias the batch introduces, mapped to its canonical
// type. Two of these words are not new: "reservoir" and "volcano" move here from
// the broader rows that used to answer to them (see TestBatch22AliasOwnership).
// The words this batch deliberately leaves alone are named in that test.
var batch22Aliases = map[string]string{
	"canal":                 "Canal",
	"waterway":              "Canal",
	"navigation canal":      "Canal",
	"lake body of water":    "LakeBodyOfWater",
	"inland lake":           "LakeBodyOfWater",
	"ocean body of water":   "OceanBodyOfWater",
	"open ocean":            "OceanBodyOfWater",
	"pond":                  "Pond",
	"millpond":              "Pond",
	"reservoir":             "Reservoir",
	"water reservoir":       "Reservoir",
	"impoundment":           "Reservoir",
	"river body of water":   "RiverBodyOfWater",
	"watercourse":           "RiverBodyOfWater",
	"sea body of water":     "SeaBodyOfWater",
	"marginal sea":          "SeaBodyOfWater",
	"volcano":               "Volcano",
	"volcanic mountain":     "Volcano",
	"church":                "Church",
	"chapel":                "Church",
	"cathedral":             "Church",
	"basilica":              "Church",
	"catholic church":       "CatholicChurch",
	"roman catholic church": "CatholicChurch",
	"buddhist temple":       "BuddhistTemple",
	"buddhist monastery":    "BuddhistTemple",
	"hindu temple":          "HinduTemple",
	"mandir":                "HinduTemple",
	"mosque":                "Mosque",
	"masjid":                "Mosque",
	"synagogue":             "Synagogue",
	"shul":                  "Synagogue",
}

// batch22Categories pins the browse facet each row lands in: a narrower body of
// water, a volcano and every place of worship browse under place, exactly like
// the parents they hang off.
var batch22Categories = map[string]string{
	"Canal":            "place",
	"LakeBodyOfWater":  "place",
	"OceanBodyOfWater": "place",
	"Pond":             "place",
	"Reservoir":        "place",
	"RiverBodyOfWater": "place",
	"SeaBodyOfWater":   "place",
	"Volcano":          "place",
	"Church":           "place",
	"CatholicChurch":   "place",
	"BuddhistTemple":   "place",
	"HinduTemple":      "place",
	"Mosque":           "place",
	"Synagogue":        "place",
}

// TestBatch22TypesAndFacets holds every new type to the browse shape the UI reads
// and pins the facet counts the batch produces.
func TestBatch22TypesAndFacets(t *testing.T) {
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
	for _, name := range batch22Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-22 type %s", name)

		require.Equal(t, batch22Parents[name], ty.Parent, "%s parent", name)
		require.True(t, names[ty.Parent], "type %s has unresolved parent %s", name, ty.Parent)

		require.Equal(t, batch22Categories[name], ty.Category, "%s category", name)
		require.Equal(t, "place", ty.Category, "%s has unexpected category %q", name, ty.Category)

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

	// The facet counts these 14 rows produce, computed over the batch's own rows.
	require.Equal(t, map[string]int{"place": 14}, facets, "batch-22 facet contribution")

	got := List(cat, ListFilter{Category: "place", Limit: maxListLimit})
	require.GreaterOrEqual(t, len(got.Types), 14, "place facet lost batch-22 types")
	for _, name := range batch22Types {
		require.True(t, hasSummary(got.Types, name), "place facet is missing %s", name)
	}
}

// TestBatch22ProjectionChains pins the hops the new anchors add, so projecting a
// leaf carries every intermediate ancestor up to Thing. The water rows reach
// Thing through BodyOfWater -> Landform -> Place; the worship rows through
// PlaceOfWorship -> CivicStructure -> Place, and CatholicChurch adds the Church
// hop on top.
func TestBatch22ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	water := []string{"BodyOfWater", "Landform", "Place", "Thing"}
	worship := []string{"PlaceOfWorship", "CivicStructure", "Place", "Thing"}
	cases := map[string][]string{
		"Canal":            water,
		"LakeBodyOfWater":  water,
		"OceanBodyOfWater": water,
		"Pond":             water,
		"Reservoir":        water,
		"RiverBodyOfWater": water,
		"SeaBodyOfWater":   water,
		"Volcano":          {"Landform", "Place", "Thing"},
		"Church":           worship,
		"CatholicChurch":   append([]string{"Church"}, worship...),
		"BuddhistTemple":   worship,
		"HinduTemple":      worship,
		"Mosque":           worship,
		"Synagogue":        worship,
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch22AliasOwnership pins every alias the batch introduces, proves the
// YAML and the list above agree, and records the two migrations this batch
// requires.
//
// A type name outranks an alias, so a new type whose name is an existing alias
// steals that word. Two classes in this batch are named by a word a broader row
// already answered to, and in both cases the narrower type is the thing the word
// means: a reservoir is a Reservoir, not merely a BodyOfWater, and a volcano is a
// Landform, not a Mountain. So the word moves down to the narrower owner rather
// than being duplicated -- the same pattern as catalog-health-types, where two
// health words migrated to the narrower types. No entry is added to
// shadowedExactFields: a correct migration leaves that allowlist untouched.
func TestBatch22AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	inBatch := make(map[string]bool, len(batch22Types))
	for _, name := range batch22Types {
		inBatch[name] = true
	}
	existing := make(map[string]string)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
		if inBatch[ty.Name] {
			continue
		}
		for _, alias := range ty.Labels {
			existing[alias] = ty.Name
		}
	}

	// The hardcoded map is the documented contract; the YAML is what ships. They
	// must name the same aliases, or one of the two is stale.
	declared := make(map[string][]string)
	for alias, name := range batch22Aliases {
		declared[name] = append(declared[name], alias)
	}
	for _, name := range batch22Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-22 type %s", name)
		require.ElementsMatch(t, declared[name], ty.Labels,
			"%s ships aliases %v but the batch test declares %v", name, ty.Labels, declared[name])
	}

	for alias, name := range batch22Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-22 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for alias, want := range batch22Aliases {
		got := ResolveTypes(cat, alias, 3)
		require.NotEmpty(t, got, "no match for %q", alias)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s", alias, got[0].Name, want)
	}

	// The two migrations, in both directions: the narrower type owns the word,
	// and the broader row no longer declares it.
	for _, moved := range []struct{ alias, from, to string }{
		{alias: "reservoir", from: "BodyOfWater", to: "Reservoir"},
		{alias: "volcano", from: "Mountain", to: "Volcano"},
	} {
		from, ok := Detail(cat, moved.from)
		require.True(t, ok, "detail of %s", moved.from)
		require.NotContains(t, from.Type.Labels, moved.alias,
			"%s must no longer declare %q; it belongs to %s now", moved.from, moved.alias, moved.to)

		to, ok := Detail(cat, moved.to)
		require.True(t, ok, "detail of %s", moved.to)
		require.Contains(t, to.Type.Labels, moved.alias,
			"%s must declare %q now that the word moved down to it", moved.to, moved.alias)
	}

	// The words the broader rows keep are still theirs, and the words this batch
	// deliberately did not take still resolve to their installed owners.
	for query, want := range map[string]string{
		"body of water":      "BodyOfWater",
		"lake":               "BodyOfWater",
		"sea":                "BodyOfWater",
		"ocean":              "BodyOfWater",
		"river":              "BodyOfWater",
		"bay":                "BodyOfWater",
		"landform":           "Landform",
		"natural feature":    "Landform",
		"terrain":            "Landform",
		"place of worship":   "PlaceOfWorship",
		"religious building": "PlaceOfWorship",
		"mountain":           "Mountain",
		"peak":               "Mountain",
		"summit":             "Mountain",
		"hill":               "Mountain",
		"waterfall":          "Waterfall",
		"beach":              "Beach",
		"bridge":             "Bridge",
		"house":              "House",
		"home":               "House",
		"residence":          "Residence",
		"dwelling":           "House",
		"villa":              "House",
		"room":               "Room",
		"meeting room":       "MeetingRoom",
		"conference room":    "Room",
		"hotel room":         "HotelRoom",
		"office":             "Room",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s; the batch must not take a word an installed type answers to",
			query, got[0].Name, want)
	}
}

// TestBatch22IconsAndPalette guards #1353 for the new types and proves the batch
// reused the palette rather than extending it. TypePalette is the reviewed list
// of identity colours; a batch that needs a new shade edits that list
// deliberately and updates this pin with its colour, so an accidental twelfth
// purple cannot pass as a batch-local choice.
func TestBatch22IconsAndPalette(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch22Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-22 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
		color, ok := ty.UI["color"].(string)
		require.True(t, ok, "%s has no ui.color", name)
		require.True(t, IsTypePaletteColor(color),
			"%s ships colour %q outside TypePalette", name, color)
	}
	require.Len(t, TypePalette, 42,
		"batch 22 adds no colour; a later batch that adds one updates this pin with it")
}

// TestBatch22ShadowedExactFieldsUnchanged proves the two alias migrations did not
// buy their cleanliness by widening the shadowed allowlist: the set is still the
// ten entries #1398 measured, and the ratchet (remove, never add) holds.
func TestBatch22ShadowedExactFieldsUnchanged(t *testing.T) {
	require.Len(t, shadowedExactFields, 10,
		"the two batch-22 migrations move a word between owners; they must not need a shadowed-field exception")
}

// TestBatch22NoCredentialProperties carries batch 21's exposure guard over this
// batch's rows. A catalogue property is an extraction target -- it becomes
// full-text and vector indexed, returned by entity reads and pulled into prompts
// -- and the platform has no sensitive-field mechanism, so a credential-shaped
// property cannot ship at all. Batch 21 removed access_code from DeliveryEvent
// for exactly this reason; see TestBatch21NoCredentialProperties.
func TestBatch22NoCredentialProperties(t *testing.T) {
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

	for _, name := range batch22Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-22 type %s", name)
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

// TestBatch22Relationships pins the edges the batch gains through ancestry. No
// relationship is declared by the batch: every new pair is the expansion of a
// declaration the catalogue already had, because each new type is a Place
// descendant and six declarations name Place.
//
// Measured on pack 1.14.0 (480 types, 37,275 pre-dedup / 35,875 deduped pairs)
// this batch moves the tip by +4,816 pairs, to 494 types and 42,091 / 40,691
// (84.2% of maxAncestryPairs). Per declaration: content_location +2,394 (14 new
// places x 171 CreativeWork descendants), contained_in_place +1,344 (a Place x
// Place cross-product: 14 x 55 target rows plus 14 x 41 source rows),
// located_at +896 (14 x 64 Event/LocalBusiness descendants), trip_origin and
// trip_destination +70 each (14 x 5 trips), home_location +42 (14 x 3 people).
// The new pairs do not collide with any existing one, so the deduped delta is
// the same +4,816.
func TestBatch22Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// contained_in_place: Place -> Place, expanded to the new leaves in both
		// directions -- a new place is a contained-in target for every place, and
		// a container of every other place.
		{"contained_in_place", "Canal", "LakeBodyOfWater"},
		{"contained_in_place", "Volcano", "Place"},
		{"contained_in_place", "Place", "Mosque"},
		// content_location: CreativeWork -> Place.
		{"content_location", "Movie", "Volcano"},
		{"content_location", "Book", "Mosque"},
		// located_at: Event / LocalBusiness -> Place.
		{"located_at", "MusicEvent", "Church"},
		{"located_at", "Restaurant", "Canal"},
		// home_location: Person -> Place.
		{"home_location", "Person", "Pond"},
		// trip_origin / trip_destination: Trip -> Place.
		{"trip_origin", "Trip", "Canal"},
		{"trip_destination", "Trip", "Synagogue"},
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
	inBatch := make(map[string]bool, len(batch22Types))
	for _, name := range batch22Types {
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
			"%s hits %s -> %s; batch 22 declares no relationship of its own",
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

	for _, name := range batch22Types {
		// 64 = 27 Event descendants + 37 LocalBusiness descendants; 55 = every
		// Place descendant after this batch; 171 = every CreativeWork descendant.
		// Floors, not equalities: a later batch that adds an event, a place or a
		// work raises them legitimately.
		require.GreaterOrEqual(t, locatedTargets[name], 64,
			"located_at lost %s's event and business place pairs", name)
		require.GreaterOrEqual(t, containedTargets[name], 55,
			"contained_in_place lost %s's container pairs", name)
		require.GreaterOrEqual(t, contentTargets[name], 171,
			"content_location lost %s's work pairs", name)
	}

	// No exact global total is pinned: the tip is only bounded, so a later batch
	// can add types without rewording this one.
	t.Logf("catalog total pairs: %d", len(cat.Relationships))
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
