-- +goose NO TRANSACTION
-- +goose Up
-- A run that was executing when the process died used to be finalized as
-- "failed" on the next boot ("server restarted while run was in progress").
-- For a background/queued run that is the wrong outcome: the work item has not
-- been done, nobody is watching, and the failure is not the agent's fault. The
-- ADK session is durable (one event per step) and keyed by the root run id, so
-- the run can be put back on the queue and continued on the same transcript
-- instead of being thrown away.
--
-- interrupted_at marks a run that was reclaimed rather than finished. It is
-- what makes the re-execution a continuation turn (and what makes the pipeline
-- load the existing session and close any tool call that was left open) rather
-- than a replay of the original trigger.
ALTER TABLE kb.agent_runs ADD COLUMN IF NOT EXISTS interrupted_at timestamp with time zone;

-- resume_attempts bounds the restart/abandon cycle: each interruption costs one
-- attempt, and a run that keeps getting killed is failed instead of looping
-- forever.
ALTER TABLE kb.agent_runs ADD COLUMN IF NOT EXISTS resume_attempts integer NOT NULL DEFAULT 0;

-- executor_instance_id and lease_expires_at let a recovering instance tell its
-- own orphaned runs (same instance id, reclaim immediately) from another
-- instance's live runs (lease still fresh, leave alone). Without the lease a
-- rolling restart would steal a run another process is still executing.
ALTER TABLE kb.agent_runs ADD COLUMN IF NOT EXISTS executor_instance_id text;
ALTER TABLE kb.agent_runs ADD COLUMN IF NOT EXISTS lease_expires_at timestamp with time zone;

-- The reclaim sweep is "working runs whose executor is gone". The partial index
-- keeps that scan proportional to the number of executing runs rather than the
-- whole run history. Built CONCURRENTLY (NO TRANSACTION) so it does not block
-- writes on the run table while it builds.
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_agent_runs_interrupted_reclaim
    ON kb.agent_runs (lease_expires_at)
    WHERE status = 'working';

COMMENT ON COLUMN kb.agent_runs.interrupted_at IS
    'When a restart/abandon sweep put this run back on the queue; the next execution is a continuation turn on the same ADK session';
COMMENT ON COLUMN kb.agent_runs.resume_attempts IS
    'How many times this run has been reclaimed after its executor disappeared';
COMMENT ON COLUMN kb.agent_runs.lease_expires_at IS
    'Liveness lease refreshed by the run heartbeat while an executor is alive; expired means the executor is gone';
COMMENT ON COLUMN kb.agent_runs.executor_instance_id IS
    'Process instance that most recently owned the run, so a restarted instance can reclaim its own runs at once';

-- +goose Down
DROP INDEX IF EXISTS kb.idx_agent_runs_interrupted_reclaim;
ALTER TABLE kb.agent_runs DROP COLUMN IF EXISTS lease_expires_at;
ALTER TABLE kb.agent_runs DROP COLUMN IF EXISTS executor_instance_id;
ALTER TABLE kb.agent_runs DROP COLUMN IF EXISTS resume_attempts;
ALTER TABLE kb.agent_runs DROP COLUMN IF EXISTS interrupted_at;
