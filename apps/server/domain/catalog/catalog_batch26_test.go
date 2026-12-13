package catalog

import (
	"io/fs"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch26Types is batch 26: the retail Store leaves. These are the store
// subclasses schema.org hangs under Store that the catalogue had not installed
// yet; the fifteen stores that were already there (BookStore, ToyStore, ...)
// stay where they are and are not re-added.
var batch26Types = []string{
	"AutoPartsStore", "ComputerStore", "GardenStore", "HobbyShop",
	"HomeGoodsStore", "MensClothingStore", "MobilePhoneStore",
	"MovieRentalStore", "MusicStore", "OfficeEquipmentStore", "OutletStore",
	"PawnShop", "SportingGoodsStore", "TireShop", "WholesaleStore",
}

// batch26Parents pins every leaf's catalogue anchor. Each one is Store: that is
// the installed retail branch, and no existing type is reparented.
var batch26Parents = map[string]string{
	"AutoPartsStore":       "Store",
	"ComputerStore":        "Store",
	"GardenStore":          "Store",
	"HobbyShop":            "Store",
	"HomeGoodsStore":       "Store",
	"MensClothingStore":    "Store",
	"MobilePhoneStore":     "Store",
	"MovieRentalStore":     "Store",
	"MusicStore":           "Store",
	"OfficeEquipmentStore": "Store",
	"OutletStore":          "Store",
	"PawnShop":             "Store",
	"SportingGoodsStore":   "Store",
	"TireShop":             "Store",
	"WholesaleStore":       "Store",
}

// batch26SchemaParents is every rdfs:subClassOf each type has in schema.org,
// transcribed from the vocabulary snapshot. Fourteen have exactly one parent;
// AutoPartsStore is the one multi-parent class (AutomotiveBusiness x Store).
var batch26SchemaParents = map[string][]string{
	"AutoPartsStore":       {"AutomotiveBusiness", "Store"},
	"ComputerStore":        {"Store"},
	"GardenStore":          {"Store"},
	"HobbyShop":            {"Store"},
	"HomeGoodsStore":       {"Store"},
	"MensClothingStore":    {"Store"},
	"MobilePhoneStore":     {"Store"},
	"MovieRentalStore":     {"Store"},
	"MusicStore":           {"Store"},
	"OfficeEquipmentStore": {"Store"},
	"OutletStore":          {"Store"},
	"PawnShop":             {"Store"},
	"SportingGoodsStore":   {"Store"},
	"TireShop":             {"Store"},
	"WholesaleStore":       {"Store"},
}

// batch26FlattenedFrom records the one upstream parent the catalogue does not
// use as AutoPartsStore's anchor. Unlike batch 24's HealthClub, this dropped
// parent IS installed: batch 24 added AutomotiveBusiness, and batch 24's design
// note deferred AutoPartsStore to a later retail batch as a Store leaf. The
// flattening is therefore deliberate -- AutoPartsStore rejoins the retail branch
// it is named for rather than the automotive-services branch -- and the anchor
// is not moved by adding it here.
var batch26FlattenedFrom = map[string]string{
	"AutoPartsStore": "AutomotiveBusiness",
}

// batch26Aliases is every alias the batch introduces, mapped to its canonical
// type. None of these words is an exact field of an installed type; the one
// near-miss found while writing the batch ("electronics shop") belongs to
// ElectronicsStore and was left alone, so ComputerStore ships "pc store"
// instead.
var batch26Aliases = map[string]string{
	"auto parts store":       "AutoPartsStore",
	"car parts store":        "AutoPartsStore",
	"auto parts shop":        "AutoPartsStore",
	"car parts":              "AutoPartsStore",
	"computer store":         "ComputerStore",
	"computer shop":          "ComputerStore",
	"pc store":               "ComputerStore",
	"computer retailer":      "ComputerStore",
	"garden store":           "GardenStore",
	"garden centre":          "GardenStore",
	"garden center":          "GardenStore",
	"plant nursery":          "GardenStore",
	"hobby shop":             "HobbyShop",
	"hobby store":            "HobbyShop",
	"model shop":             "HobbyShop",
	"craft store":            "HobbyShop",
	"home goods store":       "HomeGoodsStore",
	"housewares store":       "HomeGoodsStore",
	"home furnishings store": "HomeGoodsStore",
	"homeware store":         "HomeGoodsStore",
	"mens clothing store":    "MensClothingStore",
	"menswear":               "MensClothingStore",
	"men's clothing store":   "MensClothingStore",
	"men's wear":             "MensClothingStore",
	"mobile phone store":     "MobilePhoneStore",
	"phone store":            "MobilePhoneStore",
	"cell phone store":       "MobilePhoneStore",
	"mobile phone shop":      "MobilePhoneStore",
	"movie rental store":     "MovieRentalStore",
	"video rental store":     "MovieRentalStore",
	"video rental":           "MovieRentalStore",
	"dvd rental":             "MovieRentalStore",
	"music store":            "MusicStore",
	"record store":           "MusicStore",
	"record shop":            "MusicStore",
	"music shop":             "MusicStore",
	"office equipment store": "OfficeEquipmentStore",
	"office supply store":    "OfficeEquipmentStore",
	"stationery store":       "OfficeEquipmentStore",
	"office supplies":        "OfficeEquipmentStore",
	"outlet store":           "OutletStore",
	"outlet mall":            "OutletStore",
	"factory outlet":         "OutletStore",
	"discount store":         "OutletStore",
	"pawn shop":              "PawnShop",
	"pawnshop":               "PawnShop",
	"pawnbroker":             "PawnShop",
	"secondhand dealer":      "PawnShop",
	"sporting goods store":   "SportingGoodsStore",
	"sports store":           "SportingGoodsStore",
	"sports shop":            "SportingGoodsStore",
	"sporting goods":         "SportingGoodsStore",
	"tire shop":              "TireShop",
	"tyre shop":              "TireShop",
	"tire store":             "TireShop",
	"tyre store":             "TireShop",
	"wholesale store":        "WholesaleStore",
	"wholesaler":             "WholesaleStore",
	"wholesale":              "WholesaleStore",
	"bulk store":             "WholesaleStore",
}

// batch26Categories pins the browse facet. Every row is a retailer, so every row
// browses under commerce like Store itself.
var batch26Categories = map[string]string{
	"AutoPartsStore":       "commerce",
	"ComputerStore":        "commerce",
	"GardenStore":          "commerce",
	"HobbyShop":            "commerce",
	"HomeGoodsStore":       "commerce",
	"MensClothingStore":    "commerce",
	"MobilePhoneStore":     "commerce",
	"MovieRentalStore":     "commerce",
	"MusicStore":           "commerce",
	"OfficeEquipmentStore": "commerce",
	"OutletStore":          "commerce",
	"PawnShop":             "commerce",
	"SportingGoodsStore":   "commerce",
	"TireShop":             "commerce",
	"WholesaleStore":       "commerce",
}

// TestBatch26UpstreamAndFlattening holds the batch to the vocabulary: every leaf
// anchors at Store. Fourteen are single-parent; AutoPartsStore is multi-parent
// (AutomotiveBusiness x Store) and its dropped parent, AutomotiveBusiness, is an
// installed type -- the deliberate flattening batch 24's design note deferred to
// this batch. A batch adds types, it does not move installed ones, so the anchor
// stays Store.
func TestBatch26UpstreamAndFlattening(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch26Types, 15)

	installed := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		installed[ty.Name] = true
	}

	for _, name := range batch26Types {
		upstream := batch26SchemaParents[name]
		require.NotEmpty(t, upstream, "%s has no recorded schema.org parent", name)

		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, "Store", d.Type.Parent, "%s must be anchored at Store", name)

		anchored := false
		for _, parent := range upstream {
			if parent == d.Type.Parent {
				anchored = true
				continue
			}
			require.Equalf(t, parent, batch26FlattenedFrom[name],
				"%s drops upstream parent %s without declaring it", name, parent)
		}
		require.Truef(t, anchored,
			"%s is anchored at %s, which is not one of its upstream parents %v",
			name, d.Type.Parent, upstream)
	}

	// AutoPartsStore is the one multi-parent class, and its dropped parent is
	// installed (batch 24) -- this batch flattens onto an installed branch on
	// purpose rather than avoiding a parent that does not exist.
	require.Equal(t, []string{"AutomotiveBusiness", "Store"}, batch26SchemaParents["AutoPartsStore"])
	require.Equal(t, "AutomotiveBusiness", batch26FlattenedFrom["AutoPartsStore"])
	require.True(t, installed["AutomotiveBusiness"],
		"AutoPartsStore's flattened parent AutomotiveBusiness must be installed; batch 24 added it")

	// Every other leaf is single-parent Store.
	for _, name := range batch26Types {
		if name == "AutoPartsStore" {
			continue
		}
		require.Equal(t, []string{"Store"}, batch26SchemaParents[name],
			"%s must be single-parent Store", name)
		require.NotContains(t, batch26FlattenedFrom, name,
			"%s records a flattened parent but should be single-parent", name)
	}
}

