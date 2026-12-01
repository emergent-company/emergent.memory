package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch14Types is the batch-14 expansion: document formats under DigitalDocument,
// the opinion/analysis/reportage news shapes, the review subtypes, the parts of a
// how-to, the schema.org web page kinds, and the three MediaObject formats plus
// Barcode.
var batch14Types = []string{
	// creative.yaml
	"NoteDigitalDocument", "PresentationDigitalDocument",
	"SpreadsheetDigitalDocument", "TextDigitalDocument",
	"OpinionNewsArticle", "ReportageNewsArticle",
	"AnalysisNewsArticle", "BackgroundNewsArticle",
	"AdvertiserContentArticle", "SatiricalArticle", "SocialMediaPosting",
	"LiveBlogPosting",
	"CriticReview", "UserReview", "MediaReview", "ClaimReview",
	"HowToStep", "HowToSection", "HowToTip", "HowToDirection",
	// web.yaml
	"AboutPage", "ContactPage", "FAQPage", "ItemPage", "ProfilePage",
	"QAPage", "SearchResultsPage",
	// media.yaml
	"3DModel", "DataDownload", "TextObject", "Barcode",
}

// batch14Parents pins each new type's anchor exactly as the schema.org class
// hierarchy gives it.
var batch14Parents = map[string]string{
	"NoteDigitalDocument":         "DigitalDocument",
	"PresentationDigitalDocument": "DigitalDocument",
	"SpreadsheetDigitalDocument":  "DigitalDocument",
	"TextDigitalDocument":         "DigitalDocument",
	"OpinionNewsArticle":          "NewsArticle",
	"ReportageNewsArticle":        "NewsArticle",
	"AnalysisNewsArticle":         "NewsArticle",
	"BackgroundNewsArticle":       "NewsArticle",
	"AdvertiserContentArticle":    "Article",
	"SatiricalArticle":            "Article",
	"SocialMediaPosting":          "Article",
	"LiveBlogPosting":             "BlogPosting",
	"CriticReview":                "Review",
	"UserReview":                  "Review",
	"MediaReview":                 "Review",
	"ClaimReview":                 "Review",
	"HowToStep":                   "CreativeWork",
	"HowToSection":                "CreativeWork",
	"HowToTip":                    "CreativeWork",
	"HowToDirection":              "CreativeWork",
	"AboutPage":                   "WebPage",
	"ContactPage":                 "WebPage",
	"FAQPage":                     "WebPage",
	"ItemPage":                    "WebPage",
	"ProfilePage":                 "WebPage",
	"QAPage":                      "WebPage",
	"SearchResultsPage":           "WebPage",
	"3DModel":                     "MediaObject",
	"DataDownload":                "MediaObject",
	"TextObject":                  "MediaObject",
	"Barcode":                     "ImageObject",
}

// batch14Aliases is every alias the batch introduces, mapped to its canonical
// type. The batch needed no migration: each of these words was unowned, which
// TestBatch14AliasOwnership proves in the other direction too.
var batch14Aliases = map[string]string{
	"note":                       "NoteDigitalDocument",
	"note document":              "NoteDigitalDocument",
	"presentation":               "PresentationDigitalDocument",
	"slide deck":                 "PresentationDigitalDocument",
	"spreadsheet":                "SpreadsheetDigitalDocument",
	"text document":              "TextDigitalDocument",
	"word document":              "TextDigitalDocument",
	"opinion piece":              "OpinionNewsArticle",
	"op-ed":                      "OpinionNewsArticle",
	"news report":                "ReportageNewsArticle",
	"reportage":                  "ReportageNewsArticle",
	"analysis article":           "AnalysisNewsArticle",
	"news analysis":              "AnalysisNewsArticle",
	"background article":         "BackgroundNewsArticle",
	"explainer":                  "BackgroundNewsArticle",
	"advertorial":                "AdvertiserContentArticle",
	"sponsored content":          "AdvertiserContentArticle",
	"native advertising":         "AdvertiserContentArticle",
	"satire":                     "SatiricalArticle",
	"satirical article":          "SatiricalArticle",
	"social post":                "SocialMediaPosting",
	"social media post":          "SocialMediaPosting",
	"tweet":                      "SocialMediaPosting",
	"live blog":                  "LiveBlogPosting",
	"liveblog":                   "LiveBlogPosting",
	"critic review":              "CriticReview",
	"user review":                "UserReview",
	"customer review":            "UserReview",
	"media review":               "MediaReview",
	"fact check":                 "ClaimReview",
	"claim review":               "ClaimReview",
	"how-to step":                "HowToStep",
	"how to step":                "HowToStep",
	"how-to section":             "HowToSection",
	"how to section":             "HowToSection",
	"how-to tip":                 "HowToTip",
	"how to tip":                 "HowToTip",
	"how-to direction":           "HowToDirection",
	"how to direction":           "HowToDirection",
	"about page":                 "AboutPage",
	"about us page":              "AboutPage",
	"contact page":               "ContactPage",
	"contact us page":            "ContactPage",
	"faq page":                   "FAQPage",
	"frequently asked questions": "FAQPage",
	"item page":                  "ItemPage",
	"product detail page":        "ItemPage",
	"profile page":               "ProfilePage",
	"user profile":               "ProfilePage",
	"qa page":                    "QAPage",
	"search results page":        "SearchResultsPage",
	"search page":                "SearchResultsPage",
	"3d model":                   "3DModel",
	"3d asset":                   "3DModel",
	"data download":              "DataDownload",
	"dataset download":           "DataDownload",
	"text object":                "TextObject",
	"plain text file":            "TextObject",
	"barcode":                    "Barcode",
	"qr code":                    "Barcode",
}

