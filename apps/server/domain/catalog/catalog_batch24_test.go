package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch24Types is the batch-24 expansion: the local service trades. Three
// intermediate classes are the business groups schema.org puts under
// LocalBusiness (AutomotiveBusiness, HomeAndConstructionBusiness,
// HealthAndBeautyBusiness) and the rest are the trades a person names when they
// need a car repaired, a plumber, a haircut or a gym.
var batch24Types = []string{
	// services.yaml — automotive
	"AutomotiveBusiness", "AutoBodyShop", "AutoDealer", "AutoRental", "AutoRepair",
	"AutoWash", "GasStation", "MotorcycleDealer", "MotorcycleRepair",
	// services.yaml — home and construction
	"HomeAndConstructionBusiness", "Electrician", "GeneralContractor", "HVACBusiness",
	"HousePainter", "Locksmith", "MovingCompany", "Plumber", "RoofingContractor",
	// services.yaml — health and beauty
	"HealthAndBeautyBusiness", "BeautySalon", "DaySpa", "HairSalon", "HealthClub",
	"NailSalon", "TattooParlor",
}

// batch24Parents pins each new type's catalogue anchor. Nothing is reparented:
// the three intermediates are new rows directly under LocalBusiness, and every
// leaf hangs off its upstream parent.
var batch24Parents = map[string]string{
	"AutomotiveBusiness":          "LocalBusiness",
	"AutoBodyShop":                "AutomotiveBusiness",
	"AutoDealer":                  "AutomotiveBusiness",
	"AutoRental":                  "AutomotiveBusiness",
	"AutoRepair":                  "AutomotiveBusiness",
	"AutoWash":                    "AutomotiveBusiness",
	"GasStation":                  "AutomotiveBusiness",
	"MotorcycleDealer":            "AutomotiveBusiness",
	"MotorcycleRepair":            "AutomotiveBusiness",
	"HomeAndConstructionBusiness": "LocalBusiness",
	"Electrician":                 "HomeAndConstructionBusiness",
	"GeneralContractor":           "HomeAndConstructionBusiness",
	"HVACBusiness":                "HomeAndConstructionBusiness",
	"HousePainter":                "HomeAndConstructionBusiness",
	"Locksmith":                   "HomeAndConstructionBusiness",
	"MovingCompany":               "HomeAndConstructionBusiness",
	"Plumber":                     "HomeAndConstructionBusiness",
	"RoofingContractor":           "HomeAndConstructionBusiness",
	"HealthAndBeautyBusiness":     "LocalBusiness",
	"BeautySalon":                 "HealthAndBeautyBusiness",
	"DaySpa":                      "HealthAndBeautyBusiness",
	"HairSalon":                   "HealthAndBeautyBusiness",
	"HealthClub":                  "HealthAndBeautyBusiness",
	"NailSalon":                   "HealthAndBeautyBusiness",
	"TattooParlor":                "HealthAndBeautyBusiness",
}

// batch24SchemaParents is every rdfs:subClassOf each new type has in schema.org,
// transcribed from the vocabulary snapshot rather than read from this catalogue.
// Twenty-four have exactly one; HealthClub is the one multi-parent class
// (HealthAndBeautyBusiness x SportsActivityLocation) and is declared as such.
var batch24SchemaParents = map[string][]string{
	"AutomotiveBusiness":          {"LocalBusiness"},
	"AutoBodyShop":                {"AutomotiveBusiness"},
	"AutoDealer":                  {"AutomotiveBusiness"},
	"AutoRental":                  {"AutomotiveBusiness"},
	"AutoRepair":                  {"AutomotiveBusiness"},
	"AutoWash":                    {"AutomotiveBusiness"},
	"GasStation":                  {"AutomotiveBusiness"},
	"MotorcycleDealer":            {"AutomotiveBusiness"},
	"MotorcycleRepair":            {"AutomotiveBusiness"},
	"HomeAndConstructionBusiness": {"LocalBusiness"},
	"Electrician":                 {"HomeAndConstructionBusiness"},
	"GeneralContractor":           {"HomeAndConstructionBusiness"},
	"HVACBusiness":                {"HomeAndConstructionBusiness"},
	"HousePainter":                {"HomeAndConstructionBusiness"},
	"Locksmith":                   {"HomeAndConstructionBusiness"},
	"MovingCompany":               {"HomeAndConstructionBusiness"},
	"Plumber":                     {"HomeAndConstructionBusiness"},
	"RoofingContractor":           {"HomeAndConstructionBusiness"},
	"HealthAndBeautyBusiness":     {"LocalBusiness"},
	"BeautySalon":                 {"HealthAndBeautyBusiness"},
	"DaySpa":                      {"HealthAndBeautyBusiness"},
	"HairSalon":                   {"HealthAndBeautyBusiness"},
	"HealthClub":                  {"HealthAndBeautyBusiness", "SportsActivityLocation"},
	"NailSalon":                   {"HealthAndBeautyBusiness"},
	"TattooParlor":                {"HealthAndBeautyBusiness"},
}

