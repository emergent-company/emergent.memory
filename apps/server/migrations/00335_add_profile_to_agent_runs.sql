-- +goose Up
-- +goose StatementBegin

-- Agent profiles: a run now records which profile (build, plan, …) it executed
-- in. NULL means the default build profile — the behaviour of every row created
-- before profiles existed, so the column needs no backfill.
--
-- Persisted per run rather than per message so a paused run resumes in the
-- profile it started in. Without it a plan run that pauses for input would come
-- back as build and regain the write tools it was denied.
ALTER TABLE kb.agent_runs
    ADD COLUMN IF NOT EXISTS profile TEXT;

COMMENT ON COLUMN kb.agent_runs.profile IS
    'Agent profile the run executes in (see kb.agent_definitions.config->profiles). '
    'NULL is the default build profile. Fixed at run creation and inherited by resume.';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE kb.agent_runs DROP COLUMN IF EXISTS profile;

-- +goose StatementEnd
