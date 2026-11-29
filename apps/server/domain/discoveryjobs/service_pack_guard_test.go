package discoveryjobs

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestRequireDraftPack pins #1386's fourth invariant: extend and enrich may only
// rewrite a pack that is still under review. An applied pack (pending_review =
// false) records what was installed, and the discovery refresh proves it still
// owns a materialised type by comparing the live row against these declarations,
// so rewriting them in place would permanently strand every row the pack
// materialised.
func TestRequireDraftPack(t *testing.T) {
	draft := &MemorySchema{ID: uuid.New(), PendingReview: true}
	require.NoError(t, requireDraftPack(draft, "extend"), "a pack under review may be extended")
	require.NoError(t, requireDraftPack(draft, "enrich"), "a pack under review may be enriched")

	applied := &MemorySchema{ID: uuid.New(), PendingReview: false}
	for _, mode := range []string{"extend", "enrich"} {
		err := requireDraftPack(applied, mode)
		require.Error(t, err, "%s must refuse an applied pack", mode)
		require.Contains(t, err.Error(), "pending_review=false")
		require.Contains(t, err.Error(), mode+"ed in place")
		require.Contains(t, err.Error(), applied.ID.String(), "the refusal must name the pack")
	}
}
