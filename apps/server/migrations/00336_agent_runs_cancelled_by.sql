-- +goose Up
-- +goose StatementBegin

-- A cancelled run used to record neither why nor who: the board rendered every
-- `cancelled` row as "cancelled by a person" and an operator could not tell a
-- supervisor cancel from a step-budget stop, a lost worker or a superseded
-- dispatch (issue #1266). The reason now lives in summary.reason, which every
-- read path already surfaces; this column records the canceller explicitly so
-- "who" is never inferred from an audit log.
--
-- NULL is normal and honest: a system path (the stale-run reaper, a superseded
-- dispatch) has no human principal, and rows created before this migration
-- carry no attribution.
ALTER TABLE kb.agent_runs
    ADD COLUMN IF NOT EXISTS cancelled_by TEXT;

COMMENT ON COLUMN kb.agent_runs.cancelled_by IS
    'Principal (user profile id, or a token id prefixed token:) that cancelled the run; NULL when the cancel was system-driven or predates attribution';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE kb.agent_runs DROP COLUMN IF EXISTS cancelled_by;

-- +goose StatementEnd
