package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch19Types is the batch-19 expansion: the five broadcast channels, the three
// broadcast services, the four roles, the five member and occupational programs,
// and the three permits. All twenty sit on schema.org's Intangible branch except
// the four services, which sit on Service, and every one of them is a single
// -parent class upstream.
var batch19Types = []string{
	// intangible.yaml — broadcast channels
	"BroadcastChannel", "RadioChannel", "TelevisionChannel", "AMRadioChannel",
	"FMRadioChannel",
	// intangible.yaml — broadcast services
	"BroadcastService", "RadioBroadcastService", "CableOrSatelliteService",
	// intangible.yaml — roles
	"LinkRole", "OrganizationRole", "EmployeeRole", "PerformanceRole",
	// intangible.yaml — member and occupational programs
	"MemberProgram", "MemberProgramTier", "ProgramMembership",
	"EducationalOccupationalProgram", "WorkBasedProgram",
	// intangible.yaml — services and permits
	"GovernmentService", "GovernmentPermit", "Permit",
}

// batch19Parents pins each new type's anchor. Every class in this batch has
// exactly one rdfs:subClassOf upstream, so nothing here is a flattening: the
// catalogue repeats the vocabulary parent and TestBatch19Flattenings proves it
// against batch19SchemaParents.
//
// Five of the anchors are same-batch parents (BroadcastChannel, RadioChannel,
// OrganizationRole, EducationalOccupationalProgram and Permit), which is the
// shape batch 17 already shipped with DataFeed and CompleteDataFeed: a child may
// land beside its parent as long as the parent is in the same data set.
var batch19Parents = map[string]string{
	"BroadcastChannel":               "Intangible",
	"RadioChannel":                   "BroadcastChannel",
	"TelevisionChannel":              "BroadcastChannel",
	"AMRadioChannel":                 "RadioChannel",
	"FMRadioChannel":                 "RadioChannel",
	"BroadcastService":               "Service",
	"RadioBroadcastService":          "BroadcastService",
	"CableOrSatelliteService":        "Service",
	"LinkRole":                       "Role",
	"OrganizationRole":               "Role",
	"EmployeeRole":                   "OrganizationRole",
	"PerformanceRole":                "Role",
	"MemberProgram":                  "Intangible",
	"MemberProgramTier":              "Intangible",
	"ProgramMembership":              "Intangible",
	"EducationalOccupationalProgram": "Intangible",
	"WorkBasedProgram":               "EducationalOccupationalProgram",
	"GovernmentService":              "Service",
	"GovernmentPermit":               "Permit",
	"Permit":                         "Intangible",
}

// batch19SchemaParents is every rdfs:subClassOf each new type has in schema.org,
// read from the vocabulary snapshot rather than from this catalogue. All twenty
// have exactly one, so the catalogue cannot be flattening any of them.
var batch19SchemaParents = map[string][]string{
	"BroadcastChannel":               {"Intangible"},
	"RadioChannel":                   {"BroadcastChannel"},
	"TelevisionChannel":              {"BroadcastChannel"},
	"AMRadioChannel":                 {"RadioChannel"},
	"FMRadioChannel":                 {"RadioChannel"},
	"BroadcastService":               {"Service"},
	"RadioBroadcastService":          {"BroadcastService"},
	"CableOrSatelliteService":        {"Service"},
	"LinkRole":                       {"Role"},
	"OrganizationRole":               {"Role"},
	"EmployeeRole":                   {"OrganizationRole"},
	"PerformanceRole":                {"Role"},
	"MemberProgram":                  {"Intangible"},
	"MemberProgramTier":              {"Intangible"},
	"ProgramMembership":              {"Intangible"},
	"EducationalOccupationalProgram": {"Intangible"},
	"WorkBasedProgram":               {"EducationalOccupationalProgram"},
	"GovernmentService":              {"Service"},
	"GovernmentPermit":               {"Permit"},
	"Permit":                         {"Intangible"},
}

// TestBatch19Flattenings holds the batch to the vocabulary: every new type's
// catalogue parent must be one of its schema.org parents, and no type in this
// batch may have more than one. The second half is the assertion that the batch
// added no flattening -- a type whose anchor dropped a second parent would show
// up here rather than being silently documented.
func TestBatch19Flattenings(t *testing.T) {
	cat := loadCat(t)

	var multiParent []string
	for _, name := range batch19Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		schemaParents := batch19SchemaParents[name]
		require.NotEmpty(t, schemaParents, "%s has no recorded schema.org parent", name)
		require.Contains(t, schemaParents, d.Type.Parent,
			"%s is anchored at %s, which is not one of its schema.org parents %v",
			name, d.Type.Parent, schemaParents)
		require.Equal(t, batch19Parents[name], d.Type.Parent,
			"%s must be anchored at %s", name, batch19Parents[name])
		if len(schemaParents) > 1 {
			multiParent = append(multiParent, name)
		}
	}

	require.Empty(t, multiParent,
		"no type in batch 19 is multi-parent upstream; these gained a parent: %v", multiParent)
}