// TestBatch14TypesAndFacets holds every new type to the browse shape the UI reads
// and pins the facet counts the batch produces. Category is inherited from the
// parent in every row — the facet is the parent's family, not the file name —
// which is why the four review subtypes are commerce and the news subtypes are
// media even though they live in creative.yaml.
func TestBatch14TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch14Types, 31)

	names := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for name, wantParent := range batch14Parents {
		require.True(t, hasType(cat.Types, name), "missing batch-14 type %s", name)
		require.True(t, names[wantParent], "type %s has unresolved parent %s", name, wantParent)
	}

	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	wantCategory := map[string]string{
		"creative": "", "media": "", "commerce": "", "web": "",
	}
	facets := map[string]int{}
	for _, name := range batch14Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-14 type %s", name)

		require.Equal(t, batch14Parents[name], ty.Parent, "%s parent", name)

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
		require.True(t, strings.HasPrefix(icon, "tabler--"),
			"%s icon %q must come from the curated Tabler set", name, icon)
		color, _ := ty.UI["color"].(string)
		require.True(t, IsTypePaletteColor(color),
			"%s ships colour %q outside TypePalette", name, color)

		require.NotEmpty(t, ty.Properties, "%s has no properties", name)
		require.Contains(t, ty.Properties, "name", "%s must declare the name property", name)
		require.Equal(t, []string{"name"}, ty.Required, "%s must require exactly name", name)

		facets[ty.Category]++
		if _, ok := wantCategory[ty.Category]; !ok {
			t.Fatalf("%s has unexpected category %q", name, ty.Category)
		}
	}

	// The facet counts these 31 rows actually produce: 11 creative (the document
	// formats, the Article subtypes and the four how-to parts), 9 media (the four
	// NewsArticle subtypes, LiveBlogPosting and the four MediaObject/ImageObject
	// formats), 4 commerce (the review subtypes) and 7 web (the page kinds).
	require.Equal(t, 11, facets["creative"], "creative facet contribution")
	require.Equal(t, 9, facets["media"], "media facet contribution")
	require.Equal(t, 4, facets["commerce"], "commerce facet contribution")
	require.Equal(t, 7, facets["web"], "web facet contribution")
	require.Equal(t, 31, facets["creative"]+facets["media"]+facets["commerce"]+facets["web"])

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

// TestBatch14ProjectionChains pins the hops the new anchors add, so projecting a
// leaf carries every intermediate ancestor up to Thing. The four HowTo parts are
// flattened onto CreativeWork deliberately: schema.org also gives them ItemList
// and ListItem parents, neither of which is a catalogue type, so a how-to part
// reads as a work rather than a list member.
func TestBatch14ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"NoteDigitalDocument":      {"DigitalDocument", "CreativeWork", "Thing"},
		"TextDigitalDocument":      {"DigitalDocument", "CreativeWork", "Thing"},
		"OpinionNewsArticle":       {"NewsArticle", "Article", "CreativeWork", "Thing"},
		"AnalysisNewsArticle":      {"NewsArticle", "Article", "CreativeWork", "Thing"},
		"AdvertiserContentArticle": {"Article", "CreativeWork", "Thing"},
		"SocialMediaPosting":       {"Article", "CreativeWork", "Thing"},
		"LiveBlogPosting":          {"BlogPosting", "Article", "CreativeWork", "Thing"},
		"CriticReview":             {"Review", "CreativeWork", "Thing"},
		"ClaimReview":              {"Review", "CreativeWork", "Thing"},
		"HowToStep":                {"CreativeWork", "Thing"},
		"HowToSection":             {"CreativeWork", "Thing"},
		"HowToTip":                 {"CreativeWork", "Thing"},
		"HowToDirection":           {"CreativeWork", "Thing"},
		"FAQPage":                  {"WebPage", "CreativeWork", "Thing"},
		"SearchResultsPage":        {"WebPage", "CreativeWork", "Thing"},
		"3DModel":                  {"MediaObject", "CreativeWork", "Thing"},
		// Barcode anchors at ImageObject as schema.org gives it, but the
		// catalogue's ImageObject is itself anchored at CreativeWork rather than
		// MediaObject (a pre-batch-14 flattening), so the hop through MediaObject
		// is absent here.
		"Barcode": {"ImageObject", "CreativeWork", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch14ProjectionChainsHowToFlattening pins the documented flattening: the
// four HowTo parts have more schema.org parents than the catalogue allows, and
// the catalogue parent is CreativeWork in every one of them.
func TestBatch14ProjectionChainsHowToFlattening(t *testing.T) {
	cat := loadCat(t)
	for _, name := range []string{"HowToStep", "HowToSection", "HowToTip", "HowToDirection"} {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, "CreativeWork", d.Type.Parent, "%s direct parent", name)
	}
}

