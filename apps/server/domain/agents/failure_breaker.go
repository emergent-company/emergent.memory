package agents

import (
	"context"
	"fmt"
	"log/slog"
)

// defaultConsecutiveFailureThreshold is the floor applied when safeguards are
// unconfigured (and in tests that build an executor by hand). It is the value
// the worker pool used before this logic was shared.
const defaultConsecutiveFailureThreshold = 5

// recordAgentFailure increments an agent's consecutive-failure counter and trips
// the circuit breaker once the threshold is reached. It reports whether this
// failure tripped the breaker, so the caller can tear the agent's registration
// down instead of waiting for the next wake to discover it is disabled.
//
// It is a free function rather than a method because it has two callers with no
// state in common: queued runs fail in WorkerPool.executeJob, while cron runs
// and the legacy inline reaction path fail in
// TriggerService.executeTriggeredAgent, which never passes through the pool. The
// breaker used to live only on the pool, so a scheduled agent — the one shape
// that fires with nobody asking — could fail every tick for a month with
// `consecutive_failures` stuck at 0 and `enabled` still true, and neither the
// agent row nor the board's health readout said anything (#1279).
func recordAgentFailure(ctx context.Context, repo *Repository, threshold int, log *slog.Logger, agent *Agent) (tripped bool) {
	if err := repo.IncrementFailureCounter(ctx, agent.ID); err != nil {
		log.Warn("failed to increment failure counter",
			slog.String("agent_id", agent.ID),
			slog.String("error", err.Error()),
		)
		return false
	}

	// Reload so the count and the threshold test come from the database rather
	// than this goroutine's arithmetic: the increment is atomic in SQL, and two
	// concurrent failures must not both see an old value.
	updated, err := repo.FindByID(ctx, agent.ID, nil)
	if err != nil || updated == nil {
		log.Warn("failed to reload agent after failure increment", slog.String("agent_id", agent.ID))
		return false
	}

	if threshold <= 0 {
		threshold = defaultConsecutiveFailureThreshold
	}
	if updated.ConsecutiveFailures < threshold {
		return false
	}
	reason := fmt.Sprintf("auto-disabled after %d consecutive failures", updated.ConsecutiveFailures)
	log.Error("auto-disabling agent due to consecutive failures",
		slog.String("agent_id", agent.ID),
		slog.String("agent_name", updated.Name),
		slog.String("trigger_type", string(updated.TriggerType)),
		slog.Int("consecutive_failures", updated.ConsecutiveFailures),
		slog.Int("threshold", threshold),
	)
	if disableErr := repo.DisableAgent(ctx, agent.ID, reason); disableErr != nil {
		log.Error("failed to auto-disable agent",
			slog.String("agent_id", agent.ID),
			slog.String("error", disableErr.Error()),
		)
		return false
	}
	return true
}