// batch24FlattenedFrom records the one upstream parent the catalogue does not
// install. HealthClub is anchored at HealthAndBeautyBusiness (the personal-care
// group that fits the record) and its second upstream parent,
// SportsActivityLocation, is left out: that row does not exist yet, and a later
// sports batch that adds it must not reparent HealthClub -- a batch anchors new
// types, it does not move installed ones.
var batch24FlattenedFrom = map[string]string{
	"HealthClub": "SportsActivityLocation",
}

// batch24Aliases is every alias the batch introduces, mapped to its canonical
// type. No word here moves: none of these is already an exact field of an
// installed type, which is why the two multi-parent retail names (AutoPartsStore
// under Store, HealthClub's sports parent) are handled the way they are.
var batch24Aliases = map[string]string{
	"car business":             "AutomotiveBusiness",
	"vehicle service":          "AutomotiveBusiness",
	"automotive service":       "AutomotiveBusiness",
	"body shop":                "AutoBodyShop",
	"auto body shop":           "AutoBodyShop",
	"collision repair":         "AutoBodyShop",
	"car dealer":               "AutoDealer",
	"auto dealer":              "AutoDealer",
	"dealership":               "AutoDealer",
	"vehicle dealer":           "AutoDealer",
	"car rental":               "AutoRental",
	"auto rental":              "AutoRental",
	"rental car":               "AutoRental",
	"auto repair":              "AutoRepair",
	"car repair":               "AutoRepair",
	"mechanic":                 "AutoRepair",
	"repair shop":              "AutoRepair",
	"car wash":                 "AutoWash",
	"auto wash":                "AutoWash",
	"gas station":              "GasStation",
	"petrol station":           "GasStation",
	"fuel station":             "GasStation",
	"filling station":          "GasStation",
	"motorcycle dealer":        "MotorcycleDealer",
	"motorbike dealer":         "MotorcycleDealer",
	"motorcycle repair":        "MotorcycleRepair",
	"motorbike repair":         "MotorcycleRepair",
	"motorcycle mechanic":      "MotorcycleRepair",
	"home services":            "HomeAndConstructionBusiness",
	"construction business":    "HomeAndConstructionBusiness",
	"trades business":          "HomeAndConstructionBusiness",
	"electrical contractor":    "Electrician",
	"electrician services":     "Electrician",
	"general contractor":       "GeneralContractor",
	"building contractor":      "GeneralContractor",
	"builder":                  "GeneralContractor",
	"hvac":                     "HVACBusiness",
	"heating and cooling":      "HVACBusiness",
	"air conditioning service": "HVACBusiness",
	"house painting":           "HousePainter",
	"painting contractor":      "HousePainter",
	"locksmith services":       "Locksmith",
	"lock service":             "Locksmith",
	"mover":                    "MovingCompany",
	"moving company":           "MovingCompany",
	"removals":                 "MovingCompany",
	"plumbing service":         "Plumber",
	"plumbing contractor":      "Plumber",
	"roofer":                   "RoofingContractor",
	"roofing contractor":       "RoofingContractor",
	"roofing":                  "RoofingContractor",
	"beauty business":          "HealthAndBeautyBusiness",
	"personal care business":   "HealthAndBeautyBusiness",
	"wellness business":        "HealthAndBeautyBusiness",
	"beauty salon":             "BeautySalon",
	"beauty parlour":           "BeautySalon",
	"makeup salon":             "BeautySalon",
	"day spa":                  "DaySpa",
	"spa":                      "DaySpa",
	"wellness spa":             "DaySpa",
	"hair salon":               "HairSalon",
	"hairdresser":              "HairSalon",
	"barber":                   "HairSalon",
	"hair studio":              "HairSalon",
	"gym":                      "HealthClub",
	"fitness center":           "HealthClub",
	"fitness club":             "HealthClub",
	"health spa":               "HealthClub",
	"nail salon":               "NailSalon",
	"nail bar":                 "NailSalon",
	"manicure":                 "NailSalon",
	"tattoo studio":            "TattooParlor",
	"tattoo shop":              "TattooParlor",
	"tattoo parlor":            "TattooParlor",
}

