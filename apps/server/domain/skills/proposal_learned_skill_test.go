package skills

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// recordingLearnedSkillEnabler records which agent's loader was enabled, and can
// be told to fail so the swallow path is exercised.
type recordingLearnedSkillEnabler struct {
	projects []string
	agents   []string
	err      error
}

func (e *recordingLearnedSkillEnabler) EnsureLoadsLearnedSkills(_ context.Context, projectID, agentID uuid.UUID) error {
	e.projects = append(e.projects, projectID.String())
	e.agents = append(e.agents, agentID.String())
	return e.err
}

// TestEnsureLoadsLearnedSkillsGuards pins the seam itself: only a capture with
// an owning agent asks for the loader, a missing enabler is silent, and a
// failure never turns a committed apply into a failed review.
func TestEnsureLoadsLearnedSkillsGuards(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	projectID, agentID := uuid.New(), uuid.New()

	rec := &recordingLearnedSkillEnabler{}
	svc := NewProposalService(nil, log)
	svc.SetLearnedSkillEnabler(rec)

	// No enabler wired: nothing to do, no panic.
	require.NotPanics(t, func() {
		NewProposalService(nil, log).ensureLoadsLearnedSkills(ctx, &SkillProposal{ProjectID: projectID, AgentID: &agentID, Kind: ProposalKindCreate})
	})
	// No proposal, and an agentless proposal (an install or a human create).
	svc.ensureLoadsLearnedSkills(ctx, nil)
	svc.ensureLoadsLearnedSkills(ctx, &SkillProposal{ProjectID: projectID, Kind: ProposalKindCreate})
	// A delete has nothing to load, and an install is never a capture.
	svc.ensureLoadsLearnedSkills(ctx, &SkillProposal{ProjectID: projectID, AgentID: &agentID, Kind: ProposalKindDelete})
	svc.ensureLoadsLearnedSkills(ctx, &SkillProposal{ProjectID: projectID, AgentID: &agentID, Kind: ProposalKindInstall})
	require.Empty(t, rec.agents)

	// A capture with an owning agent is the one case that flips the loader.
	svc.ensureLoadsLearnedSkills(ctx, &SkillProposal{ProjectID: projectID, AgentID: &agentID, Kind: ProposalKindCreate})
	require.Equal(t, []string{agentID.String()}, rec.agents)
	require.Equal(t, []string{projectID.String()}, rec.projects)

	failing := &recordingLearnedSkillEnabler{err: errors.New("definitions table down")}
	svc.SetLearnedSkillEnabler(failing)
	require.NotPanics(t, func() {
		svc.ensureLoadsLearnedSkills(ctx, &SkillProposal{ProjectID: projectID, AgentID: &agentID, Kind: ProposalKindPatch})
	}, "a failed flip must not fail the review that already committed")
}

// TestApproveEnablesTheLearningAgentsLoader is the invariant end to end: a
// reviewer accepting a capture is the only configuration step, so the apply
// path (human and auto alike) must turn the agent's loader on.
func TestApproveEnablesTheLearningAgentsLoader(t *testing.T) {
	repo, db := newTestRepo(t)
	ctx := context.Background()
	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)
	agentID := uuid.New()

	proposals := NewProposalService(repo, slog.Default())
	enabler := &recordingLearnedSkillEnabler{}
	proposals.SetLearnedSkillEnabler(enabler)

	human := &SkillProposal{
		ProjectID:   pid,
		AgentID:     &agentID,
		AgentName:   "coding",
		Kind:        ProposalKindCreate,
		Name:        "coding.human-approved",
		Description: "d",
		Content:     "# Learned\n",
		Source:      ProposalSourceBackground,
		Status:      ProposalStatusPending,
		Confidence:  0.9,
	}
	require.NoError(t, repo.CreateProposal(ctx, human))
	_, err := proposals.Approve(ctx, pid, human.ID, uuid.New(), "")
	require.NoError(t, err)

	auto := &SkillProposal{
		ProjectID:   pid,
		AgentID:     &agentID,
		AgentName:   "coding",
		Kind:        ProposalKindCreate,
		Name:        "coding.auto-approved",
		Description: "d",
		Content:     "# Learned again\n",
		Source:      ProposalSourceBackground,
		Status:      ProposalStatusPending,
		Confidence:  0.95,
	}
	require.NoError(t, repo.CreateProposal(ctx, auto))
	_, err = proposals.Apply(ctx, auto, nil, true)
	require.NoError(t, err)

	require.Equal(t, []string{agentID.String(), agentID.String()}, enabler.agents,
		"both the human approve and the auto-apply path must enable the loader")
	require.Equal(t, []string{projectID, projectID}, enabler.projects)

	// An agentless proposal applies without asking for a loader it does not have.
	agentless := &SkillProposal{
		ProjectID:   pid,
		AgentName:   "",
		Kind:        ProposalKindCreate,
		Name:        "hand-written",
		Description: "d",
		Content:     "# By hand\n",
		Source:      ProposalSourceForeground,
		Status:      ProposalStatusPending,
		Confidence:  1,
	}
	require.NoError(t, repo.CreateProposal(ctx, agentless))
	_, err = proposals.Approve(ctx, pid, agentless.ID, uuid.New(), "")
	require.NoError(t, err)
	require.Len(t, enabler.agents, 2, "an agentless create has no loader to enable")
}