// batch19Aliases is every alias the batch introduces, mapped to its canonical
// type.
var batch19Aliases = map[string]string{
	"broadcast channel":       "BroadcastChannel",
	"broadcast medium":        "BroadcastChannel",
	"radio channel":           "RadioChannel",
	"radio frequency":         "RadioChannel",
	"television channel":      "TelevisionChannel",
	"tv channel":              "TelevisionChannel",
	"am radio channel":        "AMRadioChannel",
	"am band":                 "AMRadioChannel",
	"fm radio channel":        "FMRadioChannel",
	"fm band":                 "FMRadioChannel",
	"broadcast service":       "BroadcastService",
	"broadcaster":             "BroadcastService",
	"radio broadcast service": "RadioBroadcastService",
	"radio broadcaster":       "RadioBroadcastService",
	"cable service":           "CableOrSatelliteService",
	"satellite service":       "CableOrSatelliteService",
	"cable tv":                "CableOrSatelliteService",
	"link role":               "LinkRole",
	"hyperlink role":          "LinkRole",
	"organization role":       "OrganizationRole",
	"org role":                "OrganizationRole",
	"employee role":           "EmployeeRole",
	"job role":                "EmployeeRole",
	"performance role":        "PerformanceRole",
	"performer role":          "PerformanceRole",
	"membership program":      "MemberProgram",
	"member program":          "MemberProgram",
	"loyalty program":         "MemberProgram",
	"membership tier":         "MemberProgramTier",
	"member tier":             "MemberProgramTier",
	"program tier":            "MemberProgramTier",
	"program membership":      "ProgramMembership",
	"membership":              "ProgramMembership",
	"educational program":     "EducationalOccupationalProgram",
	"occupational program":    "EducationalOccupationalProgram",
	"training program":        "EducationalOccupationalProgram",
	"work-based program":      "WorkBasedProgram",
	"work based program":      "WorkBasedProgram",
	"apprenticeship":          "WorkBasedProgram",
	"government service":      "GovernmentService",
	"public service":          "GovernmentService",
	"government permit":       "GovernmentPermit",
	"public permit":           "GovernmentPermit",
	"permit":                  "Permit",
	"licence":                 "Permit",
	"license":                 "Permit",
}

// batch19Categories pins the browse facet each row lands in. Unlike the CreativeWork
// batches, category is not inherited from the parent here: Service is browsed under
// commerce and Intangible under knowledge, but a government service and a permit are
// looked for under government, which is where the existing two rows live.
var batch19Categories = map[string]string{
	"BroadcastChannel":               "media",
	"RadioChannel":                   "media",
	"TelevisionChannel":              "media",
	"AMRadioChannel":                 "media",
	"FMRadioChannel":                 "media",
	"BroadcastService":               "commerce",
	"RadioBroadcastService":          "commerce",
	"CableOrSatelliteService":        "commerce",
	"LinkRole":                       "work",
	"OrganizationRole":               "work",
	"EmployeeRole":                   "work",
	"PerformanceRole":                "work",
	"MemberProgram":                  "work",
	"MemberProgramTier":              "work",
	"ProgramMembership":              "work",
	"EducationalOccupationalProgram": "education",
	"WorkBasedProgram":               "education",
	"GovernmentService":              "government",
	"GovernmentPermit":               "government",
	"Permit":                         "government",
}

// TestBatch19TypesAndFacets holds every new type to the browse shape the UI reads
// and pins the facet counts the batch produces.
func TestBatch19TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch19Types, 20)

	names := make(map[string]bool, len(cat.Types))
	// lowerNames answers the alias check the way the resolver does: the loader
	// folds case, so an alias that differs from a type name only in case is still
	// the same word.
	lowerNames := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
		lowerNames[strings.ToLower(ty.Name)] = true
	}

	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	wantCategory := map[string]bool{
		"media": true, "commerce": true, "work": true, "education": true, "government": true,
	}
	facets := map[string]int{}
	for _, name := range batch19Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-19 type %s", name)

		require.Equal(t, batch19Parents[name], ty.Parent, "%s parent", name)
		require.True(t, names[ty.Parent], "type %s has unresolved parent %s", name, ty.Parent)

		require.Equal(t, batch19Categories[name], ty.Category, "%s category", name)
		require.True(t, wantCategory[ty.Category], "%s has unexpected category %q", name, ty.Category)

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
			lowered := strings.ToLower(alias)
			// An alias identical to its own type's name is redundant but harmless
			// (the exact type name wins in the resolver anyway); the hazard is an
			// alias that takes a word *another* installed type answers to.
			require.False(t, lowerNames[lowered] && lowered != strings.ToLower(name),
				"%s alias %q is also a type name; that word needs a migration", name, alias)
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

	// The facet counts these 20 rows produce.
	require.Equal(t, 5, facets["media"], "media facet contribution")
	require.Equal(t, 3, facets["commerce"], "commerce facet contribution")
	require.Equal(t, 7, facets["work"], "work facet contribution")
	require.Equal(t, 2, facets["education"], "education facet contribution")
	require.Equal(t, 3, facets["government"], "government facet contribution")

	got := List(cat, ListFilter{Limit: maxListLimit})
	catalogue := make(map[string]int, len(got.Categories))
	for _, c := range got.Categories {
		catalogue[c.Key] = c.Count
	}
	for category, want := range facets {
		require.GreaterOrEqual(t, catalogue[category], want,
			"%s facet lost types", category)
	}
}

