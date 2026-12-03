package sources

import (
	"context"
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

// TestEnsureReviewLanesReadyOnSameHeadRestoresPickup is the other half of the
// draft transition: GitHub sends `ready_for_review` without a push, so the lane
// keeps the same head but must leave the "draft" bookkeeping status. Leaving it
// there would silently strand the required `reviewed` check with no run, the
// exact stall #1822 fixes.
func TestEnsureReviewLanesReadyOnSameHeadRestoresPickup(t *testing.T) {
	ctx := context.Background()
	src := &Source{ID: uuid.New(), ProjectID: uuid.New()}
	agentID := uuid.NewString()
	repo := "acme/repo"
	number := 9
	head := "sha"
	laneRef := githubRef(src.ID, repo, number, "security")
	name, status := "PR · security", "draft"
	store := &reviewerLaneStore{objects: map[string]*graph.GraphObject{
		externalRefKey(laneRef): {
			ID: uuid.New(), CanonicalID: uuid.New(), Type: "GitHubReviewLane",
			Name: &name, Status: &status,
			Properties: map[string]any{"head_sha": head, "lane": "security", "status": status},
		},
	}}
	d := &SourceEventDispatcher{workObjects: store}
	p := &githubapp.WebhookPayload{Repository: githubapp.WebhookRepo{FullName: repo}}
	p.PullRequest.Number = number
	p.PullRequest.Title = "PR"
	p.PullRequest.Head.SHA = head
	gate := &ReviewGate{RequiredReviewers: []ReviewReviewer{{AgentID: agentID, Name: "security"}}}

	require.NoError(t, d.ensureReviewLanes(ctx, src, p, &githubapp.PullRequestState{Draft: false, HeadSHA: head}, "acme/repo#9", head, gate))

	lane := store.objects[externalRefKey(laneRef)]
	require.NotNil(t, lane)
	require.Equal(t, "ready", *lane.Status)
	require.Equal(t, "ready", lane.Properties["status"])
	require.Equal(t, head, lane.Properties["head_sha"])
}

// TestReviewLaneBlockedCheckPublishesClassOnly pins the disclosure contract: a
// check summary is readable by every viewer of the repository, so the block's
// free-form reason (agent/tool error text, possibly derived from an untrusted
// pull request) must never be copied into it.
func TestReviewLaneBlockedCheckPublishesClassOnly(t *testing.T) {
	reason := "provider error: 401 key sk-live-123 leaked from /home/agent/run.log"
	conclusion, title, summary := reviewLaneBlockedCheck("protocol")
	require.Equal(t, "failure", conclusion)
	require.Contains(t, title, "protocol")
	require.Contains(t, summary, "protocol")
	require.Contains(t, summary, "Retry the work item")
	require.NotContains(t, summary, reason)
	require.NotContains(t, summary, "sk-live-123")

	// A class outside the closed vocabulary (including an injected error string
	// used as a class) is replaced, never echoed.
	conclusion, title, summary = reviewLaneBlockedCheck("protocol: " + reason)
	require.Equal(t, "failure", conclusion)
	require.Contains(t, title, "unclassified")
	require.Contains(t, summary, "unclassified")
	require.NotContains(t, summary, "sk-live-123")
}
