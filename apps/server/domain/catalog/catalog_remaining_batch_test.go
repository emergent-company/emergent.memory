package catalog

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaicon"
)

// Shared assertions for the remaining schema.org catalog batches (28-34).
// Each batch file carries its own data tables and calls these helpers so the
// per-batch contract stays explicit without duplicating the boilerplate.

func assertBatchUpstream(t *testing.T, types []string, parents map[string]string,
	schemaParents map[string][]string, flattened map[string][]string,
	deviations map[string]string) {
	t.Helper()
	cat := loadCat(t)
	require.Len(t, types, len(parents), "types and parent table disagree")
	require.Len(t, types, len(schemaParents), "types and schema parent table disagree")

	installed := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		installed[ty.Name] = true
	}

	for _, name := range types {
		upstream := schemaParents[name]
		require.NotEmpty(t, upstream, "%s has no recorded schema.org parent", name)
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)

		if deviation, ok := deviations[name]; ok {
			require.Equal(t, parents[name], d.Type.Parent,
				"%s must anchor at its documented deviation parent", name)
			require.Contains(t, upstream, deviation,
				"%s deviation must name one of its schema.org parents", name)
			require.Len(t, upstream, 1, "%s is not a multi-parent deviation", name)
			continue
		}

		require.Equal(t, parents[name], d.Type.Parent, "%s parent", name)
		anchored := false
		for _, parent := range upstream {
			if parent == d.Type.Parent {
				anchored = true
				continue
			}
			require.Containsf(t, flattened[name], parent,
				"%s drops upstream parent %s without declaring it", name, parent)
		}
		require.Truef(t, anchored,
			"%s is anchored at %s, which is not one of its upstream parents %v",
			name, d.Type.Parent, upstream)
		if len(upstream) > 1 {
			require.NotEmpty(t, flattened[name], "%s is multi-parent but records no flattened parent", name)
		}
	}

	for name, dropped := range flattened {
		require.Contains(t, parents, name, "flattened table names unknown type %s", name)
		for _, parent := range dropped {
			require.Contains(t, schemaParents[name], parent,
				"%s records flattened parent %s which is not in its schema.org parent set", name, parent)
		}
	}
	for name, deviation := range deviations {
		require.Contains(t, schemaParents[name], deviation,
			"%s records deviation %s which is not in its schema.org parent set", name, deviation)
	}
}

func assertBatchTypesAndFacets(t *testing.T, types []string, parents map[string]string,
	categories map[string]string, wantFacets map[string]int) {
	t.Helper()
	cat := loadCat(t)

	names := make(map[string]bool, len(cat.Types))
	lowerNames := make(map[string]bool, len(cat.Types))
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		names[ty.Name] = true
		lowerNames[strings.ToLower(ty.Name)] = true
		byName[ty.Name] = ty
	}

	gotFacets := map[string]int{}
	inBatch := make(map[string]bool, len(types))
	for _, name := range types {
		inBatch[name] = true
		ty, ok := byName[name]
		require.True(t, ok, "missing catalog type %s", name)

		require.Equal(t, parents[name], ty.Parent, "%s parent", name)
		require.True(t, names[ty.Parent], "type %s has unresolved parent %s", name, ty.Parent)
		require.Equal(t, categories[name], ty.Category, "%s category", name)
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

		gotFacets[ty.Category]++
	}

	require.Equal(t, wantFacets, gotFacets, "batch facet contribution")
	for category, want := range wantFacets {
		got := List(cat, ListFilter{Category: category, Limit: maxListLimit})
		count := 0
		for _, summary := range got.Types {
			if inBatch[summary.Name] {
				count++
			}
		}
		require.Equal(t, want, count, "%s facet lost batch types", category)
	}
}

func assertBatchProjections(t *testing.T, want map[string][]string) {
	t.Helper()
	cat := loadCat(t)
	for name, ancestors := range want {
		d, ok := Detail(cat, name)
		require.True(t, ok, "detail of %s", name)
		require.Equal(t, ancestors, d.Ancestors, "ancestors of %s", name)
	}
}

func assertBatchIconsAndPalette(t *testing.T, types []string) {
	t.Helper()
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	for _, name := range types {
		ty, ok := byName[name]
		require.True(t, ok, "missing catalog type %s", name)
		icon, ok := ty.UI["icon"].(string)
		require.True(t, ok, "%s has no ui.icon", name)
		require.True(t, schemaicon.IsRenderable(icon),
			"%s ships unrenderable icon %q", name, icon)
		color, ok := ty.UI["color"].(string)
		require.True(t, ok, "%s has no ui.color", name)
		require.True(t, IsTypePaletteColor(color),
			"%s ships colour %q outside TypePalette", name, color)
	}
}

