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

func TestBuildChecksUpdateSuiteFailureOnReviewDispatchesOnce(t *testing.T) {
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "failure", prNumbers: []int{77}}
	upd := buildChecksUpdate(obs, "review", map[string]any{})
	require.Equal(t, checksStateFailure, upd.state)
	require.True(t, upd.dispatch, "an authoritative suite failure on a review item must dispatch rework")
	require.Empty(t, upd.failedNames)
}

func TestBuildChecksUpdateSuiteFailureOnTerminalNeverDispatches(t *testing.T) {
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "timed_out"}
	for _, status := range []string{"done", "cancelled", "blocked", "revision", ""} {
		upd := buildChecksUpdate(obs, status, map[string]any{})
		require.False(t, upd.dispatch, "status %q must not rework", status)
	}
}

func TestBuildChecksUpdateCancelledSuiteNeverDispatches(t *testing.T) {
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "cancelled"}
	upd := buildChecksUpdate(obs, "review", map[string]any{})
	require.Equal(t, checksStateCancelled, upd.state)
	require.False(t, upd.dispatch)
}

func TestBuildChecksUpdateCheckRunNeverDispatches(t *testing.T) {
	obs := checkObservation{kind: "check_run", headSHA: "head-1", conclusion: "failure", runName: "build"}
	upd := buildChecksUpdate(obs, "review", map[string]any{})
	require.Equal(t, checksStateFailure, upd.state)
	require.Equal(t, []string{"build"}, upd.failedNames)
	require.False(t, upd.dispatch, "one check run must not enqueue a rework; the suite conclusion does")
}

func TestBuildChecksUpdateAccumulatesFailedNames(t *testing.T) {
	existing := map[string]any{
		checksHeadSHAProperty: "head-1",
		checksStateProperty:   checksStateFailure,
		checksFailedProperty:  []any{"build"},
	}
	obs := checkObservation{kind: "check_run", headSHA: "head-1", conclusion: "failure", runName: "test"}
	upd := buildChecksUpdate(obs, "review", existing)
	require.Equal(t, []string{"build", "test"}, upd.failedNames)
	require.Equal(t, checksStateFailure, upd.state)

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
	require.False(t, upd.dispatch)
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

type recordingReworker struct {
	calls       int
	canonicalID string
	author      string
	text        string
}

func (r *recordingReworker) RequestWorkItemChanges(_ context.Context, _, canonicalID, author, text string) error {
	r.calls++
	r.canonicalID = canonicalID
	r.author = author
	r.text = text
	return nil
}

func checkTestDispatcher(status string) (*SourceEventDispatcher, *fakeCheckWorkStore, *recordingReworker, *Source, *SourceIssuePRLink) {
	healthy := status
	head := &graph.GraphObject{
		CanonicalID: uuid.New(), Type: "GitHubIssue", Status: &healthy,
		Properties: map[string]any{"status": status},
	}
	store := &fakeCheckWorkStore{head: head}
	reworker := &recordingReworker{}
	d := &SourceEventDispatcher{workObjects: store, reworker: reworker}
	src := &Source{ID: uuid.New(), ProjectID: uuid.New()}
	link := &SourceIssuePRLink{
		ProjectID: src.ProjectID, Repo: "owner/repo", PRNumber: 77, IssueNumber: 5,
		IssueSourceID: src.ID, State: "open", HeadSHA: "head-1",
	}
	return d, store, reworker, src, link
}

func TestMirrorCheckStateFailureDispatchesExactlyOneRework(t *testing.T) {
	d, store, reworker, src, link := checkTestDispatcher("review")
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "failure", failedNames: []string{"build"}}
	require.NoError(t, d.mirrorCheckState(context.Background(), src, link, obs))

	require.Equal(t, 1, reworker.calls, "a suite failure must enqueue exactly one rework")
	require.Equal(t, store.head.CanonicalID.String(), reworker.canonicalID)
	require.Equal(t, "ci", reworker.author)
	require.Contains(t, reworker.text, "build")
	require.NotNil(t, store.lastReq)
	require.Equal(t, "GitHubIssue", store.lastReq.Type)
	require.Equal(t, "failure", store.lastReq.Properties[checksStateProperty])
	require.Equal(t, "head-1", store.lastReq.Properties[checksHeadSHAProperty])
	require.Equal(t, "review", store.lastReq.Properties["status"], "mirroring must not move the item itself")
}

func TestMirrorCheckStateSuccessDoesNotDispatch(t *testing.T) {
	d, store, reworker, src, link := checkTestDispatcher("review")
	obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "success"}
	require.NoError(t, d.mirrorCheckState(context.Background(), src, link, obs))

	require.Zero(t, reworker.calls)
	require.Equal(t, "success", store.lastReq.Properties[checksStateProperty])
}

func TestMirrorCheckStateCheckRunNeverDispatches(t *testing.T) {
	d, store, reworker, src, link := checkTestDispatcher("review")
	obs := checkObservation{kind: "check_run", headSHA: "head-1", conclusion: "failure", runName: "build"}
	require.NoError(t, d.mirrorCheckState(context.Background(), src, link, obs))

	require.Zero(t, reworker.calls)
	require.Equal(t, "failure", store.lastReq.Properties[checksStateProperty])
	require.Equal(t, []any{"build"}, store.lastReq.Properties[checksFailedProperty])
}

func TestMirrorCheckStateTerminalItemDoesNotDispatch(t *testing.T) {
	for _, status := range []string{"done", "cancelled", "blocked", "revision", "ready"} {
		d, store, reworker, src, link := checkTestDispatcher(status)
		obs := checkObservation{kind: "check_suite", headSHA: "head-1", conclusion: "timed_out"}
		require.NoError(t, d.mirrorCheckState(context.Background(), src, link, obs), status)
		require.Zero(t, reworker.calls, "status %q must not dispatch", status)
		require.Equal(t, status, store.lastReq.Properties["status"], "mirroring must preserve the item's status")
	}
}
