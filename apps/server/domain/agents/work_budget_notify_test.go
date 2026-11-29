package agents

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/notifications"
	"github.com/emergent-company/emergent.memory/domain/notifications/taxonomy"
)

// TestWorkBudgetParkNotification pins the alert a budget-parked dispatch raises:
// it must name the escape hatch, stay in the project inbox, and coalesce many
// parked lanes from one cap into one item per member per day.
func TestWorkBudgetParkNotification(t *testing.T) {
	const projectID = "9cc039e3-8ea3-42f0-a43d-2dda1a9f7ae9"
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	ev := WorkBudgetParkedEvent{
		ProjectID:   projectID,
		CanonicalID: "canonical-1",
		ObjectType:  "GitHubReviewLane",
		AgentID:     "agent-1",
		AgentName:   "reviewer",
		Reason:      "dispatch refused: project has exceeded its spending budget",
		Head: &graph.WorkObjectHead{
			Type:       "GitHubReviewLane",
			Properties: map[string]any{"title": "Fix the budget alert"},
		},
	}

	in, ok := workBudgetParkNotification(ev, now)
	require.True(t, ok)
	require.Equal(t, taxonomy.EventWorkBudgetParked, in.EventKey)

	entry, found := taxonomy.Lookup(in.EventKey)
	require.True(t, found, "the producer and the registry must agree on the key")
	require.Equal(t, taxonomy.ScopeProject, entry.Scope)
	require.Equal(t, taxonomy.DeliveryRequired, entry.Delivery,
		"a cap that parks every dispatch must reach the members without opt-in")

	require.Equal(t, "Agent work parked: project over budget", in.Title)
	require.Contains(t, in.Message, "reviewer")
	require.Contains(t, in.Message, "Fix the budget alert")
	require.Contains(t, in.Message, "GitHubReviewLane")
	require.Contains(t, in.Message, "exceeded its spending budget")
	require.Contains(t, in.Message, "budget_usd", "the alert must name the escape hatch")
	require.Contains(t, in.Message, "reset the budget window")
	require.Equal(t, "critical", in.Severity)
	require.Equal(t, "urgent", in.Importance)
	require.NotNil(t, in.Category)
	require.Equal(t, "budget", *in.Category)
	require.NotNil(t, in.SourceID)
	require.Equal(t, projectID, *in.SourceID)

	require.NotNil(t, in.GroupKey)
	require.Equal(t, "work-budget-park-"+projectID+"-2026-11-29", *in.GroupKey)

	// A cap that persists past the day re-alerts instead of going silent.
	nextDay, ok := workBudgetParkNotification(ev, now.Add(24*time.Hour))
	require.True(t, ok)
	require.NotEqual(t, *in.GroupKey, *nextDay.GroupKey)

	// Two different lanes parked by the same cap on the same day collapse into
	// one row through the shared group key.
	otherLane := ev
	otherLane.CanonicalID = "canonical-2"
	other, ok := workBudgetParkNotification(otherLane, now)
	require.True(t, ok)
	require.Equal(t, *in.GroupKey, *other.GroupKey)

	_, ok = workBudgetParkNotification(WorkBudgetParkedEvent{}, now)
	require.False(t, ok, "an event without a project cannot be routed to members")
}

type recordedProjectNotification struct {
	projectID string
	in        notifications.CreateInput
}

type recordingProjectNotifier struct {
	mu    sync.Mutex
	calls []recordedProjectNotification
}

func (r *recordingProjectNotifier) CreateForProjectMembers(_ context.Context, projectID string, in notifications.CreateInput, _ ...notifications.FanoutOptions) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, recordedProjectNotification{projectID: projectID, in: in})
	return nil
}

func (r *recordingProjectNotifier) snapshot() []recordedProjectNotification {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]recordedProjectNotification(nil), r.calls...)
}

// TestWorkBudgetParkNotifierFansOutToProjectMembers drives the listener entry
// point: a park must reach the project membership fan-out with the alert payload
// rather than remaining a WARN only the server log sees (#1032).
func TestWorkBudgetParkNotifierFansOutToProjectMembers(t *testing.T) {
	notifier := &recordingProjectNotifier{}
	n := NewWorkBudgetParkNotifier(notifier, testAgentLogger())
	n.now = func() time.Time { return time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC) }

	n.OnWorkBudgetParked(context.Background(), WorkBudgetParkedEvent{
		ProjectID:   "project-1",
		CanonicalID: "canonical-1",
		ObjectType:  "GitHubReviewLane",
		AgentName:   "reviewer",
	})

	require.Eventually(t, func() bool { return len(notifier.snapshot()) == 1 }, time.Second, 10*time.Millisecond)
	call := notifier.snapshot()[0]
	require.Equal(t, "project-1", call.projectID)
	require.Equal(t, taxonomy.EventWorkBudgetParked, call.in.EventKey)
	require.Contains(t, call.in.Message, "budget_usd")
}

// TestWorkBudgetParkNotifierNilSafe keeps the optional wiring safe: an app with
// no notifications service must not panic on a budget park.
func TestWorkBudgetParkNotifierNilSafe(t *testing.T) {
	var nilNotifier *WorkBudgetParkNotifier
	nilNotifier.OnWorkBudgetParked(context.Background(), WorkBudgetParkedEvent{ProjectID: "p"})

	NewWorkBudgetParkNotifier(nil, testAgentLogger()).OnWorkBudgetParked(context.Background(), WorkBudgetParkedEvent{ProjectID: "p"})
}
