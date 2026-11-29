package sources

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
)

// reviewerLaneStore is an in-memory SourceWorkObjectStore keyed by external
// reference, matching the keyless identity review lanes use.
type reviewerLaneStore struct {
	objects map[string]*graph.GraphObject
}

func externalRefKey(ref graph.ExternalRefIdentity) string {
	return ref.SourceID + "|" + ref.ExternalID + "|" + ref.Lane
}

func (s *reviewerLaneStore) FindHeadObjectByExternalRef(_ context.Context, _ string, typ string, ref graph.ExternalRefIdentity) (*graph.GraphObject, error) {
	if obj := s.objects[externalRefKey(ref)]; obj != nil && obj.Type == typ {
		return obj, nil
	}
	return nil, nil
}

func (s *reviewerLaneStore) upsert(req *graph.CreateGraphObjectRequest, ref graph.ExternalRefIdentity) *graph.GraphObject {
	k := externalRefKey(ref)
	obj := s.objects[k]
	if obj == nil {
		obj = &graph.GraphObject{ID: uuid.New(), CanonicalID: uuid.New(), Type: req.Type}
		s.objects[k] = obj
	}
	obj.Type = req.Type
	obj.Name = req.Name
	obj.Status = req.Status
	obj.Assignee = req.Assignee
	obj.Properties = req.Properties
	return obj
}

func (s *reviewerLaneStore) CreateOrUpdateByExternalRef(_ context.Context, _ uuid.UUID, req *graph.CreateGraphObjectRequest, _ *uuid.UUID, ref graph.ExternalRefIdentity) (*graph.GraphObjectResponse, bool, error) {
	obj := s.upsert(req, ref)
	return &graph.GraphObjectResponse{ID: obj.ID, CanonicalID: obj.CanonicalID, Type: obj.Type, Status: obj.Status}, false, nil
}

func TestEnsureReviewLanesUpdatesLaneOnNewHead(t *testing.T) {
	ctx := context.Background()
	src := &Source{ID: uuid.New(), ProjectID: uuid.New()}
	agentID := uuid.NewString()
	repo := "acme/repo"
	number := 7
	oldHead, newHead := "oldsha", "newsha"
	laneRef := githubRef(src.ID, repo, number, "security")
	oldName := "PR · security"
	oldStatus := "ready"
	store := &reviewerLaneStore{objects: map[string]*graph.GraphObject{
		externalRefKey(laneRef): {
			ID: uuid.New(), CanonicalID: uuid.New(), Type: "GitHubReviewLane",
			Name: &oldName, Status: &oldStatus,
			Properties: map[string]any{"head_sha": oldHead, "status": oldStatus, "lane": "security"},
		},
	}}
	d := &SourceEventDispatcher{workObjects: store}
	p := &githubapp.WebhookPayload{Repository: githubapp.WebhookRepo{FullName: repo}}
	p.PullRequest.Number = number
	p.PullRequest.Title = "PR"
	p.PullRequest.Head.SHA = newHead
	gate := &ReviewGate{RequiredReviewers: []ReviewReviewer{{AgentID: agentID, Name: "security"}}}

	require.NoError(t, d.ensureReviewLanes(ctx, src, p, nil, "acme/repo#7", newHead, gate))

	// One lane per (pull request, reviewer): a new head updates it in place
	// instead of minting a second lane that has to be cancelled separately.
	require.Len(t, store.objects, 1)
	lane := store.objects[externalRefKey(laneRef)]
	require.NotNil(t, lane)
	require.Equal(t, "ready", *lane.Status)
	require.Equal(t, newHead, lane.Properties["head_sha"])
	require.Equal(t, "security", lane.Properties["lane"])
}

func TestEnsureReviewLanesPreservesSameHeadStatus(t *testing.T) {
	ctx := context.Background()
	src := &Source{ID: uuid.New(), ProjectID: uuid.New()}
	agentID := uuid.NewString()
	repo := "acme/repo"
	number := 7
	head := "sha"
	laneRef := githubRef(src.ID, repo, number, "security")
	name := "PR · security"
	status := "done"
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

	require.NoError(t, d.ensureReviewLanes(ctx, src, p, nil, "acme/repo#7", head, gate))
	require.Equal(t, "done", *store.objects[externalRefKey(laneRef)].Status)
}