// TestBatch19ProjectionChains pins the hops the new anchors add, so projecting a
// leaf carries every intermediate ancestor up to Thing. Five types are anchored at
// a same-batch parent, so their chain is three or four hops rather than two.
func TestBatch19ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"BroadcastChannel":               {"Intangible", "Thing"},
		"RadioChannel":                   {"BroadcastChannel", "Intangible", "Thing"},
		"TelevisionChannel":              {"BroadcastChannel", "Intangible", "Thing"},
		"AMRadioChannel":                 {"RadioChannel", "BroadcastChannel", "Intangible", "Thing"},
		"FMRadioChannel":                 {"RadioChannel", "BroadcastChannel", "Intangible", "Thing"},
		"BroadcastService":               {"Service", "Thing"},
		"RadioBroadcastService":          {"BroadcastService", "Service", "Thing"},
		"CableOrSatelliteService":        {"Service", "Thing"},
		"LinkRole":                       {"Role", "Thing"},
		"OrganizationRole":               {"Role", "Thing"},
		"EmployeeRole":                   {"OrganizationRole", "Role", "Thing"},
		"PerformanceRole":                {"Role", "Thing"},
		"MemberProgram":                  {"Intangible", "Thing"},
		"MemberProgramTier":              {"Intangible", "Thing"},
		"ProgramMembership":              {"Intangible", "Thing"},
		"EducationalOccupationalProgram": {"Intangible", "Thing"},
		"WorkBasedProgram":               {"EducationalOccupationalProgram", "Intangible", "Thing"},
		"GovernmentService":              {"Service", "Thing"},
		"GovernmentPermit":               {"Permit", "Intangible", "Thing"},
		"Permit":                         {"Intangible", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch19AliasOwnership pins the aliases the batch introduces and proves no
// existing type lost a word to it.
func TestBatch19AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	inBatch := make(map[string]bool, len(batch19Types))
	for _, name := range batch19Types {
		inBatch[name] = true
	}
	existing := make(map[string]string)
	for _, ty := range cat.Types {
		if inBatch[ty.Name] {
			continue
		}
		for _, alias := range ty.Labels {
			existing[alias] = ty.Name
		}
	}
	for alias, name := range batch19Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-19 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for query, want := range batch19Aliases {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}

	// The words the existing owners already had are still theirs. "channel" is
	// deliberately not asserted: it is a new word this batch introduces, and a
	// bare fuzzy query ranks one of the five channel types first, which is not a
	// migration of an existing alias.
	for query, want := range map[string]string{
		"service": "Service",
		"role":    "Role",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

// TestBatch19IconsRenderable guards #1353 for the new types.
func TestBatch19IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch19Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-19 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch19Relationships pins the one edge the batch gains through ancestry. No
// relationship is declared by the batch: provided_by is declared
// Service -> Person / Organization, and each of the four new Service descendants
// expands it over all 56 human and organizational providers.
//
// Measured on pack 1.12.2 (425 types, 34,005 pairs) this batch moves the tip by
// +224 pairs, to 445 types and 34,229: exactly 56 per new service, and no other
// declaration touches the batch. The catalogue total is logged, never asserted,
// because later batches land against the same lines.
func TestBatch19Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		{"provided_by", "BroadcastService", "Organization"},
		{"provided_by", "BroadcastService", "Person"},
		{"provided_by", "RadioBroadcastService", "NewsMediaOrganization"},
		{"provided_by", "CableOrSatelliteService", "Corporation"},
		{"provided_by", "GovernmentService", "GovernmentOrganization"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	perSource := map[string]int{}
	for _, r := range cat.Relationships {
		if r.Name == "provided_by" {
			perSource[r.SourceType]++
		}
	}
	for _, source := range []string{
		"BroadcastService", "RadioBroadcastService", "CableOrSatelliteService", "GovernmentService",
	} {
		// 56 = every Person and Organization descendant. A floor, not an equality:
		// a later batch that adds a provider type raises it by design.
		require.GreaterOrEqual(t, perSource[source], 56,
			"provided_by lost %s's provider pairs", source)
	}

	// Nothing outside Service gained the edge: a role or a program is not
	// provided by an organization in this catalogue.
	for _, name := range []string{
		"LinkRole", "OrganizationRole", "EmployeeRole", "PerformanceRole",
		"MemberProgram", "MemberProgramTier", "ProgramMembership",
		"EducationalOccupationalProgram", "WorkBasedProgram",
		"BroadcastChannel", "RadioChannel", "TelevisionChannel", "Permit",
	} {
		require.Zero(t, perSource[name], "%s must not be a provided_by source", name)
	}

	t.Logf("catalog total pairs: %d", len(cat.Relationships))
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
