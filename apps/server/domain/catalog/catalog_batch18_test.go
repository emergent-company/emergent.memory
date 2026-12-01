package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch18Types is the batch-18 expansion: the three byte-for-byte snapshots, the
// four clip kinds, the reviewed-media item, the music release, the AMP story, the
// nine graphic and short-form works, and the two software platforms.
var batch18Types = []string{
	// media.yaml — snapshots of a media object
	"AudioObjectSnapshot", "ImageObjectSnapshot", "VideoObjectSnapshot",
	// media.yaml — clips
	"MovieClip", "RadioClip", "TVClip", "VideoGameClip",
	// media.yaml — media and music
	"MediaReviewItem", "MusicRelease", "AmpStory",
	// comics.yaml — graphic and short-form works
	"ComicStory", "ComicCoverArt", "ComicIssue", "ComicSeries",
	"CoverArt", "SequentialArt", "Drawing", "SheetMusic", "ShortStory",
	// software.yaml — platforms a program runs on
	"OperatingSystem", "RuntimePlatform",
}

// batch18Parents pins each new type's anchor. Three classes are multi-parent
// upstream, and none of the three drops a relationship: MediaObject and
// VisualArtwork are not the endpoint of any relationship declaration, so the
// anchor changes the projected ancestor chain and nothing else.
//
//	AmpStory      -> CreativeWork   (upstream: CreativeWork + MediaObject)
//	ComicCoverArt -> ComicStory     (upstream: ComicStory + CoverArt)
//	SequentialArt -> Book           (upstream: Book + VisualArtwork)
//
// Each is anchored at the branch that carries the edges: an AMP story is a
// published document rather than a media file; a cover is a story in the comic's
// own branch; a collected sequential work is a book, and Book is an endpoint of
// authored_by and chapter_of while VisualArtwork is not. TestBatch18ProjectionChains
// pins each chain, so a flattening that kept the dropped parent would fail there.
//
// Atlas is not in the batch at all: the word "atlas" is Map's alias, so a type
// named Atlas would take the generic query away from the installed owner.
var batch18Parents = map[string]string{
	"AudioObjectSnapshot": "AudioObject",
	"ImageObjectSnapshot": "ImageObject",
	"VideoObjectSnapshot": "VideoObject",
	"MovieClip":           "Clip",
	"RadioClip":           "Clip",
	"TVClip":              "Clip",
	"VideoGameClip":       "Clip",
	"MediaReviewItem":     "CreativeWork",
	"MusicRelease":        "MusicPlaylist",
	"AmpStory":            "CreativeWork",
	"ComicStory":          "CreativeWork",
	"ComicCoverArt":       "ComicStory",
	"ComicIssue":          "PublicationIssue",
	"ComicSeries":         "Periodical",
	"CoverArt":            "VisualArtwork",
	"SequentialArt":       "Book",
	"Drawing":             "CreativeWork",
	"SheetMusic":          "CreativeWork",
	"ShortStory":          "CreativeWork",
	"OperatingSystem":     "SoftwareApplication",
	"RuntimePlatform":     "SoftwareApplication",
}

// batch18SchemaParents is every rdfs:subClassOf each new type has in schema.org,
// read from the vocabulary snapshot rather than from this catalogue. Eighteen of
// the twenty-one have exactly one parent and the catalogue repeats it; three have
// two, and the catalogue anchors each at one of them.
var batch18SchemaParents = map[string][]string{
	"AudioObjectSnapshot": {"AudioObject"},
	"ImageObjectSnapshot": {"ImageObject"},
	"VideoObjectSnapshot": {"VideoObject"},
	"MovieClip":           {"Clip"},
	"RadioClip":           {"Clip"},
	"TVClip":              {"Clip"},
	"VideoGameClip":       {"Clip"},
	"MediaReviewItem":     {"CreativeWork"},
	"MusicRelease":        {"MusicPlaylist"},
	"AmpStory":            {"CreativeWork", "MediaObject"},
	"ComicStory":          {"CreativeWork"},
	"ComicCoverArt":       {"ComicStory", "CoverArt"},
	"ComicIssue":          {"PublicationIssue"},
	"ComicSeries":         {"Periodical"},
	"CoverArt":            {"VisualArtwork"},
	"SequentialArt":       {"Book", "VisualArtwork"},
	"Drawing":             {"CreativeWork"},
	"SheetMusic":          {"CreativeWork"},
	"ShortStory":          {"CreativeWork"},
	"OperatingSystem":     {"SoftwareApplication"},
	"RuntimePlatform":     {"SoftwareApplication"},
}

