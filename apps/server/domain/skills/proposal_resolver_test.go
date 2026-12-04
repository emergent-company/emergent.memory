package skills

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingProposalResolver records the proposals whose staged inbox row was
// resolved, and can be told to fail so the swallow path is exercised.
type recordingProposalResolver struct {
	projects  []string
	proposals []string
	remaining []int
	err       error
}

func (r *recordingProposalResolver) ResolveSkillProposal(_ context.Context, projectID, proposalID string, remaining int) error {
	r.projects = append(r.projects, projectID)
	r.proposals = append(r.proposals, proposalID)
	r.remaining = append(r.remaining, remaining)
	return r.err
}

// TestResolveProposalCallsResolverAndSwallowsFailure pins the seam itself: a
// decision calls the resolver with the proposal's project and id, a missing
// resolver is silent, and a resolver failure never turns a committed decision
// into a failed review.
func TestResolveProposalCallsResolverAndSwallowsFailure(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx := context.Background()
	p := &SkillProposal{ID: uuid.New(), ProjectID: uuid.New()}

	noResolver := NewProposalService(nil, log)
	require.NotPanics(t, func() { noResolver.resolveProposal(ctx, p) })

	rec := &recordingProposalResolver{}
	svc := NewProposalService(nil, log)
	svc.SetResolver(rec)
	svc.resolveProposal(ctx, p)
	require.Equal(t, []string{p.ProjectID.String()}, rec.projects)
	require.Equal(t, []string{p.ID.String()}, rec.proposals)
	require.Equal(t, []int{-1}, rec.remaining,
		"a service with no repository cannot know the depth and must report unknown")

	failing := &recordingProposalResolver{err: errors.New("notifications down")}
	svc.SetResolver(failing)
	require.NotPanics(t, func() { svc.resolveProposal(ctx, p) },
		"a failed resolve must not fail the review that already committed")
}

// TestProposal_DecisionResolvesStagedNotification is the integration guard: the
// human approve and reject paths must both clear the action-required row the
// capture loop raised, or it stays in the inbox forever.
func TestProposal_DecisionResolvesStagedNotification(t *testing.T) {
	repo, db := newTestRepo(t)
	ctx := context.Background()
	_, projectID := seedProject(t, db)
	pid := uuid.MustParse(projectID)

	proposals := NewProposalService(repo, slog.Default())
	resolver := &recordingProposalResolver{}
	proposals.SetResolver(resolver)

	create := &SkillProposal{
		ProjectID:   pid,
		AgentName:   "coding",
		Kind:        ProposalKindCreate,
		Name:        "coding.resolve-on-approve",
		Description: "d",
		Content:     "# Approve me\n",
		Source:      ProposalSourceBackground,
		Status:      ProposalStatusPending,
		Confidence:  0.9,
	}
	require.NoError(t, repo.CreateProposal(ctx, create))
	_, err := proposals.Approve(ctx, pid, create.ID, uuid.New(), "")
	require.NoError(t, err)
	require.Equal(t, []string{create.ID.String()}, resolver.proposals)
	require.Equal(t, []int{0}, resolver.remaining, "the only pending proposal was just approved")

	reject := &SkillProposal{
		ProjectID:   pid,
		AgentName:   "coding",
		Kind:        ProposalKindCreate,
		Name:        "coding.resolve-on-reject",
		Description: "d",
		Content:     "# Reject me\n",
		Source:      ProposalSourceBackground,
		Status:      ProposalStatusPending,
		Confidence:  0.9,
	}
	require.NoError(t, repo.CreateProposal(ctx, reject))
	require.NoError(t, proposals.Reject(ctx, pid, reject.ID, uuid.New(), "not useful"))
	assert.Equal(t, []string{create.ID.String(), reject.ID.String()}, resolver.proposals)
	assert.Equal(t, []string{projectID, projectID}, resolver.projects)
	assert.Equal(t, []int{0, 0}, resolver.remaining)
}