// TestBatch26TypesAndFacets holds every new type to the browse shape the UI reads.
func TestBatch26TypesAndFacets(t *testing.T) {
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
	for _, name := range batch26Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-26 type %s", name)

		require.Equal(t, batch26Parents[name], ty.Parent, "%s parent", name)
		require.True(t, names[ty.Parent], "type %s has unresolved parent %s", name, ty.Parent)

		require.Equal(t, batch26Categories[name], ty.Category, "%s category", name)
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

	require.Equal(t, map[string]int{"commerce": 15}, facets, "batch-26 facet contribution")

	got := List(cat, ListFilter{Category: "commerce", Limit: maxListLimit})
	count := 0
	for _, summary := range got.Types {
		if inBatch26(summary.Name) {
			count++
		}
	}
	require.Equal(t, 15, count, "commerce facet lost batch-26 types")
}

// TestBatch26ProjectionChains pins the hops the new leaves project: each one
// reaches Thing through Store, LocalBusiness and Organization.
func TestBatch26ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	want := []string{"Store", "LocalBusiness", "Organization", "Thing"}
	for _, name := range batch26Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, want, d.Ancestors, "ancestors of %s", name)
	}

	// Pin the two representative leaves by name for a readable failure.
	for _, name := range []string{"AutoPartsStore", "TireShop"} {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, []string{"Store", "LocalBusiness", "Organization", "Thing"}, d.Ancestors,
			"%s must project Store -> LocalBusiness -> Organization -> Thing", name)
	}
}

