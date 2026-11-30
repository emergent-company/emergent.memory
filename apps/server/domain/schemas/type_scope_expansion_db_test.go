package schemas_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

// registryObjectSchema is the minimal registry-shaped definition a seeded tree
// row needs: the expansion read (loadTypeTreeShape) takes only the name and
// parent columns, never json_schema.
const registryObjectSchema = `{"type":"object","properties":{}}`

// seedExpansionTree writes the tree the expansion tests resolve:
//
//	CreativeWork -> Thing
//	Movie        -> CreativeWork
//	Novel        -> CreativeWork
//	Person       -> Thing
//	Organization -> Thing
func seedExpansionTree(t *testing.T, ctx context.Context, db bun.IDB, projectID string) {
	t.Helper()
	for _, row := range []struct {
		name   string
		parent string
	}{
		{"Thing", ""},
		{"CreativeWork", "Thing"},
		{"Movie", "CreativeWork"},
		{"Novel", "CreativeWork"},
		{"Person", "Thing"},
		{"Organization", "Thing"},
	} {
		seedRegistryRow(t, ctx, db, projectID, row.name, "custom", registryObjectSchema, row.parent)
	}
}

// TestExpandObjectTypeScopeLoadsTheLiveTree proves the repository method reads
// the project's live registry rows and applies the expansion rules to them —
// the pure rules are pinned in type_scope_expansion_test.go, this pins that the
// database read feeds them.
func TestExpandObjectTypeScopeLoadsTheLiveTree(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	seedExpansionTree(t, ctx, db, projectID)

	cases := []struct {
		name string
		in   []string
		want []string
	}{
		{name: "parent gains its descendants", in: []string{"CreativeWork"}, want: []string{"CreativeWork", "Movie", "Novel"}},
		{name: "sibling excluded", in: []string{"Person"}, want: []string{"Person"}},
		{name: "ancestor not implied", in: []string{"Movie"}, want: []string{"Movie"}},
		{name: "unknown kept verbatim", in: []string{"Widget"}, want: []string{"Widget"}},
		{name: "case-insensitive match uses the live spelling", in: []string{"creativework"}, want: []string{"CreativeWork", "Movie", "Novel"}},
		{name: "empty stays empty", in: nil, want: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := repo.ExpandObjectTypeScope(ctx, projectID, tc.in)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestExpandObjectTypeScopeIsReDerivedPerCall pins the per-run derivation: a
// child installed after a run started is allowed by the next derivation, with no
// cached scope keyed on the definition.
func TestExpandObjectTypeScopeIsReDerivedPerCall(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	seedExpansionTree(t, ctx, db, projectID)

	before, err := repo.ExpandObjectTypeScope(ctx, projectID, []string{"CreativeWork"})
	require.NoError(t, err)
	require.Equal(t, []string{"CreativeWork", "Movie", "Novel"}, before)

	seedRegistryRow(t, ctx, db, projectID, "Short", "custom", registryObjectSchema, "Movie")

	after, err := repo.ExpandObjectTypeScope(ctx, projectID, []string{"CreativeWork"})
	require.NoError(t, err)
	require.Equal(t, []string{"CreativeWork", "Movie", "Novel", "Short"}, after,
		"a child added after the first derivation must be allowed by the next one")
}

// TestExpandObjectTypeScopeDoesNotFoldCaseVariantOfRoot pins the case rule
// against the live registry: a name differing from the reserved root only by
// letter case is never resolved to the root. With the root materialized it stays
// verbatim (unknown, denied); with a live project type spelled exactly that way
// it resolves to that type and its descendants only.
func TestExpandObjectTypeScopeDoesNotFoldCaseVariantOfRoot(t *testing.T) {
	t.Run("materialized root only", func(t *testing.T) {
		ctx, repo, db, projectID := setupTypeRegistryTest(t)
		seedExpansionTree(t, ctx, db, projectID) // materializes "Thing"
		for _, name := range []string{"thing", "THING"} {
			got, err := repo.ExpandObjectTypeScope(ctx, projectID, []string{name})
			require.NoError(t, err)
			require.Equal(t, []string{name}, got,
				"a case variant must stay verbatim, never resolve to the root's tree")
		}
	})

	t.Run("live project type", func(t *testing.T) {
		ctx, repo, db, projectID := setupTypeRegistryTest(t)
		seedRegistryRow(t, ctx, db, projectID, "thing", "custom", registryObjectSchema, "")
		seedRegistryRow(t, ctx, db, projectID, "thingChild", "custom", registryObjectSchema, "thing")
		seedRegistryRow(t, ctx, db, projectID, "Other", "custom", registryObjectSchema, "")

		got, err := repo.ExpandObjectTypeScope(ctx, projectID, []string{"thing"})
		require.NoError(t, err)
		require.Equal(t, []string{"thing", "thingChild"}, got,
			"a case variant must resolve to the project type with that exact spelling and its descendants only")
	})
}

// TestExpandObjectTypeScopeRetiredRowsAreNotDescendants pins that expansion reads
// the same live rows the rest of the tree code does: a superseded row is not a
// type, so it must not be added to a scope.
func TestExpandObjectTypeScopeRetiredRowsAreNotDescendants(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)
	seedExpansionTree(t, ctx, db, projectID)
	seedRegistryRow(t, ctx, db, projectID, "RetiredChild", "custom", registryObjectSchema, "CreativeWork")

	_, err := db.ExecContext(ctx, `
		UPDATE kb.project_object_schema_registry
		SET superseded_at = now()
		WHERE project_id = ? AND type_name = 'RetiredChild'
	`, projectID)
	require.NoError(t, err)

	got, err := repo.ExpandObjectTypeScope(ctx, projectID, []string{"CreativeWork"})
	require.NoError(t, err)
	require.Equal(t, []string{"CreativeWork", "Movie", "Novel"}, got)
}
