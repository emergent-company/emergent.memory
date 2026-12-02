package catalog

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func loadCat(t *testing.T) *Catalog {
	t.Helper()
	cat, err := Load()
	require.NoError(t, err)
	require.NotEmpty(t, cat.Types)
	require.NotEmpty(t, cat.Relationships)
	return cat
}

func hasType(types []Type, name string) bool {
	for _, t := range types {
		if t.Name == name {
			return true
		}
	}
	return false
}

func hasPair(rels []Relationship, name, source, target string) bool {
	for _, r := range rels {
		if r.Name == name && r.SourceType == source && r.TargetType == target {
			return true
		}
	}
	return false
}

func TestLoadIncludesRelationships(t *testing.T) {
	cat := loadCat(t)
	require.True(t, hasType(cat.Types, "Movie"))
	require.True(t, hasPair(cat.Relationships, "directed_by", "Movie", "Person"))

	seen := map[string]bool{}
	for _, r := range cat.Relationships {
		key := relationshipKey(r)
		require.False(t, seen[key], "duplicate relationship %q", key)
		seen[key] = true
	}
}

func TestLoadExpandsPluralRelationships(t *testing.T) {
	fsys := fstest.MapFS{
		"data/x.yaml": &fstest.MapFile{Data: []byte(`
name: x
version: 1.0.0
objectTypeSchemas:
  - name: A
  - name: B
relationshipTypeSchemas:
  - name: links
    sourceTypes: [A, B]
    targetTypes: [B]
`)},
	}
	cat, err := load(fsys, "data")
	require.NoError(t, err)
	require.Len(t, cat.Relationships, 2)
	require.True(t, hasPair(cat.Relationships, "links", "A", "B"))
	require.True(t, hasPair(cat.Relationships, "links", "B", "B"))
}

func TestProjectGatesByEndpoints(t *testing.T) {
	cat := loadCat(t)

	onlyMovie := Project(cat, []string{"Movie"})
	require.True(t, hasType(onlyMovie.Types, "Movie"))
	require.False(t, hasType(onlyMovie.Types, "Person"))
	// The closure brings the chain in, but the gate below still reads the
	// requested set, not Types (see TestProjectingAnAncestorDoesNotActivateItsEdge).
	require.True(t, hasType(onlyMovie.Types, "CreativeWork"))
	require.True(t, hasType(onlyMovie.Types, "Thing"))
	require.Equal(t, []string{"Thing", "CreativeWork"}, onlyMovie.Projected)
	require.Empty(t, onlyMovie.Relationships)
	require.True(t, hasPair(onlyMovie.Deferred, "directed_by", "Movie", "Person"))

	withPerson := Project(cat, []string{"Movie", "Person"})
	require.True(t, hasPair(withPerson.Relationships, "directed_by", "Movie", "Person"))
	require.False(t, hasPair(withPerson.Deferred, "directed_by", "Movie", "Person"))
	require.True(t, hasPair(withPerson.Deferred, "produced_by", "Movie", "Organization"))
}

func TestProjectUnknownAndProblems(t *testing.T) {
	cat := &Catalog{
		Types: []Type{{Name: "A"}, {Name: "B"}},
		Relationships: []Relationship{
			{Name: "ok", SourceType: "A", TargetType: "B"},
			{Name: "dangling", SourceType: "A", TargetType: "Ghost"},
		},
	}
	proj := Project(cat, []string{"A", "Nope"})
	require.Equal(t, []string{"Nope"}, proj.Unknown)
	require.Len(t, proj.Problems, 1)
	require.Contains(t, proj.Problems[0], "Ghost")
}

func TestDetail(t *testing.T) {
	cat := loadCat(t)

	movie, ok := Detail(cat, "Movie")
	require.True(t, ok)
	require.Equal(t, []string{"CreativeWork", "Thing"}, movie.Ancestors)
	require.Empty(t, movie.Children)
	require.True(t, hasPair(movie.RelatedRelationships, "directed_by", "Movie", "Person"))

	creative, ok := Detail(cat, "CreativeWork")
	require.True(t, ok)
	for _, want := range []string{"Movie", "Article", "Book", "TVSeries", "SoftwareApplication"} {
		require.Contains(t, creative.Children, want)
	}

	root, ok := Detail(cat, "Thing")
	require.True(t, ok)
	require.Empty(t, root.Ancestors)
	for _, want := range []string{"Person", "Organization", "Event", "CreativeWork", "Product"} {
		require.Contains(t, root.Children, want)
	}

	_, ok = Detail(cat, "NotAType")
	require.False(t, ok)
}

