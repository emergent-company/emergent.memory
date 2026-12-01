package sources

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
)

// TestReviewLaneDisabledCheck pins the head-bound state a disabled reviewer
// leaves behind (#1699): the required `reviewed` check must be terminal with an
// actionable reason, never neutral (GitHub treats a neutral required check as a
// success, which would make an unreviewed head mergeable).
func TestReviewLaneDisabledCheck(t *testing.T) {
	conclusion, title, summary := reviewLaneDisabledCheck("review")
	require.Equal(t, "failure", conclusion)
	require.Contains(t, title, "agent disabled")
	require.Contains(t, summary, `"review"`)
	require.Contains(t, summary, "Re-enable the agent")

	_, _, unnamed := reviewLaneDisabledCheck("  ")
	require.Contains(t, unnamed, "the review agent")
}

// TestSourceSubjectRef covers the subject key a disabled-agent skip releases:
// pull requests use the PR number, issues use the issue number.
func TestSourceSubjectRef(t *testing.T) {
	ref, ok := sourceSubjectRef(&agents.SourceSubject{Repo: "owner/repo", Kind: "pull_request", PRNumber: 7, HeadSHA: "abc"})
	require.True(t, ok)
	require.Equal(t, "owner/repo#7", ref)

	ref, ok = sourceSubjectRef(&agents.SourceSubject{Repo: "owner/repo", Kind: "issue", IssueNumber: 9})
	require.True(t, ok)
	require.Equal(t, "owner/repo#9", ref)

	for _, subj := range []*agents.SourceSubject{
		nil,
		{Repo: "", PRNumber: 7},
		{Repo: "owner/repo"},
	} {
		_, ok := sourceSubjectRef(subj)
		require.False(t, ok)
	}
}

// TestOnAgentDisabledSkipNilSafe keeps the optional wiring safe: a dispatcher
// with no repository, or an event with an unusable project id, must return
// without panicking and without touching the database.
func TestOnAgentDisabledSkipNilSafe(t *testing.T) {
	var nilDispatcher *SourceEventDispatcher
	nilDispatcher.OnAgentDisabledSkip(context.Background(), agents.AgentDisabledSkipEvent{ProjectID: "p"})

	d := &SourceEventDispatcher{}
	d.OnAgentDisabledSkip(context.Background(), agents.AgentDisabledSkipEvent{ProjectID: "p"})

	d = &SourceEventDispatcher{repo: &Repository{}}
	d.OnAgentDisabledSkip(context.Background(), agents.AgentDisabledSkipEvent{ProjectID: "not-a-uuid"})
}
