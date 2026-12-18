package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch27Types is batch 27: schools, civic institutions and government buildings.
// The six school kinds are siblings under EducationalOrganization (schema.org
// does not nest them under School); ChildCare is a LocalBusiness; Library and the
// emergency stations are civic structures; the government offices and buildings
// complete the civic branch.
var batch27Types = []string{
	// organization.yaml
	"School", "ElementarySchool", "MiddleSchool", "HighSchool", "Preschool",
	"CollegeOrUniversity", "ChildCare",
	// place.yaml
	"Library", "PostOffice", "PoliceStation", "FireStation",
	"EmergencyService", "Courthouse", "CityHall", "Embassy", "GovernmentOffice",
}

// batch27Parents pins each new type's catalogue anchor.
var batch27Parents = map[string]string{
	"School":              "EducationalOrganization",
	"ElementarySchool":    "EducationalOrganization",
	"MiddleSchool":        "EducationalOrganization",
	"HighSchool":          "EducationalOrganization",
	"Preschool":           "EducationalOrganization",
	"CollegeOrUniversity": "EducationalOrganization",
	"ChildCare":           "LocalBusiness",
	"Library":             "CivicStructure",
	"PostOffice":          "GovernmentOffice",
	"PoliceStation":       "CivicStructure",
	"FireStation":         "CivicStructure",
	"EmergencyService":    "LocalBusiness",
	"Courthouse":          "GovernmentBuilding",
	"CityHall":            "GovernmentBuilding",
	"Embassy":             "GovernmentBuilding",
	"GovernmentOffice":    "LocalBusiness",
}

// batch27SchemaParents transcribes every rdfs:subClassOf each new type has in
// schema.org. Most are single-parent; PoliceStation and FireStation are
// multi-parent (CivicStructure x EmergencyService). Library is single-parent
// LocalBusiness upstream but deliberately anchors at CivicStructure in the
// catalogue (documented deviation, see batch27Deviations).
var batch27SchemaParents = map[string][]string{
	"School":              {"EducationalOrganization"},
	"ElementarySchool":    {"EducationalOrganization"},
	"MiddleSchool":        {"EducationalOrganization"},
	"HighSchool":          {"EducationalOrganization"},
	"Preschool":           {"EducationalOrganization"},
	"CollegeOrUniversity": {"EducationalOrganization"},
	"ChildCare":           {"LocalBusiness"},
	"Library":             {"LocalBusiness"},
	"PostOffice":          {"GovernmentOffice"},
	"PoliceStation":       {"CivicStructure", "EmergencyService"},
	"FireStation":         {"CivicStructure", "EmergencyService"},
	"EmergencyService":    {"LocalBusiness"},
	"Courthouse":          {"GovernmentBuilding"},
	"CityHall":            {"GovernmentBuilding"},
	"Embassy":             {"GovernmentBuilding"},
	"GovernmentOffice":    {"LocalBusiness"},
}

// batch27FlattenedFrom records the upstream parent the catalogue does not use as
// a multi-parent anchor. PoliceStation and FireStation rejoin the Place branch
// (CivicStructure) and drop EmergencyService, the business branch.
var batch27FlattenedFrom = map[string]string{
	"PoliceStation": "EmergencyService",
	"FireStation":   "EmergencyService",
}

// batch27Deviations records the one single-parent class whose catalogue anchor
// deviates from its schema.org parent: Library is a LocalBusiness upstream but is
// modelled as a public building under CivicStructure so it keeps its Place
// ancestry.
var batch27Deviations = map[string]string{
	"Library": "LocalBusiness",
}