func TestDetailCycleGuard(t *testing.T) {
	cat := &Catalog{Types: []Type{{Name: "A", Parent: "B"}, {Name: "B", Parent: "A"}}}
	d, ok := Detail(cat, "A")
	require.True(t, ok)
	require.Equal(t, []string{"B"}, d.Ancestors)
}

func TestResolveTypes(t *testing.T) {
	cat := loadCat(t)

	exact := ResolveTypes(cat, "Movie", 5)
	require.NotEmpty(t, exact)
	require.Equal(t, "Movie", exact[0].Name)
	require.Equal(t, 1.0, exact[0].Score)

	alias := ResolveTypes(cat, "film", 5)
	require.NotEmpty(t, alias)
	require.Equal(t, "Movie", alias[0].Name)
	require.Contains(t, alias[0].Matched, "alias")

	multi := ResolveTypes(cat, "tv series", 5)
	require.NotEmpty(t, multi)
	require.Equal(t, "TVSeries", multi[0].Name)

	require.Empty(t, ResolveTypes(cat, "zzzznotatype", 5))
	require.Empty(t, ResolveTypes(cat, "  ", 5))
	require.Empty(t, ResolveTypes(nil, "Movie", 5))
}

type keywordEmbedder struct{ enabled bool }

var embedKeys = []string{"film", "movie", "motion", "picture", "commerce", "product", "person", "organization", "event", "book", "series"}

func keywordVec(s string) []float32 {
	v := make([]float32, len(embedKeys))
	tokens := tokenize(s)
	for _, tok := range tokens {
		for i, k := range embedKeys {
			if tok == k {
				v[i] = 1
			}
		}
	}
	return v
}

func (e keywordEmbedder) IsEnabled() bool { return e.enabled }
func (e keywordEmbedder) EmbedQuery(_ context.Context, s string) ([]float32, error) {
	return keywordVec(s), nil
}
func (e keywordEmbedder) EmbedDocuments(_ context.Context, docs []string) ([][]float32, error) {
	out := make([][]float32, len(docs))
	for i, d := range docs {
		out[i] = keywordVec(d)
	}
	return out, nil
}

func TestSemantic(t *testing.T) {
	cat := loadCat(t)
	got, err := Semantic(context.Background(), cat, keywordEmbedder{enabled: true}, "motion", 5)
	require.NoError(t, err)
	require.NotEmpty(t, got)
	require.Equal(t, "Movie", got[0].Name)
	require.Contains(t, got[0].Matched, "semantic")

	_, err = Semantic(context.Background(), cat, nil, "film", 5)
	require.True(t, errors.Is(err, ErrEmbeddingsUnavailable))
	_, err = Semantic(context.Background(), cat, keywordEmbedder{enabled: false}, "film", 5)
	require.True(t, errors.Is(err, ErrEmbeddingsUnavailable))
}

func TestHybridFallsBackToLexical(t *testing.T) {
	cat := loadCat(t)
	got, err := Hybrid(context.Background(), cat, nil, "film", 5)
	require.NoError(t, err)
	require.NotEmpty(t, got)
	require.Equal(t, "Movie", got[0].Name)
}

func TestMergeMatches(t *testing.T) {
	lexical := []TypeMatch{{Name: "Movie"}, {Name: "CreativeWork"}}
	semantic := []TypeMatch{{Name: "CreativeWork"}, {Name: "Brand"}}
	require.Equal(t, []string{"Movie", "CreativeWork", "Brand"}, matchNames(mergeMatches(lexical, semantic, 10)))
	require.Equal(t, []string{"Movie", "CreativeWork"}, matchNames(mergeMatches(lexical, semantic, 2)))
}

func matchNames(ms []TypeMatch) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.Name
	}
	return out
}

func TestCosineSimilarity(t *testing.T) {
	require.InDelta(t, 1.0, cosineSimilarity([]float32{1, 0}, []float32{2, 0}), 1e-9)
	require.InDelta(t, 0.0, cosineSimilarity([]float32{1, 0}, []float32{0, 1}), 1e-9)
	require.Equal(t, 0.0, cosineSimilarity(nil, []float32{1}))
}

