package sources

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

// A provider pack may only redeclare an inherited catalogue property with the
// same type: every project type sits under the catalogue root, and the type-tree
// validator refuses a pack whose declaration disagrees with the root's.
//
// That refusal is not local to the pack. `ensureIssuePRLink` installs this pack
// on every pull_request delivery *before* dispatch, so a single mismatch stops
// the whole GitHub App pipeline: no review run, no `reviewed` check, and nothing
// can merge. This is exactly what a `GitHubIssue.url` declared as `string`
// against the root's `url` declared as `url` did in production on 2026-11-29.
func TestGitHubAppObjectTypesAgreeWithTheCatalogRoot(t *testing.T) {
	cat, err := catalog.Load()
	require.NoError(t, err)

	var root *catalog.Type
	for i := range cat.Types {
		if cat.Types[i].Name == catalog.RootTypeName {
			root = &cat.Types[i]
			break
		}
	}
	require.NotNil(t, root, "the shipped catalogue must declare the root type %q", catalog.RootTypeName)

	pack := (&githubAppProvider{}).ObjectTypes()
	for _, def := range pack.ObjectTypes {
		for name, decl := range def.Properties {
			inherited, ok := root.Properties[name]
			if !ok {
				continue
			}
			require.Equal(t,
				propertyTypeName(inherited), propertyTypeName(decl),
				"%s redeclares inherited property %q with a different type", def.Name, name,
			)
		}
	}
}

// propertyTypeName reads the "type" of a property schema declaration.
func propertyTypeName(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	t, _ := m["type"].(string)
	return t
}
