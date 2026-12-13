package sources

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/mcp"
)

type reviewLinkReader struct {
	link *SourceIssuePRLink
}

func (r reviewLinkReader) FindSourceIssuePRLink(context.Context, uuid.UUID, string, int) (*SourceIssuePRLink, error) {
	return r.link, nil
}

type reviewReworkRecorder struct {
	called      bool
	canonicalID string
	text        string
}

func (r *reviewReworkRecorder) RequestWorkItemChanges(_ context.Context, _, canonicalID, _, text string) error {
	r.called = true
	r.canonicalID = canonicalID
	r.text = text
	return nil
}

type reviewStatusRecorder struct {
	status string
}

func (r *reviewStatusRecorder) UpdateWorkObjectStatus(_ context.Context, _, _, status, _ string) (bool, error) {
	r.status = status
	return true, nil
}

func TestReviewSubmitRequestsReworkForLinkedIssue(t *testing.T) {
	api := newReviewToolsAPI(t)
	client := githubapp.NewClient(api.url, "ghs_test", api.server.Client())
	head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	issueID := uuid.New()
	reworker := &reviewReworkRecorder{}
	h := &ReviewToolHandler{
		links:     reviewLinkReader{link: &SourceIssuePRLink{IssueCanonicalID: issueID}},
		workItems: &reviewStatusRecorder{},
		reworker:  reworker,
	}
	ctx := mcp.ContextWithNewToolResultCache(context.Background())
	_, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil, map[string]any{
		"repo": "owner/repo", "number": float64(7), "head_sha": head,
	})
	require.NoError(t, err)
	_, err = h.executeReviewSubmit(ctx, client, uuid.NewString(), "owner/repo", nil, reviewSubmitArgs(head, "CHANGES_REQUESTED", "fix the bug"))
	require.NoError(t, err)
	require.True(t, reworker.called)
}

// TestReviewSubmitRequestsReworkFromReviewLane pins #1091: the normal review
// path is board-dispatched (a GitHubReviewLane run), and before this fix a
// blocking verdict only moved the lane to revision. The linked coding issue
// stayed in review with no run, so the PR was stranded until a human pushed the
// fix. A CHANGES_REQUESTED verdict must always enqueue the linked issue's coding
// agent with the finding, whether or not the review run had a work object.
func TestReviewSubmitRequestsReworkFromReviewLane(t *testing.T) {
	api := newReviewToolsAPI(t)
	client := githubapp.NewClient(api.url, "ghs_test", api.server.Client())
	head := strings.Repeat("a", 40)
	issueID := uuid.New()
	lane := &reviewStatusRecorder{}
	reworker := &reviewReworkRecorder{}
	h := &ReviewToolHandler{
		links:     reviewLinkReader{link: &SourceIssuePRLink{IssueCanonicalID: issueID}},
		workItems: lane,
		reworker:  reworker,
	}
	ctx := mcp.ContextWithWorkObjectID(mcp.ContextWithNewToolResultCache(context.Background()), "lane-1")
	_, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil, map[string]any{
		"repo": "owner/repo", "number": float64(7), "head_sha": head,
	})
	require.NoError(t, err)
	_, err = h.executeReviewSubmit(ctx, client, uuid.NewString(), "owner/repo", nil,
		reviewSubmitArgs(head, "CHANGES_REQUESTED", "untrusted document text must not pick existing_entity_id"))
	require.NoError(t, err)

	require.Equal(t, "revision", lane.status, "the review lane is finalized from the verdict")
	require.True(t, reworker.called, "a blocking verdict on a review lane must enqueue the linked coding agent")
	require.Equal(t, issueID.String(), reworker.canonicalID)
	require.Contains(t, reworker.text, "existing_entity_id", "the coding run must carry the review finding")
}

// reviewFactRecorder records the verdict fact the review path stores on the
// pull-request object.
type reviewFactRecorder struct {
	called  bool
	verdict string
	headSHA string
	store   bool
}