// batch27Aliases is every alias the batch introduces, including the aliases
// migrated off EducationalOrganization and GovernmentBuilding.
var batch27Aliases = map[string]string{
	"school":                       "School",
	"schoolhouse":                  "School",
	"elementary school":            "ElementarySchool",
	"grade school":                 "ElementarySchool",
	"primary school":               "ElementarySchool",
	"middle school":                "MiddleSchool",
	"junior high school":           "MiddleSchool",
	"junior high":                  "MiddleSchool",
	"high school":                  "HighSchool",
	"secondary school":             "HighSchool",
	"senior high school":           "HighSchool",
	"preschool":                    "Preschool",
	"pre-school":                   "Preschool",
	"nursery school":               "Preschool",
	"kindergarten":                 "Preschool",
	"college":                      "CollegeOrUniversity",
	"university":                   "CollegeOrUniversity",
	"college or university":        "CollegeOrUniversity",
	"higher education institution": "CollegeOrUniversity",
	"childcare":                    "ChildCare",
	"child care":                   "ChildCare",
	"daycare":                      "ChildCare",
	"nursery":                      "ChildCare",
	"library":                      "Library",
	"public library":               "Library",
	"lending library":              "Library",
	"post office":                  "PostOffice",
	"mail office":                  "PostOffice",
	"postal office":                "PostOffice",
	"police station":               "PoliceStation",
	"police precinct":              "PoliceStation",
	"precinct":                     "PoliceStation",
	"fire station":                 "FireStation",
	"firehouse":                    "FireStation",
	"fire hall":                    "FireStation",
	"emergency service":            "EmergencyService",
	"emergency services":           "EmergencyService",
	"emergency responder":          "EmergencyService",
	"courthouse":                   "Courthouse",
	"court house":                  "Courthouse",
	"court building":               "Courthouse",
	"city hall":                    "CityHall",
	"town hall":                    "CityHall",
	"municipal hall":               "CityHall",
	"embassy":                      "Embassy",
	"consulate":                    "Embassy",
	"diplomatic mission":           "Embassy",
	"government office":            "GovernmentOffice",
	"public office":                "GovernmentOffice",
	"government department":        "GovernmentOffice",
}

// batch27Categories pins the browse facets.
var batch27Categories = map[string]string{
	"School":              "education",
	"ElementarySchool":    "education",
	"MiddleSchool":        "education",
	"HighSchool":          "education",
	"Preschool":           "education",
	"CollegeOrUniversity": "education",
	"ChildCare":           "education",
	"Library":             "place",
	"PostOffice":          "government",
	"PoliceStation":       "government",
	"FireStation":         "government",
	"EmergencyService":    "government",
	"Courthouse":          "government",
	"CityHall":            "government",
	"Embassy":             "government",
	"GovernmentOffice":    "government",
}

// TestBatch27UpstreamAndFlattening holds the batch to the vocabulary snapshot:
// every anchor is a schema.org parent except Library's documented CivicStructure
// deviation, the only multi-parent classes are PoliceStation and FireStation, and
// no existing type was reparented.
func TestBatch27UpstreamAndFlattening(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch27Types, 16)

	installed := make(map[string]bool, len(cat.Types))
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		installed[ty.Name] = true
		byName[ty.Name] = ty
	}

	for _, name := range batch27Types {
		upstream := batch27SchemaParents[name]
		require.NotEmpty(t, upstream, "%s has no recorded schema.org parent", name)

		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)

		if deviation, ok := batch27Deviations[name]; ok {
			require.Equal(t, batch27Parents[name], d.Type.Parent,
				"%s must anchor at its documented deviation parent", name)
			require.Equal(t, []string{deviation}, upstream,
				"%s deviation must name its schema.org parent", name)
			require.Len(t, upstream, 1, "%s is not a multi-parent deviation", name)
			continue
		}

		require.Equal(t, batch27Parents[name], d.Type.Parent, "%s parent", name)
		anchored := false
		for _, parent := range upstream {
			if parent == d.Type.Parent {
				anchored = true
				continue
			}
			require.Equalf(t, parent, batch27FlattenedFrom[name],
				"%s drops upstream parent %s without declaring it", name, parent)
		}
		require.Truef(t, anchored,
			"%s is anchored at %s, which is not one of its upstream parents %v",
			name, d.Type.Parent, upstream)
	}

	// The multi-parent set is exactly PoliceStation and FireStation; each flattens
	// EmergencyService, which lands in this same batch.
	for _, name := range []string{"PoliceStation", "FireStation"} {
		require.Equal(t, []string{"CivicStructure", "EmergencyService"}, batch27SchemaParents[name], name)
		require.Equal(t, "EmergencyService", batch27FlattenedFrom[name], name)
		require.True(t, installed["EmergencyService"], "EmergencyService must land in batch 27")
	}
	for _, name := range batch27Types {
		if len(batch27SchemaParents[name]) > 1 {
			require.Contains(t, []string{"PoliceStation", "FireStation"}, name,
				"%s is multi-parent but not a declared flattening", name)
		}
	}

	// No existing type was reparented.
	require.Equal(t, "Organization", byName["EducationalOrganization"].Parent)
	require.Equal(t, "CivicStructure", byName["GovernmentBuilding"].Parent)
	require.Equal(t, "LocalBusiness", byName["GovernmentOffice"].Parent)
	require.Equal(t, "Organization", byName["LocalBusiness"].Parent)
	require.Equal(t, "Place", byName["CivicStructure"].Parent)
}

