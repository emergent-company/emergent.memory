-- +goose Up
-- +goose StatementBegin

-- A durable work block is keyed on the work item's canonical id, which is the
-- pull request — not the reviewed head. A protocol/no_artifact park therefore
-- outlived the run that caused it: a new head re-created the review lane under
-- the same canonical id, inherited the block, and stayed parked with no run and
-- no visible cause (#1822).
--
-- Stamp the head a run-scoped block was written against. The reconciler ignores
-- (and clears) such a block when the subject's live head differs: a new head is
-- new work. Blocks with no head_sha — a human unblock/cancel, a deliberate
-- deterministic stop — keep their old, item-scoped meaning.
ALTER TABLE kb.work_blocks ADD COLUMN IF NOT EXISTS head_sha text;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
ALTER TABLE kb.work_blocks DROP COLUMN IF EXISTS head_sha;
-- +goose StatementEnd
