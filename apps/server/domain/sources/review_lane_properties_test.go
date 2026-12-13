package sources

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
)

// TestReviewLanePropertiesProjectTheSubjectOntoTheLane pins the one projection
// selection and dispatch share: the selection bag and the minted lane satisfy the
// same rule, so a condition cannot select a reviewer and then reject the lane it
// was selected for.
func TestReviewLanePropertiesProjectTheSubjectOntoTheLane(t *testing.T) {
	p := &githubapp.WebhookPayload{Repository: githubapp.WebhookRepo{FullName: "acme/repo"}}
	p.PullRequest.Number = 7
	p.PullRequest.Title = "Fix the widget"
	p.PullRequest.Head.SHA = "headsha"
	p.PullRequest.Base.SHA = "basesha"
	p.PullRequest.State = "open"
	p.PullRequest.User = githubapp.WebhookUser{Login: "octocat", Type: "User"}
	p.PullRequest.Labels = []githubapp.WebhookLabel{{Name: "review:ui"}}

	subject := reviewSubjectProperties(p, nil, "acme/repo#7")
	selection := reviewLaneProperties(subject)
	lane := reviewLaneMintProperties(subject, "security", uuid.NewString())

	// The lane records the pull request's author as reporter: it has no author
	// field of its own.
	require.Equal(t, "octocat", selection["reporter"])
	require.Equal(t, "User", selection["reporter_type"])
	require.NotContains(t, selection, "author")
	require.NotContains(t, selection, "author_type")

	rule := agents.AgentObjectRule{Match: []agents.ReactionPropertyMatch{
		{Path: "/reporter", Operator: "equals", Value: "octocat"},
	}}
	require.True(t, rule.MatchesProperties(selection), "the selection bag satisfies a reporter condition")
	require.True(t, rule.MatchesProperties(lane), "the minted lane satisfies the same condition")
	require.False(t, rule.MatchesProperties(subject), "the subject carries author, not reporter")

	// The mint-time plumbing is not an item property, so a rule naming it
	// selects nothing.
	for _, key := range []string{"lane", "agent", "source_id"} {
		require.NotContains(t, selection, key)
	}

	// The lane's status is its own pickup status, not the pull request's state.
	require.Equal(t, "open", subject["status"])
	require.Equal(t, "ready", selection["status"])
	require.Equal(t, "ready", lane["status"])
}

// TestReviewLanePropertiesParksADraftHead pins #1822 through the same
// projection: a draft head is bookkept at `draft`, never offered for pickup.
func TestReviewLanePropertiesParksADraftHead(t *testing.T) {
	p := &githubapp.WebhookPayload{Repository: githubapp.WebhookRepo{FullName: "acme/repo"}}
	p.PullRequest.Number = 7
	p.PullRequest.Title = "WIP"
	p.PullRequest.Head.SHA = "headsha"
	p.PullRequest.State = "open"
	p.PullRequest.Draft = true

	subject := reviewSubjectProperties(p, nil, "acme/repo#7")
	require.Equal(t, "draft", reviewLaneProperties(subject)["status"])
}
