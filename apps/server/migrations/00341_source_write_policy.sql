-- +goose Up
-- +goose StatementBegin

-- write_policy makes source ownership enforceable (#1701). A source-owned
-- object (data_class = 'source' or 'adopted', owner_source_id set) could still
-- be versioned by any writer — a PATCH, an upsert, a tombstone or a branch
-- merge — and CreateVersion carried the owner stamp onto the edit, so the
-- object kept claiming the source owned content somebody else had changed.
--
-- 'shared' is the pre-#1701 behaviour and the default, so no existing source
-- changes behaviour until it opts in. 'exclusive' makes the objects the source
-- owns a mirror only the owner's changeset and the principals it lists in
-- kb.source_write_principals (project, role, user, agent) may change; every
-- other content write is refused with 409 source_owned. Work state (status,
-- assignee) is platform-owned and is never gated.
--
-- The policy lives on the source row, not on each object: one switch is what an
-- integration can reason about, and flipping it is an UPDATE of one row rather
-- than a migration of object data.
ALTER TABLE kb.sources
    ADD COLUMN IF NOT EXISTS write_policy text NOT NULL DEFAULT 'shared';

-- The CHECK runs on writes only: the DEFAULT backfills every existing row, and
-- a value outside the two modes is a bug rather than a policy.
ALTER TABLE kb.sources
    DROP CONSTRAINT IF EXISTS chk_sources_write_policy;
ALTER TABLE kb.sources
    ADD CONSTRAINT chk_sources_write_policy CHECK (write_policy IN ('shared', 'exclusive'));

COMMENT ON COLUMN kb.sources.write_policy IS
    'Whether the objects this source owns are editable by other writers: shared (pre-#1701, any writer versions them) or exclusive (only this source''s changeset and the principals in kb.source_write_principals may change them; other content writes are refused with 409 source_owned). Work state (status, assignee) is never gated';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE kb.sources DROP CONSTRAINT IF EXISTS chk_sources_write_policy;
ALTER TABLE kb.sources DROP COLUMN IF EXISTS write_policy;

-- +goose StatementEnd