// batch24Categories pins the browse facet each row lands in. The automotive
// trades browse under commerce like Store (they sell and service goods); the
// home and construction trades browse under organization like ProfessionalService
// (they are services, not retailers); the health and beauty trades browse under
// health like MedicalOrganization.
var batch24Categories = map[string]string{
	"AutomotiveBusiness":          "commerce",
	"AutoBodyShop":                "commerce",
	"AutoDealer":                  "commerce",
	"AutoRental":                  "commerce",
	"AutoRepair":                  "commerce",
	"AutoWash":                    "commerce",
	"GasStation":                  "commerce",
	"MotorcycleDealer":            "commerce",
	"MotorcycleRepair":            "commerce",
	"HomeAndConstructionBusiness": "organization",
	"Electrician":                 "organization",
	"GeneralContractor":           "organization",
	"HVACBusiness":                "organization",
	"HousePainter":                "organization",
	"Locksmith":                   "organization",
	"MovingCompany":               "organization",
	"Plumber":                     "organization",
	"RoofingContractor":           "organization",
	"HealthAndBeautyBusiness":     "health",
	"BeautySalon":                 "health",
	"DaySpa":                      "health",
	"HairSalon":                   "health",
	"HealthClub":                  "health",
	"NailSalon":                   "health",
	"TattooParlor":                "health",
}

// TestBatch24SingleParentUpstream holds the batch to the vocabulary: every new
// type's recorded upstream parent is either its anchor, or -- for the one
// multi-parent class -- the anchor is one of them and every dropped parent is
// declared. SportsActivityLocation later landed in batch 30, so HealthClub's
// flattening is now onto an installed branch; the anchor stays HealthAndBeautyBusiness.
func TestBatch24SingleParentUpstream(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch24Types, 25)

	byName := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = true
	}

	for _, name := range batch24Types {
		upstream := batch24SchemaParents[name]
		require.NotEmpty(t, upstream, "%s has no recorded schema.org parent", name)

		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, batch24Parents[name], d.Type.Parent,
			"%s must be anchored at %s", name, batch24Parents[name])

		anchored := false
		for _, parent := range upstream {
			if parent == d.Type.Parent {
				anchored = true
				continue
			}
			require.Equalf(t, parent, batch24FlattenedFrom[name],
				"%s drops upstream parent %s without declaring it", name, parent)
			if name == "HealthClub" && parent == "SportsActivityLocation" {
				require.Truef(t, byName[parent],
					"batch 30 installed SportsActivityLocation, which HealthClub flattens")
				continue
			}
			require.Falsef(t, byName[parent],
				"%s drops upstream parent %s, but it is an installed type", name, parent)
		}
		require.Truef(t, anchored,
			"%s is anchored at %s, which is not one of its upstream parents %v",
			name, d.Type.Parent, upstream)
	}
}

// TestBatch24TypesAndFacets holds every new type to the browse shape the UI reads.
func TestBatch24TypesAndFacets(t *testing.T) {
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
	for _, name := range batch24Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-24 type %s", name)

		require.Equal(t, batch24Parents[name], ty.Parent, "%s parent", name)
		require.True(t, names[ty.Parent], "type %s has unresolved parent %s", name, ty.Parent)

		require.Equal(t, batch24Categories[name], ty.Category, "%s category", name)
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

	require.Equal(t, map[string]int{"commerce": 9, "organization": 9, "health": 7}, facets,
		"batch-24 facet contribution")

	for facet, want := range map[string]int{"commerce": 9, "organization": 9, "health": 7} {
		got := List(cat, ListFilter{Category: facet, Limit: maxListLimit})
		count := 0
		for _, summary := range got.Types {
			if inBatch24(summary.Name) {
				count++
			}
		}
		require.Equal(t, want, count, "%s facet lost batch-24 types", facet)
	}
}

