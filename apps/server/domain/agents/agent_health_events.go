package agents

import (
	"context"
	"log/slog"

	"github.com/emergent-company/emergent.memory/domain/events"
)

// NewAgentHealthEventPublisher returns the repository health listener that
// turns an agent health change into the agent.updated event the work board's
// live stream listens for.
//
// The listener reloads the row rather than trusting the caller's copy: the
// circuit breaker writes enabled/disabled_reason through the repository, the
// counter methods write only one column, and the API edit changes several — the
// row is the one place all of them agree. A failed reload is logged and
// publishes nothing; a stale event is worse than none, because the stream
// resolves the readout from the newest state anyway and the heartbeat is still
// the fallback.
func NewAgentHealthEventPublisher(repo *Repository, svc *events.Service, log *slog.Logger) AgentHealthListener {
	return func(ctx context.Context, agentID string) {
		if repo == nil || svc == nil || agentID == "" {
			return
		}
		agent, err := repo.FindByID(ctx, agentID, nil)
		if err != nil {
			if log != nil {
				log.Warn("failed to reload agent for health event",
					slog.String("agent_id", agentID),
					slog.String("error", err.Error()),
				)
			}
			return
		}
		if agent == nil {
			// The row is gone (a delete racing the notification): nothing to
			// publish.
			return
		}
		emitAgentHealthEvent(ctx, svc, agent)
	}
}

// emitAgentHealthEvent publishes the facts the work board's health readout is
// resolved from, so a consumer can act on the event without a second read. The
// stream still re-reads the agent list, because the readout joins the newest run
// history; the payload is the signal and its facts, not a replacement for the
// projection.
func emitAgentHealthEvent(ctx context.Context, svc *events.Service, agent *Agent) {
	if svc == nil || agent == nil || agent.ID == "" || agent.ProjectID == "" {
		return
	}
	data := map[string]any{
		"name":                agent.Name,
		"enabled":             agent.Enabled,
		"consecutiveFailures": agent.ConsecutiveFailures,
		"triggerType":         string(agent.TriggerType),
	}
	if agent.DisabledReason != nil {
		data["disabledReason"] = *agent.DisabledReason
	}
	svc.EmitAgentUpdated(ctx, agent.ID, agent.ProjectID, &events.EmitOptions{Data: data})
}
