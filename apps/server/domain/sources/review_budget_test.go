package sources

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/githubapp"
)

// TestPullRequestChangedFiles_PrefersTheLiveRead pins the sizing input for a
// review lane's step budget (#1078). A delivery payload omits changed_files on
// some actions, so the live pull request read is the primary source; the payload
// is the fallback so a lane still gets a sized budget.
func TestPullRequestChangedFiles_PrefersTheLiveRead(t *testing.T) {
	payload := &githubapp.WebhookPayload{}
	payload.PullRequest.ChangedFiles = 12

	require.Equal(t, 12, pullRequestChangedFiles(payload, nil),
		"the payload count is used when there is no live read")
	require.Equal(t, 56, pullRequestChangedFiles(payload, &githubapp.PullRequestState{ChangedFiles: 56}),
		"the live read wins over the delivery payload")
	require.Equal(t, 12, pullRequestChangedFiles(payload, &githubapp.PullRequestState{}),
		"an unpopulated live read falls back to the payload")
	require.Equal(t, 0, pullRequestChangedFiles(nil, nil))
	require.Equal(t, 7, pullRequestChangedFiles(nil, &githubapp.PullRequestState{ChangedFiles: 7}))
}
