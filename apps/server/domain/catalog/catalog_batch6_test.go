package catalog

import (
	"testing"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
	"github.com/stretchr/testify/require"
)

// batch6Types is the batch-6 expansion: media, news and article subtypes.
var batch6Types = []string{
	"Blog", "BlogPosting", "NewsArticle", "Report", "TechArticle", "APIReference",
	"BookSeries", "Audiobook",
	"MediaObject", "AudioObject", "Clip", "MusicVideoObject",
	"TVSeason", "TVEpisode", "PodcastSeason", "PodcastEpisode",
	"RadioSeries", "RadioSeason", "RadioEpisode", "MovieSeries", "VideoGameSeries",
}

func TestBatch6TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch6Types, 21)
	for _, want := range batch6Types {
		require.True(t, hasType(cat.Types, want), "missing batch-6 type %s", want)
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

	got := List(cat, ListFilter{Limit: maxListLimit})
	cats := map[string]bool{}
	for _, c := range got.Categories {
		cats[c.Key] = true
	}
	require.True(t, cats["media"], "missing media category facet")
}

// TestBatch6ProjectionChains pins the schema.org parent hops batch 6 adds, so a
// projection of the leaf carries every intermediate ancestor up to Thing.
func TestBatch6ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"TVEpisode":    {"Episode", "CreativeWork", "Thing"},
		"APIReference": {"TechArticle", "Article", "CreativeWork", "Thing"},
		"Audiobook":    {"Book", "CreativeWork", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch6AliasMigrations pins the alias migrations batch 6 performs: a word
// already owned by the abstract parent moves to the new concrete subtype.
func TestBatch6AliasMigrations(t *testing.T) {
	cat := loadCat(t)
	cases := map[string]string{
		"clip":       "Clip",
		"tv season":  "TVSeason",
		"tv episode": "TVEpisode",
	}
	for q, want := range cases {
		got := ResolveTypes(cat, q, 5)
		require.NotEmpty(t, got, "no match for %q", q)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", q, got[0].Name, want)
	}

	moved := map[string]string{
		"VideoObject":        "clip",
		"CreativeWorkSeason": "tv season",
		"Episode":            "tv_episode",
	}
	for typ, word := range moved {
		d, ok := Detail(cat, typ)
		require.True(t, ok, "detail of %s", typ)
		require.NotContains(t, d.Type.Labels, word,
			"the %q alias must move to its new subtype, not stay on %s", word, typ)
	}
}

// TestBatch6IconsRenderable guards against shipping an icon the UI cannot draw:
// schemaicon is the single catalog the gateway, CLI and iOS client agree on.
func TestBatch6IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch6Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing type %s", name)
		icon, _ := ty.UI["icon"].(string)
		require.NotEmpty(t, icon, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon), "%s icon %q is not renderable", name, icon)
	}
}

// TestBatch6GenericWordsStayOnParents pins the words that name a whole branch,
// not one of its new leaves. Each parent must keep the word as an exact alias,
// and ResolveTypes must rank that exact alias above any subtype whose name
// merely contains the word (the exactness tier from #1390). Without this test,
// an alias reordering or a dropped parent alias leaves the suite green while
// the generic word silently resolves to a new subtype.
func TestBatch6GenericWordsStayOnParents(t *testing.T) {
	cat := loadCat(t)
	cases := map[string]string{
		"news":    "Article",
		"post":    "Article",
		"story":   "Article",
		"podcast": "PodcastSeries",
		// Batch 43 later migrates the bare word "series" to the generic Series
		// type; the creative-work branch keeps its own "work series" alias.
		"work series": "CreativeWorkSeries",
		"video":       "VideoObject",
		"season":      "CreativeWorkSeason",
		"episode":     "Episode",
	}

	// The guarantee is an exact alias on the parent, not a score accident.
	for word, parent := range cases {
		d, ok := Detail(cat, parent)
		require.True(t, ok, "detail of %s", parent)
		require.Contains(t, d.Type.Labels, word,
			"%s must own %q as an exact alias, or the subtype that names it wins", parent, word)
	}

	for word, parent := range cases {
		got := ResolveTypes(cat, word, 1)
		require.NotEmpty(t, got, "no match for %q", word)
		require.Equal(t, parent, got[0].Name,
			"query %q resolved to %s, want its parent %s", word, got[0].Name, parent)
	}
}
