package catalog

import (
	"encoding/json"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

// Load serves every caller the same *Catalog. The dataset is static embedded
// data, so parsing it and expanding its ancestry is a per-process cost: a
// shipped-only re-parse on every request path is what this pins against.
func TestLoadIsMemoized(t *testing.T) {
	first, err := Load()
	require.NoError(t, err)
	require.NotEmpty(t, first.Types)

	second, err := Load()
	require.NoError(t, err)
	require.Same(t, first, second, "Load must return the memoized catalog, not a fresh parse")
}

// TestLoadMemoizedUnderConcurrency exercises the sync.OnceValues path the way
// request handlers do: many callers racing the first load. Every one must get
// the same catalog and no error, and under -race this also catches an
// unsynchronized lazy read.
func TestLoadMemoizedUnderConcurrency(t *testing.T) {
	const callers = 32
	results := make([]*Catalog, callers)
	errs := make([]error, callers)

	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = Load()
		}(i)
	}
	wg.Wait()

	for i := 0; i < callers; i++ {
		require.NoError(t, errs[i])
		require.Same(t, results[0], results[i], "concurrent Load callers must share one catalog")
	}
}

// TestProjectAndDetailLeaveCatalogUntouched holds the other half of the
// memoization contract: the shared *Catalog is read-only. Project and Detail are
// the request-path readers; if either wrote to it, one caller's request would
// corrupt every other caller's view.
func TestProjectAndDetailLeaveCatalogUntouched(t *testing.T) {
	cat, err := Load()
	require.NoError(t, err)
	before := snapshotCatalog(t, cat)

	_ = Project(cat, []string{"Movie", "Person", "Organization"})
	_, ok := Detail(cat, "Movie")
	require.True(t, ok, "Movie must be in the shipped catalog")

	require.Equal(t, before, snapshotCatalog(t, cat), "Project and Detail must not write to the shared catalog")

	again, err := Load()
	require.NoError(t, err)
	require.Same(t, cat, again)
}

// TestLoadFromFixtureIsNotMemoized keeps the memoization scoped to Load(): load()
// is what fixture tests call with their own fs.FS, and two calls must not share
// state.
func TestLoadFromFixtureIsNotMemoized(t *testing.T) {
	fsys := fstest.MapFS{
		"data/x.yaml": &fstest.MapFile{Data: []byte(`
name: x
version: 1.0.0
objectTypeSchemas:
  - name: ` + RootTypeName + `
    label: Thing
`)},
	}

	first, err := load(fsys, "data")
	require.NoError(t, err)
	second, err := load(fsys, "data")
	require.NoError(t, err)
	require.NotSame(t, first, second, "load must keep parsing the fs.FS it is given")
}

func snapshotCatalog(t *testing.T, cat *Catalog) string {
	t.Helper()
	b, err := json.Marshal(cat)
	require.NoError(t, err)
	return string(b)
}