// TestBatch26AliasOwnership pins every alias the batch introduces, proves the
// YAML and the list above agree, and proves the batch took no word an installed
// type answers to by name, label or alias.
func TestBatch26AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	byName := make(map[string]Type, len(cat.Types))
	existing := make(map[string]string)
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
		if inBatch26(ty.Name) {
			continue
		}
		existing[strings.ToLower(ty.Name)] = ty.Name
		existing[strings.ToLower(ty.Label)] = ty.Name
		for _, alias := range ty.Labels {
			existing[strings.ToLower(alias)] = ty.Name
		}
	}

	declared := make(map[string][]string)
	for alias, name := range batch26Aliases {
		declared[name] = append(declared[name], alias)
	}
	for _, name := range batch26Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-26 type %s", name)
		require.ElementsMatch(t, declared[name], ty.Labels,
			"%s ships aliases %v but the batch test declares %v", name, ty.Labels, declared[name])
	}

	for alias, name := range batch26Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-26 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for alias, want := range batch26Aliases {
		got := ResolveTypes(cat, alias, 3)
		require.NotEmpty(t, got, "no match for %q", alias)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s", alias, got[0].Name, want)
	}

	// The words this batch deliberately does not take still resolve to their
	// installed owners. "electronics shop" is ElectronicsStore's; "store" is
	// Store's.
	for query, want := range map[string]string{
		"electronics shop": "ElectronicsStore",
		"electronics":      "ElectronicsStore",
		"store":            "Store",
		"school":           "EducationalOrganization",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s; the batch must not take a word an installed type answers to",
			query, got[0].Name, want)
	}
}