// TestBatch18Flattenings holds the batch to the anchor it documents: every new
// type's catalogue parent must be one of its schema.org parents, and the set of
// multi-parent types must be exactly the three the flattening table names. The
// second half is what keeps the table honest -- a flattening cannot be added, or
// a pin silently go stale because upstream gained a parent, without this failing.
func TestBatch18Flattenings(t *testing.T) {
	cat := loadCat(t)

	documented := map[string]string{
		// AmpStory: also a MediaObject upstream. Anchored on the document branch;
		// MediaObject is nobody's endpoint, so the drop costs no pairs.
		"AmpStory": "CreativeWork",
		// ComicCoverArt: also a CoverArt upstream. Anchored on the comic branch so
		// it inherits the comic chain; CoverArt is nobody's endpoint.
		"ComicCoverArt": "ComicStory",
		// SequentialArt: also a VisualArtwork upstream. Anchored on Book, which is
		// an authored_by and chapter_of endpoint; VisualArtwork is not.
		"SequentialArt": "Book",
	}

	var multiParent []string
	for _, name := range batch18Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		schemaParents := batch18SchemaParents[name]
		require.NotEmpty(t, schemaParents, "%s has no recorded schema.org parent", name)
		require.Contains(t, schemaParents, d.Type.Parent,
			"%s is anchored at %s, which is not one of its schema.org parents %v",
			name, d.Type.Parent, schemaParents)
		if len(schemaParents) > 1 {
			multiParent = append(multiParent, name)
		}
	}

	require.ElementsMatch(t, []string{"AmpStory", "ComicCoverArt", "SequentialArt"}, multiParent,
		"exactly the three documented types have more than one schema.org parent")

	for name, wantParent := range documented {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantParent, d.Type.Parent, "%s must be anchored at %s", name, wantParent)
		require.Greater(t, len(batch18SchemaParents[name]), 1,
			"%s must still have more than one schema.org parent, or this pin is stale", name)
	}
}

// batch18Aliases is every alias the batch introduces, mapped to its canonical
// type.
var batch18Aliases = map[string]string{
	"audio snapshot":       "AudioObjectSnapshot",
	"audio version":        "AudioObjectSnapshot",
	"image snapshot":       "ImageObjectSnapshot",
	"image version":        "ImageObjectSnapshot",
	"video snapshot":       "VideoObjectSnapshot",
	"video version":        "VideoObjectSnapshot",
	"film clip":            "MovieClip",
	"movie clip":           "MovieClip",
	"radio clip":           "RadioClip",
	"radio segment":        "RadioClip",
	"tv clip":              "TVClip",
	"tv segment":           "TVClip",
	"game clip":            "VideoGameClip",
	"gameplay clip":        "VideoGameClip",
	"reviewed item":        "MediaReviewItem",
	"evaluated item":       "MediaReviewItem",
	"album release":        "MusicRelease",
	"record release":       "MusicRelease",
	"amp story":            "AmpStory",
	"web story":            "AmpStory",
	"comic":                "ComicStory",
	"comic story":          "ComicStory",
	"comic strip":          "ComicStory",
	"comic cover":          "ComicCoverArt",
	"comic cover art":      "ComicCoverArt",
	"comic issue":          "ComicIssue",
	"comic book issue":     "ComicIssue",
	"comic series":         "ComicSeries",
	"comic title":          "ComicSeries",
	"cover artwork":        "CoverArt",
	"album cover":          "CoverArt",
	"bande dessinee":       "SequentialArt",
	"graphic storytelling": "SequentialArt",
	"sketch":               "Drawing",
	"illustration":         "Drawing",
	"sheet music":          "SheetMusic",
	"printed music":        "SheetMusic",
	"short story":          "ShortStory",
	"tale":                 "ShortStory",
	"operating system":     "OperatingSystem",
	"os":                   "OperatingSystem",
	"runtime":              "RuntimePlatform",
	"runtime environment":  "RuntimePlatform",
}

