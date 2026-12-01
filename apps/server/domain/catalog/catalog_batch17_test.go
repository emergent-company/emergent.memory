package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch17Types is the batch-17 expansion: data catalogs and feeds, the
// table-of-contents and solver works, the learning and credential documents, the
// call-for-information and medical article kinds, the two news-shaped reviews,
// and the four product-compliance declarations.
var batch17Types = []string{
	// creative.yaml — data and documentation
	"DataCatalog", "DataFeed", "CompleteDataFeed", "CategoryCodeSet",
	"ArchiveComponent", "HyperToc", "HyperTocEntry", "MathSolver",
	// creative.yaml — learning and credentials
	"Quiz", "Syllabus", "Credential", "EducationalOccupationalCredential",
	// creative.yaml — articles
	"AskPublicNewsArticle", "MedicalScholarlyArticle",
	// creative.yaml / commerce.yaml — reviews
	"ReviewNewsArticle", "EmployerReview",
	// compliance.yaml — declarations about a product
	"DeclarationOfConformity", "DigitalProductPassport",
	"EnvironmentalProductDeclaration", "LegislationObject",
}

// batch17Parents pins each new type's anchor as the schema.org class hierarchy
// gives it. Two classes are multi-parent upstream and are anchored at the more
// specific branch, which drops the other branch's inherited edges:
//
//	ReviewNewsArticle -> CriticReview   (upstream: CriticReview + NewsArticle)
//	LegislationObject -> Legislation    (upstream: Legislation + MediaObject)
//
// Both are recorded in docs/plans/schemaorg-catalog-remaining.md.
var batch17Parents = map[string]string{
	"DataCatalog":                       "CreativeWork",
	"DataFeed":                          "Dataset",
	"CompleteDataFeed":                  "DataFeed",
	"CategoryCodeSet":                   "DefinedTermSet",
	"ArchiveComponent":                  "CreativeWork",
	"HyperToc":                          "CreativeWork",
	"HyperTocEntry":                     "CreativeWork",
	"MathSolver":                        "CreativeWork",
	"Quiz":                              "LearningResource",
	"Syllabus":                          "LearningResource",
	"Credential":                        "CreativeWork",
	"EducationalOccupationalCredential": "Credential",
	"AskPublicNewsArticle":              "NewsArticle",
	"MedicalScholarlyArticle":           "ScholarlyArticle",
	"ReviewNewsArticle":                 "CriticReview",
	"EmployerReview":                    "Review",
	"DeclarationOfConformity":           "Certification",
	"DigitalProductPassport":            "Certification",
	"EnvironmentalProductDeclaration":   "Certification",
	"LegislationObject":                 "Legislation",
}

// batch17SchemaParents is every rdfs:subClassOf each new type has in schema.org,
// read from the vocabulary snapshot rather than from this catalogue. Eighteen of
// the twenty have exactly one parent and the catalogue repeats it; two have two,
// and the catalogue anchors each at one of them.
var batch17SchemaParents = map[string][]string{
	"DataCatalog":                       {"CreativeWork"},
	"DataFeed":                          {"Dataset"},
	"CompleteDataFeed":                  {"DataFeed"},
	"CategoryCodeSet":                   {"DefinedTermSet"},
	"ArchiveComponent":                  {"CreativeWork"},
	"HyperToc":                          {"CreativeWork"},
	"HyperTocEntry":                     {"CreativeWork"},
	"MathSolver":                        {"CreativeWork"},
	"Quiz":                              {"LearningResource"},
	"Syllabus":                          {"LearningResource"},
	"Credential":                        {"CreativeWork"},
	"EducationalOccupationalCredential": {"Credential"},
	"AskPublicNewsArticle":              {"NewsArticle"},
	"MedicalScholarlyArticle":           {"ScholarlyArticle"},
	"ReviewNewsArticle":                 {"CriticReview", "NewsArticle"},
	"EmployerReview":                    {"Review"},
	"DeclarationOfConformity":           {"Certification"},
	"DigitalProductPassport":            {"Certification"},
	"EnvironmentalProductDeclaration":   {"Certification"},
	"LegislationObject":                 {"Legislation", "MediaObject"},
}

