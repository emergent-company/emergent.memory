-- +goose Up
-- +goose StatementBegin

-- The hourly discovery pass used to pick its batch with a fixed
-- `ORDER BY created_at ASC LIMIT 20` and no cursor, so the same twenty oldest
-- projects were re-discovered every tick and project 21 onward never got a turn
-- (#1911). On prod that meant 72 of 86 live projects had never had a pair row,
-- including the newest one, however many duplicates it held.
--
-- Rotation needs a per-project watermark. last_run_at is stamped when the
-- scheduler finishes a project's discovery item, including a run that proposed
-- zero pairs; the batch then orders `last_run_at NULLS FIRST, created_at ASC`,
-- so a project whose turn has not come ranks above one that ran an hour ago and
-- a project's turn returns every ceil(N / batch) ticks instead of never.
-- Similarity band 3 already keeps its anchor cursor in this table, and both
-- columns describe the same project-level discovery state, so this extends the
-- existing table rather than adding a second one.
--
-- No index: the table holds one row per project (86 on prod), so the rotation
-- read is a sequential scan and sort of a handful of rows. A plain CREATE INDEX
-- here would also take a SHARE lock on a populated table during migration.
ALTER TABLE kb.consolidation_discovery_state
    ADD COLUMN IF NOT EXISTS last_run_at timestamptz;

COMMENT ON COLUMN kb.consolidation_discovery_state.last_run_at IS
    'When the scheduler consolidation-discovery pass last finished this project (0 pairs included); drives the least-recently-run rotation order.';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE kb.consolidation_discovery_state
    DROP COLUMN IF EXISTS last_run_at;

-- +goose StatementEnd
