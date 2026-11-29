package skills

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// recordingNotifier captures the lifecycle events a repository announces.
type recordingNotifier struct {
	events   []SkillEventNotice
	projects []string
	err      error
}

func (n *recordingNotifier) NotifySkillEvent(_ context.Context, projectID string, notice SkillEventNotice) error {
	n.projects = append(n.projects, projectID)
	n.events = append(n.events, notice)
	return n.err
}

func testRepository(n SkillEventNotifier) *Repository {
	return NewRepository(nil, slog.New(slog.NewTextHandler(io.Discard, nil)), WithNotifier(n))
}

func projectSkill(t *testing.T, projectID string) *Skill {
	t.Helper()
	return &Skill{
		ID:          uuid.New(),
		Name:        "coding.probe",
		Description: "d",
		Content:     "c",
		ProjectID:   &projectID,
	}
}

// TestAnnounceSkipsGlobalAndMissingNotifier pins the two silent cases: a global
// skill has no project members to fan out to, and a process without the
// notifications domain (CLI, dev MCP, tests) must not panic or write.
func TestAnnounceSkipsGlobalAndMissingNotifier(t *testing.T) {
	ctx := context.Background()

	noNotifier := testRepository(nil)
	sk := projectSkill(t, uuid.NewString())
	noNotifier.announce(ctx, SkillEventCreated, sk) // must not panic

	withNotifier := &recordingNotifier{}
	global := projectSkill(t, uuid.NewString())
	global.ProjectID = nil
	testRepository(withNotifier).announce(ctx, SkillEventCreated, global)
	require.Empty(t, withNotifier.events, "a global skill must not announce")

	empty := projectSkill(t, uuid.NewString())
	empty.ProjectID = new(string)
	testRepository(withNotifier).announce(ctx, SkillEventCreated, empty)
	require.Empty(t, withNotifier.events, "an empty project id must not announce")
}

// TestAnnounceAgentAuthorship pins the message a captured skill produces: the
// author comes from provenance and is named as an agent.
func TestAnnounceAgentAuthorship(t *testing.T) {
	projectID := uuid.NewString()
	sk := projectSkill(t, projectID)
	sk.Metadata = &SkillMetadata{Source: SourceAgent, CreatedBy: "agent", Author: "coding"}

	n := &recordingNotifier{}
	testRepository(n).announce(context.Background(), SkillEventCreated, sk)

	require.Len(t, n.events, 1)
	require.Equal(t, []string{projectID}, n.projects)
	got := n.events[0]
	require.Equal(t, SkillEventCreated, got.EventKey)
	require.Equal(t, sk.ID.String(), got.SkillID)
	require.Equal(t, "coding.probe", got.SkillName)
	require.Equal(t, "agent", got.AuthorKind)
	require.Equal(t, "coding", got.Author)
	require.Equal(t, "coding.probe — created by agent coding", got.Message)
	require.Empty(t, got.ActorUserID, "a captured skill has no human actor")
}

// TestAnnounceMemberActor pins actor propagation from the request context: the
// fan-out must skip the member who made the write, even when their display name
// cannot be resolved (an unknown id must not fail the announcement).
func TestAnnounceMemberActor(t *testing.T) {
	projectID := uuid.NewString()
	sk := projectSkill(t, projectID)
	user := &auth.AuthUser{ID: "not-a-uuid"}

	ctx := auth.ContextWithUser(context.Background(), user)
	n := &recordingNotifier{}
	testRepository(n).announce(ctx, SkillEventUpdated, sk)

	require.Len(t, n.events, 1)
	require.Equal(t, "not-a-uuid", n.events[0].ActorUserID)
	require.Equal(t, "member", n.events[0].AuthorKind)
	require.Empty(t, n.events[0].Author, "an unresolvable display name is absent, not invented")
	require.Equal(t, "coding.probe", n.events[0].Message)
}

// TestAnnounceAgentWriteReachesTriggeringMember pins the actor carve-out for
// agent-authored writes: only a member-authored write excludes the actor, so an
// agent skill produced inside a member's session still reaches that member.
func TestAnnounceAgentWriteReachesTriggeringMember(t *testing.T) {
	projectID := uuid.NewString()
	sk := projectSkill(t, projectID)
	sk.Metadata = &SkillMetadata{Source: SourceAgent, CreatedBy: "agent", Author: "coding"}

	ctx := auth.ContextWithUser(context.Background(), &auth.AuthUser{ID: uuid.NewString()})
	n := &recordingNotifier{}
	testRepository(n).announce(ctx, SkillEventCreated, sk)

	require.Len(t, n.events, 1)
	require.Empty(t, n.events[0].ActorUserID,
		"an agent write must not exclude the member whose session triggered it")
	require.Equal(t, "coding.probe — created by agent coding", n.events[0].Message)
}

// TestAnnounceSwallowsDeliveryFailure pins that a failed announcement never
// fails the write: the skill is already committed by the time we announce.
func TestAnnounceSwallowsDeliveryFailure(t *testing.T) {
	n := &recordingNotifier{err: errors.New("boom")}
	sk := projectSkill(t, uuid.NewString())
	require.NotPanics(t, func() {
		testRepository(n).announce(context.Background(), SkillEventCreated, sk)
	})
}

// TestNewSkillNoticeTitles pins the two titles and the unattributed form.
func TestNewSkillNoticeTitles(t *testing.T) {
	sk := projectSkill(t, uuid.NewString())
	created := newSkillNotice(SkillEventCreated, sk, "", "")
	require.Equal(t, "Skill created", created.Title)
	require.Equal(t, "coding.probe", created.Message)

	updated := newSkillNotice(SkillEventUpdated, sk, "member", "Ada")
	require.Equal(t, "Skill updated", updated.Title)
	require.Equal(t, "coding.probe — updated by Ada", updated.Message)
}