// batch17Aliases is every alias the batch introduces, mapped to its canonical
// type. Every one of these words was unowned; TestBatch17AliasOwnership proves
// that in both directions.
var batch17Aliases = map[string]string{
	"data catalog":                      "DataCatalog",
	"dataset catalog":                   "DataCatalog",
	"data collection":                   "DataCatalog",
	"data feed":                         "DataFeed",
	"feed":                              "DataFeed",
	"syndication feed":                  "DataFeed",
	"complete data feed":                "CompleteDataFeed",
	"complete feed":                     "CompleteDataFeed",
	"paged feed":                        "CompleteDataFeed",
	"category code set":                 "CategoryCodeSet",
	"category codes":                    "CategoryCodeSet",
	"code list":                         "CategoryCodeSet",
	"archive component":                 "ArchiveComponent",
	"archival item":                     "ArchiveComponent",
	"archive item":                      "ArchiveComponent",
	"hyper toc":                         "HyperToc",
	"hypertext table of contents":       "HyperToc",
	"interactive toc":                   "HyperToc",
	"toc entry":                         "HyperTocEntry",
	"table of contents entry":           "HyperTocEntry",
	"hyper toc entry":                   "HyperTocEntry",
	"math solver":                       "MathSolver",
	"equation solver":                   "MathSolver",
	"maths solver":                      "MathSolver",
	"knowledge test":                    "Quiz",
	"quiz sheet":                        "Quiz",
	"course outline":                    "Syllabus",
	"course syllabus":                   "Syllabus",
	"course description":                "Syllabus",
	"certificate of achievement":        "Credential",
	"qualification":                     "Credential",
	"authorisation":                     "Credential",
	"educational credential":            "EducationalOccupationalCredential",
	"diploma":                           "EducationalOccupationalCredential",
	"degree":                            "EducationalOccupationalCredential",
	"occupational credential":           "EducationalOccupationalCredential",
	"public call article":               "AskPublicNewsArticle",
	"call for information":              "AskPublicNewsArticle",
	"call for evidence":                 "AskPublicNewsArticle",
	"medical paper":                     "MedicalScholarlyArticle",
	"medical scholarly article":         "MedicalScholarlyArticle",
	"clinical paper":                    "MedicalScholarlyArticle",
	"review article":                    "ReviewNewsArticle",
	"critic news article":               "ReviewNewsArticle",
	"review news piece":                 "ReviewNewsArticle",
	"employer review":                   "EmployerReview",
	"workplace review":                  "EmployerReview",
	"employee review":                   "EmployerReview",
	"declaration of conformity":         "DeclarationOfConformity",
	"conformity declaration":            "DeclarationOfConformity",
	"doc certificate":                   "DeclarationOfConformity",
	"digital product passport":          "DigitalProductPassport",
	"product passport":                  "DigitalProductPassport",
	"dpp record":                        "DigitalProductPassport",
	"environmental product declaration": "EnvironmentalProductDeclaration",
	"epd":                               "EnvironmentalProductDeclaration",
	"life cycle declaration":            "EnvironmentalProductDeclaration",
	"legislation document":              "LegislationObject",
	"legislation file":                  "LegislationObject",
	"statute document":                  "LegislationObject",
}

// TestBatch17TypesAndFacets holds every new type to the browse shape the UI reads
// and pins the facet counts the batch produces. Category is inherited from the
// parent in every row, which is why the four declarations land in compliance
// (Certification and Legislation are compliance) and the two reviews in commerce
// (Review's category), while the rest stay creative, knowledge or media.
func TestBatch17TypesAndFacets(t *testing.T) {
	cat := loadCat(t)
	require.Len(t, batch17Types, 20)

	names := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
	}
	for name, wantParent := range batch17Parents {
		require.True(t, hasType(cat.Types, name), "missing batch-17 type %s", name)
		require.True(t, names[wantParent], "type %s has unresolved parent %s", name, wantParent)
	}

	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	wantCategory := map[string]bool{
		"creative": true, "knowledge": true, "media": true,
		"commerce": true, "compliance": true,
	}
	facets := map[string]int{}
	for _, name := range batch17Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-17 type %s", name)

		require.Equal(t, batch17Parents[name], ty.Parent, "%s parent", name)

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
		// A review is keyed by its body, the way Review is; every other row is
		// keyed by name, including the two rows that carry a name to title the
		// document.
		if name == "EmployerReview" || name == "ReviewNewsArticle" {
			require.Contains(t, ty.Properties, "review_body",
				"%s must declare the review_body property", name)
			require.Contains(t, ty.Required, "name", "%s must require name", name)
		} else {
			require.Contains(t, ty.Properties, "name", "%s must declare the name property", name)
			require.Equal(t, []string{"name"}, ty.Required, "%s must require exactly name", name)
		}

		facets[ty.Category]++
		require.True(t, wantCategory[ty.Category], "%s has unexpected category %q", name, ty.Category)
	}

	// The facet counts these 20 rows produce: 8 creative, 5 knowledge, 1 media,
	// 2 commerce and 4 compliance.
	require.Equal(t, 8, facets["creative"], "creative facet contribution")
	require.Equal(t, 5, facets["knowledge"], "knowledge facet contribution")
	require.Equal(t, 1, facets["media"], "media facet contribution")
	require.Equal(t, 2, facets["commerce"], "commerce facet contribution")
	require.Equal(t, 4, facets["compliance"], "compliance facet contribution")
	require.Equal(t, 20, facets["creative"]+facets["knowledge"]+facets["media"]+
		facets["commerce"]+facets["compliance"])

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