func TestListFiltersAndFacets(t *testing.T) {
	cat := loadCat(t)

	all := List(cat, ListFilter{})
	require.Equal(t, len(cat.Types), all.Total)
	// No limit is the browse surface asking for the whole catalogue: the
	// vocabulary has grown past any page-sized default, so a capped page here
	// would silently drop the tail (see #1553).
	require.Len(t, all.Types, len(cat.Types))
	require.Equal(t, all.Total, all.Limit)
	require.NotEmpty(t, all.Categories)
	require.Equal(t, cat.Version, all.Version)

	media := List(cat, ListFilter{Category: "media"})
	require.NotEmpty(t, media.Types)
	for _, s := range media.Types {
		require.Equal(t, "media", s.Category)
	}

	film := List(cat, ListFilter{Query: "film"})
	require.True(t, hasSummary(film.Types, "Movie"))

	subtypes := List(cat, ListFilter{Parent: "CreativeWork"})
	require.True(t, hasSummary(subtypes.Types, "Movie"))
	require.False(t, hasSummary(subtypes.Types, "Person"))

	page := List(cat, ListFilter{Limit: 2, Offset: 1})
	require.Equal(t, len(cat.Types), page.Total)
	require.Len(t, page.Types, 2)
	require.Equal(t, all.Types[1].Name, page.Types[0].Name)

	// An explicit limit still pages, and the cap bounds it rather than letting
	// an oversized page bypass the maximum.
	capped := List(cat, ListFilter{Limit: maxListLimit + 1})
	require.Equal(t, maxListLimit, capped.Limit)
	require.Len(t, capped.Types, min(len(cat.Types), maxListLimit))
}

// TestListWithoutLimitReturnsWholeCatalogue pins the browse contract #1553
// settled on: the catalogue is reference data, so omitting the limit returns
// every match instead of a page that drops types once the vocabulary grows.
func TestListWithoutLimitReturnsWholeCatalogue(t *testing.T) {
	cat := loadCat(t)
	all := List(cat, ListFilter{})
	require.Equal(t, len(cat.Types), all.Total)
	require.Len(t, all.Types, len(cat.Types))
	require.Equal(t, all.Total, all.Limit)
}

func hasSummary(list []Summary, name string) bool {
	for _, s := range list {
		if s.Name == name {
			return true
		}
	}
	return false
}

func TestLoadAncestryExpandsEdges(t *testing.T) {
	fsys := fstest.MapFS{
		"data/x.yaml": &fstest.MapFile{Data: []byte(`
name: x
version: 1.0.0
objectTypeSchemas:
  - name: Parent
  - name: Child
    parent: Parent
  - name: Sibling
relationshipTypeSchemas:
  - name: links
    sourceType: Parent
    targetType: Sibling
`)},
	}
	cat, err := load(fsys, "data")
	require.NoError(t, err)
	require.True(t, hasPair(cat.Relationships, "links", "Parent", "Sibling"))
	require.True(t, hasPair(cat.Relationships, "links", "Child", "Sibling"),
		"a declared edge on the parent must apply to its subtype")
}

// TestLoadRefusesAncestryCycle is the load-time half of the cycle rule: a
// dataset whose parent edges loop is refused, naming the members in order, so
// ancestry expansion can never see one. (The walk's own depth guard is covered
// by TestTreeWalkIsBoundedOnACycle in tree_test.go.)
func TestLoadRefusesAncestryCycle(t *testing.T) {
	fsys := fstest.MapFS{
		"data/x.yaml": &fstest.MapFile{Data: []byte(`
name: x
version: 1.0.0
objectTypeSchemas:
  - name: A
    parent: B
  - name: B
    parent: A
relationshipTypeSchemas:
  - name: links
    sourceType: A
    targetType: A
`)},
	}
	_, err := load(fsys, "data")
	require.Error(t, err)
	require.Contains(t, err.Error(), "cycle")
	require.Contains(t, err.Error(), "A -> B -> A")
}

// TestLoadManifestAndSplitCount is the single place the shipped catalogue
// version is pinned. A batch that adds types bumps data/00-manifest.yaml and
// this literal together -- one edit, not three (issue #1419). The type count is
// deliberately NOT pinned here: it is derived from the data files in
// TestShippedTypeCountMatchesDataFiles, so a new batch needs no count edit and
// two parallel batches cannot disagree about a hand-typed total.
//
// The pin is what makes a version bump a conscious act rather than a silent
// dataset change; scripts/preflight/catalog-version.sh is the gate that proves
// the number is above the base branch's when a batch lands.
func TestLoadManifestAndSplitCount(t *testing.T) {
	cat, err := Load()
	require.NoError(t, err)
	require.Equal(t, "1.14.0", cat.Version,
		"bump data/00-manifest.yaml and this literal together when adding types")
	require.True(t, hasPair(cat.Relationships, "authored_by", "Movie", "Person"),
		"ancestry expansion must apply authored_by (CreativeWork) to Movie")
}

