package sources

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/mcp"
	"github.com/emergent-company/emergent.memory/domain/provider"
)

// fakeReviewGate is the review aggregator the review tool drives, reduced to a
// fixed aggregate status. The tool's gate branches only read the status and the
// reviewer snapshot, so a fake pins the verdict-to-marker mapping of every
// branch without a database (#1406).
type fakeReviewGate struct {
	status   string
	err      error
	verdicts []string
}

func (f *fakeReviewGate) RecordVerdict(_ context.Context, projectID uuid.UUID, subjectType, subjectRef, headSHA, reviewerAgentID, reviewerName, verdict, _ string) (*ReviewGate, error) {
	f.verdicts = append(f.verdicts, verdict)
	if f.err != nil {
		return nil, f.err
	}
	return &ReviewGate{
		ProjectID:         projectID,
		SubjectType:       subjectType,
		SubjectRef:        subjectRef,
		HeadSHA:           headSHA,
		RequiredReviewers: []ReviewReviewer{{AgentID: reviewerAgentID, Name: reviewerName}},
		MinReviewers:      1,
		Status:            f.status,
	}, nil
}

func (f *fakeReviewGate) MarkUnapprovable(context.Context, uuid.UUID, string, string, string, string) (*ReviewGate, error) {
	return nil, ErrReviewGateNotFound
}

func (f *fakeReviewGate) MarkAncestryOnly(context.Context, uuid.UUID, string, string, string, ReviewAncestryEvidence, string) (*ReviewGate, error) {
	return nil, ErrReviewGateNotFound
}

// fakeReviewerRuns identifies a reviewer agent for the run in context, which is
// what routes a verdict through the gate instead of the legacy path.
type fakeReviewerRuns struct {
	agentID string
	name    string
}

func (f fakeReviewerRuns) FindRunByIDForProject(context.Context, string, string) (*agents.AgentRun, error) {
	return &agents.AgentRun{AgentID: f.agentID}, nil
}

func (f fakeReviewerRuns) FindByID(context.Context, string, *string) (*agents.Agent, error) {
	return &agents.Agent{ID: f.agentID, Name: f.name}, nil
}

// gateMarkerHandler wires a handler to the fake GitHub API and the supplied
// review gate. It is the gate-branch counterpart of reviewToolsFixture, without
// the database: the review tool's post-verdict path never touches it.
func gateMarkerHandler(t *testing.T, gate reviewGateRecorder, logBuf *bytes.Buffer) (*ReviewToolHandler, *reviewToolsAPI, context.Context) {
	t.Helper()
	api := newReviewToolsAPI(t)
	h := NewReviewToolHandler(nil, nil, slog.New(slog.NewTextHandler(logBuf, nil)))
	h.newClient = func(_, token string) *githubapp.Client {
		return githubapp.NewClient(api.url, token, api.server.Client())
	}
	// The handler keeps the repository as its issue/PR link reader; this test has
	// no database, so it drops the link lookup instead of calling into a nil repo.
	h.links = nil
	h.reviewGates = gate
	h.agentRuns = fakeReviewerRuns{agentID: uuid.New().String(), name: "review"}
	ctx := provider.ContextWithRunID(mcp.ContextWithNewToolResultCache(context.Background()), "run-gate-marker")
	return h, api, ctx
}

// submitVerdict runs one github-review-submit through the gate path and returns
// the tool result. A MERGE verdict is authorized exactly the way
// github-pr-diff authorizes it: by the run-scoped evidence key for the reviewed
// pull request head.
func submitVerdict(t *testing.T, h *ReviewToolHandler, api *reviewToolsAPI, ctx context.Context, head, verdict, summary string) error {
	t.Helper()
	if verdict == "MERGE" {
		mcp.MarkRunEvidence(ctx, diffEvidenceKey("owner/repo", 7, head))
	}
	client := h.newClient(api.url, "")
	_, err := h.executeReviewSubmit(ctx, client, uuid.New().String(), "owner/repo", &resolvedReviewSource{}, reviewSubmitArgs(head, verdict, summary))
	return err
}