// TestBatch24ProjectionChains pins the hops the three new anchors add, so
// projecting a trade carries every intermediate ancestor up to Thing.
func TestBatch24ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	local := []string{"LocalBusiness", "Organization", "Thing"}
	cases := map[string][]string{
		"AutomotiveBusiness":          local,
		"AutoBodyShop":                append([]string{"AutomotiveBusiness"}, local...),
		"AutoDealer":                  append([]string{"AutomotiveBusiness"}, local...),
		"AutoRental":                  append([]string{"AutomotiveBusiness"}, local...),
		"AutoRepair":                  append([]string{"AutomotiveBusiness"}, local...),
		"AutoWash":                    append([]string{"AutomotiveBusiness"}, local...),
		"GasStation":                  append([]string{"AutomotiveBusiness"}, local...),
		"MotorcycleDealer":            append([]string{"AutomotiveBusiness"}, local...),
		"MotorcycleRepair":            append([]string{"AutomotiveBusiness"}, local...),
		"HomeAndConstructionBusiness": local,
		"Electrician":                 append([]string{"HomeAndConstructionBusiness"}, local...),
		"GeneralContractor":           append([]string{"HomeAndConstructionBusiness"}, local...),
		"HVACBusiness":                append([]string{"HomeAndConstructionBusiness"}, local...),
		"HousePainter":                append([]string{"HomeAndConstructionBusiness"}, local...),
		"Locksmith":                   append([]string{"HomeAndConstructionBusiness"}, local...),
		"MovingCompany":               append([]string{"HomeAndConstructionBusiness"}, local...),
		"Plumber":                     append([]string{"HomeAndConstructionBusiness"}, local...),
		"RoofingContractor":           append([]string{"HomeAndConstructionBusiness"}, local...),
		"HealthAndBeautyBusiness":     local,
		"BeautySalon":                 append([]string{"HealthAndBeautyBusiness"}, local...),
		"DaySpa":                      append([]string{"HealthAndBeautyBusiness"}, local...),
		"HairSalon":                   append([]string{"HealthAndBeautyBusiness"}, local...),
		"HealthClub":                  append([]string{"HealthAndBeautyBusiness"}, local...),
		"NailSalon":                   append([]string{"HealthAndBeautyBusiness"}, local...),
		"TattooParlor":                append([]string{"HealthAndBeautyBusiness"}, local...),
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch24AliasOwnership pins every alias the batch introduces, proves the
// YAML and the list above agree, and proves the batch took no word an installed
// type answers to. Batch 24 needs no migration: the words that would need one
// (AutoPartsStore's retail word and HealthClub's sports parent) are handled by
// parent choice, not by stealing an alias.
func TestBatch24AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	byName := make(map[string]Type, len(cat.Types))
	existing := make(map[string]string)
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
		if inBatch24(ty.Name) {
			continue
		}
		for _, alias := range ty.Labels {
			existing[alias] = ty.Name
		}
	}

	declared := make(map[string][]string)
	for alias, name := range batch24Aliases {
		declared[name] = append(declared[name], alias)
	}
	for _, name := range batch24Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-24 type %s", name)
		require.ElementsMatch(t, declared[name], ty.Labels,
			"%s ships aliases %v but the batch test declares %v", name, ty.Labels, declared[name])
	}

	for alias, name := range batch24Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-24 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for alias, want := range batch24Aliases {
		got := ResolveTypes(cat, alias, 3)
		require.NotEmpty(t, got, "no match for %q", alias)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s", alias, got[0].Name, want)
	}

	// The words this batch deliberately does not take still resolve to their
	// installed owners: the retail word of AutoPartsStore and the sports parent
	// of HealthClub.
	for query, want := range map[string]string{
		"motorcycle":  "Motorcycle",
		"store":       "Store",
		"school":      "School",
		"sports club": "SportsClub",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s; the batch must not take a word an installed type answers to",
			query, got[0].Name, want)
	}
}