// TestBatch18TypesAndFacets holds every new type to the browse shape the UI reads
// and pins the facet counts the batch produces. Category is inherited from the
// parent in every row: the snapshots, clips, music release and the two comic
// periodical kinds are media, the graphic and short-form works are creative, and
// the two platforms software.
func TestBatch18TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch18Types, 21)

	names := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for name, wantParent := range batch18Parents {
		require.True(t, hasType(cat.Types, name), "missing batch-18 type %s", name)
		require.True(t, names[wantParent], "type %s has unresolved parent %s", name, wantParent)
	}

	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	wantCategory := map[string]bool{"media": true, "creative": true, "software": true}
	facets := map[string]int{}
	for _, name := range batch18Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-18 type %s", name)

		require.Equal(t, batch18Parents[name], ty.Parent, "%s parent", name)

		parent := byName[ty.Parent]
		require.Equal(t, parent.Category, ty.Category,
			"%s must inherit %s's category %q", name, ty.Parent, parent.Category)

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
		require.Contains(t, ty.Properties, "name", "%s must declare the name property", name)
		require.Equal(t, []string{"name"}, ty.Required, "%s must require exactly name", name)

		facets[ty.Category]++
		require.True(t, wantCategory[ty.Category], "%s has unexpected category %q", name, ty.Category)
	}

	// The facet counts these 21 rows produce: 10 media, 9 creative, 2 software.
	require.Equal(t, 10, facets["media"], "media facet contribution")
	require.Equal(t, 9, facets["creative"], "creative facet contribution")
	require.Equal(t, 2, facets["software"], "software facet contribution")
	require.Equal(t, 21, facets["media"]+facets["creative"]+facets["software"])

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