// The approved gate branch posts exactly one merge-guard marker carrying the two
// header lines and nothing else. The summary belongs to the review and the
// reviewed check, which are also asserted byte-exact (#1406).
func TestReviewGateApprovedMarkerIsByteExact(t *testing.T) {
	gate := &fakeReviewGate{status: ReviewGateApproved}
	h, api, ctx := gateMarkerHandler(t, gate, &bytes.Buffer{})
	head := strings.Repeat("a", 40)

	require.NoError(t, submitVerdict(t, h, api, ctx, head, "MERGE", "looks good"))

	reviews, checks, comments := api.snapshot()
	require.Equal(t, 1, reviews, "exactly one review")
	require.Equal(t, 1, checks, "exactly one reviewed check")
	require.Equal(t, 1, comments, "exactly one merge-guard marker")
	require.Equal(t, []string{"MERGE"}, gate.verdicts)

	require.Equal(t, "Reviewed-SHA: "+head+"\nVerdict: MERGE", api.commentBody["body"],
		"the approved gate branch posts the header-only marker")
	require.NotContains(t, api.commentBody["body"], "looks good",
		"the summary belongs in the review, not the marker")

	require.Equal(t, "APPROVE", api.reviewBody["event"])
	require.Equal(t, head, api.reviewBody["commit_id"])
	require.Equal(t, "looks good", api.reviewBody["body"], "the summary rides the review")

	output := api.checkBody["output"].(map[string]any)
	require.Equal(t, "success", api.checkBody["conclusion"])
	require.Equal(t, "reviewed: all reviewers approved", output["title"])
	require.Equal(t, "looks good", output["summary"], "the summary rides the reviewed check")
}

// The changes-requested gate branch posts its own header-only marker, and a
// failed marker comment does not fail the tool call: the review is already
// posted, and a retry would post a second one. The failure is logged instead
// (#1406).
func TestReviewGateChangesRequestedMarkerIsByteExact(t *testing.T) {
	gate := &fakeReviewGate{status: ReviewGateChangesRequested}
	h, api, ctx := gateMarkerHandler(t, gate, &bytes.Buffer{})
	head := strings.Repeat("a", 40)

	require.NoError(t, submitVerdict(t, h, api, ctx, head, "CHANGES_REQUESTED", "needs work"))

	reviews, checks, comments := api.snapshot()
	require.Equal(t, 1, reviews)
	require.Equal(t, 1, checks)
	require.Equal(t, 1, comments)
	require.Equal(t, "Reviewed-SHA: "+head+"\nVerdict: CHANGES_REQUESTED", api.commentBody["body"],
		"the changes-requested gate branch posts the header-only marker")
	require.NotContains(t, api.commentBody["body"], "needs work")

	require.Equal(t, "REQUEST_CHANGES", api.reviewBody["event"])
	require.Equal(t, "needs work", api.reviewBody["body"])
	output := api.checkBody["output"].(map[string]any)
	require.Equal(t, "failure", api.checkBody["conclusion"])
	require.Equal(t, "reviewed: changes requested", output["title"])
	require.Equal(t, "needs work", output["summary"])
}

func TestReviewGateChangesRequestedMarkerFailureIsLoggedNotReturned(t *testing.T) {
	var logBuf bytes.Buffer
	gate := &fakeReviewGate{status: ReviewGateChangesRequested}
	h, api, ctx := gateMarkerHandler(t, gate, &logBuf)
	head := strings.Repeat("a", 40)
	api.setCommentFailStatus(500)

	require.NoError(t, submitVerdict(t, h, api, ctx, head, "CHANGES_REQUESTED", "needs work"),
		"a failed marker comment must not fail the verdict: the rejection blocks regardless and a retry would post a second review")

	reviews, _, comments := api.snapshot()
	require.Equal(t, 1, reviews, "the review is posted exactly once, even when the marker comment fails")
	require.Zero(t, comments, "the failed comment did not land")
	require.Contains(t, logBuf.String(), "review marker comment was not posted",
		"the swallowed failure is recorded rather than dropped silently")
}

// A run that submits both verdicts must post exactly one marker per verdict:
// the regression behind #1403's predecessor was the same body posted twice. Each
// gate branch is pinned to its own byte-exact marker here, so removing either
// reviewMarker call leaves one of the counts at zero.
func TestReviewGateMarkersDoNotDuplicateAcrossVerdicts(t *testing.T) {
	gate := &fakeReviewGate{status: ReviewGateApproved}
	h, api, ctx := gateMarkerHandler(t, gate, &bytes.Buffer{})
	head := strings.Repeat("a", 40)

	require.NoError(t, submitVerdict(t, h, api, ctx, head, "MERGE", "looks good"))
	_, _, approvedComments := api.snapshot()
	require.Equal(t, 1, approvedComments)
	require.Equal(t, "Reviewed-SHA: "+head+"\nVerdict: MERGE", api.commentBody["body"])

	gate.status = ReviewGateChangesRequested
	require.NoError(t, submitVerdict(t, h, api, ctx, head, "CHANGES_REQUESTED", "needs work"))
	reviews, _, changesRequestedComments := api.snapshot()
	require.Equal(t, 2, reviews)
	require.Equal(t, 2, changesRequestedComments, "one marker per verdict, no duplicate from the previous branch")
	require.Equal(t, "Reviewed-SHA: "+head+"\nVerdict: CHANGES_REQUESTED", api.commentBody["body"])
}
