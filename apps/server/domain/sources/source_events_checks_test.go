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

const checkSuitePayload = `{
  "action": "completed",
  "installation": {"id": 42},
  "repository": {"full_name": "owner/repo"},
  "check_suite": {
    "id": 9001,
    "head_sha": "abc123def456",
    "head_branch": "fix/1003",
    "status": "completed",
    "conclusion": "failure",
    "app": {"slug": "github-actions"},
    "pull_requests": [{"number": 77, "head": {"sha": "abc123def456"}}]
  }
}`

const checkRunPayload = `{
  "action": "completed",
  "installation": {"id": 42},
  "repository": {"full_name": "owner/repo"},
  "check_run": {
    "id": 1,
    "name": "build",
    "head_sha": "abc123def456",
    "status": "completed",
    "conclusion": "failure",
    "app": {"slug": "github-actions"},
    "check_suite": {"id": 9001},
    "pull_requests": [{"number": 77, "head": {"sha": "abc123def456"}}]
  }
}`

func parsePayload(t *testing.T, body string) *githubapp.WebhookPayload {
	t.Helper()
	p, err := githubapp.ParseWebhook([]byte(body))
	require.NoError(t, err)
	return p
}

func TestObservationFromCheckSuite(t *testing.T) {
	obs, ok := observationFromCheckSuite(parsePayload(t, checkSuitePayload))
	require.True(t, ok)
	require.Equal(t, "check_suite", obs.kind)
	require.Equal(t, "abc123def456", obs.headSHA)
	require.Equal(t, "failure", obs.conclusion)
	require.Equal(t, "github-actions", obs.appSlug)
	require.Equal(t, []int{77}, obs.prNumbers)
}

func TestObservationFromCheckRun(t *testing.T) {
	obs, ok := observationFromCheckRun(parsePayload(t, checkRunPayload))
	require.True(t, ok)
	require.Equal(t, "check_run", obs.kind)
	require.Equal(t, "build", obs.runName)
	require.Equal(t, "abc123def456", obs.headSHA)
	require.Equal(t, []int{77}, obs.prNumbers)
}

func TestObservationIgnoresNonCompletedActions(t *testing.T) {
	p := parsePayload(t, checkSuitePayload)
	p.Action = "requested"
	_, ok := observationFromCheckSuite(p)
	require.False(t, ok)

	p = parsePayload(t, checkRunPayload)
	p.Action = "created"
	_, ok = observationFromCheckRun(p)
	require.False(t, ok)
}

func TestNormalizeChecksState(t *testing.T) {
	cases := map[string]string{
		"success":         checksStateSuccess,
		"neutral":         checksStateSuccess,
		"skipped":         checksStateSuccess,
		"failure":         checksStateFailure,
		"timed_out":       checksStateFailure,
		"startup_failure": checksStateFailure,
		"cancelled":       checksStateCancelled,
		"":                checksStatePending,
	}
	for conclusion, want := range cases {
		require.Equal(t, want, normalizeChecksState(conclusion), conclusion)
	}
}

func TestBuildChecksUpdateSuiteFailureMirrorsStateOnly(t *testing.T) {
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "failure", prNumbers: []int{77}}
	upd := buildChecksUpdate(obs, "review", map[string]any{})
	require.Equal(t, checksStateFailure, upd.state)
	require.Equal(t, "failure", upd.conclusion)
	require.Empty(t, upd.failedNames)
}

func TestBuildChecksUpdateTerminalStatusStillMirrorsState(t *testing.T) {
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "timed_out"}
	for _, status := range []string{"done", "cancelled", "blocked", "revision", "", "review"} {
		upd := buildChecksUpdate(obs, status, map[string]any{})
		require.Equal(t, checksStateFailure, upd.state, "status %q must not change the mirrored fact", status)
	}
}

func TestBuildChecksUpdateCancelledSuiteMirrorsCancelled(t *testing.T) {
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "cancelled"}
	upd := buildChecksUpdate(obs, "review", map[string]any{})
	require.Equal(t, checksStateCancelled, upd.state)
}

func TestBuildChecksUpdateCheckRunAccumulatesFailedNames(t *testing.T) {
	existing := map[string]any{
		checksHeadSHAProperty: "head-1",
		checksStateProperty:   checksStateFailure,
		checksFailedProperty:  []any{"build"},
	}
	obs := checkObservation{kind: "check_run", headSHA: "head-1", conclusion: "failure", runName: "test"}
	upd := buildChecksUpdate(obs, "review", existing)
	require.Equal(t, checksStateFailure, upd.state)
	require.Equal(t, []string{"build", "test"}, upd.failedNames)

	// A successful rerun removes its own name; the other failure remains.
	obs.conclusion = "success"
	upd = buildChecksUpdate(obs, "review", existing)
	require.Equal(t, []string{"build"}, upd.failedNames)
	require.Equal(t, checksStateFailure, upd.state)
}

func TestBuildChecksUpdateSuiteSuccessClearsFailures(t *testing.T) {
	existing := map[string]any{
		checksHeadSHAProperty: "head-1",
		checksStateProperty:   checksStateFailure,
		checksFailedProperty:  []any{"build", "test"},
	}
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "success"}
	upd := buildChecksUpdate(obs, "review", existing)
	require.Equal(t, checksStateSuccess, upd.state)
	require.Empty(t, upd.failedNames)
}