// TestBatch27TypesAndFacets holds every new type to the browse shape the UI reads.
func TestBatch27TypesAndFacets(t *testing.T) {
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
	for _, name := range batch27Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-27 type %s", name)

		require.Equal(t, batch27Parents[name], ty.Parent, "%s parent", name)
		require.True(t, names[ty.Parent], "type %s has unresolved parent %s", name, ty.Parent)

		require.Equal(t, batch27Categories[name], ty.Category, "%s category", name)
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

	require.Equal(t, map[string]int{"education": 7, "government": 8, "place": 1}, facets,
		"batch-27 facet contribution")

	for category, want := range facets {
		got := List(cat, ListFilter{Category: category, Limit: maxListLimit})
		count := 0
		for _, summary := range got.Types {
			if inBatch27(summary.Name) {
				count++
			}
		}
		require.Equal(t, want, count, "%s facet lost batch-27 types", category)
	}
}

// TestBatch27ProjectionChains pins the ancestry each new type projects.
func TestBatch27ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	want := map[string][]string{
		"School":              {"EducationalOrganization", "Organization", "Thing"},
		"ElementarySchool":    {"EducationalOrganization", "Organization", "Thing"},
		"MiddleSchool":        {"EducationalOrganization", "Organization", "Thing"},
		"HighSchool":          {"EducationalOrganization", "Organization", "Thing"},
		"Preschool":           {"EducationalOrganization", "Organization", "Thing"},
		"CollegeOrUniversity": {"EducationalOrganization", "Organization", "Thing"},
		"ChildCare":           {"LocalBusiness", "Organization", "Thing"},
		"Library":             {"CivicStructure", "Place", "Thing"},
		"PostOffice":          {"GovernmentOffice", "LocalBusiness", "Organization", "Thing"},
		"PoliceStation":       {"CivicStructure", "Place", "Thing"},
		"FireStation":         {"CivicStructure", "Place", "Thing"},
		"EmergencyService":    {"LocalBusiness", "Organization", "Thing"},
		"Courthouse":          {"GovernmentBuilding", "CivicStructure", "Place", "Thing"},
		"CityHall":            {"GovernmentBuilding", "CivicStructure", "Place", "Thing"},
		"Embassy":             {"GovernmentBuilding", "CivicStructure", "Place", "Thing"},
		"GovernmentOffice":    {"LocalBusiness", "Organization", "Thing"},
	}
	for name, ancestors := range want {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, ancestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch27IconsAndPalette guards the icon and palette rules for the new
// types. No palette entry is added and every icon is in the renderable set.
func TestBatch27IconsAndPalette(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch27Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-27 type %s", name)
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

// TestBatch27AliasOwnership pins every alias the batch introduces, proves the
// YAML and the list above agree, proves no alias collides with an existing type
// outside the batch, and pins both directions of every migration.
func TestBatch27AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	byName := make(map[string]Type, len(cat.Types))
	existing := make(map[string]string)
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
		if inBatch27(ty.Name) {
			continue
		}
		existing[strings.ToLower(ty.Name)] = ty.Name
		existing[strings.ToLower(ty.Label)] = ty.Name
		for _, alias := range ty.Labels {
			existing[strings.ToLower(alias)] = ty.Name
		}
	}

	declared := make(map[string][]string)
	for alias, name := range batch27Aliases {
		declared[name] = append(declared[name], alias)
	}
	for _, name := range batch27Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-27 type %s", name)
		require.ElementsMatch(t, declared[name], ty.Labels,
			"%s ships aliases %v but the batch test declares %v", name, ty.Labels, declared[name])
	}

	for alias, name := range batch27Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-27 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for alias, want := range batch27Aliases {
		got := ResolveTypes(cat, alias, 3)
		require.NotEmpty(t, got, "no match for %q", alias)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s", alias, got[0].Name, want)
	}

	// Migrated words leave the old owners; the old owners keep their generic words.
	require.ElementsMatch(t, []string{"education"}, byName["EducationalOrganization"].Labels,
		"EducationalOrganization must keep only education after migrating school/college/university")
	require.ElementsMatch(t, []string{"government building", "parliament", "capitol"},
		byName["GovernmentBuilding"].Labels,
		"GovernmentBuilding must keep only its generic words after migrating courthouse/city hall/town hall/embassy")

	for query, want := range map[string]string{
		"education":           "EducationalOrganization",
		"government building": "GovernmentBuilding",
		"parliament":          "GovernmentBuilding",
		"capitol":             "GovernmentBuilding",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

// TestBatch27ShadowedExactFieldsUnchanged proves no row in this batch needed a
// shadowed-field exception. The allowlist may only shrink from the ten entries
// #1398 measured.
func TestBatch27ShadowedExactFieldsUnchanged(t *testing.T) {
	require.Len(t, shadowedExactFields, 10,
		"batch 27 migrates aliases instead of adding a shadowed field")
}

// TestBatch27NoCredentialProperties carries batch 21's exposure guard over this
// batch's rows, reusing its tokenizer and code-field allowlist.
func TestBatch27NoCredentialProperties(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	words := make(map[string]bool, len(batch21CredentialWords))
	for _, word := range batch21CredentialWords {
		words[word] = true
	}

	for _, name := range batch27Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-27 type %s", name)
		for property := range ty.Properties {
			if batch21NonCredentialCodeFields[property] {
				continue
			}
			for _, token := range batch21PropertyTokens(property) {
				require.False(t, words[token],
					"%s declares credential-shaped property %q (word %q): a catalogue property is an extraction target, so it becomes searchable, embedded and prompt-visible; the platform has no sensitive-field mechanism to exclude it",
					name, property, token)
			}
		}
	}
}

