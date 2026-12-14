package sources

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
)

func feedbackAuthor(s string) *string { return &s }

func TestFailedChecksReworkCandidate(t *testing.T) {
	head := "abc123def4567890"
	props := map[string]any{
		checksStateProperty:      checksStateFailure,
		checksConclusionProperty: "timed_out",
		checksHeadSHAProperty:    head,
		checksFailedProperty:     []any{"ci", "preflight", ""},
	}

	gotHead, failed, conclusion, ok := failedChecksReworkCandidate("review", "review", props, head)
	require.True(t, ok)
	require.Equal(t, head, gotHead)
	require.Equal(t, []string{"ci", "preflight"}, failed)
	require.Equal(t, "timed_out", conclusion)

	// The item must still be in the review lane.
	_, _, _, ok = failedChecksReworkCandidate("in_progress", "review", props, head)
	require.False(t, ok)
	_, _, _, ok = failedChecksReworkCandidate("review", "", props, head)
	require.False(t, ok)

	// Only a failing state triggers rework.
	success := map[string]any{
		checksStateProperty:   checksStateSuccess,
		checksHeadSHAProperty: head,
	}
	_, _, _, ok = failedChecksReworkCandidate("review", "review", success, head)
	require.False(t, ok)

	// A stale failure from an older head must not rework the new head.
	_, _, _, ok = failedChecksReworkCandidate("review", "review", props, "differenthead")
	require.False(t, ok)
}

func TestFailedChecksReworkCandidateAcceptsStringSlice(t *testing.T) {
	head := "abc123"
	props := map[string]any{
		checksStateProperty:   checksStateFailure,
		checksHeadSHAProperty: head,
		checksFailedProperty:  []string{"ci"},
	}
	_, failed, _, ok := failedChecksReworkCandidate("review", "review", props, head)
	require.True(t, ok)
	require.Equal(t, []string{"ci"}, failed)
}

func TestChecksReworkAlreadyDispatchedDeduplicatesPerHead(t *testing.T) {
	head := "abc123def4567890"
	text := failedChecksReworkFeedback(&SourceIssuePRLink{PRNumber: 77, Branch: "fix/1", Repo: "o/r"}, head, []string{"ci"}, "failure")
	feedback := []*agents.WorkItemFeedback{{Author: feedbackAuthor("ci"), Text: text}}
	require.True(t, checksReworkAlreadyDispatched(feedback, 77, head))

	// A newer head is new work and may dispatch once.
	require.False(t, checksReworkAlreadyDispatched(feedback, 77, "def456abc1230000"))
	// A human review round is not a CI rework round.
	require.False(t, checksReworkAlreadyDispatched([]*agents.WorkItemFeedback{{Author: feedbackAuthor("reviewer"), Text: text}}, 77, head))
	// A different PR number has its own marker.
	require.False(t, checksReworkAlreadyDispatched(feedback, 78, head))
}

func TestFailedChecksReworkFeedbackNamesBranchAndChecks(t *testing.T) {
	link := &SourceIssuePRLink{PRNumber: 77, Branch: "fix/2129-red-ci"}
	text := failedChecksReworkFeedback(link, "abc123def4567890", []string{"ci", "preflight"}, "timed_out")
	require.Contains(t, text, "pull request #77 at abc123def456")
	require.Contains(t, text, "ci, preflight")
	require.Contains(t, text, "on branch fix/2129-red-ci")
	require.Contains(t, text, "timed_out")
}

func TestReconcileFailedChecksSkipsWithoutDependencies(t *testing.T) {
	var d *SourceEventDispatcher
	require.NoError(t, d.ReconcileFailedChecks(t.Context()))
	require.NoError(t, (&SourceEventDispatcher{}).ReconcileFailedChecks(t.Context()))
}
