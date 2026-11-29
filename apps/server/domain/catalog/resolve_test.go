package catalog

import (
	"context"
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
// contract for names: every shipped type name, resolved against its own
// catalogue, must return that type first. It failed for Event -> BusinessEvent
// and Service -> FinancialService before #1389, and it is what stops a future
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

// shadowedField is one catalogue exact field that does not resolve to its owner,
// with the type that currently wins instead. The winner is recorded so a change
// to which type steals a shadowed word fails as loudly as a new collision.
type shadowedField struct {
	kind   string // "name", "label" or "alias"
	value  string
	owner  string
	winner string
}

func (s shadowedField) key() string {
	return s.kind + "\x00" + s.value + "\x00" + s.owner
}

// shadowedExactFields is the exhaustive allowlist of catalogue exact fields that
// resolved to the wrong owner when the contract was introduced (#1398). It may
// only shrink: a fix removes the duplicate alias and its entry, and a new
// collision is a failing test rather than a silent ranking change. Names are
// absent because every one of them resolves to itself.
var shadowedExactFields = []shadowedField{
	{kind: "alias", value: "app", owner: "SoftwareApplication", winner: "MobileApplication"},
	{kind: "alias", value: "business", owner: "Organization", winner: "LocalBusiness"},
	{kind: "alias", value: "class", owner: "EducationEvent", winner: "Course"},
	{kind: "alias", value: "clinic", owner: "Hospital", winner: "MedicalOrganization"},
	{kind: "alias", value: "dish", owner: "Recipe", winner: "MenuItem"},
	{kind: "alias", value: "hospital", owner: "MedicalOrganization", winner: "Hospital"},
	{kind: "alias", value: "machine", owner: "Equipment", winner: "Device"},
	{kind: "alias", value: "medical", owner: "MedicalOrganization", winner: "MedicalEntity"},
	{kind: "alias", value: "position", owner: "JobPosting", winner: "Role"},
	{kind: "alias", value: "site", owner: "TouristAttraction", winner: "WebSite"},
}

// TestEveryCatalogExactFieldResolvesToItsOwner extends the #1390 name contract to
// every exact field a type declares: its name, its label and each alias. Because
// #1390 made ranking deterministic (name > label > alias > partial), a new type
// whose name or label equals an existing alias now steals it deterministically;
// the name-only test cannot see that. The allowlist above is the measured
// shadowed set and is asserted to never grow.
func TestEveryCatalogExactFieldResolvesToItsOwner(t *testing.T) {
	cat := loadCat(t)

	allowed := make(map[string]shadowedField, len(shadowedExactFields))
	for _, s := range shadowedExactFields {
		key := s.key()
		_, dup := allowed[key]
		require.Falsef(t, dup, "duplicate allowlist entry for %s %q owned by %s", s.kind, s.value, s.owner)
		allowed[key] = s
	}

	seen := make(map[string]bool, len(allowed))
	counts := map[string]int{}
	for _, ty := range cat.Types {
		fields := make([]shadowedField, 0, 2+len(ty.Labels))
		fields = append(fields, shadowedField{kind: "name", value: ty.Name, owner: ty.Name})
		if ty.Label != "" {
			fields = append(fields, shadowedField{kind: "label", value: ty.Label, owner: ty.Name})
		}
		for _, alias := range ty.Labels {
			fields = append(fields, shadowedField{kind: "alias", value: alias, owner: ty.Name})
		}

		for _, f := range fields {
			counts[f.kind]++
			got := ResolveTypes(cat, f.value, 3)
			require.NotEmptyf(t, got, "catalog %s %q owned by %s resolved to nothing", f.kind, f.value, f.owner)
			if got[0].Name == f.owner {
				continue
			}
			entry, ok := allowed[f.key()]
			if !ok {
				t.Errorf("catalog %s %q owned by %s resolves to %s first and is not in the allowlist; "+
					"remove the duplicate field or promote it to a documented exception",
					f.kind, f.value, f.owner, got[0].Name)
				continue
			}
			seen[f.key()] = true
			require.Equalf(t, entry.winner, got[0].Name,
				"catalog %s %q owned by %s used to resolve to %s and now resolves to %s",
				f.kind, f.value, f.owner, entry.winner, got[0].Name)
		}
	}

	for _, s := range shadowedExactFields {
		if !seen[s.key()] {
			t.Errorf("allowlist entry %s %q owned by %s (winner %s) no longer mismatches; "+
				"remove it so the allowlist only shrinks", s.kind, s.value, s.owner, s.winner)
		}
	}

	// The contract must actually cover all three field kinds; an empty field kind
	// would make the loop above vacuous for it.
	for _, kind := range []string{"name", "label", "alias"} {
		require.NotZerof(t, counts[kind], "no catalogue %s fields were checked", kind)
	}
}

// docEmbedder is a deterministic TextEmbedder keyed by the exact document text,
// so a semantic-ordering test can give an exact-field match a lower cosine than
// a merely similar type.
type docEmbedder struct {
	enabled bool
	byDoc   map[string][]float32
	query   []float32
}

func (e docEmbedder) IsEnabled() bool { return e.enabled }

func (e docEmbedder) EmbedQuery(context.Context, string) ([]float32, error) {
	return e.query, nil
}

func (e docEmbedder) EmbedDocuments(_ context.Context, docs []string) ([][]float32, error) {
	out := make([][]float32, len(docs))
	for i, d := range docs {
		out[i] = e.byDoc[d]
	}
	return out, nil
}

// TestSemanticExactLabelBeatsSemanticNeighbor pins the exact-field tier in the
// pure-semantic path: an exact label match outranks a type with a strictly
// higher cosine similarity, because blueprints.Service.ResolveCatalogSemantic
// calls Semantic directly, without Hybrid's lexical ordering.
func TestSemanticExactLabelBeatsSemanticNeighbor(t *testing.T) {
	cat := loadFixture(t, `
name: fixture
version: 1.0.0
objectTypeSchemas:
  - name: Thing
  - name: Picture
    label: Movie
    parent: Thing
    category: creative
  - name: MotionPicture
    parent: Thing
    category: movie
`)

	embedder := docEmbedder{
		enabled: true,
		query:   []float32{1, 0},
		byDoc: map[string][]float32{
			"Thing":                           {0, 0},
			"Picture. Movie. creative. Thing": {1, 1},
			"MotionPicture. movie. Thing":     {1, 0},
		},
	}

	got, err := Semantic(context.Background(), cat, embedder, "movie", 5)
	require.NoError(t, err)
	require.Len(t, got, 2)
	require.Equal(t, "Picture", got[0].Name, "the exact label match must win on tier")
	require.Equal(t, "MotionPicture", got[1].Name)
	require.Lessf(t, got[0].Score, got[1].Score,
		"the exact label match (%v) must outrank the closer neighbour (%v) on tier, not score",
		got[0].Score, got[1].Score)
}
