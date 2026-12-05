package sources

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReviewGateAncestryInvalidated pins the base binding of an ancestry-only
// approval. The approval was verified against one exact base tip; any other tip
// (a retarget, or a force-push that rewrote the base) makes it stale and the
// required check must be republished red instead of green.
func TestReviewGateAncestryInvalidated(t *testing.T) {
	base := strings.Repeat("b", 40)
	other := strings.Repeat("c", 40)
	gate := &ReviewGate{Status: ReviewGateAncestryOnly, AncestryBaseSHA: base, AncestryHeadTreeSHA: "tree-dev"}

	require.False(t, reviewGateAncestryInvalidated(nil, base), "no gate means no ancestry approval")
	require.False(t, reviewGateAncestryInvalidated(gate, base),
		"the approval still holds while the base tip is the verified one")
	require.False(t, reviewGateAncestryInvalidated(gate, strings.ToUpper(base)),
		"a commit SHA comparison is case-insensitive")
	require.True(t, reviewGateAncestryInvalidated(gate, other),
		"a retargeted base invalidates the approval")
	require.True(t, reviewGateAncestryInvalidated(gate, ""),
		"an unknown base cannot re-confirm the approval")

	// A gate reopened by Ensure keeps the sentinel reason, so a later webhook
	// replay still recognises the invalidated approval.
	reopened := &ReviewGate{
		Status:          ReviewGatePending,
		StatusReason:    reviewGateAncestryInvalidatedPrefix + "base moved",
		AncestryBaseSHA: base,
	}
	require.True(t, reviewGateAncestryInvalidated(reopened, other))
	require.True(t, reviewGateAncestryInvalidated(reopened, base),
		"the sentinel records that the approval was invalidated, not re-validated")

	require.False(t, reviewGateAncestryInvalidated(&ReviewGate{Status: ReviewGatePending}, base),
		"an ordinary pending gate is not an invalidated ancestry approval")
	require.False(t, reviewGateAncestryInvalidated(&ReviewGate{Status: ReviewGateApproved, AncestryBaseSHA: base}, other),
		"an approved gate is judged by its verdicts, not ancestry evidence")

	// A legacy ancestry row with no evidence fails closed: it cannot be shown to
	// match any base.
	require.True(t, reviewGateAncestryInvalidated(&ReviewGate{Status: ReviewGateAncestryOnly}, base))
}

// TestReviewGateBaseSHA pins how Ensure reads the live base tip: only a real
// string from the provider properties is used, trimmed.
func TestReviewGateBaseSHA(t *testing.T) {
	require.Empty(t, reviewGateBaseSHA(nil))
	require.Empty(t, reviewGateBaseSHA(map[string]any{"base_sha": 42}))
	require.Equal(t, "abc", reviewGateBaseSHA(map[string]any{"base_sha": "  abc  "}))
}

// TestReviewSubjectNumber pins the pull request number parsed from a canonical
// review subject ref, the identity a push delivery has to reconstruct to
// materialize review lanes for an invalidated ancestry-only head (#1929).
func TestReviewSubjectNumber(t *testing.T) {
	require.Equal(t, 7, reviewSubjectNumber("owner/repo#7"))
	require.Equal(t, 1234, reviewSubjectNumber("owner/repo.v2#1234"))
	require.Zero(t, reviewSubjectNumber("owner/repo"))
	require.Zero(t, reviewSubjectNumber("owner/repo#"))
	require.Zero(t, reviewSubjectNumber("owner/repo#nope"))
	require.Zero(t, reviewSubjectNumber("owner/repo#0"))
	require.Zero(t, reviewSubjectNumber(""))
}
