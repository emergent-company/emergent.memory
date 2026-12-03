package catalog

import (
	"fmt"
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

const (
	// organizationTailSize is the number of Organization classes the import plan
	// has left (#1849). Organization already has 53 installed descendants, which
	// is what makes the tail expensive: parent_organization alone expands to
	// (53+103)^2 - 53^2 = 21,527 pairs before the other fifteen declarations
	// that name Organization add anything.
	organizationTailSize = 103
	// organizationTailProjectedPairs is the issue's projection for the whole
	// tail: ~72,700 pairs, taking the pre-dedup tip from 47,686 to ~120,400.
	organizationTailProjectedPairs = 72_700
	// organizationTailProjectedTip is the shipped pre-dedup tip plus that
	// projection. The cap must admit it with margin.
	organizationTailProjectedTip = 47_686 + organizationTailProjectedPairs
)

// shippedWithOrganizationTail copies the shipped dataset and appends 103
// synthetic direct Organization descendants. The class names are stand-ins, not
// the import list: what the tail costs is its shape -- 103 more leaves under a
// type sixteen declarations name -- so the fixture reproduces the pair growth
// without baking an unimported vocabulary into the repo. The fixtures are loaded
// through loadWithLimit(), which never touches the memoized shipped catalog.
func shippedWithOrganizationTail(tb testing.TB) fstest.MapFS {
	tb.Helper()

	entries, err := fs.ReadDir(dataFS, "data")
	require.NoError(tb, err)
	fsys := make(fstest.MapFS, len(entries)+1)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".yaml") {
			continue
		}
		raw, err := fs.ReadFile(dataFS, "data/"+entry.Name())
		require.NoError(tb, err)
		fsys["data/"+entry.Name()] = &fstest.MapFile{Data: raw}
	}

	var tail strings.Builder
	tail.WriteString("name: schemaorg\nversion: 1.16.0\nobjectTypeSchemas:\n")
	for i := 0; i < organizationTailSize; i++ {
		fmt.Fprintf(&tail,
			"  - name: OrganizationTail%03d\n    label: Organization tail %d\n    parent: Organization\n    category: organization\n",
			i, i)
	}
	fsys["data/zz-organization-tail.yaml"] = &fstest.MapFile{Data: []byte(tail.String())}
	return fsys
}

// TestMaxAncestryPairsAdmitsTheOrganizationTail is the check #1849 asks for: the
// projected tail tip is loadable under the shipped cap, and would have been
// refused by the cap it replaced. The refusal is asserted against an explicit
// 50,000 budget rather than the constant, so the test keeps describing the
// original defect if the constant moves again.
func TestMaxAncestryPairsAdmitsTheOrganizationTail(t *testing.T) {
	fsys := shippedWithOrganizationTail(t)

	base, err := load(dataFS, "data")
	require.NoError(t, err)

	_, err = loadWithLimit(fsys, "data", 50_000)
	require.Error(t, err, "the Organization tail's projected tip must not fit the pre-#1849 cap")
	require.Contains(t, err.Error(), "safe pair limit")

	tail, err := load(fsys, "data")
	require.NoError(t, err, "the Organization tail's projected tip must load under maxAncestryPairs")
	require.Len(t, tail.Types, len(base.Types)+organizationTailSize)

	// The deduped tip is the pre-dedup expansion minus collisions; it still has
	// to be past the old cap for the refusal above to mean anything, and under
	// the new one for the load to have succeeded.
	require.Greater(t, len(tail.Relationships), 50_000,
		"the tail fixture must exercise the pair space beyond the old cap")
	require.Less(t, len(tail.Relationships), maxAncestryPairs)
	t.Logf("shipped tip: %d types, %d deduped pairs; organization tail fixture: %d types, %d deduped pairs",
		len(base.Types), len(base.Relationships), len(tail.Types), len(tail.Relationships))
}

// TestMaxAncestryPairsSizedForTheOrganizationTail pins the headroom the cap
// leaves for the projection, so a later shrink of the constant cannot quietly
// re-block the tail. It is a floor plus a sanity ceiling, not an equality: the
// cap may move with a new measurement, but not back under the projection.
func TestMaxAncestryPairsSizedForTheOrganizationTail(t *testing.T) {
	require.GreaterOrEqual(t, maxAncestryPairs, organizationTailProjectedTip+organizationTailProjectedTip/5,
		"maxAncestryPairs must leave at least 20%% headroom over the Organization tail's projected tip (%d pairs)", organizationTailProjectedTip)
	require.LessOrEqual(t, maxAncestryPairs, 250_000,
		"a cap this far above the measurement stops being a runaway bound; record the measurement before raising it")
}

// BenchmarkLoadShippedTip measures the per-process cost Load() pays once since it
// was memoized (#1850).
func BenchmarkLoadShippedTip(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := load(dataFS, "data"); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkLoadOrganizationTail measures that cost at the Organization tail's
// projected tip -- the number recorded next to maxAncestryPairs.
func BenchmarkLoadOrganizationTail(b *testing.B) {
	fsys := shippedWithOrganizationTail(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := load(fsys, "data"); err != nil {
			b.Fatal(err)
		}
	}
}