// TestShippedTypeCountMatchesDataFiles is the count assertion that the
// hand-typed `require.Len(t, cat.Types, 172)` used to make twice (issue #1419).
// The expected number is derived from the shipped data files themselves, so a
// batch only edits data; the check still catches what the literal was for -- the
// loader silently losing, skipping or duplicating an entry -- and it cannot
// disagree with itself in two places.
//
// It also asserts the loaded set equals the declared set by name, so a count
// that happens to match a partial load (one entry dropped, one duplicated) is
// still refused.
func TestShippedTypeCountMatchesDataFiles(t *testing.T) {
	declared := make(map[string]bool)

	entries, err := fs.ReadDir(dataFS, "data")
	require.NoError(t, err)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".yaml") {
			continue
		}
		raw, err := fs.ReadFile(dataFS, "data/"+entry.Name())
		require.NoError(t, err)
		doc, err := decode(raw)
		require.NoError(t, err, "%s", entry.Name())
		types := doc.ObjectTypeSchemas
		if len(types) == 0 {
			types = doc.ObjectTypes
		}
		for _, ty := range types {
			if name := strings.ToLower(strings.TrimSpace(ty.Name)); name != "" {
				declared[name] = true
			}
		}
	}
	require.NotEmpty(t, declared, "the shipped data files must declare types")

	cat, err := Load()
	require.NoError(t, err)
	require.Len(t, cat.Types, len(declared),
		"loaded types must equal the entries declared under data/*.yaml")

	loaded := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		loaded[strings.ToLower(strings.TrimSpace(ty.Name))] = true
	}
	for name := range declared {
		require.True(t, loaded[name], "data declares type %q that Load() did not return", name)
	}
}

func TestBatch2TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	for _, want := range []string{"Vehicle", "InsurancePolicy", "Restaurant", "Meeting", "Flight", "Hospital", "VideoGame", "Order"} {
		require.True(t, hasType(cat.Types, want), "missing batch-2 type %s", want)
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
	// The catalog is the sole common-entity taxonomy now that the tv-movies
	// blueprint is retired, so it must define the canonical concepts itself.
	for _, want := range []string{"Person", "Organization", "Place", "TVSeries", "CreativeWork"} {
		require.True(t, names[want], "catalog must define canonical type %s", want)
	}
	got := List(cat, ListFilter{Limit: maxListLimit})
	cats := map[string]bool{}
	for _, c := range got.Categories {
		cats[c.Key] = true
	}
	for _, want := range []string{"government", "finance", "travel", "transport"} {
		require.True(t, cats[want], "missing category facet %s", want)
	}
}

func TestVehicleInsuranceDeferredReconcile(t *testing.T) {
	cat := loadCat(t)
	only := Project(cat, []string{"Vehicle"})
	require.True(t, hasPair(only.Deferred, "insured_by", "Vehicle", "InsurancePolicy"))
	require.False(t, hasPair(only.Relationships, "insured_by", "Vehicle", "InsurancePolicy"))

	both := Project(cat, []string{"Vehicle", "InsurancePolicy"})
	require.True(t, hasPair(both.Relationships, "insured_by", "Vehicle", "InsurancePolicy"))
}

func TestAncestryBatch2(t *testing.T) {
	cat := loadCat(t)
	require.True(t, hasPair(cat.Relationships, "authored_by", "Movie", "Person"))
	require.True(t, hasPair(cat.Relationships, "located_at", "Restaurant", "Place"))
	require.True(t, hasPair(cat.Relationships, "reviews", "Review", "Vehicle"))
	require.True(t, hasPair(cat.Relationships, "made_by", "Vehicle", "Organization"))
	require.True(t, hasPair(cat.Relationships, "performed_by", "MusicEvent", "Person"))
}