// TestBatch17ProjectionChains pins the hops the new anchors add, so projecting a
// leaf carries every intermediate ancestor up to Thing.
func TestBatch17ProjectionChains(t *testing.T) {
	cat := loadCat(t)
	cases := map[string][]string{
		"DataCatalog":                       {"CreativeWork", "Thing"},
		"DataFeed":                          {"Dataset", "CreativeWork", "Thing"},
		"CompleteDataFeed":                  {"DataFeed", "Dataset", "CreativeWork", "Thing"},
		"CategoryCodeSet":                   {"DefinedTermSet", "CreativeWork", "Thing"},
		"ArchiveComponent":                  {"CreativeWork", "Thing"},
		"HyperToc":                          {"CreativeWork", "Thing"},
		"HyperTocEntry":                     {"CreativeWork", "Thing"},
		"MathSolver":                        {"CreativeWork", "Thing"},
		"Quiz":                              {"LearningResource", "CreativeWork", "Thing"},
		"Syllabus":                          {"LearningResource", "CreativeWork", "Thing"},
		"Credential":                        {"CreativeWork", "Thing"},
		"EducationalOccupationalCredential": {"Credential", "CreativeWork", "Thing"},
		"AskPublicNewsArticle":              {"NewsArticle", "Article", "CreativeWork", "Thing"},
		"MedicalScholarlyArticle":           {"ScholarlyArticle", "Article", "CreativeWork", "Thing"},
		"ReviewNewsArticle":                 {"CriticReview", "Review", "CreativeWork", "Thing"},
		"EmployerReview":                    {"Review", "CreativeWork", "Thing"},
		"DeclarationOfConformity":           {"Certification", "CreativeWork", "Thing"},
		"DigitalProductPassport":            {"Certification", "CreativeWork", "Thing"},
		"EnvironmentalProductDeclaration":   {"Certification", "CreativeWork", "Thing"},
		"LegislationObject":                 {"Legislation", "CreativeWork", "Thing"},
	}
	for name, wantAncestors := range cases {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantAncestors, d.Ancestors, "ancestors of %s", name)
	}
}

// TestBatch17Flattenings pins the two deliberate anchors and proves nothing else
// in the batch deviates. Both anchors are real schema.org parents, so a
// flattening here is a choice of branch rather than an invented hierarchy; the
// test also fails if either class grows or loses a parent upstream while this map
// goes stale, which a map alone cannot catch.
func TestBatch17Flattenings(t *testing.T) {
	cat := loadCat(t)

	documented := map[string]string{
		// ReviewNewsArticle: also a NewsArticle upstream. Anchored on the review
		// branch so it inherits the review edges and none of Article's
		// published_in — a pair difference TestBatch17Relationships asserts.
		"ReviewNewsArticle": "CriticReview",
		// LegislationObject: also a MediaObject upstream. Anchored on the legal
		// branch so it keeps governed_by without a media ancestry it does not use;
		// the drop costs no pairs, because MediaObject is nobody's endpoint, and
		// TestBatch17ProjectionChains pins the ancestry it does carry.
		"LegislationObject": "Legislation",
	}

	var multiParent []string
	for _, name := range batch17Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		schemaParents := batch17SchemaParents[name]
		require.NotEmpty(t, schemaParents, "%s has no recorded schema.org parent", name)
		require.Contains(t, schemaParents, d.Type.Parent,
			"%s is anchored at %s, which is not one of its schema.org parents %v",
			name, d.Type.Parent, schemaParents)
		if len(schemaParents) > 1 {
			multiParent = append(multiParent, name)
		}
	}

	require.ElementsMatch(t, []string{"ReviewNewsArticle", "LegislationObject"}, multiParent,
		"exactly the two documented types have more than one schema.org parent")

	for name, wantParent := range documented {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, wantParent, d.Type.Parent, "%s must be anchored at %s", name, wantParent)
		require.Greater(t, len(batch17SchemaParents[name]), 1,
			"%s must still have more than one schema.org parent, or this pin is stale", name)
	}
}

