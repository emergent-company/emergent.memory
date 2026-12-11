package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// batch25Types is the batch-25 expansion: the domain-neutral concepts a
// discovery run kept inventing because the catalogue had no type for them.
// None of the three has a schema.org class of its own, so all of them anchor at
// the abstract Intangible root rather than inventing a new root or borrowing the
// CreativeWork/Product edges they do not mean.
var batch25Types = []string{"Patent", "Market", "Simulation"}

var batch25Parents = map[string]string{
	"Patent":     "Intangible",
	"Market":     "Intangible",
	"Simulation": "Intangible",
}

var batch25Categories = map[string]string{
	"Patent":     "knowledge",
	"Market":     "commerce",
	"Simulation": "knowledge",
}

// batch25Aliases is every alias the batch introduces, mapped to its canonical
// type. None of these is already an exact field of an installed type.
var batch25Aliases = map[string]string{
	"patent filing":        "Patent",
	"patent application":   "Patent",
	"patent grant":         "Patent",
	"market segment":       "Market",
	"addressable market":   "Market",
	"target market":        "Market",
	"simulation run":       "Simulation",
	"simulation result":    "Simulation",
	"numerical simulation": "Simulation",
}

// documentationPageAlias closes the reuse hole #1798 names: a discovered
// DocumentationPage is a TechArticle with a different label, not a new root.
const (
	documentationPageAlias = "documentation page"
	documentationPageOwner = "TechArticle"
)

// TestBatch25TypesAndFacets holds every new type to the browse shape the UI
// reads, the same contract batch 24 applies to its rows.
func TestBatch25TypesAndFacets(t *testing.T) {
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
	for _, name := range batch25Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-25 type %s", name)

		require.Equal(t, batch25Parents[name], ty.Parent, "%s parent", name)
		require.True(t, names[ty.Parent], "type %s has unresolved parent %s", name, ty.Parent)

		require.Equal(t, batch25Categories[name], ty.Category, "%s category", name)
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

	require.Equal(t, map[string]int{"knowledge": 2, "commerce": 1}, facets,
		"batch-25 facet contribution")

	for facet, want := range map[string]int{"knowledge": 2, "commerce": 1} {
		got := List(cat, ListFilter{Category: facet, Limit: maxListLimit})
		count := 0
		for _, summary := range got.Types {
			if inBatch25(summary.Name) {
				count++
			}
		}
		require.Equal(t, want, count, "%s facet lost batch-25 types", facet)
	}
}

// TestBatch25AnchorsAtIntangible pins the anchor decision: each type is an
// abstract concept, so it sits under Intangible and inherits neither the
// CreativeWork edges (authored_by, content_location) nor the Organization or
// Product ones. A re-anchor would silently grant them.
func TestBatch25AnchorsAtIntangible(t *testing.T) {
	cat := loadCat(t)
	for _, name := range batch25Types {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, "Intangible", d.Type.Parent, "%s must stay Intangible-anchored", name)
		require.Equal(t, []string{"Intangible", "Thing"}, d.Ancestors, "ancestors of %s", name)

		require.False(t, hasPair(cat.Relationships, "authored_by", name, "Person"),
			"%s is Intangible-anchored and must not inherit authored_by", name)
		require.False(t, hasPair(cat.Relationships, "made_by", name, "Organization"),
			"%s is Intangible-anchored and must not inherit made_by", name)
	}
}

// TestBatch25AliasOwnership pins every alias the batch introduces, proves the
// YAML and the list above agree, and proves the batch took no word an installed
// type answers to.
func TestBatch25AliasOwnership(t *testing.T) {
	cat := loadCat(t)

	byName := make(map[string]Type, len(cat.Types))
	existing := make(map[string]string)
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
		if inBatch25(ty.Name) {
			continue
		}
		for _, alias := range ty.Labels {
			existing[alias] = ty.Name
		}
	}

	declared := make(map[string][]string)
	for alias, name := range batch25Aliases {
		declared[name] = append(declared[name], alias)
	}
	for _, name := range batch25Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-25 type %s", name)
		require.ElementsMatch(t, declared[name], ty.Labels,
			"%s ships aliases %v but the batch test declares %v", name, ty.Labels, declared[name])
	}

	for alias, name := range batch25Aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"batch-25 alias %q on %s is already owned by %s; migrate it instead",
			alias, name, owner)
	}

	for alias, want := range batch25Aliases {
		got := ResolveTypes(cat, alias, 3)
		require.NotEmpty(t, got, "no match for %q", alias)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s", alias, got[0].Name, want)
	}
}

