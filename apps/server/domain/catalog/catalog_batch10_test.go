package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch10Types is the batch-10 expansion: the CreativeWork subtypes a document
// uses for the artefacts it files, sends, quotes, prints or displays, plus
// Recommendation, which schema.org derives from Review rather than CreativeWork.
var batch10Types = []string{
	"DigitalDocument", "Collection", "Message", "Conversation", "Quotation",
	"Manuscript", "Thesis", "Statement", "Photograph", "Map", "Play",
	"MusicComposition", "DefinedTermSet", "LearningResource", "Claim",
	"Recommendation", "Poster", "Sculpture",
}

// batch10KnowledgeTypes are the batch-10 types that are knowledge artefacts
// rather than works of art. They carry the `knowledge` browse facet; the rest of
// the batch is `creative`. Category is the browse facet, not the type's parent or
// its file: all 18 live in creative.yaml.
var batch10KnowledgeTypes = []string{"Thesis", "DefinedTermSet", "LearningResource", "Claim"}

func TestBatch10TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch10Types, 18)
	for _, want := range batch10Types {
		require.True(t, hasType(cat.Types, want), "missing batch-10 type %s", want)
	}

	// Every declared parent must resolve to a catalog type.
	names := map[string]bool{}
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for _, ty := range cat.Types {
		if ty.Parent != "" {
			require.True(t, names[ty.Parent], "type %s has unresolved parent %s", ty.Name, ty.Parent)
		}
	}

	// Every batch type carries the full browse shape, and its description is one
	// sentence ending in ".", so a future edit cannot drop the card fields or
	// append a second sentence.
	knowledge := map[string]bool{}
	for _, name := range batch10KnowledgeTypes {
		knowledge[name] = true
	}
	require.Len(t, knowledge, 4)

	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch10Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-10 type %s", name)

		require.NotEmptyf(t, ty.Label, "%s has no label", name)
		require.Truef(t, strings.HasSuffix(ty.Description, "."), "%s description must end in '.': %q", name, ty.Description)
		require.Equalf(t, 1, strings.Count(ty.Description, "."), "%s description must be one sentence: %q", name, ty.Description)

		wantCategory := "creative"
		if knowledge[name] {
			wantCategory = "knowledge"
		}
		require.Equalf(t, wantCategory, ty.Category, "%s category", name)

		require.NotEmptyf(t, ty.Labels, "%s has no aliases", name)
		for _, alias := range ty.Labels {
			require.Equalf(t, strings.ToLower(alias), alias, "%s alias %q must be lowercase", name, alias)
		}

		require.NotEmptyf(t, ty.Properties, "%s has no properties", name)
		require.LessOrEqualf(t, len(ty.Properties), 3, "%s declares more than three properties", name)
		require.Containsf(t, ty.Required, "name", "%s must require name", name)
	}

	// Both facets exist and are counted, and each type is listable under the
	// facet it declares.
	got := List(cat, ListFilter{Limit: maxListLimit})
	cats := map[string]int{}
	for _, c := range got.Categories {
		cats[c.Key] = c.Count
	}
	require.NotZero(t, cats["creative"], "missing category facet creative")
	require.NotZero(t, cats["knowledge"], "missing category facet knowledge")

	for _, name := range batch10Types {
		ty := byName[name]
		facet := List(cat, ListFilter{Category: ty.Category, Limit: maxListLimit})
		require.Truef(t, hasSummary(facet.Types, name), "%s is not listed under its %s facet", name, ty.Category)
	}

	// Seventeen of the batch hang off CreativeWork; Recommendation hangs off
	// Review. The parent filter is what the hierarchy browser uses, so it must
	// agree with the declared parents.
	creativeWorkChildren := List(cat, ListFilter{Parent: "CreativeWork", Limit: maxListLimit})
	underCreativeWork := 0
	for _, name := range batch10Types {
		if name == "Recommendation" {
			require.False(t, hasSummary(creativeWorkChildren.Types, name),
				"Recommendation is a Review, not a direct CreativeWork child")
			continue
		}
		require.Truef(t, hasSummary(creativeWorkChildren.Types, name),
			"%s should be a direct child of CreativeWork", name)
		underCreativeWork++
	}
	require.Equal(t, 17, underCreativeWork)
}

// TestBatch10ProjectionChains pins the parent hops batch 10 adds, so a projection
// of a leaf carries every intermediate ancestor up to Thing. Recommendation is the
// one deviation from the batch's CreativeWork parent: schema.org puts it under
// Review, and Review is already anchored at CreativeWork.
func TestBatch10ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"DigitalDocument":  {"CreativeWork", "Thing"},
		"Message":          {"CreativeWork", "Thing"},
		"Map":              {"CreativeWork", "Thing"},
		"MusicComposition": {"CreativeWork", "Thing"},
		"DefinedTermSet":   {"CreativeWork", "Thing"},
		"Play":             {"CreativeWork", "Thing"},
		"Recommendation":   {"Review", "CreativeWork", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}

	rec, ok := Detail(cat, "Recommendation")
	require.True(t, ok)
	require.Equal(t, "Review", rec.Type.Parent, "Recommendation must stay under Review")
}

