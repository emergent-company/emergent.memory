package skills

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// recordingProposalNotifier captures the staged-proposal announcements a
// CaptureService makes.
type recordingProposalNotifier struct {
	calls []struct {
		projectID, agentName, proposalID, kind, name string
	}
}

func (n *recordingProposalNotifier) NotifySkillProposal(_ context.Context, projectID, agentName, proposalID, kind, name string) {
	n.calls = append(n.calls, struct{ projectID, agentName, proposalID, kind, name string }{
		projectID, agentName, proposalID, kind, name,
	})
}

func newCaptureTestService(t *testing.T, repo *Repository, notifier ProposalNotifier) *CaptureService {
	t.Helper()
	cs := NewCaptureService(repo, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	cs.SetNotifier(notifier)
	return cs
}

func seedReview(t *testing.T, repo *Repository, projectID uuid.UUID, agentID uuid.UUID, agentName string) *SkillReview {
	t.Helper()
	r := &SkillReview{
		ProjectID: projectID,
		AgentID:   &agentID,
		AgentName: agentName,
		Status:    ReviewStatusRunning,
		Model:     "test-model",
		Input:     map[string]any{},
	}
	require.NoError(t, repo.CreateReview(context.Background(), r))
	return r
}

// TestStageCandidate_NotifiesStagedProposal pins the suggest-mode path: a
// proposal left pending announces exactly one staged event, and the store
// announces no skill because no skill was written.
func TestStageCandidate_NotifiesStagedProposal(t *testing.T) {
	repo, db := newTestRepo(t)
	notifications := &recordingNotifier{}
	repo.notifier = notifications
	agentName := "coding"
	proposals := &recordingProposalNotifier{}
	cs := newCaptureTestService(t, repo, proposals)

	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)
	agentID := uuid.New()
	review := seedReview(t, repo, pid, agentID, agentName)

	cfg := &ProjectSkillCaptureConfig{Mode: SkillCaptureSuggest}
	c := reviewCandidate{
		Action:      ProposalKindCreate,
		Name:        "empty results",
		Description: "What to do when a search returns nothing",
		Content:     "# Empty results\n\nWiden the query, then say what you tried.\n",
		Confidence:  0.9,
	}

	staged := cs.stageCandidate(context.Background(), review, cfg, c, map[string]*Skill{}, agentName)
	require.True(t, staged, "a clean candidate in suggest mode is staged")

	require.Len(t, proposals.calls, 1, "a pending proposal announces exactly once")
	got := proposals.calls[0]
	require.Equal(t, projectID, got.projectID)
	require.Equal(t, agentName, got.agentName)
	require.Equal(t, ProposalKindCreate, got.kind)
	require.NotEmpty(t, got.proposalID)
	require.Equal(t, "coding.empty-results", got.name)

	require.Empty(t, notifications.events,
		"nothing was written to the library, so the store must not announce a skill")
}

// TestStageCandidate_AutoApplyAnnouncesSkillNotProposal pins the other branch:
// when the proposal is auto-applied, the store's create announcement is the one
// notification and no staged event is written for the same proposal — one
// capture never produces two rows.
func TestStageCandidate_AutoApplyAnnouncesSkillNotProposal(t *testing.T) {
	repo, db := newTestRepo(t)
	notifications := &recordingNotifier{}
	repo.notifier = notifications
	agentName := "coding"
	proposals := &recordingProposalNotifier{}
	cs := newCaptureTestService(t, repo, proposals)
	cs.SetProposalService(NewProposalService(repo, slog.Default()))

	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)
	agentID := uuid.New()
	review := seedReview(t, repo, pid, agentID, agentName)

	// Earned trust: one human-approved proposal for this agent unlocks
	// auto-apply. It is backdated because the per-agent daily create cap (one)
	// counts applications, and a fresh approval would consume today's slot.
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO kb.skill_proposals
			(project_id, agent_id, agent_name, kind, name, description, content, status, auto_applied, applied_at)
		 VALUES (?, ?, ?, 'create', 'coding.previous', 'd', 'c', 'applied', false, now() - interval '3 days')`,
		projectID, agentID, agentName)
	require.NoError(t, err)

	cfg := &ProjectSkillCaptureConfig{Mode: SkillCaptureAuto, AutoApply: true}
	c := reviewCandidate{
		Action:      ProposalKindCreate,
		Name:        "retry policy",
		Description: "Retry with backoff instead of failing fast",
		Content:     "# Retry\n\nBack off exponentially, then fail with the attempt count.\n",
		Confidence:  0.95,
	}

	staged := cs.stageCandidate(context.Background(), review, cfg, c, map[string]*Skill{}, agentName)
	require.True(t, staged)

	require.Empty(t, proposals.calls,
		"an auto-applied proposal must not also announce itself as pending")
	require.Len(t, notifications.events, 1, "the applied skill announces exactly once")
	require.Equal(t, SkillEventCreated, notifications.events[0].EventKey)
	require.Equal(t, "coding.retry-policy", notifications.events[0].SkillName)
}