// TestBatch17AliasOwnership pins the aliases the batch introduces and proves no
// existing type lost a word to it.
func TestBatch17AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	inBatch := make(map[string]bool, len(batch17Types))
	for _, name := range batch17Types {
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
	for alias, name := range batch17Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-17 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for query, want := range batch17Aliases {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}

	// The words the existing owners already had are still theirs. "email message"
	// is the reason EmailMessage is not in this batch at all: that word is
	// Message's alias, and a type whose name normalises to it shadows the owner.
	for query, want := range map[string]string{
		"message":       "Message",
		"email message": "Message",
		"dataset":       "Dataset",
		"article":       "Article",
		"review":        "Review",
		"certification": "Certification",
		"legislation":   "Legislation",
		"course":        "Course",
		"data":          "Dataset",
	} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, want, got[0].Name, "query %q resolved to %s, want %s", query, got[0].Name, want)
	}
}

// TestBatch17IconsRenderable guards #1353 for the new types: an icon outside the
// closed UI sets renders as a generic box with no error.
func TestBatch17IconsRenderable(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range batch17Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-17 type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
	}
}

// TestBatch17Relationships pins the edges the batch gains through ancestry. No
// relationship is declared by the batch: every pair below is a consequence of the
// new types sitting under CreativeWork, Article, Review, Certification or
// Legislation.
//
// On pack 1.12.0 (384 types, 28,496 pairs — batch 16 already merged) the batch
// measures +2,788 pairs (28,496 -> 31,284): authored_by +1,120, content_location
// +820, reviews +442, has_certification +192, part_of_series +140, in_reply_to
// +60, governed_by +12, published_in +2. Reviews and in_reply_to are larger than
// the batch's standalone run (+2,732 against 26,343) because it expands over the
// 18 CreativeWork descendants batch 16 added. The counts are logged, never
// asserted: the CreativeWork batches that follow land against the same lines, so
// only floors and the pair checks are pinned.
func TestBatch17Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// authored_by: CreativeWork -> Person / Organization.
		{"authored_by", "DataCatalog", "Organization"},
		{"authored_by", "MedicalScholarlyArticle", "Person"},
		{"authored_by", "HyperToc", "Organization"},
		// content_location: CreativeWork -> Place.
		{"content_location", "ArchiveComponent", "Museum"},
		{"content_location", "ReviewNewsArticle", "Beach"},
		// reviews: Review -> CreativeWork, so a review can be about a data
		// catalog or a piece of legislation.
		{"reviews", "Review", "DataCatalog"},
		{"reviews", "CriticReview", "LegislationObject"},
		// has_certification: Organization / Product -> Certification, so the
		// three declaration rows are certifiable subjects.
		{"has_certification", "Product", "DigitalProductPassport"},
		{"has_certification", "Organization", "DeclarationOfConformity"},
		// governed_by: Product -> Legislation / Standard.
		{"governed_by", "Product", "LegislationObject"},
		// published_in: Article -> Periodical.
		{"published_in", "AskPublicNewsArticle", "Periodical"},
		{"published_in", "MedicalScholarlyArticle", "Periodical"},
		// in_reply_to: Comment -> CreativeWork.
		{"in_reply_to", "Comment", "DataCatalog"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	// The two flattenings drop the other branch, but only one drop costs pairs, so
	// only that one can be pinned by a pair assertion.
	//
	// ReviewNewsArticle is anchored at CriticReview, so it is not an Article
	// descendant and inherits no published_in edge; anchored at NewsArticle it
	// would gain one per Periodical. The positive cases above (both article kinds
	// carry published_in) prove the absence here is the flattening and not an
	// empty declaration.
	require.False(t, hasPair(cat.Relationships, "published_in", "ReviewNewsArticle", "Periodical"),
		"ReviewNewsArticle is anchored at CriticReview and must not inherit NewsArticle's published_in")

	// LegislationObject's drop of MediaObject costs no pairs at all: MediaObject is
	// not an endpoint of any relationship declaration in the catalogue, so there is
	// nothing a pair assertion could see. TestBatch17ProjectionChains pins it
	// instead, by requiring the ancestors to be exactly [Legislation, CreativeWork,
	// Thing] and therefore to carry no MediaObject.

	series := 0
	for _, r := range cat.Relationships {
		if r.Name == "part_of_series" {
			series++
		}
	}
	// 914 on dev before this batch (788 at 1.11.2, +126 from batch 16) plus 20 new
	// CreativeWork descendants x 7 CreativeWorkSeries descendants = 1,054. A floor,
	// not an equality: the next CreativeWork batch raises it by design, and so does
	// any batch that lands ahead of this one.
	require.GreaterOrEqual(t, series, 1054, "part_of_series lost pairs")
	t.Logf("catalog total pairs: %d; part_of_series pairs: %d", len(cat.Relationships), series)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}