// TestBatch24IconsAndPalette guards #1353 for the new types and proves the batch
// reused the palette rather than extending it. TypePalette's length pin lives in
// catalog_batch22_test.go, which owns the "no new shade" assertion; this test
// asserts the per-row membership only.
func TestBatch24IconsAndPalette(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch24Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-24 type %s", name)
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

// TestBatch24ShadowedExactFieldsUnchanged proves no row in this batch needed a
// shadowed-field exception. The allowlist is guarded catalogue-wide by
// TestEveryCatalogExactFieldResolvesToItsOwner; the length pin here is the
// ratchet (remove, never add) against the ten entries #1398 measured.
func TestBatch24ShadowedExactFieldsUnchanged(t *testing.T) {
	require.Len(t, shadowedExactFields, 10,
		"batch 24 adds no shadowed field; a row that needs one is held back, not allowlisted")
}

// TestBatch24NoCredentialProperties carries batch 21's exposure guard over this
// batch's rows. A catalogue property is an extraction target -- it becomes
// full-text and vector indexed, returned by entity reads and pulled into prompts
// -- and the platform has no sensitive-field mechanism, so a credential-shaped
// property cannot ship at all. The tokenizer and the code-field allowlist are
// batch 21's, shared rather than re-implemented.
func TestBatch24NoCredentialProperties(t *testing.T) {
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

	for _, name := range batch24Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-24 type %s", name)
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

// TestBatch24Relationships pins the edges the batch gains through ancestry. The
// batch declares no relationship: every new pair is the expansion of a
// declaration the catalogue already had, because all twenty-five types are
// LocalBusiness descendants and seventeen declarations name Organization or
// LocalBusiness.
//
// Measured on pack 1.16.1 (509 types, 47,686 pre-dedup / 46,286 deduped pairs)
// this batch moves the tip by +15,425 pre-dedup, to 534 types and 63,111 / 61,111.
// The largest term is authored_by (+4,275: every new LocalBusiness is an
// Organization target for 171 CreativeWork sources), then founder and
// parent_organization (+3,350 and +3,275), and located_at (+1,750: 25 new
// businesses x 70 Place descendants). No new pair collides, so the deduped
// delta is the same +14,825.
func TestBatch24Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// located_at: Event / LocalBusiness -> Place.
		{"located_at", "AutoRepair", "Cemetery"},
		{"located_at", "Plumber", "TrainStation"},
		// parent_organization: Organization -> Organization.
		{"parent_organization", "Plumber", "LocalBusiness"},
		// founder: Organization -> Person.
		{"founder", "HealthClub", "Person"},
		// works_for and member_of: Person -> Organization.
		{"works_for", "Person", "Electrician"},
		{"member_of", "Person", "HairSalon"},
		// provided_by: Service -> Organization.
		{"provided_by", "Service", "Plumber"},
		// made_by: Product -> Organization.
		{"made_by", "Product", "HealthAndBeautyBusiness"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	// No relationship is declared by this batch: every row naming a new type comes
	// from a declaration that already existed. A new edge name here means the batch
	// (or a later one) added a declaration, which is a deliberate change and not
	// this test's assumption.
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
		// Batch 25 declared produces, has_project and uses_technology on
		// Organization, so these businesses are now their sources; a later
		// batch that names one of them here is a deliberate declaration, not
		// this test's assumption.
		"produces":        true,
		"has_project":     true,
		"uses_technology": true,
	}
	locatedSources := map[string]int{}
	authoredTargets := map[string]int{}
	for _, r := range cat.Relationships {
		if !inBatch24(r.SourceType) && !inBatch24(r.TargetType) {
			continue
		}
		require.True(t, expanding[r.Name],
			"%s hits %s -> %s; batch 24 declares no relationship of its own",
			r.Name, r.SourceType, r.TargetType)
		if r.Name == "located_at" && inBatch24(r.SourceType) {
			locatedSources[r.SourceType]++
		}
		if r.Name == "authored_by" && inBatch24(r.TargetType) {
			authoredTargets[r.TargetType]++
		}
	}

	for _, name := range batch24Types {
		// 70 = every Place descendant after this batch; 171 = every CreativeWork
		// descendant. Floors, not equalities: a later batch that adds a place or a
		// work raises them legitimately.
		require.GreaterOrEqual(t, locatedSources[name], 70,
			"located_at lost %s's place pairs", name)
		require.GreaterOrEqual(t, authoredTargets[name], 171,
			"authored_by lost %s's work pairs", name)
	}

	// 61,111 is the measured deduped tip of pack 1.17.0; a later batch can only
	// raise it, while a lost declaration or a dropped ancestor fails.
	require.GreaterOrEqual(t, len(cat.Relationships), 61_111,
		"the catalogue lost ancestry pairs batch 24 shipped")
	t.Logf("catalog total pairs: %d", len(cat.Relationships))
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}

// TestBatch24BudgetBound is the closing budget check: the whole catalogue after
// this batch must still fit maxAncestryPairs. It is a bound, not a pinned total,
// so a later batch moves the number without editing this file.
func TestBatch24BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}

func inBatch24(name string) bool {
	for _, n := range batch24Types {
		if n == name {
			return true
		}
	}
	return false
}
