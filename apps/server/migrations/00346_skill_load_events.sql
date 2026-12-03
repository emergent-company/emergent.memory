-- +goose Up
-- +goose StatementBegin
-- Skill load telemetry: one append-only row each time a skill is actually
-- served to a caller, plus a per-day rollup the insights page reads.
--
-- Why this exists (openspec change add-skill-usage-insights). Loads were only
-- recoverable by scanning kb.agent_run_tool_calls for tool_name='skill', which
-- is a trace search: it cannot see MCP clients (they create no run), it cannot
-- be read in a window without a full scan, and it vanishes when a run is
-- pruned. Counting at the load site -- one INSERT on the read path -- makes the
-- number exact by construction and attributable to an agent, a definition and a
-- run.
--
-- kb.skill_usage (migration 00270) is NOT replaced. It is the curator's ageing
-- signal (use_count / last_used_at) and keeps its own counter; this table is the
-- audit trail behind it.
CREATE TABLE kb.skill_load_events (
    id                  UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    skill_id            UUID        NOT NULL REFERENCES kb.skills(id) ON DELETE CASCADE,
    -- Every load happens inside a project (the agent run's, or the MCP
    -- request's). A skill itself may be global, so attribution is by the
    -- loading project, not the skill's own scope.
    project_id          UUID        NOT NULL REFERENCES kb.projects(id) ON DELETE CASCADE,
    -- kb.agents.id: the runtime agent entity, when a run produced the load.
    agent_id            UUID        REFERENCES kb.agents(id) ON DELETE SET NULL,
    -- kb.agent_definitions.id: the canonical actor for actor_type='agent'
    -- (executor.actorAgentID). Deliberately NO foreign key: deleting a
    -- definition must not destroy or (with ON DELETE SET NULL) collapse two
    -- historical rows onto one, so the rollup keeps the id and the read joins
    -- render a missing definition as an empty name (the id and its counts stay).
    agent_definition_id UUID,
    -- kb.agent_runs.id, SET NULL rather than CASCADE: pruning an old run must
    -- not erase the fact that the load happened.
    run_id              UUID        REFERENCES kb.agent_runs(id) ON DELETE SET NULL,
    actor_type          TEXT        NOT NULL,
    actor_id            UUID,
    source              TEXT        NOT NULL,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT skill_load_events_actor_type_check
        CHECK (actor_type IN ('agent', 'user', 'system', 'source')),
    CONSTRAINT skill_load_events_source_check
        CHECK (source IN ('agent-tool', 'mcp-get', 'backfill'))
);

COMMENT ON TABLE kb.skill_load_events IS
    'Append-only record of each skill body actually served; the audit trail behind kb.skill_usage_daily.';
COMMENT ON COLUMN kb.skill_load_events.source IS
    'agent-tool = the native `skill` tool in an agent run; mcp-get = MCP get_skill; backfill = reconstructed from kb.agent_run_tool_calls at migration 00346.';
COMMENT ON COLUMN kb.skill_load_events.actor_type IS
    'Provenance actor, the same vocabulary auth.WithActor stamps: agent (actor_id = agent definition), user, system, source. External MCP traffic is not a separate actor: it is source = mcp-get, with a NULL agent_definition_id unless a per-agent endpoint stamped the definition.';
COMMENT ON COLUMN kb.skill_load_events.agent_definition_id IS
    'No foreign key by design: a deleted definition keeps its historical id so events and the rollup still agree.';

-- The two read shapes: a project's window (every insights query), and one
-- skill's own history.
CREATE INDEX idx_skill_load_events_project
    ON kb.skill_load_events (project_id, created_at DESC);

CREATE INDEX idx_skill_load_events_skill
    ON kb.skill_load_events (skill_id, created_at DESC);

CREATE INDEX idx_skill_load_events_agent_definition
    ON kb.skill_load_events (agent_definition_id, created_at DESC);

-- Per-day rollup: the insights endpoint reads this and never scans the events
-- table, so a growing audit trail cannot make the page slower. The grain is
-- (skill, agent definition, project, source, day); agent_definition_id is NULL
-- for unattributed loads (external MCP tokens, system), and NULLS NOT DISTINCT
-- (PG15+, already used by migration 00206) makes the NULL bucket a single row
-- so the write can be one ON CONFLICT upsert.
CREATE TABLE kb.skill_usage_daily (
    skill_id            UUID        NOT NULL REFERENCES kb.skills(id) ON DELETE CASCADE,
    agent_definition_id UUID,
    project_id          UUID        NOT NULL REFERENCES kb.projects(id) ON DELETE CASCADE,
    source              TEXT        NOT NULL,
    day                 DATE        NOT NULL,
    loads               BIGINT      NOT NULL DEFAULT 0,
    last_load_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT skill_usage_daily_unique
        UNIQUE NULLS NOT DISTINCT (skill_id, agent_definition_id, project_id, source, day),
    CONSTRAINT skill_usage_daily_loads_check CHECK (loads > 0)
);

COMMENT ON TABLE kb.skill_usage_daily IS
    'Per-day skill load counts; the single read source for skill insights. Rebuilt/backfilled from kb.skill_load_events.';
COMMENT ON COLUMN kb.skill_usage_daily.day IS
    'UTC calendar day (created_at AT TIME ZONE UTC), so a window boundary does not depend on the server''s zone.';
COMMENT ON COLUMN kb.skill_usage_daily.agent_definition_id IS
    'NULL for unattributed loads (external MCP token, system). Unique NULLS NOT DISTINCT, so the NULL bucket is one row per (skill, project, source, day).';

CREATE INDEX idx_skill_usage_daily_project_day
    ON kb.skill_usage_daily (project_id, day DESC);

CREATE INDEX idx_skill_usage_daily_skill_day
    ON kb.skill_usage_daily (skill_id, day DESC);

-- Backfill: reconstruct the history that already exists in the tool-call trace
-- so the page is not born empty. Restricted to body loads of the native `skill`
-- tool (a call with a `path` is a file read, not a load) and tagged
-- source='backfill' so it can be told apart from measured loads.
--
-- The skill is resolved by the narrowest scope visible to the run's project
-- (project > org > global), matching skills.SelectForAgent; a name that resolves
-- to no visible skill is skipped rather than guessed.
--
-- Only a call that actually EXECUTED is a load. The executor persists a
-- policy-blocked, share-denied or confirmation-paused call with status
-- 'completed' too (the tool never ran, toolErr is nil, and the synthetic result
-- is stored in output). Those outputs carry one of the sentinel keys below; a
-- real skill body result carries only content/files. This also collapses the
-- confirmation pair: the paused row is excluded, and the approved row written by
-- confirmResponseBody is the one counted.
WITH calls AS (
    SELECT tc.id,
           tc.run_id,
           tc.created_at,
           tc.input->>'name' AS skill_name,
           a.project_id,
           r.agent_id,
           -- The run recorded the definition at creation; the agent's live link
           -- may since have been cleared (dedupe). Prefer the run's capture.
           COALESCE(r.agent_definition_id, a.agent_definition_id) AS agent_definition_id,
           p.organization_id
      FROM kb.agent_run_tool_calls tc
      JOIN kb.agent_runs r ON r.id = tc.run_id
      -- kb.agent_runs has no project_id: the run's project is its agent's, and
      -- agent_id is NOT NULL, so the inner join loses no call.
      JOIN kb.agents a ON a.id = r.agent_id
      JOIN kb.projects p ON p.id = a.project_id
     WHERE tc.tool_name = 'skill'
       AND tc.status = 'completed'
       AND COALESCE(tc.input->>'name', '') <> ''
       AND COALESCE(tc.input->>'path', '') = ''
       -- Not executions: awaiting_confirmation, cancelled, rejected, disabled,
       -- share-denied. Each writes a sentinel key into the persisted output.
       AND COALESCE(tc.output->>'status', '') = ''
       AND COALESCE(tc.output->>'policy', '') = ''
       AND COALESCE(tc.output->>'policy_decision', '') = ''
       AND COALESCE(tc.output->>'error', '') = ''
),
resolved AS (
    SELECT DISTINCT ON (c.id)
           c.id,
           s.id AS skill_id,
           c.project_id,
           c.agent_id,
           c.agent_definition_id,
           c.run_id,
           c.created_at
      FROM calls c
      JOIN kb.skills s
        ON s.name = c.skill_name
       AND (
             s.project_id = c.project_id
          OR (s.project_id IS NULL AND s.org_id = c.organization_id)
          OR (s.project_id IS NULL AND s.org_id IS NULL)
       )
     ORDER BY c.id,
              CASE
                  WHEN s.project_id IS NOT NULL THEN 1
                  WHEN s.org_id IS NOT NULL THEN 2
                  ELSE 3
              END
)
-- DISTINCT ON (skill, run, instant): a guard against a call persisted twice at
-- the same instant. A genuine second load of the same skill in the same run is a
-- later instant and survives.
INSERT INTO kb.skill_load_events
    (skill_id, project_id, agent_id, agent_definition_id, run_id,
     actor_type, actor_id, source, created_at)
SELECT DISTINCT ON (skill_id, run_id, created_at)
       skill_id,
       project_id,
       agent_id,
       agent_definition_id,
       run_id,
       'agent',
       agent_definition_id,
       'backfill',
       created_at
  FROM resolved
 ORDER BY skill_id, run_id, created_at;

INSERT INTO kb.skill_usage_daily
    (skill_id, agent_definition_id, project_id, source, day, loads, last_load_at)
SELECT skill_id,
       agent_definition_id,
       project_id,
       source,
       (created_at AT TIME ZONE 'UTC')::date,
       count(*),
       max(created_at)
  FROM kb.skill_load_events
 GROUP BY skill_id, agent_definition_id, project_id, source,
          (created_at AT TIME ZONE 'UTC')::date;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE IF EXISTS kb.skill_usage_daily;
DROP TABLE IF EXISTS kb.skill_load_events;
-- +goose StatementEnd