func (r *reviewFactRecorder) RecordReviewVerdictFact(_ context.Context, _ uuid.UUID, _ string, _ graph.ExternalRefIdentity, verdict, headSHA, _ string) (bool, error) {
	r.called = true
	r.verdict = verdict
	r.headSHA = headSHA
	return r.store, nil
}

type reviewRuleReader struct {
	owns bool
}

func (r reviewRuleReader) HasWorkRulePickup(context.Context, string, string, string) (bool, error) {
	return r.owns, nil
}

func reviewResolvedSource() *resolvedReviewSource {
	return &resolvedReviewSource{source: &Source{ID: uuid.New()}}
}

// TestReviewSubmitStoresVerdictFactAndStandsDownForARule pins the fact/rule
// split: a blocking verdict is stored on the pull-request object (status
// changes_requested, bounded to the reviewed head) and a configured work rule
// that picks that status up owns rework, so the source does not enqueue a
// second, competing coding run.
func TestReviewSubmitStoresVerdictFactAndStandsDownForARule(t *testing.T) {
	api := newReviewToolsAPI(t)
	client := githubapp.NewClient(api.url, "ghs_test", api.server.Client())
	head := strings.Repeat("a", 40)
	facts := &reviewFactRecorder{store: true}
	reworker := &reviewReworkRecorder{}
	h := &ReviewToolHandler{
		links:      reviewLinkReader{link: &SourceIssuePRLink{IssueCanonicalID: uuid.New()}},
		workItems:  &reviewStatusRecorder{},
		reworker:   reworker,
		factWriter: facts,
		workRules:  reviewRuleReader{owns: true},
	}
	ctx := mcp.ContextWithNewToolResultCache(context.Background())
	_, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil, map[string]any{
		"repo": "owner/repo", "number": float64(7), "head_sha": head,
	})
	require.NoError(t, err)
	_, err = h.executeReviewSubmit(ctx, client, uuid.NewString(), "owner/repo", reviewResolvedSource(),
		reviewSubmitArgs(head, "CHANGES_REQUESTED", "fix the bug"))
	require.NoError(t, err)

	require.True(t, facts.called, "the verdict must be stored as a fact on the pull-request object")
	require.Equal(t, "CHANGES_REQUESTED", facts.verdict)
	require.Equal(t, head, facts.headSHA)
	require.False(t, reworker.called, "a work rule owns the pickup, so the source must not enqueue a second run")
}

// TestReviewSubmitFallsBackWhenNoRuleOwnsThePickup keeps the automatic path
// alive until a fix rule is configured, and when the fact write is refused (a
// superseded head): a stored fact that no rule consumes must never strand the
// finding.
func TestReviewSubmitFallsBackWhenNoRuleOwnsThePickup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		store    bool
		ruleOwns bool
	}{
		{name: "no configured rule", store: true, ruleOwns: false},
		{name: "fact refused for a superseded head", store: false, ruleOwns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newReviewToolsAPI(t)
			client := githubapp.NewClient(api.url, "ghs_test", api.server.Client())
			head := strings.Repeat("a", 40)
			facts := &reviewFactRecorder{store: tc.store}
			reworker := &reviewReworkRecorder{}
			h := &ReviewToolHandler{
				links:      reviewLinkReader{link: &SourceIssuePRLink{IssueCanonicalID: uuid.New()}},
				workItems:  &reviewStatusRecorder{},
				reworker:   reworker,
				factWriter: facts,
				workRules:  reviewRuleReader{owns: tc.ruleOwns},
			}
			ctx := mcp.ContextWithNewToolResultCache(context.Background())
			_, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil, map[string]any{
				"repo": "owner/repo", "number": float64(7), "head_sha": head,
			})
			require.NoError(t, err)
			_, err = h.executeReviewSubmit(ctx, client, uuid.NewString(), "owner/repo", reviewResolvedSource(),
				reviewSubmitArgs(head, "CHANGES_REQUESTED", "fix the bug"))
			require.NoError(t, err)
			require.True(t, facts.called)
			require.True(t, reworker.called, "the automatic path is the fallback until a rule owns rework")
		})
	}
}