func TestBuildChecksUpdateNewHeadResetsPreviousFailures(t *testing.T) {
	existing := map[string]any{
		checksHeadSHAProperty: "head-1",
		checksStateProperty:   checksStateFailure,
		checksFailedProperty:  []any{"build"},
	}
	obs := checkObservation{kind: "check_suite", headSHA: "head-2", conclusion: "failure"}
	upd := buildChecksUpdate(obs, "review", existing)
	require.Empty(t, upd.failedNames, "a failure on a new head must not inherit the old head's names")
}

func TestCapCheckNames(t *testing.T) {
	names := make([]string, 0, maxFailedCheckNames+5)
	for i := 0; i < maxFailedCheckNames+5; i++ {
		names = append(names, "job-"+strings.Repeat("x", i%3)+string(rune('a'+i%26)))
	}
	names = append(names, names[0]) // duplicate must not consume the cap
	capped := capCheckNames(names)
	require.Len(t, capped, maxFailedCheckNames)
}

func TestCheckLinkApplies(t *testing.T) {
	link := &SourceIssuePRLink{State: "open", HeadSHA: "head-1"}
	require.True(t, checkLinkApplies(link, "head-1"))
	require.False(t, checkLinkApplies(link, "head-2"), "a stale commit must not move the item")
	require.False(t, checkLinkApplies(&SourceIssuePRLink{State: "merged", HeadSHA: "head-1"}, "head-1"))
	require.False(t, checkLinkApplies(&SourceIssuePRLink{State: "open", HeadSHA: "head-1"}, ""))
	require.False(t, checkLinkApplies(nil, "head-1"))
}

type fakeCheckWorkStore struct {
	head    *graph.GraphObject
	lastReq *graph.CreateGraphObjectRequest
}

func (f *fakeCheckWorkStore) CreateOrUpdateByExternalRef(_ context.Context, _ uuid.UUID, req *graph.CreateGraphObjectRequest, _ *uuid.UUID, _ graph.ExternalRefIdentity) (*graph.GraphObjectResponse, bool, error) {
	f.lastReq = req
	return &graph.GraphObjectResponse{CanonicalID: uuid.New()}, true, nil
}

func (f *fakeCheckWorkStore) FindHeadObjectByExternalRef(context.Context, string, string, graph.ExternalRefIdentity) (*graph.GraphObject, error) {
	return f.head, nil
}

func checkTestDispatcher(status string) (*SourceEventDispatcher, *fakeCheckWorkStore, *Source, *SourceIssuePRLink) {
	healthy := status
	head := &graph.GraphObject{
		CanonicalID: uuid.New(), Type: "GitHubIssue", Status: &healthy,
		Properties: map[string]any{"status": status},
	}
	store := &fakeCheckWorkStore{head: head}
	d := &SourceEventDispatcher{workObjects: store}
	src := &Source{ID: uuid.New(), ProjectID: uuid.New()}
	link := &SourceIssuePRLink{
		ProjectID: src.ProjectID, Repo: "owner/repo", PRNumber: 77, IssueNumber: 5,
		IssueSourceID: src.ID, State: "open", HeadSHA: "head-1",
	}
	return d, store, src, link
}

// TestMirrorCheckStateFailureMirrorsFactOnly pins the sync-only boundary: a
// failing suite writes checks_state/checks_failed facts and never dispatches,
// retries or requests rework itself.
func TestMirrorCheckStateFailureMirrorsFactOnly(t *testing.T) {
	d, store, src, link := checkTestDispatcher("review")
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "failure", failedNames: []string{"build"}}
	require.NoError(t, d.mirrorCheckState(context.Background(), src, link, obs))

	require.NotNil(t, store.lastReq)
	require.Equal(t, "GitHubIssue", store.lastReq.Type)
	require.Equal(t, "failure", store.lastReq.Properties[checksStateProperty])
	require.Equal(t, "head-1", store.lastReq.Properties[checksHeadSHAProperty])
	require.Equal(t, []any{"build"}, store.lastReq.Properties[checksFailedProperty])
	require.Equal(t, "review", store.lastReq.Properties["status"], "mirroring must not move the item itself")
}

func TestMirrorCheckStateSuccessMirrorsState(t *testing.T) {
	d, store, src, link := checkTestDispatcher("review")
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "success"}
	require.NoError(t, d.mirrorCheckState(context.Background(), src, link, obs))
	require.Equal(t, "success", store.lastReq.Properties[checksStateProperty])
}

func TestMirrorCheckStateCheckRunMirrorsFailedNames(t *testing.T) {
	d, store, src, link := checkTestDispatcher("review")
	obs := checkObservation{kind: "check_run", headSHA: "head-1", conclusion: "failure", runName: "build"}
	require.NoError(t, d.mirrorCheckState(context.Background(), src, link, obs))
	require.Equal(t, "failure", store.lastReq.Properties[checksStateProperty])
	require.Equal(t, []any{"build"}, store.lastReq.Properties[checksFailedProperty])
}

func TestMirrorCheckStatePreservesTerminalStatus(t *testing.T) {
	for _, status := range []string{"done", "cancelled", "blocked", "revision", "ready"} {
		d, store, src, link := checkTestDispatcher(status)
		obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "timed_out"}
		require.NoError(t, d.mirrorCheckState(context.Background(), src, link, obs), status)
		require.Equal(t, status, store.lastReq.Properties["status"], "mirroring must preserve the item's status")
	}
}