// TestSchemaOrgRelationalCore pins the schema.org relational layer added for the
// test corpora: social, place, and series edges expand along the catalog
// ancestry so a subtype (e.g. Movie, Restaurant) inherits the parent's edge.
func TestSchemaOrgRelationalCore(t *testing.T) {
	cat := loadCat(t)
	pairs := [][3]string{
		{"contained_in_place", "Place", "Place"},
		{"home_location", "Person", "Place"},
		{"spouse", "Person", "Person"},
		{"sibling", "Person", "Person"},
		{"knows", "Person", "Person"},
		{"colleague", "Person", "Person"},
		{"content_location", "Movie", "Place"}, // CreativeWork edge expands to Movie
		{"founder", "Organization", "Person"},
		{"part_of_series", "Episode", "TVSeries"},
	}
	for _, p := range pairs {
		require.True(t, hasPair(cat.Relationships, p[0], p[1], p[2]), "missing schema.org relationship %v", p)
	}
}

// batch4Types is the batch-4 expansion: administrative and natural places,
// organizations and local services, and work, discussion and publications.
var batch4Types = []string{
	"Country", "State", "City", "Continent", "Landform", "BodyOfWater", "Mountain",
	"CivicStructure", "GovernmentBuilding", "Room", "Apartment", "House",
	"NGO", "Corporation", "SportsTeam", "MusicGroup",
	"ProfessionalService", "FinancialService", "TravelAgency", "EmploymentAgency",
	"Project", "Comment", "Question", "Answer", "DiscussionForumPosting",
	"EventSeries", "Trip", "CreativeWorkSeries", "Periodical", "PublicationIssue",
	"PublicationVolume", "Chapter", "CreativeWorkSeason", "MusicPlaylist",
}

func TestBatch4TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch4Types, 34)
	for _, want := range batch4Types {
		require.True(t, hasType(cat.Types, want), "missing batch-4 type %s", want)
	}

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
	for _, want := range []string{
		"place", "organization", "government", "finance", "travel", "work", "creative", "media", "event",
	} {
		require.True(t, cats[want], "missing category facet %s", want)
	}
}

// TestBatch4ProjectionChains pins the schema.org parent hops that batch 4 adds,
// so a projection of the leaf carries every intermediate ancestor up to Thing.
func TestBatch4ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"PublicationIssue":    {"CreativeWork", "Thing"},
		"GovernmentBuilding":  {"CivicStructure", "Place", "Thing"},
		"City":                {"AdministrativeArea", "Place", "Thing"},
		"Mountain":            {"Landform", "Place", "Thing"},
		"ProfessionalService": {"LocalBusiness", "Organization", "Thing"},
		"Answer":              {"Comment", "CreativeWork", "Thing"},
		"Periodical":          {"CreativeWorkSeries", "CreativeWork", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestProjectAnchorsAtThing pins the documented deviation from schema.org: the
// catalogue anchors Project at Thing, not Organization, so a project does not
// inherit employment, membership or founder edges.
func TestProjectAnchorsAtThing(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "Project")
	require.True(t, ok)
	require.Equal(t, "Thing", d.Type.Parent)
	require.Equal(t, []string{"Thing"}, d.Ancestors)

	require.True(t, hasPair(cat.Relationships, "works_on", "Person", "Project"))
	for _, name := range []string{"works_for", "member_of"} {
		require.False(t, hasPair(cat.Relationships, name, "Person", "Project"),
			"Project must not inherit the Organization edge %s", name)
	}
	require.False(t, hasPair(cat.Relationships, "founder", "Project", "Person"),
		"Project must not inherit the Organization edge founder")
}

// TestTripAnchorsAtThing pins the other root-anchored batch-4 type: schema.org
// hangs Trip off the abstract Intangible, which this catalogue does not define, so
// it sits directly under Thing.
func TestTripAnchorsAtThing(t *testing.T) {
	cat := loadCat(t)
	d, ok := Detail(cat, "Trip")
	require.True(t, ok)
	require.Equal(t, "Thing", d.Type.Parent)
	require.Equal(t, []string{"Thing"}, d.Ancestors)
}

// TestDiscussionTypesRequireTheRightIdentifier pins which property carries each
// discussion type: a comment and an answer are identified by their text, a question
// and a forum thread by a title. Comment requires no name, so a reply cannot be
// forced into a headline.
func TestDiscussionTypesRequireTheRightIdentifier(t *testing.T) {
	cat := loadCat(t)
	cases := map[string]struct{ want, notWant string }{
		"Comment":                {want: "text", notWant: "name"},
		"Answer":                 {want: "text", notWant: "name"},
		"Question":               {want: "name", notWant: "text"},
		"DiscussionForumPosting": {want: "name", notWant: "text"},
	}
	for name, c := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Contains(t, d.Type.Required, c.want, "%s must require %s", name, c.want)
		require.NotContains(t, d.Type.Required, c.notWant, "%s must not require %s", name, c.notWant)
	}
}

