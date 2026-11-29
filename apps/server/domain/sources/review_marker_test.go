package sources

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// The merge guard reads exactly two lines out of a pull request comment
// (scripts/lib/review-marker.sh in the infra repo, and the product copy in
// .github/workflows/merge-guard.yml): a `Reviewed-SHA: <40 hex>` line and a
// `Verdict: <WORD>` line. It also scans the remaining lines for a contradicting
// verdict, which is why the marker must carry nothing else.
//
// Before this rule the comment repeated the whole review body, so every review
// appeared twice in the conversation. That is the regression this test pins.
func TestReviewMarkerIsHeaderOnly(t *testing.T) {
	head := strings.Repeat("a", 40)

	for _, verdict := range []string{"MERGE", "CHANGES_REQUESTED"} {
		body := reviewMarker(head, verdict)
		require.Equal(t, []string{"Reviewed-SHA: " + head, "Verdict: " + verdict},
			strings.Split(body, "\n"), "the marker is exactly two lines: %s", verdict)
	}
}

// A summary crafted to look like a second verdict must never reach the marker:
// the gate rejects a PR when any line of a comment reads as a non-MERGE verdict,
// so echoing review prose into the marker could block a merge.
func TestReviewMarkerCannotCarryASecondVerdict(t *testing.T) {
	head := strings.Repeat("b", 40)

	body := reviewMarker(head, "MERGE")
	require.NotContains(t, body, "CHANGES_REQUESTED")
	require.Equal(t, 1, strings.Count(body, "Verdict:"))
}