// TestBatch18ProjectionChains pins the hops the new anchors add, so projecting a
// leaf carries every intermediate ancestor up to Thing. The equality is also the
// assertion that a flattening really dropped the other branch: a ComicCoverArt
// that still carried CoverArt, or a SequentialArt that still carried
// VisualArtwork, would show an ancestor this case does not list.
func TestBatch18ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"AudioObjectSnapshot": {"AudioObject", "MediaObject", "CreativeWork", "Thing"},
		"ImageObjectSnapshot": {"ImageObject", "CreativeWork", "Thing"},
		"VideoObjectSnapshot": {"VideoObject", "CreativeWork", "Thing"},
		"MovieClip":           {"Clip", "CreativeWork", "Thing"},
		"RadioClip":           {"Clip", "CreativeWork", "Thing"},
		"TVClip":              {"Clip", "CreativeWork", "Thing"},
		"VideoGameClip":       {"Clip", "CreativeWork", "Thing"},
		"MediaReviewItem":     {"CreativeWork", "Thing"},
		"MusicRelease":        {"MusicPlaylist", "CreativeWork", "Thing"},
		"AmpStory":            {"CreativeWork", "Thing"},
		"ComicStory":          {"CreativeWork", "Thing"},
		"ComicCoverArt":       {"ComicStory", "CreativeWork", "Thing"},
		"ComicIssue":          {"PublicationIssue", "CreativeWork", "Thing"},
		"ComicSeries":         {"Periodical", "CreativeWorkSeries", "CreativeWork", "Thing"},
		"CoverArt":            {"VisualArtwork", "CreativeWork", "Thing"},
		"SequentialArt":       {"Book", "CreativeWork", "Thing"},
		"Drawing":             {"CreativeWork", "Thing"},
		"SheetMusic":          {"CreativeWork", "Thing"},
		"ShortStory":          {"CreativeWork", "Thing"},
		"OperatingSystem":     {"SoftwareApplication", "CreativeWork", "Thing"},
		"RuntimePlatform":     {"SoftwareApplication", "CreativeWork", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch18AliasOwnership pins the aliases the batch introduces and proves no
// existing type lost a word to it.
func TestBatch18AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	inBatch := make(map[string]bool, len(batch18Types))
	for _, name := range batch18Types {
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
	for alias, name := range batch18Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-18 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for query, want := range batch18Aliases {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}

	// The words the existing owners already had are still theirs, including
	// "atlas" — the reason Atlas is not in this batch.
	for query, want := range map[string]string{
		"map":   "Map",
		"atlas": "Map",
		"clip":  "Clip",
		"album": "MusicAlbum",
		"image": "ImageObject",
		"video": "VideoObject",
		"book":  "Book",
		"music": "MusicEvent",
		"comic": "ComicStory",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

// TestBatch18IconsRenderable guards #1353 for the new types.
func TestBatch18IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch18Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-18 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch18Relationships pins the edges the batch gains through ancestry. No
// relationship is declared by the batch: every pair below is a consequence of the
// new types sitting under a media object, CreativeWork, Book, PublicationIssue,
// Periodical or SoftwareApplication.
//
// Measured on pack 1.12.1 (404 types, 31,284 pairs, batch 17 merged) this batch
// moves the tip by +2,721 pairs, to 425 types and 34,005: authored_by +1,176,
// content_location +861, part_of_series +318, reviews +168, offered_by +106,
// in_reply_to +63, published_in +18, season_of +4, issue_of +3, and chapter_of,
// volume_of, part_of_volume and has_track +1 each. Against the batch-16 tip alone
// it is +2,657 (405 types, 31,153 pairs): the 64-pair difference is batch 17's 20
// CreativeWork descendants expanding the same declarations, so the chained figure
// is the one the tip moves by. The catalogue total is logged, never asserted,
// because later batches land against the same lines.
func TestBatch18Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// authored_by: CreativeWork -> Person / Organization.
		{"authored_by", "ComicStory", "Person"},
		{"authored_by", "ShortStory", "Organization"},
		{"authored_by", "RuntimePlatform", "Organization"},
		// content_location: CreativeWork -> Place.
		{"content_location", "ComicSeries", "Museum"},
		{"content_location", "OperatingSystem", "Beach"},
		// part_of_series: CreativeWork -> CreativeWorkSeries.
		{"part_of_series", "ComicStory", "Periodical"},
		{"part_of_series", "MusicRelease", "Periodical"},
		// reviews: Review -> CreativeWork.
		{"reviews", "Review", "Drawing"},
		{"reviews", "CriticReview", "ComicIssue"},
		// issue_of: PublicationIssue -> Periodical, so a comic issue belongs to
		// its comic series.
		{"issue_of", "ComicIssue", "Periodical"},
		{"issue_of", "ComicIssue", "ComicSeries"},
		// chapter_of: Chapter -> Book, expanded over the new Book descendant.
		{"chapter_of", "Chapter", "SequentialArt"},
		// in_reply_to: Comment -> CreativeWork.
		{"in_reply_to", "Comment", "ComicStory"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	series := 0
	for _, r := range cat.Relationships {
		if r.Name == "part_of_series" {
			series++
		}
	}
	// 1,054 on dev before this batch (788 at 1.11.2, +126 from batch 16, +140
	// from batch 17) plus the batch's chained +318 = 1,372. A floor, not an
	// equality: the next CreativeWork batch raises it by design, and so does any
	// batch that lands ahead of this one.
	require.GreaterOrEqual(t, series, 1372, "part_of_series lost pairs")
	t.Logf("catalog total pairs: %d; part_of_series pairs: %d", len(cat.Relationships), series)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
