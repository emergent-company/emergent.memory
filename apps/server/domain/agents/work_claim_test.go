package agents

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

type recordingWorkIssueClaimer struct {
	calls  int
	last   WorkIssueClaimRequest
	result *WorkIssueClaim
	err    error
}

func (f *recordingWorkIssueClaimer) ClaimWorkIssue(_ context.Context, req WorkIssueClaimRequest) (*WorkIssueClaim, error) {
	f.calls++
	f.last = req
	return f.result, f.err
}

func issueClaimHead(props map[string]any) *graph.WorkObjectHead {
	return &graph.WorkObjectHead{CanonicalID: "obj-1", Type: "GitHubIssue", Properties: props}
}

func dispatchedIssueHead() *graph.WorkObjectHead {
	return issueClaimHead(map[string]any{
		"source_trigger_id": "trigger-1",
		"source_id":         "source-1",
		"repo":              "owner/repo",
		"issue_number":      float64(737),
	})
}

func claimTestResolver() fakeWorkInvocationResolver {
	return fakeWorkInvocationResolver{rows: map[string]*SourceTriggerRow{
		"trigger-1": {TriggerID: "trigger-1", SourceID: "source-1", AgentName: "coding"},
	}}
}

func TestClaimWorkIssueSkipsWithoutAClaimer(t *testing.T) {
	degraded, mayStart := claimWorkIssue(context.Background(), nil, claimTestResolver(), nil, "project-1", "GitHubIssue", "coding", dispatchedIssueHead())
	require.True(t, mayStart)
	require.Empty(t, degraded)
}

// A backfilled issue has no proven trigger row, so the bulk-backfill path never
// touches GitHub (issue #1729).
func TestClaimWorkIssueLeavesBackfillOffline(t *testing.T) {
	claimer := &recordingWorkIssueClaimer{result: &WorkIssueClaim{Foreign: true}}
	head := issueClaimHead(map[string]any{"repo": "owner/repo", "issue_number": float64(7)})
	degraded, mayStart := claimWorkIssue(context.Background(), claimer, claimTestResolver(), nil, "project-1", "GitHubIssue", "coding", head)
	require.True(t, mayStart)
	require.Empty(t, degraded)
	require.Zero(t, claimer.calls, "a backfilled issue must never be claimed")
}

func TestClaimWorkIssueSkipsNonIssueObjects(t *testing.T) {
	claimer := &recordingWorkIssueClaimer{result: &WorkIssueClaim{Foreign: true}}
	head := issueClaimHead(map[string]any{"source_trigger_id": "trigger-1", "source_id": "source-1"})
	_, mayStart := claimWorkIssue(context.Background(), claimer, claimTestResolver(), nil, "project-1", "ResearchRequest", "coding", head)
	require.True(t, mayStart)
	require.Zero(t, claimer.calls)
}

func TestClaimWorkIssueClaimsTheProvenTrigger(t *testing.T) {
	claimer := &recordingWorkIssueClaimer{result: &WorkIssueClaim{Degraded: "sources: add issue claim labels: status: in-progress"}}
	degraded, mayStart := claimWorkIssue(context.Background(), claimer, claimTestResolver(), slog.New(slog.NewTextHandler(io.Discard, nil)), "project-1", "GitHubIssue", "coding", dispatchedIssueHead())
	require.True(t, mayStart, "a degraded claim write must not cancel the run (issue #1438)")
	require.Equal(t, "sources: add issue claim labels: status: in-progress", degraded)
	require.Equal(t, 1, claimer.calls)
	require.Equal(t, WorkIssueClaimRequest{
		ProjectID:   "project-1",
		SourceID:    "source-1",
		TriggerID:   "trigger-1",
		AgentName:   "coding",
		Repo:        "owner/repo",
		IssueNumber: 737,
	}, claimer.last)
}

// A peer claim confirmed against the live issue at run start must stop the run:
// that is the same verdict skipForeignIssueClaim reaches from the mirror, now
// checked at the moment it matters (issue #1729).
func TestClaimWorkIssueStopsOnForeignClaim(t *testing.T) {
	claimer := &recordingWorkIssueClaimer{result: &WorkIssueClaim{Configured: true, Foreign: true}}
	degraded, mayStart := claimWorkIssue(context.Background(), claimer, claimTestResolver(), nil, "project-1", "GitHubIssue", "coding", dispatchedIssueHead())
	require.False(t, mayStart)
	require.Empty(t, degraded)
	require.Equal(t, 1, claimer.calls)
}

// Without a live read the item cannot be proven to be the only owner, so the
// dispatch fails closed and the reconciler retries the ready item later.
func TestClaimWorkIssueFailsClosedOnError(t *testing.T) {
	claimer := &recordingWorkIssueClaimer{err: errors.New("github unavailable")}
	_, mayStart := claimWorkIssue(context.Background(), claimer, claimTestResolver(), nil, "project-1", "GitHubIssue", "coding", dispatchedIssueHead())
	require.False(t, mayStart)
}

func TestClaimWorkIssueSkipsItemWithoutGitHubCoordinate(t *testing.T) {
	claimer := &recordingWorkIssueClaimer{result: &WorkIssueClaim{Foreign: true}}
	head := issueClaimHead(map[string]any{"source_trigger_id": "trigger-1", "source_id": "source-1"})
	_, mayStart := claimWorkIssue(context.Background(), claimer, claimTestResolver(), nil, "project-1", "GitHubIssue", "coding", head)
	require.True(t, mayStart)
	require.Zero(t, claimer.calls)
}