// TestBatch10AliasOwnership pins both directions of the alias budget for the
// batch. The words documents use casually were checked against every existing
// name, label and alias before the batch landed: none of the 18 type names steals
// an alias, and the words that already had an owner keep it, so the batch test
// fails if a later edit moves one silently.
func TestBatch10AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	// Every batch type resolves from its own name and from each of its aliases.
	for _, name := range batch10Types {
		self := ResolveTypes(cat, name, 3)
		require.NotEmptyf(t, self, "catalog type %q resolved to nothing", name)
		require.Equalf(t, name, self[0].Name, "catalog type %q resolved to %q first", name, self[0].Name)
	}

	aliases := map[string]string{
		"electronic document":    "DigitalDocument",
		"digital file":           "DigitalDocument",
		"collection of items":    "Collection",
		"compilation":            "Collection",
		"email message":          "EmailMessage",
		"chat message":           "Message",
		"chat":                   "Conversation",
		"dialogue":               "Conversation",
		"quote":                  "Quotation",
		"citation":               "Quotation",
		"handwritten draft":      "Manuscript",
		"unpublished manuscript": "Manuscript",
		"dissertation":           "Thesis",
		"doctoral thesis":        "Thesis",
		"fact":                   "Statement",
		"photographic print":     "Photograph",
		"atlas":                  "Atlas",
		"cartographic map":       "Map",
		"drama":                  "Play",
		"theatrical play":        "Play",
		"musical composition":    "MusicComposition",
		"music score":            "MusicComposition",
		"glossary":               "DefinedTermSet",
		"vocabulary":             "DefinedTermSet",
		"course material":        "LearningResource",
		"training material":      "LearningResource",
		"factual claim":          "Claim",
		"allegation":             "Claim",
		"recommended option":     "Recommendation",
		"advice":                 "Recommendation",
		"placard":                "Poster",
		"wall poster":            "Poster",
		"statue":                 "Sculpture",
		"carving":                "Sculpture",
	}
	for alias, want := range aliases {
		got := ResolveTypes(cat, alias, 5)
		require.NotEmptyf(t, got, "no match for alias %q", alias)
		require.Equalf(t, want, got[0].Name, "alias %q resolved to %s, want %s", alias, got[0].Name, want)
	}

	// The casual words the batch's type names are close to already had an owner,
	// and the batch leaves them there. These are the ones a careless alias would
	// have taken: a generic document is a CreativeWork, a photo and a picture are
	// ImageObjects, a song is a MusicRecording, a bill is an Invoice, a thread is a
	// DiscussionForumPosting, and a stage play is still the TheaterEvent alias
	// because Play owns the work, not the performance.
	casual := map[string]string{
		"document":   "CreativeWork",
		"photo":      "ImageObject",
		"picture":    "ImageObject",
		"song":       "MusicRecording",
		"bill":       "Invoice",
		"thread":     "DiscussionForumPosting",
		"stage play": "TheaterEvent",
	}
	for word, want := range casual {
		got := ResolveTypes(cat, word, 5)
		require.NotEmptyf(t, got, "no match for %q", word)
		require.Equalf(t, want, got[0].Name, "%q resolved to %s, want its existing owner %s", word, got[0].Name, want)
	}

	// Both directions for the two owners the batch is closest to: CreativeWork
	// keeps its generic "document" alias, and TheaterEvent keeps "stage play".
	creative, ok := Detail(cat, "CreativeWork")
	require.True(t, ok)
	require.Contains(t, creative.Type.Labels, "document",
		"DigitalDocument is an electronic file; the generic document alias stays on CreativeWork")
	theater, ok := Detail(cat, "TheaterEvent")
	require.True(t, ok)
	require.Contains(t, theater.Type.Labels, "stage play",
		"stage play names the theater event; Play owns the work under its own name")
}

// TestBatch10IconsRenderable guards the bug in #1353 for the new types: an icon
// outside the closed UI sets renders as a generic box.
func TestBatch10IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch10Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-10 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch10ColorsUseDeclaredPalette keeps the batch inside the reviewed
// identity palette: every new type reuses a colour rather than adding a shade.
func TestBatch10ColorsUseDeclaredPalette(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch10Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-10 type %s", name)
		raw, ok := ty.UI["color"].(string)
		require.Truef(t, ok && strings.TrimSpace(raw) != "", "%s has no ui.color", name)
		require.Truef(t, IsTypePaletteColor(raw), "%s declares ui.color %q, which is not in TypePalette", name, raw)
	}
}

// TestBatch10Relationships pins the expanded pairs the batch relies on. No
// relationship is declared by the batch: every pair arrives through ancestry
// expansion on the CreativeWork and Review endpoints, which is why a new subtype
// inherits authorship, content location, series membership and review targets
// without a declaration of its own.
func TestBatch10Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		{"authored_by", "Message", "Person"},
		{"authored_by", "MusicComposition", "Organization"},
		{"authored_by", "Thesis", "Person"},
		{"content_location", "Photograph", "Place"},
		{"content_location", "Poster", "Place"},
		{"part_of_series", "Collection", "CreativeWorkSeries"},
		{"in_reply_to", "Comment", "Message"},
		{"reviews", "Recommendation", "Product"},
		{"reviews", "Recommendation", "Photograph"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing expanded pair %s %s -> %s", pair.name, pair.source, pair.target)
	}

	// The batch stays a CreativeWork-shaped edge set: a new subtype must not have
	// acquired Product-only edges, which would mean it was anchored on Product.
	for _, name := range []string{"DigitalDocument", "Message", "Photograph", "Sculpture"} {
		require.False(t, hasPair(cat.Relationships, "made_by", name, "Organization"),
			"%s is a CreativeWork and must not inherit the Product edge made_by", name)
		require.False(t, hasPair(cat.Relationships, "has_offer", name, "Offer"),
			"%s is a CreativeWork and must not inherit the Product edge has_offer", name)
	}

	require.Less(t, len(cat.Relationships), maxAncestryPairs)
	t.Logf("catalog expanded relationships after batch 10: %d", len(cat.Relationships))
}