func assertBatchAliases(t *testing.T, types []string, aliases map[string]string) {
	t.Helper()
	cat := loadCat(t)

	inBatch := make(map[string]bool, len(types))
	for _, name := range types {
		inBatch[name] = true
	}

	byName := make(map[string]Type, len(cat.Types))
	existing := make(map[string]string)
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
		if inBatch[ty.Name] {
			continue
		}
		existing[strings.ToLower(ty.Name)] = ty.Name
		existing[strings.ToLower(ty.Label)] = ty.Name
		for _, alias := range ty.Labels {
			existing[strings.ToLower(alias)] = ty.Name
		}
	}

	declared := make(map[string][]string)
	for alias, name := range aliases {
		declared[name] = append(declared[name], alias)
	}
	for _, name := range types {
		ty, ok := byName[name]
		require.True(t, ok, "missing catalog type %s", name)
		require.ElementsMatch(t, declared[name], ty.Labels,
			"%s ships aliases %v but the test declares %v", name, ty.Labels, declared[name])
	}

	for alias, name := range aliases {
		owner, taken := existing[alias]
		require.False(t, taken,
			"alias %q on %s is already owned by %s; migrate it instead", alias, name, owner)
	}
	for alias, want := range aliases {
		got := ResolveTypes(cat, alias, 3)
		require.NotEmpty(t, got, "no match for %q", alias)
		require.Equal(t, want, got[0].Name,
			"query %q resolved to %s, want %s", alias, got[0].Name, want)
	}
}

func assertAliasMigrated(t *testing.T, oldOwner string, oldLabels []string,
	newOwner string, words ...string) {
	t.Helper()
	cat := loadCat(t)
	var old Type
	found := false
	for _, ty := range cat.Types {
		if ty.Name == oldOwner {
			old = ty
			found = true
			break
		}
	}
	require.True(t, found, "missing old alias owner %s", oldOwner)
	require.ElementsMatch(t, oldLabels, old.Labels,
		"%s labels did not match the remaining generic words", oldOwner)
	for _, word := range words {
		require.NotContains(t, old.Labels, word,
			"%s still declares migrated word %q", oldOwner, word)
		got := ResolveTypes(cat, word, 3)
		require.NotEmpty(t, got, "no match for %q", word)
		require.Equal(t, newOwner, got[0].Name,
			"query %q resolved to %s, want %s", word, got[0].Name, newOwner)
	}
}

func assertNoNewRelationshipForBatch(t *testing.T, types []string, expanding map[string]bool) {
	t.Helper()
	cat := loadCat(t)
	inBatch := make(map[string]bool, len(types))
	for _, name := range types {
		inBatch[name] = true
	}
	for _, r := range cat.Relationships {
		if !inBatch[r.SourceType] && !inBatch[r.TargetType] {
			continue
		}
		require.Truef(t, expanding[r.Name],
			"%s hits %s -> %s; this batch declares no new relationship",
			r.Name, r.SourceType, r.TargetType)
	}
}

func assertHasRelationshipPair(t *testing.T, name, source, target string) {
	t.Helper()
	cat := loadCat(t)
	require.True(t, hasPair(cat.Relationships, name, source, target),
		"missing relationship %s %s -> %s", name, source, target)
}

func assertBatchPairBudget(t *testing.T, minDeduped, minPreDedup int) {
	t.Helper()
	cat := loadCat(t)
	preDedup := batch26PreDedupPairs(t)
	require.GreaterOrEqual(t, len(cat.Relationships), minDeduped,
		"the catalogue lost ancestry pairs this batch shipped")
	require.GreaterOrEqual(t, preDedup, minPreDedup,
		"the catalogue lost pre-dedup pairs this batch shipped")
	require.Less(t, preDedup, maxAncestryPairs,
		"pre-dedup expansion must stay under the 150,000-pair ancestry budget")
	require.Less(t, len(cat.Relationships), maxAncestryPairs)
	t.Logf("catalog total pairs: %d deduped, %d pre-dedup", len(cat.Relationships), preDedup)
}

func assertBatchNoCredentialProperties(t *testing.T, types []string) {
	t.Helper()
	cat := loadCat(t)
	byName := make(map[string]Type, len(cat.Types))
	for _, ty := range cat.Types {
		byName[ty.Name] = ty
	}
	words := make(map[string]bool, len(batch21CredentialWords))
	for _, word := range batch21CredentialWords {
		words[word] = true
	}
	for _, name := range types {
		ty, ok := byName[name]
		require.True(t, ok, "missing catalog type %s", name)
		for property := range ty.Properties {
			if batch21NonCredentialCodeFields[property] {
				continue
			}
			for _, token := range batch21PropertyTokens(property) {
				require.False(t, words[token],
					"%s declares credential-shaped property %q (word %q): a catalogue property is an extraction target, so it becomes searchable, embedded and prompt-visible; the platform has no sensitive-field mechanism to exclude it",
					name, property, token)
			}
		}
	}
}

func assertBatchShadowedExactFieldsUnchanged(t *testing.T) {
	t.Helper()
	require.Len(t, shadowedExactFields, 10,
		"this batch resolves aliases by migration, not by growing shadowedExactFields")
}
