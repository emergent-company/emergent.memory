package sources

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
)

// TestReviewRunTerminalCheck pins the text of the check published when a review
// run ends without a verdict: it must be a failure (a neutral required check
// counts as a pass) and it must never mirror the run's raw error text into a
// repository-visible summary.
func TestReviewRunTerminalCheck(t *testing.T) {
	cases := []struct {
		status agents.AgentRunStatus
		want   string
	}{
		{agents.RunStatusCancelled, "The review run was cancelled before it posted a verdict."},
		{agents.RunStatusError, "The review run failed before it posted a verdict."},
		{agents.RunStatusSkipped, "The review run was skipped before it posted a verdict."},
		{agents.RunStatusSuccess, "The review run ended without posting a verdict."},
	}
	for _, tc := range cases {
		conclusion, title, summary := reviewRunTerminalCheck(tc.status, "")
		require.Equal(t, "failure", conclusion, "a required check must fail, never be neutral: %s", tc.status)
		require.Contains(t, title, "reviewed")
		require.Contains(t, summary, tc.want)
		require.Contains(t, summary, "push a new head")
	}
}

// TestReviewRunTerminalCheckNamesNoArtifact pins the #1823 shape: a review run
// that failed closed with failure_class=no_artifact (the agent refused a head
// that moved under it) must say so on the PR. The previous generic text did not
// distinguish an unreadable or moved head from any other empty run, so the pending
// required check looked like the App was simply slow.
func TestReviewRunTerminalCheckNamesNoArtifact(t *testing.T) {
	conclusion, title, summary := reviewRunTerminalCheck(agents.RunStatusSuccess, string(agents.FailureClassNoArtifact))
	require.Equal(t, "failure", conclusion)
	require.Contains(t, title, "no artifact")
	require.Contains(t, summary, "produced no artifact")
	require.Contains(t, summary, "head may have moved")
	require.NotEmpty(t, summary)
}

// TestReviewRunOwesTerminalCheck pins the predicate that decides whether a
// terminated run must settle the head's required `reviewed` check. It is the
// fail-open guard for every shape that is already settled or not this run's to
// settle (issue #1768).
func TestReviewRunOwesTerminalCheck(t *testing.T) {
	gate := func(status string) *ReviewGate {
		return &ReviewGate{
			Status: status,
			RequiredReviewers: []ReviewReviewer{
				{AgentID: "reviewer-1", Name: "review"},
				{AgentID: "reviewer-2", Name: "second"},
			},
		}
	}

	require.True(t, reviewRunOwesTerminalCheck(gate(ReviewGatePending), "reviewer-1", false),
		"a required reviewer that ended without a verdict must settle the pending check")
	require.True(t, reviewRunOwesTerminalCheck(gate(ReviewGatePending), "reviewer-2", false))

	require.False(t, reviewRunOwesTerminalCheck(nil, "reviewer-1", false),
		"a legacy source without a gate has no aggregation to settle")
	require.False(t, reviewRunOwesTerminalCheck(gate(ReviewGateApproved), "reviewer-1", false),
		"a late duplicate run must not red an approved head")
	require.False(t, reviewRunOwesTerminalCheck(gate(ReviewGateChangesRequested), "reviewer-1", false))
	require.False(t, reviewRunOwesTerminalCheck(gate(ReviewGateUnapprovable), "reviewer-1", false))
	require.False(t, reviewRunOwesTerminalCheck(gate(ReviewGatePending), "reviewer-1", true),
		"the verdict path already published the check for this run")
	require.False(t, reviewRunOwesTerminalCheck(gate(ReviewGatePending), "coding-agent", false),
		"a non-reviewer run on the same pull request never owed the review check")
	require.False(t, reviewRunOwesTerminalCheck(gate(ReviewGatePending), "", false))
}

// TestRunStatusHonoursClaim pins which run statuses still own a subject claim.
// A terminal (or cancelling) run cannot do work, so its claim is a stale
// duplicate marker and the next delivery must be able to dispatch (issue #1768).
func TestRunStatusHonoursClaim(t *testing.T) {
	for _, status := range []agents.AgentRunStatus{
		agents.RunStatusQueued, agents.RunStatusRunning, agents.RunStatusPaused,
	} {
		require.True(t, runStatusHonoursClaim(status), "%s is a live run", status)
	}
	for _, status := range []agents.AgentRunStatus{
		agents.RunStatusSuccess, agents.RunStatusError, agents.RunStatusSkipped,
		agents.RunStatusCancelled, agents.RunStatusCancelling,
	} {
		require.False(t, runStatusHonoursClaim(status), "%s no longer owns its claim", status)
	}
}
