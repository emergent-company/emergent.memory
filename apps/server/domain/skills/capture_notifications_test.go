package skills

import (
	"context"
	"fmt"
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
		pending                                      int
	}
}

func (n *recordingProposalNotifier) NotifySkillProposal(_ context.Context, projectID, agentName, proposalID, kind, name string, pending int) {
	n.calls = append(n.calls, struct {
		projectID, agentName, proposalID, kind, name string
		pending                                      int
	}{
		projectID, agentName, proposalID, kind, name, pending,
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
	require.Equal(t, 1, got.pending, "the staged proposal is the one item in the queue")

	require.Empty(t, notifications.events,
		"nothing was written to the library, so the store must not announce a skill")
}

// TestStageCandidate_StopsAtPendingQueueCap pins the queue bound: once a
// project has MaxPending pending proposals, background capture drops the
// candidate instead of stacking another row on a list nobody is draining.
func TestStageCandidate_StopsAtPendingQueueCap(t *testing.T) {
	repo, db := newTestRepo(t)
	agentName := "coding"
	proposals := &recordingProposalNotifier{}
	cs := newCaptureTestService(t, repo, proposals)

	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)
	agentID := uuid.New()
	review := seedReview(t, repo, pid, agentID, agentName)

	const queueCap = 2
	for i := 0; i < queueCap; i++ {
		require.NoError(t, repo.CreateProposal(context.Background(), &SkillProposal{
			ProjectID:   pid,
			AgentName:   agentName,
			Kind:        ProposalKindCreate,
			Name:        fmt.Sprintf("coding.queued-%d", i),
			Description: "already waiting",
			Content:     "# Queued\n",
		}))
	}

	cfg := &ProjectSkillCaptureConfig{Mode: SkillCaptureSuggest, MaxPending: queueCap}
	c := reviewCandidate{
		Action:      ProposalKindCreate,
		Name:        "one too many",
		Description: "Should be dropped while the queue is full",
		Content:     "# One too many\n\nThis candidate must not be staged.\n",
		Confidence:  0.9,
	}

	staged := cs.stageCandidate(context.Background(), review, cfg, c, map[string]*Skill{}, agentName)
	require.False(t, staged, "a full review queue must not accept another candidate")
	require.Empty(t, proposals.calls, "nothing was staged, so nothing is announced")

	queued, err := repo.CountPendingProposals(context.Background(), pid)
	require.NoError(t, err)
	require.Equal(t, queueCap, queued, "the queue depth is unchanged")

	// Raising the cap lets the next candidate through, so the bound is a
	// setting and not a permanent refusal.
	cfg.MaxPending = queueCap + 1
	require.True(t, cs.stageCandidate(context.Background(), review, cfg, c, map[string]*Skill{}, agentName))
	require.Len(t, proposals.calls, 1)
	require.Equal(t, queueCap+1, proposals.calls[0].pending)
}

// TestStageCandidate_AutoApplyExemptFromQueueCap pins the exemption the cap
// needs: an auto-appliable candidate never accumulates in the queue, so a full
// queue must not silently drop a high-confidence lesson that would have been
// applied immediately.
func TestStageCandidate_AutoApplyExemptFromQueueCap(t *testing.T) {
	repo, db := newTestRepo(t)
	agentName := "coding"
	proposals := &recordingProposalNotifier{}
	cs := newCaptureTestService(t, repo, proposals)
	cs.SetProposalService(NewProposalService(repo, slog.Default()))

	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)
	agentID := uuid.New()
	review := seedReview(t, repo, pid, agentID, agentName)

	// Earned trust: a previously approved proposal unlocks auto-apply for this
	// agent (backdated, so it does not consume today's per-agent apply cap).
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO kb.skill_proposals
			(project_id, agent_id, agent_name, kind, name, description, content, status, auto_applied, applied_at)
		 VALUES (?, ?, ?, 'create', 'coding.previous', 'd', 'c', 'applied', false, now() - interval '3 days')`,
		projectID, agentID, agentName)
	require.NoError(t, err)

	// The review queue is already at its cap.
	require.NoError(t, repo.CreateProposal(context.Background(), &SkillProposal{
		ProjectID:   pid,
		AgentName:   agentName,
		Kind:        ProposalKindCreate,
		Name:        "coding.queued",
		Description: "already waiting",
		Content:     "# Queued\n",
	}))

	cfg := &ProjectSkillCaptureConfig{Mode: SkillCaptureAuto, AutoApply: true, MaxPending: 1}
	c := reviewCandidate{
		Action:      ProposalKindCreate,
		Name:        "exempt-from-cap",
		Description: "Applied immediately, so it never joins the queue",
		Content:     "# Exempt\n\nApply now instead of queueing.\n",
		Confidence:  0.95,
	}

	staged := cs.stageCandidate(context.Background(), review, cfg, c, map[string]*Skill{}, agentName)
	require.True(t, staged, "an auto-applied candidate is exempt from the pending queue cap")
	require.Empty(t, proposals.calls, "it was applied, not left pending")

	var status string
	require.NoError(t, db.NewRaw(
		`SELECT status FROM kb.skill_proposals WHERE project_id = ? AND name = ?`,
		projectID, "coding.exempt-from-cap").Scan(context.Background(), &status))
	require.Equal(t, ProposalStatusApplied, status)
}

// TestProposalDepthCounts pins the two counts apart, because they answer
// different questions and one answer must not be used for the other.
//
// Depth (`CountUndecidedProposals`, what the notification title reports) counts
// `applying`: a decision has not been made yet. Counting only `pending` let a
// queue read 0 while an apply was in flight, resolve the project's inbox row,
// and then have the apply fail behind a resolved row that nothing reopens.
//
// The cap (`CountPendingProposals`) counts only `pending`: it bounds work sitting
// in the queue. Counting `applying` there would let a crashed apply hold a slot
// until someone opened the proposals list — the only place the stale sweep runs —
// and freeze background capture in the meantime.
func TestProposalDepthCounts(t *testing.T) {
	repo, db := newTestRepo(t)
	ctx := context.Background()
	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)

	require.NoError(t, repo.CreateProposal(ctx, &SkillProposal{
		ProjectID:   pid,
		AgentName:   "coding",
		Kind:        ProposalKindCreate,
		Name:        "coding.in-flight",
		Description: "being applied right now",
		Content:     "# In flight\n",
	}))
	_, err := db.ExecContext(ctx,
		`UPDATE kb.skill_proposals SET status = ? WHERE project_id = ?`,
		ProposalStatusApplying, projectID)
	require.NoError(t, err)

	depth, err := repo.CountUndecidedProposals(ctx, pid)
	require.NoError(t, err)
	require.Equal(t, 1, depth, "an in-flight apply is still undecided work")

	queued, err := repo.CountPendingProposals(ctx, pid)
	require.NoError(t, err)
	require.Zero(t, queued, "an in-flight apply does not consume a queue slot")
}

// TestStageCandidate_AutoApplyAnnouncesSkillNotProposal pins the other half of
// the auto-apply path: when the proposal is auto-applied, the store's create
// announcement is the one notification and no staged event is written for the
// same proposal — one capture never produces two rows.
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
