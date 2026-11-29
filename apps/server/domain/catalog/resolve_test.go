package catalog

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

// loadFixture builds a catalog from an inline YAML document so a resolution
// test can pin an exact shape without touching the shipped data.
func loadFixture(t *testing.T, doc string) *Catalog {
	t.Helper()
	fsys := fstest.MapFS{
		"data/x.yaml": &fstest.MapFile{Data: []byte(doc)},
	}
	cat, err := load(fsys, "data")
	require.NoError(t, err)
	require.NotEmpty(t, cat.Types)
	return cat
}

// TestResolveExactNameBeatsSaturatingSubtype is the regression contract for
// #1389: scoreType caps at 1.0, so a subtype that accumulates every partial
// signal ties an exact name match and used to win on alphabetical order. The
// second assertion pins that the subtype still saturates to 1.0 — the fix is the
// tier, not a retuned weight.
func TestResolveExactNameBeatsSaturatingSubtype(t *testing.T) {
	cat := loadFixture(t, `
name: fixture
version: 1.0.0
objectTypeSchemas:
  - name: Thing
  - name: Event
    label: Event
    parent: Thing
    category: event
  - name: BusinessEvent
    label: Business Event
    parent: Event
    category: event
    description: A business event such as a conference or a sale.
  - name: Organization
    label: Organization
    parent: Thing
    category: organization
  - name: NewsMediaOrganization
    label: News Media Organization
    parent: Organization
    category: organization
    description: A news organization that publishes reporting.
`)

	for _, want := range []struct{ query, subtype string }{
		{query: "Event", subtype: "BusinessEvent"},
		{query: "Organization", subtype: "NewsMediaOrganization"},
	} {
		got := ResolveTypes(cat, want.query, 3)
		require.NotEmpty(t, got, "query %q resolved to nothing", want.query)
		require.Equal(t, want.query, got[0].Name,
			"query %q must resolve to the type named exactly that", want.query)
		require.Len(t, got, 2, "query %q", want.query)
		require.Equal(t, want.subtype, got[1].Name)
		require.Equal(t, 1.0, got[1].Score,
			"%s must still saturate the score cap at 1.0; the tier is what ranks %s first",
			want.subtype, want.query)
	}
}

// TestResolveExactLabelBeatsPartialOverlap pins the second tier: an exact label
// match outranks a type that only overlaps partially, even when the partial one
// saturates the score cap and sorts earlier by name.
func TestResolveExactLabelBeatsPartialOverlap(t *testing.T) {
	cat := loadFixture(t, `
name: fixture
version: 1.0.0
objectTypeSchemas:
  - name: CreativeWork
  - name: Picture
    label: Movie
    parent: CreativeWork
    category: creative
    description: A movie.
  - name: MovieClip
    label: Movie Clip
    parent: CreativeWork
    category: movie
    description: A short movie clip.
`)

	got := ResolveTypes(cat, "movie", 5)
	require.NotEmpty(t, got)
	require.Equal(t, "Picture", got[0].Name, "the exact label match must win")
	require.Contains(t, got[0].Matched, "label")
	require.Equal(t, 1.0, got[0].Score)

	require.Len(t, got, 2)
	require.Equal(t, "MovieClip", got[1].Name, "the partial-overlap type still matches, below")
	require.Equal(t, 1.0, got[1].Score, "the partial type must still saturate, so the tier decided")
}

// TestResolveExactAliasBeatsPartialOverlap pins the third tier: an exact alias
// match outranks a partially similar type, even when the partial one saturates
// the cap and sorts earlier by name.
func TestResolveExactAliasBeatsPartialOverlap(t *testing.T) {
	cat := loadFixture(t, `
name: fixture
version: 1.0.0
objectTypeSchemas:
  - name: CreativeWork
  - name: Picture
    label: Picture
    parent: CreativeWork
    category: creative
    labels: [movie]
    description: A movie.
  - name: MovieClip
    label: Movie Clip
    parent: CreativeWork
    category: movie
    description: A short movie clip.
`)

	got := ResolveTypes(cat, "movie", 5)
	require.NotEmpty(t, got)
	require.Equal(t, "Picture", got[0].Name, "the exact alias match must win")
	require.Contains(t, got[0].Matched, "alias")
	require.Equal(t, 1.0, got[0].Score)

	require.Len(t, got, 2)
	require.Equal(t, "MovieClip", got[1].Name)
	require.Equal(t, 1.0, got[1].Score)
}

// TestResolvePartialMatchesStillRankByScore guards the unchanged half of the
// ordering: with no exact match anywhere, the ranking is still score descending,
// then name. The alphabetically earlier type scores lower here, so a stray
// name-first sort would invert the result.
func TestResolvePartialMatchesStillRankByScore(t *testing.T) {
	cat := loadFixture(t, `
name: fixture
version: 1.0.0
objectTypeSchemas:
  - name: AlphaCinema
    label: Alpha Cinema
    category: place
    description: A movie theatre.
  - name: ZetaMovieClip
    label: Zeta Movie Clip
    category: movie
    description: A short movie clip.
`)

	got := ResolveTypes(cat, "movie", 5)
	require.Len(t, got, 2)
	require.Equal(t, "ZetaMovieClip", got[0].Name)
	require.Equal(t, 1.0, got[0].Score)
	require.Equal(t, "AlphaCinema", got[1].Name)
	require.Equal(t, 0.1, got[1].Score)
}

// TestEveryCatalogTypeNameResolvesToItself is the catalogue-wide regression
// contract: every shipped type name, resolved against its own catalogue, must
// return that type first. It failed for Event -> BusinessEvent and
// Service -> FinancialService before #1389, and it is what stops a future
// catalogue batch from silently re-introducing the saturation tie.
func TestEveryCatalogTypeNameResolvesToItself(t *testing.T) {
	cat := loadCat(t)
	for _, ty := range cat.Types {
		got := ResolveTypes(cat, ty.Name, 3)
		require.NotEmptyf(t, got, "catalog type %q resolved to nothing", ty.Name)
		require.Equalf(t, ty.Name, got[0].Name,
			"catalog type %q resolved to %q first", ty.Name, got[0].Name)
	}
}
