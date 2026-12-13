package agents

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/events"
	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// The work board's agent-health readout is resolved from facts that used to
// publish no event at all: an operator or the circuit breaker disabling an
// agent, and a reaction agent failing with no work item bound. These tests pin
// the agent.updated event those writes now publish, so the live board no longer
// has to poll a heartbeat to notice them (#2011).

// TestEmitAgentHealthEvent pins the payload a consumer receives: the entity/id
// identify the runtime agent, and the data carries the same facts the board's
// readout resolves, so a change can be acted on without a second read.
func TestEmitAgentHealthEvent(t *testing.T) {
	log := testAgentLogger()
	svc := events.NewService(log)
	got := make(chan events.EntityEvent, 1)
	svc.Subscribe("proj-1", func(ev events.EntityEvent) { got <- ev })

	reason := "auto-disabled after 3 consecutive failures"
	emitAgentHealthEvent(context.Background(), svc, &Agent{
		ID:                  "a1",
		ProjectID:           "proj-1",
		Name:                "worker",
		Enabled:             false,
		TriggerType:         TriggerTypeReaction,
		ConsecutiveFailures: 3,
		DisabledReason:      &reason,
	})

	select {
	case ev := <-got:
		require.Equal(t, events.EventTypeAgentUpdated, ev.Type,
			"the event must be its own type so a wildcard reaction agent listening for entity.updated is not dispatched")
		require.Equal(t, events.EntityAgent, ev.Entity)
		require.NotNil(t, ev.ID)
		require.Equal(t, "a1", *ev.ID)
		require.Equal(t, "proj-1", ev.ProjectID)
		require.Equal(t, "worker", ev.Data["name"])
		require.Equal(t, false, ev.Data["enabled"])
		require.Equal(t, 3, ev.Data["consecutiveFailures"])
		require.Equal(t, "reaction", ev.Data["triggerType"])
		require.Equal(t, reason, ev.Data["disabledReason"])
	case <-time.After(2 * time.Second):
		t.Fatal("no agent.updated event was published")
	}
}

// TestEmitAgentHealthEventWithoutProjectSkips pins the guard: the project stream
// is scoped by project id, and an event with none would be delivered to nobody.
func TestEmitAgentHealthEventWithoutProjectSkips(t *testing.T) {
	svc := events.NewService(testAgentLogger())
	got := make(chan struct{}, 1)
	svc.Subscribe("*", func(events.EntityEvent) { got <- struct{}{} })

	emitAgentHealthEvent(context.Background(), svc, &Agent{ID: "a1"})

	select {
	case <-got:
		t.Fatal("an agent without a project published an event no stream can receive")
	case <-time.After(50 * time.Millisecond):
	}
}

// TestNotifyAgentHealthChangedFansOut covers the repository fan-out the mutation
// paths use. It needs no database: the listener contract is what the API edit
// relies on after it writes an enable/disable through Update.
func TestNotifyAgentHealthChangedFansOut(t *testing.T) {
	repo := NewRepository(nil)
	var ids []string
	repo.AddAgentHealthListener(func(_ context.Context, agentID string) { ids = append(ids, agentID) })

	repo.NotifyAgentHealthChanged(context.Background(), "a1")

	require.Equal(t, []string{"a1"}, ids)
}

// TestAgentHealthRepoWritesPublishAgentUpdated is the end-to-end half: every
// repository write that changes the facts the readout resolves — the failure
// counter, the breaker's disable, enabling the agent again — must publish
// agent.updated on its own, with no work-item event to ride along with.
func TestAgentHealthRepoWritesPublishAgentUpdated(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_health_events")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "worker")
	_, err := tdb.DB.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type = 'reaction', reaction_config = '{"events":["created"]}'::jsonb WHERE id = ?`,
		agentID)
	require.NoError(t, err)

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := events.NewService(log)
	got := make(chan events.EntityEvent, 16)
	svc.Subscribe(projectID, func(ev events.EntityEvent) { got <- ev })
	repo.AddAgentHealthListener(NewAgentHealthEventPublisher(repo, svc, log))

	next := func() events.EntityEvent {
		t.Helper()
		select {
		case ev := <-got:
			require.Equal(t, events.EventTypeAgentUpdated, ev.Type)
			require.Equal(t, events.EntityAgent, ev.Entity)
			require.NotNil(t, ev.ID)
			require.Equal(t, agentID, *ev.ID)
			require.Equal(t, projectID, ev.ProjectID)
			return ev
		case <-time.After(3 * time.Second):
			t.Fatal("expected an agent.updated event")
			return events.EntityEvent{}
		}
	}

	// A failed run increments the counter: the enabled agent now carries one
	// failure, which is enough for the banner to name it even without a run row.
	require.NoError(t, repo.IncrementFailureCounter(ctx, agentID))
	ev := next()
	require.Equal(t, true, ev.Data["enabled"])
	require.Equal(t, 1, ev.Data["consecutiveFailures"])

	// The breaker disables it directly, bypassing any API handler.
	require.NoError(t, repo.DisableAgent(ctx, agentID, "auto-disabled after 2 consecutive failures"))
	ev = next()
	require.Equal(t, false, ev.Data["enabled"])
	require.Equal(t, "auto-disabled after 2 consecutive failures", ev.Data["disabledReason"])

	// Enabling it again clears both the flag and the counter, so the row must
	// disappear from the readout on the event, not on a later heartbeat.
	require.NoError(t, repo.EnableAgent(ctx, agentID))
	ev = next()
	require.Equal(t, true, ev.Data["enabled"])
	require.Equal(t, 0, ev.Data["consecutiveFailures"])
}

// TestResetFailureCounterPublishesOnlyWhenCounterMoved covers the common case:
// a healthy agent completing a run must not publish, because every connected
// board would then re-read the agent list for nothing. A real reset still does.
func TestResetFailureCounterPublishesOnlyWhenCounterMoved(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_health_reset")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "worker")

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := events.NewService(log)
	got := make(chan events.EntityEvent, 4)
	svc.Subscribe(projectID, func(ev events.EntityEvent) { got <- ev })
	repo.AddAgentHealthListener(NewAgentHealthEventPublisher(repo, svc, log))

	// Already zero: no write, no event.
	require.NoError(t, repo.ResetFailureCounter(ctx, agentID))
	select {
	case ev := <-got:
		t.Fatalf("a reset of an already-zero counter published %q", ev.Type)
	case <-time.After(100 * time.Millisecond):
	}

	_, err := tdb.DB.ExecContext(ctx, `UPDATE kb.agents SET consecutive_failures = 2 WHERE id = ?`, agentID)
	require.NoError(t, err)

	require.NoError(t, repo.ResetFailureCounter(ctx, agentID))
	select {
	case ev := <-got:
		require.Equal(t, events.EventTypeAgentUpdated, ev.Type)
		require.Equal(t, 0, ev.Data["consecutiveFailures"])
	case <-time.After(3 * time.Second):
		t.Fatal("a real counter reset published no agent.updated event")
	}
}