// TestBatch26IconsAndPalette guards #1353 for the new types and proves the batch
// reused the palette rather than extending it.
func TestBatch26IconsAndPalette(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch26Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-26 type %s", name)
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

// TestBatch26ShadowedExactFieldsUnchanged proves no row in this batch needed a
// shadowed-field exception. The allowlist may only shrink from the ten entries
// #1398 measured.
func TestBatch26ShadowedExactFieldsUnchanged(t *testing.T) {
	require.Len(t, shadowedExactFields, 10,
		"batch 26 adds no shadowed field; a row that needs one is held back, not allowlisted")
}

// TestBatch26NoCredentialProperties carries batch 21's exposure guard over this
// batch's rows, reusing its tokenizer and code-field allowlist.
func TestBatch26NoCredentialProperties(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	words := make(map[string]bool, len(batch21CredentialWords))
	for _, word := range batch21CredentialWords {
		words[word] = true
	}

	for _, name := range batch26Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-26 type %s", name)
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

// batch26PreDedupPairs walks the shipped data's relationship declarations and
// counts every concrete (source, target) pair before deduplication. The loader's
// `expanded` counter is the same number but is not exposed, so the test
// recomputes it from the same helpers the loader uses.
func batch26PreDedupPairs(tb testing.TB) int {
	tb.Helper()
	cat, err := Load()
	require.NoError(tb, err)
	desc := descendants(cat.Types)

	entries, err := fs.ReadDir(dataFS, "data")
	require.NoError(tb, err)
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".yaml") {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)

	total := 0
	for _, name := range names {
		raw, err := fs.ReadFile(dataFS, "data/"+name)
		require.NoError(tb, err)
		doc, err := decode(raw)
		require.NoError(tb, err)
		rels := doc.RelationshipTypeSchemas
		if len(rels) == 0 {
			rels = doc.RelationshipTypes
		}
		for _, r := range rels {
			pairs, err := expandPairs(r)
			require.NoError(tb, err)
			for _, pair := range pairs {
				total += len(expandAncestry(pair, desc))
			}
		}
	}
	return total
}

// TestBatch26Relationships pins the edges the batch gains through ancestry. The
// batch declares no relationship: every new pair is the expansion of a
// declaration the catalogue already had, because all fifteen types are Store
// descendants and therefore Organization descendants, which twenty
// declarations name (seventeen already did; batch 25 added produces,
// has_project and uses_technology).
//
// Measured on pack 1.18.0 (537 types, 64,764 pre-dedup / 62,764 deduped pairs)
// this batch moves the tip by +10,725 pre-dedup, to 552 types and
// 75,489 / 73,129 — 50.3% of the 150,000-pair ancestry budget. There is no new
// intermediate, so the delta is fifteen leaves' worth of Organization edges:
// founder +2,610 and parent_organization +2,565, authored_by +2,565,
// located_at +1,050 (15 stores x 70 Place descendants), the batch-25 reuse edges
// at produces +225, has_project +30 and uses_technology +15, and the rest as
// measured. 360 of the 10,725 pre-dedup pairs fold into a pair the catalogue
// already had, so the deduped delta is +10,365.
func TestBatch26Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// located_at: Event / LocalBusiness -> Place.
		{"located_at", "TireShop", "Cemetery"},
		{"located_at", "WholesaleStore", "TrainStation"},
		// parent_organization: Organization -> Organization.
		{"parent_organization", "MusicStore", "Store"},
		// founder: Organization -> Person.
		{"founder", "AutoPartsStore", "Person"},
		// works_for and member_of: Person -> Organization.
		{"works_for", "Person", "ComputerStore"},
		{"member_of", "Person", "HobbyShop"},
		// provided_by: Service -> Organization.
		{"provided_by", "Service", "GardenStore"},
		// made_by: Product -> Organization.
		{"made_by", "Product", "WholesaleStore"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	// No relationship is declared by this batch: every row naming a new type
	// comes from a declaration that already existed.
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
		// Batch 25 (#1798) declared produces, has_project and uses_technology on
		// Organization, so these stores are now their sources; a later batch that
		// names one of them here is a deliberate declaration, not this test's
		// assumption.
		"produces":        true,
		"has_project":     true,
		"uses_technology": true,
	}
	locatedSources := map[string]int{}
	authoredTargets := map[string]int{}
	for _, r := range cat.Relationships {
		if !inBatch26(r.SourceType) && !inBatch26(r.TargetType) {
			continue
		}
		require.True(t, expanding[r.Name],
			"%s hits %s -> %s; batch 26 declares no relationship of its own",
			r.Name, r.SourceType, r.TargetType)
		if r.Name == "located_at" && inBatch26(r.SourceType) {
			locatedSources[r.SourceType]++
		}
		if r.Name == "authored_by" && inBatch26(r.TargetType) {
			authoredTargets[r.TargetType]++
		}
	}

	for _, name := range batch26Types {
		// 70 = every Place descendant; 171 = every CreativeWork descendant.
		// Floors, not equalities: a later batch that adds a place or a work
		// raises them legitimately.
		require.GreaterOrEqual(t, locatedSources[name], 70,
			"located_at lost %s's place pairs", name)
		require.GreaterOrEqual(t, authoredTargets[name], 171,
			"authored_by lost %s's work pairs", name)
	}

	preDedup := batch26PreDedupPairs(t)
	require.GreaterOrEqual(t, len(cat.Relationships), 73_129,
		"the catalogue lost ancestry pairs batch 26 shipped")
	require.Less(t, preDedup, 150_000,
		"pre-dedup expansion must stay under the 150,000-pair ancestry budget")
	t.Logf("catalog total pairs: %d deduped, %d pre-dedup", len(cat.Relationships), preDedup)
}

// TestBatch26BudgetBound is the closing budget check: the whole catalogue after
// this batch must still fit maxAncestryPairs. It is a bound, not a pinned total.
func TestBatch26BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}

func inBatch26(name string) bool {
	for _, n := range batch26Types {
		if n == name {
			return true
		}
	}
	return false
}
