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
	p.PullRequest.User = githubapp.WebhookUser{Login: "octocat", Type: "User"}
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
	// The lane carries whose work it reviews without a join back to the parent
	// pull request object.
	require.Equal(t, "octocat", lane.Properties["reporter"])
	require.Equal(t, "User", lane.Properties["reporter_type"])
}

// TestEnsureReviewLanesReporterPrefersLiveState pins the identity precedence:
// the live pull request read wins over the delivery payload, because a relayed
// or synthetic payload can omit the user and the review gate's bot quorum reads
// the same identity.
func TestEnsureReviewLanesReporterPrefersLiveState(t *testing.T) {
	ctx := context.Background()
	src := &Source{ID: uuid.New(), ProjectID: uuid.New()}
	agentID := uuid.NewString()
	repo := "acme/repo"
	number := 7
	head := "sha"
	laneRef := githubRef(src.ID, repo, number, "security")
	store := &reviewerLaneStore{objects: map[string]*graph.GraphObject{}}
	d := &SourceEventDispatcher{workObjects: store}
	p := &githubapp.WebhookPayload{Repository: githubapp.WebhookRepo{FullName: repo}}
	p.PullRequest.Number = number
	p.PullRequest.Title = "PR"
	p.PullRequest.Head.SHA = head
	p.PullRequest.User = githubapp.WebhookUser{Login: "stale-payload", Type: "User"}
	state := &githubapp.PullRequestState{UserLogin: "memory-coding[bot]", UserType: "Bot"}
	gate := &ReviewGate{RequiredReviewers: []ReviewReviewer{{AgentID: agentID, Name: "security"}}}

	require.NoError(t, d.ensureReviewLanes(ctx, src, p, state, "acme/repo#7", head, gate))
	lane := store.objects[externalRefKey(laneRef)]
	require.NotNil(t, lane)
	require.Equal(t, "memory-coding[bot]", lane.Properties["reporter"])
	require.Equal(t, "Bot", lane.Properties["reporter_type"])
}

// TestEnsureReviewLanesKeepsReporterWhenPayloadOmitsUser pins the guard for a
// delivery that cannot see the author: the property bag is replaced on upsert,
// so the lane must keep the reporter an earlier delivery recorded.
func TestEnsureReviewLanesKeepsReporterWhenPayloadOmitsUser(t *testing.T) {
	ctx := context.Background()
	src := &Source{ID: uuid.New(), ProjectID: uuid.New()}
	agentID := uuid.NewString()
	repo := "acme/repo"
	number := 7
	head := "sha"
	laneRef := githubRef(src.ID, repo, number, "security")
	name := "PR · security"
	status := "ready"
	store := &reviewerLaneStore{objects: map[string]*graph.GraphObject{
		externalRefKey(laneRef): {
			ID: uuid.New(), CanonicalID: uuid.New(), Type: "GitHubReviewLane",
			Name: &name, Status: &status,
			Properties: map[string]any{
				"head_sha": head, "lane": "security",
				"reporter": "octocat", "reporter_type": "User",
			},
		},
	}}
	d := &SourceEventDispatcher{workObjects: store}
	p := &githubapp.WebhookPayload{Repository: githubapp.WebhookRepo{FullName: repo}}
	p.PullRequest.Number = number
	p.PullRequest.Title = "PR"
	p.PullRequest.Head.SHA = head
	gate := &ReviewGate{RequiredReviewers: []ReviewReviewer{{AgentID: agentID, Name: "security"}}}

	require.NoError(t, d.ensureReviewLanes(ctx, src, p, nil, "acme/repo#7", head, gate))
	lane := store.objects[externalRefKey(laneRef)]
	require.NotNil(t, lane)
	require.Equal(t, "octocat", lane.Properties["reporter"])
	require.Equal(t, "User", lane.Properties["reporter_type"])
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

// recordingLaneRetryStore records the per-item failure state a head move is
// expected to clear.
type recordingLaneRetryStore struct {
	blocks []string
	states []string
}

func (f *recordingLaneRetryStore) ClearWorkBlock(_ context.Context, canonicalID string) (bool, error) {
	f.blocks = append(f.blocks, canonicalID)
	return true, nil
}

func (f *recordingLaneRetryStore) ClearWorkItemState(_ context.Context, _, canonicalID string) error {
	f.states = append(f.states, canonicalID)
	return nil
}

// TestEnsureReviewLanesClearsSupersededHeadFailure pins #1823: a lane re-pinned
// to a new head must not inherit the old head's durable block or failure budget.
// Those were earned by runs that could not review a head that had already moved,
// and leaving them in place made the reconciler refuse to dispatch the live
// head, so the required `reviewed` check never resolved.
func TestEnsureReviewLanesClearsSupersededHeadFailure(t *testing.T) {
	ctx := context.Background()
	src := &Source{ID: uuid.New(), ProjectID: uuid.New()}
	repo := "acme/repo"
	laneRef := githubRef(src.ID, repo, 7, "security")
	oldName, oldStatus := "PR · security", "ready"
	canonicalID := uuid.New()
	obj := &graph.GraphObject{
		ID: uuid.New(), CanonicalID: canonicalID, Type: "GitHubReviewLane",
		Name: &oldName, Status: &oldStatus,
		Properties: map[string]any{"head_sha": "oldsha", "lane": "security"},
	}
	store := &reviewerLaneStore{objects: map[string]*graph.GraphObject{externalRefKey(laneRef): obj}}
	retries := &recordingLaneRetryStore{}
	d := &SourceEventDispatcher{workObjects: store, laneRetries: retries}
	p := &githubapp.WebhookPayload{Repository: githubapp.WebhookRepo{FullName: repo}}
	p.PullRequest.Number = 7
	p.PullRequest.Title = "PR"
	gate := &ReviewGate{RequiredReviewers: []ReviewReviewer{{AgentID: uuid.NewString(), Name: "security"}}}

	require.NoError(t, d.ensureReviewLanes(ctx, src, p, nil, "acme/repo#7", "newsha", gate))
	require.Equal(t, []string{canonicalID.String()}, retries.blocks,
		"a new head must clear the block the old head's failed review earned")
	require.Equal(t, []string{canonicalID.String()}, retries.states,
		"a new head must reset the failure ledger")

	// A same-head replay must not clear the failure state: only a moved head
	// supersedes the run that produced it.
	retries.blocks, retries.states = nil, nil
	obj.Status = &oldStatus
	obj.Properties["head_sha"] = "newsha"
	require.NoError(t, d.ensureReviewLanes(ctx, src, p, nil, "acme/repo#7", "newsha", gate))
	require.Empty(t, retries.blocks)
	require.Empty(t, retries.states)
}