func TestBatch4Relationships(t *testing.T) {
	cat := loadCat(t)
	pairs := [][3]string{
		{"has_answer", "Question", "Answer"},
		{"in_reply_to", "Comment", "Movie"},
		{"in_reply_to", "Answer", "Question"},
		{"part_of_event_series", "MusicEvent", "EventSeries"},
		{"works_on", "Person", "Project"},
		{"chapter_of", "Chapter", "Book"},
		{"season_of", "CreativeWorkSeason", "TVSeries"},
		{"season_of", "CreativeWorkSeason", "CreativeWorkSeries"},
		{"issue_of", "PublicationIssue", "Periodical"},
		{"volume_of", "PublicationVolume", "Periodical"},
		{"published_in", "ScholarlyArticle", "Periodical"},
	}
	for _, p := range pairs {
		require.True(t, hasPair(cat.Relationships, p[0], p[1], p[2]), "missing batch-4 relationship %v", p)
	}
}

// TestBatch4AliasOwnership pins the alias migration that batch 4 performs: the
// new subtypes own their words instead of resolving to the abstract parent.
func TestBatch4AliasOwnership(t *testing.T) {
	cat := loadCat(t)
	cases := map[string]string{
		"city":       "City",
		"province":   "State",
		"country":    "Country",
		"band":       "MusicGroup",
		"magazine":   "Periodical",
		"thread":     "DiscussionForumPosting",
		"initiative": "Project",
		"river":      "BodyOfWater",
		"apartment":  "Apartment",
	}
	for q, want := range cases {
		got := ResolveTypes(cat, q, 5)
		require.NotEmpty(t, got, "no match for %q", q)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", q, got[0].Name, want)
	}

	area, ok := Detail(cat, "AdministrativeArea")
	require.True(t, ok)
	require.NotContains(t, area.Type.Labels, "city",
		"the city alias must move to the City type, not stay on its parent")
}

// TestBatch4EdgeGaps pins the four edges that let batch-4 types participate in
// the graph instead of only carrying a duplicate name or a count: a trip reaches
// its places, an issue belongs to a volume, a creative work belongs to a series,
// and a playlist contains its recordings in an order.
func TestBatch4EdgeGaps(t *testing.T) {
	cat := loadCat(t)
	pairs := [][3]string{
		{"trip_origin", "Trip", "Place"},
		{"trip_destination", "Trip", "Place"},
		{"part_of_volume", "PublicationIssue", "PublicationVolume"},
		{"part_of_series", "CreativeWork", "CreativeWorkSeries"},
		{"part_of_series", "Episode", "TVSeries"},
		{"has_track", "MusicPlaylist", "MusicRecording"},
	}
	for _, p := range pairs {
		require.True(t, hasPair(cat.Relationships, p[0], p[1], p[2]), "missing batch-4 edge %v", p)
	}
}

// TestRelationshipEndpointsResolve guards the failure mode where a declared
// source or target type is misspelled: expansion silently yields no pair for an
// unknown endpoint, so a typo would otherwise look like a missing edge. Load
// validates only the root, so check every expanded endpoint here.
func TestRelationshipEndpointsResolve(t *testing.T) {
	cat := loadCat(t)
	names := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for _, r := range cat.Relationships {
		require.True(t, names[r.SourceType], "relationship %q has unresolved source type %q", r.Name, r.SourceType)
		require.True(t, names[r.TargetType], "relationship %q has unresolved target type %q", r.Name, r.TargetType)
	}
}

// TestPlaylistTrackOrdering pins the ordered-membership shape: every other edge
// in the catalogue is unordered, so a playlist track edge must carry the
// position that makes the membership a list (schema.org itemListElement).
func TestPlaylistTrackOrdering(t *testing.T) {
	cat := loadCat(t)
	var rel *Relationship
	for i := range cat.Relationships {
		r := &cat.Relationships[i]
		if r.Name == "has_track" && r.SourceType == "MusicPlaylist" && r.TargetType == "MusicRecording" {
			rel = r
			break
		}
	}
	require.NotNil(t, rel, "has_track MusicPlaylist -> MusicRecording")
	require.Equal(t, []string{"position"}, rel.Required, "the track position must be required")

	pos, ok := rel.Properties["position"].(map[string]any)
	require.True(t, ok, "position must be declared as a relationship property")
	require.Equal(t, "integer", pos["type"])
}

