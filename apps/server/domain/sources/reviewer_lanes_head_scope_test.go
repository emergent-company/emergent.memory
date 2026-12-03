package sources

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
)

// TestEnsureReviewLanesDraftKeepsLaneOutOfPickup pins the lane-bookkeeping half
// of #1822: a synchronize on a draft must still write the new head onto the
// lane, but the lane must not stay in a pickup status or the reconciler would
// dispatch a review run for an unreviewable draft head.
func TestEnsureReviewLanesDraftKeepsLaneOutOfPickup(t *testing.T) {
	ctx := context.Background()
	src := &Source{ID: uuid.New(), ProjectID: uuid.New()}
	agentID := uuid.NewString()
	repo := "acme/repo"
	number := 9
	newHead := "draftsha"
	laneRef := githubRef(src.ID, repo, number, "security")
	store := &reviewerLaneStore{objects: map[string]*graph.GraphObject{}}
	d := &SourceEventDispatcher{workObjects: store}
	p := &githubapp.WebhookPayload{Repository: githubapp.WebhookRepo{FullName: repo}}
	p.PullRequest.Number = number
	p.PullRequest.Title = "PR"
	p.PullRequest.Head.SHA = newHead
	gate := &ReviewGate{RequiredReviewers: []ReviewReviewer{{AgentID: agentID, Name: "security"}}}

	require.NoError(t, d.ensureReviewLanes(ctx, src, p, &githubapp.PullRequestState{Draft: true, HeadSHA: newHead}, "acme/repo#9", newHead, gate))

	lane := store.objects[externalRefKey(laneRef)]
	require.NotNil(t, lane)
	require.Equal(t, "draft", *lane.Status)
	require.Equal(t, newHead, lane.Properties["head_sha"])
}

// TestEnsureReviewLanesDraftOnSameHeadLeavesPickupStatus covers a replay on a
// lane that is still ready: a draft transition must demote it, not preserve the
// pickup status.
func TestEnsureReviewLanesDraftOnSameHeadLeavesPickupStatus(t *testing.T) {
	ctx := context.Background()
	src := &Source{ID: uuid.New(), ProjectID: uuid.New()}
	agentID := uuid.NewString()
	repo := "acme/repo"
	number := 9
	head := "sha"
	laneRef := githubRef(src.ID, repo, number, "security")
	name, status := "PR · security", "ready"
	store := &reviewerLaneStore{objects: map[string]*graph.GraphObject{
		externalRefKey(laneRef): {
			ID: uuid.New(), CanonicalID: uuid.New(), Type: "GitHubReviewLane",
			Name: &name, Status: &status,
			Properties: map[string]any{"head_sha": head, "lane": "security"},
		},
	}}
	d := &SourceEventDispatcher{workObjects: store}
	p := &githubapp.WebhookPayload{Repository: githubapp.WebhookRepo{FullName: repo}}
	p.PullRequest.Number = number
	p.PullRequest.Title = "PR"
	p.PullRequest.Head.SHA = head
	gate := &ReviewGate{RequiredReviewers: []ReviewReviewer{{AgentID: agentID, Name: "security"}}}

	require.NoError(t, d.ensureReviewLanes(ctx, src, p, &githubapp.PullRequestState{Draft: true, HeadSHA: head}, "acme/repo#9", head, gate))
	require.Equal(t, "draft", *store.objects[externalRefKey(laneRef)].Status)
}

func TestReviewLaneBlockedCheckNamesTheParkedCause(t *testing.T) {
	conclusion, title, summary := reviewLaneBlockedCheck("protocol", "run produced no artifact: no file write, no commit and no review verdict")
	require.Equal(t, "failure", conclusion)
	require.Contains(t, title, "protocol")
	require.Contains(t, summary, "protocol")
	require.Contains(t, summary, "run produced no artifact")
	require.Contains(t, summary, "Retry the work item")

	// An unclassified block still names itself, and an oversized reason is
	// bounded before it reaches a public check summary.
	conclusion, title, summary = reviewLaneBlockedCheck("", strings.Repeat("x", reviewLaneBlockedReasonLimit+50))
	require.Equal(t, "failure", conclusion)
	require.Contains(t, title, "unclassified")
	require.LessOrEqual(t, len(summary), reviewLaneBlockedReasonLimit+400)
}
