package sources

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/githubapp"
)

func TestIssueNumberForPullRequest(t *testing.T) {
	cases := []struct {
		name string
		pr   githubapp.WebhookPullRequest
		want int
	}{
		{name: "closes", pr: githubapp.WebhookPullRequest{Body: "Closes #811"}, want: 811},
		{name: "fixes", pr: githubapp.WebhookPullRequest{Body: "fixes #726"}, want: 726},
		{name: "branch", pr: githubapp.WebhookPullRequest{Head: githubapp.WebhookRef{Ref: "fix/813-docs"}}, want: 813},
		{name: "title", pr: githubapp.WebhookPullRequest{Title: "fix: thing (#814)"}, want: 814},
		{name: "none", pr: githubapp.WebhookPullRequest{Body: "no issue"}, want: 0},
		// A body mention without a closing keyword must not be mistaken for the
		// pull request's own issue (#1382).
		{name: "refs only", pr: githubapp.WebhookPullRequest{Body: "Refs #1307", Head: githubapp.WebhookRef{Ref: "feat/agent-profiles"}}, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, issueNumberForPullRequest(&githubapp.WebhookPayload{PullRequest: tc.pr}))
		})
	}
}

func TestResolvePRIssueReferencePrecedence(t *testing.T) {
	cases := []struct {
		name string
		pr   githubapp.WebhookPullRequest
		want prIssueReference
	}{
		{
			name: "closing body wins",
			pr: githubapp.WebhookPullRequest{
				Body: "Closes #7", Head: githubapp.WebhookRef{Ref: "feat/9-other"}, Title: "feat: other (#9)",
			},
			want: prIssueReference{Number: 7, Closing: true, Binding: true},
		},
		{
			name: "branch outranks a body ref",
			pr: githubapp.WebhookPullRequest{
				Body: "Refs #9", Head: githubapp.WebhookRef{Ref: "fix/7-padded-type"}, Title: "fix: padded type",
			},
			want: prIssueReference{Number: 7, Binding: true},
		},
		{
			name: "title outranks a body ref",
			pr: githubapp.WebhookPullRequest{
				Body: "Refs #9", Head: githubapp.WebhookRef{Ref: "feature/no-number"}, Title: "fix: padded type (#7)",
			},
			want: prIssueReference{Number: 7, Binding: true},
		},
		{
			name: "body ref only relates",
			pr: githubapp.WebhookPullRequest{
				Body: "Refs #1307", Head: githubapp.WebhookRef{Ref: "feat/agent-profiles"}, Title: "feat(agents): agent profiles",
			},
			want: prIssueReference{Number: 1307},
		},
		{
			name: "nothing",
			pr:   githubapp.WebhookPullRequest{Body: "no issue", Head: githubapp.WebhookRef{Ref: "feat/agent-profiles"}},
			want: prIssueReference{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, resolvePRIssueReference(&githubapp.WebhookPayload{PullRequest: tc.pr}))
		})
	}

	require.Equal(t, prIssueReference{}, resolvePRIssueReference(nil))
}

func TestIssueReferenceForPullRequestIgnoresNonClosingBodyMention(t *testing.T) {
	n, closes := issueReferenceForPullRequest(&githubapp.WebhookPayload{PullRequest: githubapp.WebhookPullRequest{
		Body: "Refs #1382", Head: githubapp.WebhookRef{Ref: "feat/agent-profiles"}, Title: "feat(agents): agent profiles",
	}})
	require.Zero(t, n)
	require.False(t, closes)
}
