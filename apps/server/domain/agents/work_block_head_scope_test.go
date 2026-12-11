package agents

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// strptr is defined in work_maintenance_test.go in this package.
func TestHeadScopedFailureClass(t *testing.T) {
	for _, class := range []FailureClass{
		FailureClassProtocol,
		FailureClassNoArtifact,
		FailureClassRetryable,
		FailureClassTimeout,
		FailureClassStepWatchdog,
	} {
		require.True(t, headScopedFailureClass(class), "%s describes one run against one head", class)
	}
	for _, class := range []FailureClass{
		FailureClassDeterministic,
		FailureClassBudget,
		FailureClassStepLimit,
		FailureClassCapability,
	} {
		require.False(t, headScopedFailureClass(class), "%s is an item-level stop", class)
	}
}

func TestBlockAppliesToHead(t *testing.T) {
	newHead := "new-sha"
	lane := &graph.WorkObjectHead{Type: "GitHubReviewLane", Properties: map[string]any{"head_sha": newHead}}

	// A deliberate item-level stop records no head and survives every head.
	require.True(t, blockAppliesToHead(&WorkBlock{}, lane))
	require.True(t, blockAppliesToHead(&WorkBlock{HeadSHA: strptr("")}, lane))

	// A block recorded against the live head is in force.
	require.True(t, blockAppliesToHead(&WorkBlock{HeadSHA: strptr(newHead)}, lane))

	// A block recorded against an earlier head is stale: a new head is new work
	// (#1822).
	require.False(t, blockAppliesToHead(&WorkBlock{HeadSHA: strptr("old-sha")}, lane))

	// An object with no head (an issue) cannot scope the block by head.
	issue := &graph.WorkObjectHead{Type: "GitHubIssue", Properties: map[string]any{"title": "x"}}
	require.True(t, blockAppliesToHead(&WorkBlock{HeadSHA: strptr("old-sha")}, issue))
	require.True(t, blockAppliesToHead(&WorkBlock{HeadSHA: strptr("old-sha")}, &graph.WorkObjectHead{}))
}

func TestBlockFailureClassNamesAnUnclassifiedBlock(t *testing.T) {
	require.Equal(t, "unclassified", blockFailureClass(nil))
	require.Equal(t, "unclassified", blockFailureClass(&WorkBlock{}))
	require.Equal(t, "unclassified", blockFailureClass(&WorkBlock{FailureClass: strptr("  ")}))
	require.Equal(t, "protocol", blockFailureClass(&WorkBlock{FailureClass: strptr("protocol")}))
}