// TestDocumentationPageResolvesToTechArticle is the reuse contract #1798 asks
// for: a discovered DocumentationPage is a TechArticle with a different label,
// not a new root. "Document" keeps resolving to the CreativeWork shape.
func TestDocumentationPageResolvesToTechArticle(t *testing.T) {
	cat := loadCat(t)

	require.False(t, hasType(cat.Types, "DocumentationPage"),
		"DocumentationPage must not be a root type; it is a TechArticle label")

	for _, query := range []string{"DocumentationPage", "documentation page", "documentation-page"} {
		got := ResolveTypes(cat, query, 3)
		require.NotEmpty(t, got, "no match for %q", query)
		require.Equal(t, documentationPageOwner, got[0].Name,
			"query %q resolved to %s, want %s", query, got[0].Name, documentationPageOwner)
	}

	got := ResolveTypes(cat, "Document", 3)
	require.NotEmpty(t, got)
	require.Equal(t, "CreativeWork", got[0].Name,
		"the Document shape must resolve to CreativeWork")

	owner, ok := Detail(cat, documentationPageOwner)
	require.True(t, ok)
	require.Contains(t, owner.Type.Labels, documentationPageAlias)

	report, ok := Detail(cat, "Report")
	require.True(t, ok)
	require.NotContains(t, report.Type.Labels, documentationPageAlias,
		"the alias belongs to TechArticle, not Report")
}

// TestBatch25Relationships pins the five edges the batch declares and the
// generality of their endpoints: each is declared on the most general type, so
// ancestry expansion must reach the leaves a discovery run proposes.
func TestBatch25Relationships(t *testing.T) {
	cat := loadCat(t)
	for _, pair := range []struct{ name, source, target string }{
		// produces: Organization / System -> Product. Vehicle, Component and
		// EnergyCarrier are Product descendants, so one declaration covers them.
		{"produces", "Organization", "Product"},
		{"produces", "Corporation", "Vehicle"},
		{"produces", "System", "EnergyCarrier"},
		// variant_of: Product -> Product.
		{"variant_of", "Product", "Product"},
		{"variant_of", "Vehicle", "Component"},
		// uses_technology: Project / Organization / System -> Technology.
		{"uses_technology", "Project", "Technology"},
		{"uses_technology", "Organization", "Technology"},
		{"uses_technology", "System", "Technology"},
		// has_project: Organization -> Project. ResearchProject is a Project
		// descendant, so it is covered without its own declaration.
		{"has_project", "Corporation", "ResearchProject"},
		// funded_by: Project -> Grant / FundingRound.
		{"funded_by", "Project", "Grant"},
		{"funded_by", "ResearchProject", "FundingRound"},
	} {
		require.True(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"missing relationship %s %s -> %s", pair.name, pair.source, pair.target)
	}

	// The endpoint choice is deliberate: each edge names the branch a discovery
	// run proposes, so a type outside that branch has no pair.
	for _, pair := range []struct{ name, source, target string }{
		{"produces", "Person", "Product"},
		{"uses_technology", "Person", "Technology"},
		{"has_project", "Person", "Project"},
		{"funded_by", "Corporation", "Grant"},
	} {
		require.False(t, hasPair(cat.Relationships, pair.name, pair.source, pair.target),
			"%s must not be declared for %s -> %s", pair.name, pair.source, pair.target)
	}

	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}

// TestBatch25NoCredentialProperties carries the catalogue-wide exposure guard
// over this batch's rows, using batch 21's tokenizer and code-field allowlist.
func TestBatch25NoCredentialProperties(t *testing.T) {
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}

	words := make(map[string]bool, len(batch21CredentialWords))
	for _, word := range batch21CredentialWords {
		words[word] = true
	}

	const why = "a catalogue property is an extraction target, so it becomes " +
		"searchable, embedded and prompt-visible, and the platform has no " +
		"sensitive-field mechanism to exclude it"

	for _, name := range batch25Types {
		ty, ok := byName[name]
		require.True(t, ok, "missing batch-25 type %s", name)
		for property := range ty.Properties {
			if batch21NonCredentialCodeFields[property] {
				continue
			}
			for _, token := range batch21PropertyTokens(property) {
				require.False(t, words[token],
					"%s declares credential-shaped property %q (word %q): %s",
					name, property, token, why)
			}
		}
	}
}

// TestBatch25ShadowedExactFieldsUnchanged proves no row in this batch needed a
// shadowed-field exception. The allowlist is guarded catalogue-wide by
// TestEveryCatalogExactFieldResolvesToItsOwner; the length pin here is the
// ratchet (remove, never add) against the ten entries #1398 measured.
func TestBatch25ShadowedExactFieldsUnchanged(t *testing.T) {
	require.Len(t, shadowedExactFields, 10,
		"batch 25 adds no shadowed field; a row that needs one is held back, not allowlisted")
}

// TestBatch25BudgetBound is the closing budget check: the whole catalogue after
// this batch must still fit maxAncestryPairs.
func TestBatch25BudgetBound(t *testing.T) {
	cat := loadCat(t)
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
}

func inBatch25(name string) bool {
	for _, n := range batch25Types {
		if n == name {
			return true
		}
	}
	return false
}