// TestBatch27Relationships pins the edges the batch gains through ancestry. The
// batch declares no relationship: every new pair is the expansion of a
// declaration the catalogue already had, because the new types are Place or
// Organization descendants and the existing declarations name those branches.
//
// Measured on pack 1.19.0 (552 types, 75,489 pre-dedup / 73,129 deduped pairs)
// this batch moves the tip by +9,858 pre-dedup to 568 types and 85,347 / 82,747
// pairs (+9,618 deduped), 56.9% of the 150,000-pair ancestry budget.
func TestBatch27Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// located_at: Event / LocalBusiness -> Place.
		{"located_at", "ChildCare", "Library"},
		{"located_at", "GovernmentOffice", "Cemetery"},
		// parent_organization: Organization -> Organization.
		{"parent_organization", "School", "EducationalOrganization"},
		{"parent_organization", "PostOffice", "GovernmentOffice"},
		// founder: Organization -> Person.
		{"founder", "School", "Person"},
		// authored_by: CreativeWork -> Organization.
		{"authored_by", "CreativeWork", "School"},
		// works_for and member_of: Person -> Organization.
		{"works_for", "Person", "School"},
		{"member_of", "Person", "School"},
		// provided_by: Service -> Organization.
		{"provided_by", "Service", "School"},
		// made_by: Product -> Organization.
		{"made_by", "Product", "School"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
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
		// Place-target and Place-source declarations that did not touch batch 26's
		// pure-Organization stores but do expand to batch 27's civic types.
		"trip_origin":        true,
		"trip_destination":   true,
		"contained_in_place": true,
		"home_location":      true,
		"content_location":   true,
	}
	locatedSources := map[string]int{}
	authoredTargets := map[string]int{}
	for _, r := range cat.Relationships {
		if !inBatch27(r.SourceType) && !inBatch27(r.TargetType) {
			continue
		}
		require.True(t, expanding[r.Name],
			"%s hits %s -> %s; batch 27 declares no relationship of its own",
			r.Name, r.SourceType, r.TargetType)
		if r.Name == "located_at" && inBatch27(r.SourceType) {
			locatedSources[r.SourceType]++
		}
		if r.Name == "authored_by" && inBatch27(r.TargetType) {
			authoredTargets[r.TargetType]++
		}
	}

	// Only LocalBusiness descendants are located_at sources; every Organization
	// descendant is an authored_by / works_for / member_of / founder target.
	for _, name := range batch27Types {
		if name == "ChildCare" || name == "GovernmentOffice" || name == "EmergencyService" || name == "PostOffice" {
			require.GreaterOrEqual(t, locatedSources[name], 70,
				"located_at lost %s's place pairs", name)
		}
		if name != "Library" && name != "PoliceStation" && name != "FireStation" &&
			name != "Courthouse" && name != "CityHall" && name != "Embassy" {
			require.GreaterOrEqual(t, authoredTargets[name], 171,
				"authored_by lost %s's work pairs", name)
		}
	}

	preDedup := batch26PreDedupPairs(t)
	require.GreaterOrEqual(t, len(cat.Relationships), 82_747,
		"the catalogue lost ancestry pairs batch 27 shipped")
	require.GreaterOrEqual(t, preDedup, 85_347,
		"the catalogue lost pre-dedup pairs batch 27 shipped")
	require.Less(t, preDedup, 150_000,
		"pre-dedup expansion must stay under the 150,000-pair ancestry budget")
	t.Logf("catalog total pairs: %d deduped, %d pre-dedup", len(cat.Relationships), preDedup)
}

// TestBatch27BudgetBound is the closing budget check: the whole catalogue after
// this batch must still fit maxAncestryPairs. It is a bound, not a pinned total.
func TestBatch27BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}

func inBatch27(name string) bool {
	for _, n := range batch27Types {
		if n == name {
			return true
		}
	}
	return false
}