// TestSeriesMembershipStaysBounded guards the CreativeWork -> CreativeWorkSeries
// cross-product, the widest declaration in the catalogue. The count grows by one
// pair per new CreativeWork descendant per CreativeWorkSeries descendant, so a
// magic ceiling has to be retuned by every CreativeWork batch — batch 10, batch 14
// and batch 16 each moved it — and each move taught the next author to raise the
// number rather than read it.
//
// So pin the shape, and pin that both declarations are still there. part_of_series
// is declared twice — Episode -> TVSeries and CreativeWork -> CreativeWorkSeries —
// so the pairs must cover *exactly* the CreativeWork and Episode descendants as
// sources and exactly the CreativeWorkSeries and TVSeries descendants as targets.
// Containment catches a declaration widened to any other type; the coverage loops
// catch a declaration that narrowed or disappeared, which no ceiling ever could.
func TestSeriesMembershipStaysBounded(t *testing.T) {
	cat := loadCat(t)
	desc := descendants(cat.Types)

	wantSources := make(map[string]bool)
	for _, name := range desc["CreativeWork"] {
		wantSources[name] = true
	}
	for _, name := range desc["Episode"] {
		wantSources[name] = true
	}
	wantTargets := make(map[string]bool)
	for _, name := range desc["CreativeWorkSeries"] {
		wantTargets[name] = true
	}
	for _, name := range desc["TVSeries"] {
		wantTargets[name] = true
	}

	sources := make(map[string]bool)
	targets := make(map[string]bool)
	for _, r := range cat.Relationships {
		if r.Name != "part_of_series" {
			continue
		}
		require.Truef(t, wantSources[r.SourceType],
			"part_of_series source %s is neither a CreativeWork nor an Episode descendant", r.SourceType)
		require.Truef(t, wantTargets[r.TargetType],
			"part_of_series target %s is neither a CreativeWorkSeries nor a TVSeries descendant", r.TargetType)
		sources[r.SourceType] = true
		targets[r.TargetType] = true
	}

	// Coverage in both directions. Containment alone would stay green if one of
	// the two declarations were deleted: the other declaration's pairs are still
	// in shape. Every ancestor in each set is a source or target of at least one
	// pair, so a lost declaration shows up as a missing name, not as a green test.
	for name := range wantSources {
		require.Truef(t, sources[name], "part_of_series lost its %s source", name)
	}
	for name := range wantTargets {
		require.Truef(t, targets[name], "part_of_series lost its %s target", name)
	}
	t.Logf("part_of_series: %d pairs from %d sources x %d targets; catalog total: %d",
		len(sources)*len(targets), len(sources), len(targets), len(cat.Relationships))
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}

// TestEpisodeSeriesMembership pins the membership edge from every episode shape
// to the series it belongs to. The generic CreativeWork -> CreativeWorkSeries
// declaration carries podcast and radio episodes to their series; TVEpisode
// still relies on the explicit Episode -> TVSeries edge because TVSeries is
// anchored directly at CreativeWork. Before the podcast series was re-anchored
// at CreativeWorkSeries, a PodcastEpisode had no catalogue edge to its own
// series and could only record the series_name string.
func TestEpisodeSeriesMembership(t *testing.T) {
	cat := loadCat(t)
	pairs := [][3]string{
		{"part_of_series", "PodcastEpisode", "PodcastSeries"},
		{"part_of_series", "RadioEpisode", "RadioSeries"},
		{"part_of_series", "TVEpisode", "TVSeries"},
		{"season_of", "PodcastSeason", "PodcastSeries"},
	}
	for _, p := range pairs {
		require.True(t, hasPair(cat.Relationships, p[0], p[1], p[2]), "missing series membership %v", p)
	}

	// Membership is inherited from the series ancestry, not declared per
	// episode type, so the series must sit under CreativeWorkSeries.
	d, ok := Detail(cat, "PodcastSeries")
	require.True(t, ok)
	require.Equal(t, []string{"CreativeWorkSeries", "CreativeWork", "Thing"}, d.Ancestors)
}
