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

type reviewStatusRecorder struct {
	status string
}

func (r *reviewStatusRecorder) UpdateWorkObjectStatus(_ context.Context, _, _, status, _ string) (bool, error) {
	r.status = status
	return true, nil
}

// TestReviewSubmitDoesNotRequestReworkForLinkedIssue pins the source/sync
// boundary: a CHANGES_REQUESTED verdict is a fact only. The source handler has no
// rework path at all; how a blocking verdict is acted on lives in the project's
// agent/work configuration.
func TestReviewSubmitDoesNotRequestReworkForLinkedIssue(t *testing.T) {
	api := newReviewToolsAPI(t)
	client := githubapp.NewClient(api.url, "ghs_test", api.server.Client())
	head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	lane := &reviewStatusRecorder{}
	h := &ReviewToolHandler{workItems: lane}
	ctx := mcp.ContextWithWorkObjectID(mcp.ContextWithNewToolResultCache(context.Background()), "lane-1")
	_, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil, map[string]any{
		"repo": "owner/repo", "number": float64(7), "head_sha": head,
	})
	require.NoError(t, err)
	_, err = h.executeReviewSubmit(ctx, client, uuid.NewString(), "owner/repo", nil, reviewSubmitArgs(head, "CHANGES_REQUESTED", "fix the bug"))
	require.NoError(t, err)
	require.Equal(t, "revision", lane.status, "the review lane is finalized from the verdict")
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

func reviewResolvedSource() *resolvedReviewSource {
	return &resolvedReviewSource{source: &Source{ID: uuid.New()}}
}

// TestReviewSubmitStoresVerdictFact pins the fact/rule split: a blocking verdict
// is stored on the pull-request object (status changes_requested, bounded to the
// reviewed head). The source never enqueues a competing rework run; a configured
// work rule consumes the fact.
func TestReviewSubmitStoresVerdictFact(t *testing.T) {
	api := newReviewToolsAPI(t)
	client := githubapp.NewClient(api.url, "ghs_test", api.server.Client())
	head := strings.Repeat("a", 40)
	facts := &reviewFactRecorder{store: true}
	h := &ReviewToolHandler{
		workItems:  &reviewStatusRecorder{},
		factWriter: facts,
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
}

// TestReviewSubmitLeavesReworkToRulesWhenFactRefused pins that even a refused
// fact write (a superseded head) does not revive a source-side fallback: the
// source records facts and finalizes its own lane, never enqueues rework.
func TestReviewSubmitLeavesReworkToRulesWhenFactRefused(t *testing.T) {
	api := newReviewToolsAPI(t)
	client := githubapp.NewClient(api.url, "ghs_test", api.server.Client())
	head := strings.Repeat("a", 40)
	facts := &reviewFactRecorder{store: false}
	lane := &reviewStatusRecorder{}
	h := &ReviewToolHandler{
		workItems:  lane,
		factWriter: facts,
	}
	ctx := mcp.ContextWithWorkObjectID(mcp.ContextWithNewToolResultCache(context.Background()), "lane-1")
	_, err := h.executePRDiff(ctx, client, "project-1", "owner/repo", nil, map[string]any{
		"repo": "owner/repo", "number": float64(7), "head_sha": head,
	})
	require.NoError(t, err)
	_, err = h.executeReviewSubmit(ctx, client, uuid.NewString(), "owner/repo", reviewResolvedSource(),
		reviewSubmitArgs(head, "CHANGES_REQUESTED", "fix the bug"))
	require.NoError(t, err)
	require.True(t, facts.called)
	require.Equal(t, "revision", lane.status)
}
