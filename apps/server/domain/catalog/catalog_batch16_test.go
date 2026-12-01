package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch16Types is the batch-16 expansion: the parts a web page is assembled from
// (WebPageElement and its seven kinds, WebContent and its health-topic form),
// the four remaining schema.org page kinds, the three media gallery kinds, the
// special announcement, and the correction comment.
var batch16Types = []string{
	// web.yaml — page parts
	"WebPageElement", "SiteNavigationElement", "Table", "WPAdBlock",
	"WPFooter", "WPHeader", "WPSideBar",
	// web.yaml — content and page kinds
	"WebContent", "HealthTopicContent",
	"CheckoutPage", "CollectionPage", "MedicalWebPage", "RealEstateListing",
	"MediaGallery", "ImageGallery", "VideoGallery",
	// web.yaml — announcement and correction
	"SpecialAnnouncement", "CorrectionComment",
}

// batch16Parents pins each new type's anchor exactly as the schema.org class
// hierarchy gives it. All 18 classes are single-parent upstream.
var batch16Parents = map[string]string{
	"WebPageElement":        "CreativeWork",
	"SiteNavigationElement": "WebPageElement",
	"Table":                 "WebPageElement",
	"WPAdBlock":             "WebPageElement",
	"WPFooter":              "WebPageElement",
	"WPHeader":              "WebPageElement",
	"WPSideBar":             "WebPageElement",
	"WebContent":            "CreativeWork",
	"HealthTopicContent":    "WebContent",
	"CheckoutPage":          "WebPage",
	"CollectionPage":        "WebPage",
	"MedicalWebPage":        "WebPage",
	"RealEstateListing":     "WebPage",
	"MediaGallery":          "CollectionPage",
	"ImageGallery":          "MediaGallery",
	"VideoGallery":          "MediaGallery",
	"SpecialAnnouncement":   "CreativeWork",
	"CorrectionComment":     "Comment",
}

// batch16Aliases is every alias the batch introduces, mapped to its canonical
// type. The batch needed no migration: each of these words was unowned, which
// TestBatch16AliasOwnership proves in both directions.
var batch16Aliases = map[string]string{
	"web page element":     "WebPageElement",
	"page element":         "WebPageElement",
	"html element":         "WebPageElement",
	"navigation element":   "SiteNavigationElement",
	"nav menu":             "SiteNavigationElement",
	"site navigation":      "SiteNavigationElement",
	"table element":        "Table",
	"data table":           "Table",
	"html table":           "Table",
	"ad block":             "WPAdBlock",
	"advertising section":  "WPAdBlock",
	"ad unit":              "WPAdBlock",
	"page footer":          "WPFooter",
	"footer section":       "WPFooter",
	"page header":          "WPHeader",
	"header section":       "WPHeader",
	"sidebar":              "WPSideBar",
	"side bar":             "WPSideBar",
	"sidebar section":      "WPSideBar",
	"web content":          "WebContent",
	"online content":       "WebContent",
	"health content":       "HealthTopicContent",
	"health article":       "HealthTopicContent",
	"health topic content": "HealthTopicContent",
	"checkout page":        "CheckoutPage",
	"checkout":             "CheckoutPage",
	"collection page":      "CollectionPage",
	"listing page":         "CollectionPage",
	"medical web page":     "MedicalWebPage",
	"medical page":         "MedicalWebPage",
	"real estate listing":  "RealEstateListing",
	"property listing":     "RealEstateListing",
	"home listing":         "RealEstateListing",
	"media gallery":        "MediaGallery",
	"gallery page":         "MediaGallery",
	"image gallery":        "ImageGallery",
	"photo gallery":        "ImageGallery",
	"video gallery":        "VideoGallery",
	"special announcement": "SpecialAnnouncement",
	"public announcement":  "SpecialAnnouncement",
	"urgent notice":        "SpecialAnnouncement",
	"correction":           "CorrectionComment",
	"correction comment":   "CorrectionComment",
	"erratum":              "CorrectionComment",
}

// TestBatch16TypesAndFacets holds every new type to the browse shape the UI reads
// and pins the facet counts the batch produces. Category is inherited from the
// parent in every row — the facet is the parent's family, not the file name —
// which is why the seven page parts are creative (they sit under CreativeWork)
// and the correction comment is knowledge (Comment's category).
func TestBatch16TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch16Types, 18)

	names := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for name, wantParent := range batch16Parents {
		require.True(t, hasType(cat.Types, name), "missing batch-16 type %s", name)
		require.True(t, names[wantParent], "type %s has unresolved parent %s", name, wantParent)
	}

	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	wantCategory := map[string]bool{"creative": true, "web": true, "knowledge": true}
	facets := map[string]int{}
	for _, name := range batch16Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-16 type %s", name)

		require.Equal(t, batch16Parents[name], ty.Parent, "%s parent", name)

		// Category is inherited: every row declares its parent's category.
		parent := byName[ty.Parent]
		require.Equal(t, parent.Category, ty.Category,
			"%s must inherit %s's category %q", name, ty.Parent, parent.Category)

		require.NotEmpty(t, ty.Label, "%s has no label", name)

		// Discovery reads the description as prose, so it is one sentence.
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
			require.False(t, names[alias],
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
		// A comment is keyed by its text, the way Comment is; every other row is
		// keyed by name.
		if name == "CorrectionComment" {
			require.Contains(t, ty.Properties, "text", "%s must declare the text property", name)
			require.Equal(t, []string{"text"}, ty.Required, "%s must require exactly text", name)
		} else {
			require.Contains(t, ty.Properties, "name", "%s must declare the name property", name)
			require.Equal(t, []string{"name"}, ty.Required, "%s must require exactly name", name)
		}

		facets[ty.Category]++
		require.True(t, wantCategory[ty.Category], "%s has unexpected category %q", name, ty.Category)
	}

	// The facet counts these 18 rows actually produce: 10 creative (the seven
	// page parts, WebContent, HealthTopicContent and SpecialAnnouncement), 7 web
	// (the four page kinds and the three gallery kinds) and 1 knowledge (the
	// correction comment).
	require.Equal(t, 10, facets["creative"], "creative facet contribution")
	require.Equal(t, 7, facets["web"], "web facet contribution")
	require.Equal(t, 1, facets["knowledge"], "knowledge facet contribution")
	require.Equal(t, 18, facets["creative"]+facets["web"]+facets["knowledge"])

	// The catalogue-wide facet is the batch's contribution plus what was already
	// there, so it can only be at least as large.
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