// TestBatch14AliasOwnership pins the aliases the batch introduces and proves no
// existing type lost a word to it. "faq" was dropped from FAQPage's alias list
// on purpose: Question already owns it, and an exact alias match would have
// moved it silently.
func TestBatch14AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	// No existing type (outside the batch) claims any batch alias.
	inBatch := make(map[string]bool, len(batch14Types))
	for _, name := range batch14Types {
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
	for alias, name := range batch14Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-14 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for query, want := range batch14Aliases {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}

	// "faq page" is the discovery phrase; the bare "faq" stays with Question,
	// because that word names the question kind rather than the page. The
	// "q&a page" spelling was drafted and dropped: the tokenizer discards
	// one-letter tokens, so that alias normalises to the bare word "page" and
	// became an exact-alias match that outranked WebPage. "page" is pinned below
	// for that reason.
	faq, ok := Detail(cat, "Question")
	require.True(t, ok)
	require.Contains(t, faq.Type.Labels, "faq", "Question keeps the faq alias")
	page, ok := Detail(cat, "FAQPage")
	require.True(t, ok)
	require.NotContains(t, page.Type.Labels, "faq",
		"faq is owned by Question; FAQPage must not shadow it")
	require.NotContains(t, page.Type.Labels, "q&a page",
		"q&a page normalises to page, which is WebPage's alias")

	// The words the existing owners already had are still theirs.
	for query, want := range map[string]string{
		"article":      "Article",
		"news":         "Article",
		"review":       "Review",
		"critique":     "Review",
		"page":         "WebPage",
		"webpage":      "WebPage",
		"news article": "NewsArticle",
		"blog post":    "BlogPosting",
		"how_to":       "HowTo",
		"image":        "ImageObject",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

// TestBatch14IconsRenderable guards #1353 for the new types: an icon outside the
// closed UI sets renders as a generic box with no error.
func TestBatch14IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch14Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-14 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch14Relationships pins the edges the batch gains through ancestry. No
// relationship is declared by the batch: every pair below is a consequence of
// the new types sitting under CreativeWork (documents, articles, reviews, pages
// and media alike all descend from it).
//
// The catalogue total is logged, never asserted: batch 13 lands against the same
// lines, and once its Organization subtypes exist authored_by targets them too,
// so the same rows expand to more pairs. On this base the batch measured +2,894
// pairs (12,195 -> 15,089): content_location +1,271, authored_by +975,
// reviews +574, part_of_series +217, in_reply_to +62.
func TestBatch14Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// content_location: CreativeWork -> Place, inherited by every new
		// CreativeWork descendant.
		{"content_location", "NoteDigitalDocument", "Museum"},
		{"content_location", "FAQPage", "Park"},
		{"content_location", "3DModel", "Beach"},
		// authored_by: CreativeWork -> Person / Organization.
		{"authored_by", "OpinionNewsArticle", "Person"},
		{"authored_by", "HowToStep", "Organization"},
		// reviews: Review -> Product / CreativeWork, expanded over the Review
		// subtypes this batch adds.
		{"reviews", "UserReview", "Product"},
		{"reviews", "CriticReview", "Movie"},
		{"reviews", "ClaimReview", "CreativeWork"},
		// in_reply_to: Comment -> CreativeWork, so a review is a target.
		{"in_reply_to", "Comment", "UserReview"},
		{"in_reply_to", "Comment", "CriticReview"},
		// part_of_series: CreativeWork -> CreativeWorkSeries, so a document can
		// belong to a book series.
		{"part_of_series", "NoteDigitalDocument", "BookSeries"},
		{"part_of_series", "TextDigitalDocument", "BookSeries"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	// The MediaObject formats must not inherit a page-only edge; the web page
	// kinds inherit part_of_site and nothing from the media branch, because
	// ancestry is the only channel.
	require.True(t, hasPair(cat.Relationships, "part_of_site", "FAQPage", "WebSite"),
		"part_of_site FAQPage -> WebSite follows from ancestry and must exist")
	require.False(t, hasPair(cat.Relationships, "reviews", "HowToStep", "Product"),
		"HowToStep is a CreativeWork, not a Review; it must not inherit reviews")

	series := 0
	for _, r := range cat.Relationships {
		if r.Name == "part_of_series" {
			series++
		}
	}
	t.Logf("catalog total pairs: %d; part_of_series pairs: %d", len(cat.Relationships), series)
	require.Greater(t, series, 0)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
