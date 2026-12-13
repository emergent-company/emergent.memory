-- Renumbered from 00358: dev carried two migrations at version 358 (this one and
-- 00358_graph_object_type_retirement_guard.sql), which makes goose panic with
-- "duplicate version 358 detected" before applying anything -- so no environment
-- can have recorded this file under 358, and moving it to the next free version
-- is the documented duplicate-version REPAIR. The DDL is idempotent
-- (ADD COLUMN IF NOT EXISTS), so even a database that somehow did apply it
-- re-runs it as a no-op. The fold for #2081 is 00360.
--
-- An object-type merge records itself in kb.object_type_merges so it can be
-- undone, and the unmerge that undoes it has to record itself the same way: the
-- operation moves every retyped object back, so "was this conversion already
-- undone, and by whom?" cannot be answered from the objects afterwards.
--
-- A column pair rather than a second table: the unmerge is a fact about this
-- merge, has no rows of its own, and a merge is undone at most once (the
-- operation refuses a second one). `unmerged_at` doubles as the idempotency
-- guard — a row whose unmerged_at is set is no longer in effect.
--
-- Both columns are nullable: every merge recorded before this migration is
-- still in effect, which is exactly what a NULL means.
--
-- +goose Up
-- +goose StatementBegin

ALTER TABLE kb.object_type_merges
    ADD COLUMN IF NOT EXISTS unmerged_at timestamptz,
    ADD COLUMN IF NOT EXISTS unmerged_by uuid;

COMMENT ON COLUMN kb.object_type_merges.unmerged_at IS
    'When the conversion was undone, or NULL while it is still in effect. An unmerge refuses a row that already carries one.';
COMMENT ON COLUMN kb.object_type_merges.unmerged_by IS
    'The user who undid the conversion; NULL for an API token or a caller with no user identity.';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE kb.object_type_merges
    DROP COLUMN IF EXISTS unmerged_by,
    DROP COLUMN IF EXISTS unmerged_at;

-- +goose StatementEnd