// TestBatch16ProjectionChains pins the hops the new anchors add, so projecting a
// leaf carries every intermediate ancestor up to Thing.
func TestBatch16ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"WebPageElement":        {"CreativeWork", "Thing"},
		"SiteNavigationElement": {"WebPageElement", "CreativeWork", "Thing"},
		"Table":                 {"WebPageElement", "CreativeWork", "Thing"},
		"WPAdBlock":             {"WebPageElement", "CreativeWork", "Thing"},
		"WPFooter":              {"WebPageElement", "CreativeWork", "Thing"},
		"WPHeader":              {"WebPageElement", "CreativeWork", "Thing"},
		"WPSideBar":             {"WebPageElement", "CreativeWork", "Thing"},
		"WebContent":            {"CreativeWork", "Thing"},
		"HealthTopicContent":    {"WebContent", "CreativeWork", "Thing"},
		"CheckoutPage":          {"WebPage", "CreativeWork", "Thing"},
		"CollectionPage":        {"WebPage", "CreativeWork", "Thing"},
		"MedicalWebPage":        {"WebPage", "CreativeWork", "Thing"},
		"RealEstateListing":     {"WebPage", "CreativeWork", "Thing"},
		"MediaGallery":          {"CollectionPage", "WebPage", "CreativeWork", "Thing"},
		"ImageGallery":          {"MediaGallery", "CollectionPage", "WebPage", "CreativeWork", "Thing"},
		"VideoGallery":          {"MediaGallery", "CollectionPage", "WebPage", "CreativeWork", "Thing"},
		"SpecialAnnouncement":   {"CreativeWork", "Thing"},
		"CorrectionComment":     {"Comment", "CreativeWork", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch16AliasOwnership pins the aliases the batch introduces and proves no
// existing type lost a word to it.
func TestBatch16AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	// No existing type (outside the batch) claims any batch alias.
	inBatch := make(map[string]bool, len(batch16Types))
	for _, name := range batch16Types {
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
	for alias, name := range batch16Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-16 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for query, want := range batch16Aliases {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}

	// The words the existing owners already had are still theirs.
	for query, want := range map[string]string{
		"page":    "WebPage",
		"webpage": "WebPage",
		"comment": "Comment",
		"reply":   "Comment",
		"article": "Article",
		"website": "WebSite",
		"site":    "WebSite",
		"image":   "ImageObject",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

// TestBatch16IconsRenderable guards #1353 for the new types: an icon outside the
// closed UI sets renders as a generic box with no error.
func TestBatch16IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch16Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-16 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch16Relationships pins the edges the batch gains through ancestry. No
// relationship is declared by the batch: every pair below is a consequence of
// the new types sitting under CreativeWork or WebPage.
//
// On this base the batch measured +2,153 pairs (26,343 -> 28,496): authored_by
// +1,008, content_location +738, in_reply_to +166, part_of_series +126, reviews
// +108 and part_of_site +7. The review and author edges are the largest part of
// the batch, not a rounding error: every new CreativeWork is a subject of
// authored_by and a target of reviews, and those declarations already span the
// whole subtree. The catalogue total is logged, never asserted, because the next
// CreativeWork batch lands against the same lines.
func TestBatch16Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// content_location: CreativeWork -> Place, inherited by every new
		// CreativeWork descendant.
		{"content_location", "WebPageElement", "Museum"},
		{"content_location", "SpecialAnnouncement", "Park"},
		{"content_location", "ImageGallery", "Beach"},
		// part_of_site: WebPage -> WebSite.
		{"part_of_site", "CheckoutPage", "WebSite"},
		{"part_of_site", "MedicalWebPage", "WebSite"},
		// in_reply_to: Comment -> CreativeWork, so a correction comment is a
		// target of a reply and a page part can be replied to.
		{"in_reply_to", "Comment", "CorrectionComment"},
		{"in_reply_to", "Comment", "WebPageElement"},
		// authored_by: CreativeWork -> Person / Organization.
		{"authored_by", "SpecialAnnouncement", "Organization"},
		{"authored_by", "HealthTopicContent", "Person"},
		// reviews: Review -> CreativeWork, expanded over the new works.
		{"reviews", "Review", "HealthTopicContent"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	// The page parts are CreativeWork, not Review: they must not inherit the
	// review edge's source side.
	require.False(t, hasPair(cat.Relationships, "reviews", "WebPageElement", "Product"),
		"WebPageElement is a CreativeWork, not a Review; it must not inherit reviews")

	series := 0
	for _, r := range cat.Relationships {
		if r.Name == "part_of_series" {
			series++
		}
	}
	// 788 before the batch + 18 new CreativeWork descendants * 7
	// CreativeWorkSeries descendants = 914. A floor, not an equality: the next
	// CreativeWork batch raises it by design.
	require.GreaterOrEqual(t, series, 914, "part_of_series lost pairs")
	t.Logf("catalog total pairs: %d; part_of_series pairs: %d", len(cat.Relationships), series)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
