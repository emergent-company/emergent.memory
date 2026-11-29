package catalog

import (
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

// loadFixtureDir loads one fixture directory the way Load loads the shipped
// dataset: load() reads it, then validateRoot() asserts the tree's anchor. The
// fixtures live under testdata/<case>/data/*.yaml so a filename collision (the
// duplicate-name case) and a split across files (the good case) are exercised
// with the real directory reader rather than an in-memory map.
func loadFixtureDir(t *testing.T, name string) (*Catalog, error) {
	t.Helper()
	cat, err := load(os.DirFS("testdata/"+name), "data")
	if err != nil {
		return nil, err
	}
	if err := cat.validateRoot(); err != nil {
		return nil, err
	}
	return cat, nil
}

// TestLoadValidatesTheTree covers task 4.1's structural rules through the same
// entry point fixtures and the shipped data use: a good dataset loads, and each
// malformed one is refused with the offending names in the message — not merely
// "an error occurred", because the value of the check is the diagnosis.
func TestLoadValidatesTheTree(t *testing.T) {
	tests := []struct {
		name string
		// want is every fragment the message must carry. The rule each fixture
		// proves is the first entry.
		want []string
	}{
		{name: "good"},
		{
			name: "dangling-parent",
			want: []string{"not defined in the catalog", `type "Movie"`, `parent "CreativeWork"`},
		},
		{
			name: "second-root",
			want: []string{"2 parentless types (Entity, Thing)", `exactly one root, "Thing"`},
		},
		{
			name: "cycle",
			want: []string{"contains a cycle", "CreativeWork -> Movie -> CreativeWork"},
		},
		{
			name: "duplicate-name",
			want: []string{`duplicate type "Person"`, "a-people.yaml and b-people.yaml"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cat, err := loadFixtureDir(t, tt.name)
			if len(tt.want) == 0 {
				require.NoError(t, err)
				require.NotEmpty(t, cat.Types)
				return
			}
			require.Error(t, err)
			t.Logf("refused: %v", err)
			for _, fragment := range tt.want {
				require.Contains(t, err.Error(), fragment)
			}
		})
	}
}

// TestLoadRefusesADuplicateWithinOneFile covers the same rule when both
// definitions arrive in a single file: there is no second filename to name, so
// the message says which file holds the pair rather than printing it twice.
func TestLoadRefusesADuplicateWithinOneFile(t *testing.T) {
	fsys := fstest.MapFS{"data/people.yaml": &fstest.MapFile{Data: []byte(`
name: fixture
objectTypeSchemas:
  - name: Thing
  - name: Person
    parent: Thing
  - name: Person
    parent: Thing
`)}}
	_, err := load(fsys, "data")
	require.Error(t, err)
	require.Contains(t, err.Error(), `duplicate type "Person" appears twice in people.yaml`)
}

// TestTreeWalkIsBoundedOnACycle keeps the defence inside descendants() honest.
// load() now refuses a cyclic dataset before ancestry expansion, so the walk
// cannot receive one through the public path; it still guards itself, and this
// pins that a cycle in hand-built types terminates instead of looping.
func TestTreeWalkIsBoundedOnACycle(t *testing.T) {
	types := []Type{
		{Name: "A", Parent: "B"},
		{Name: "B", Parent: "A"},
	}
	got := descendants(types)
	require.Len(t, got, 2, "a cycle must terminate, not expand past its members")
	require.LessOrEqual(t, len(got["A"]), len(types))
	require.LessOrEqual(t, len(got["B"]), len(types))
}

// TestShippedCatalogPassesTheTreeGate is the guard against a rule the real
// dataset cannot satisfy: the embedded catalogue must still load, and its tree
// must be structurally sound on its own terms (the check that would have refused
// a dangling parent or a duplicate shipped type).
func TestShippedCatalogPassesTheTreeGate(t *testing.T) {
	cat, err := Load()
	require.NoError(t, err)
	require.NotEmpty(t, cat.Types)

	seen := make(map[string]bool, len(cat.Types))
	for _, ty := range cat.Types {
		require.False(t, seen[ty.Name], "shipped catalogue declares %q twice", ty.Name)
		seen[ty.Name] = true
	}
	// Load ran validateTree, so this is a re-statement for the reader: names are
	// unique and every parent named above resolves.
	for _, ty := range cat.Types {
		if strings.TrimSpace(ty.Parent) == "" {
			continue
		}
		require.True(t, seen[ty.Parent], "shipped type %q has unresolved parent %q", ty.Name, ty.Parent)
	}
}
