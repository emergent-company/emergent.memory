-- +goose Up
-- +goose StatementBegin

-- The `thing` unknown-type fallback persists an object whose type is outside the
-- effective schema as the reserved root and keeps a quarantine row for the type
-- the extractor proposed. The row needs a pointer to that object, or a reviewer
-- reading the quarantine cannot find the content and a reclassification pass
-- cannot retype it.
--
-- Deliberately NOT a foreign key: an object may live only on a branch, so the
-- pointer is a soft reference that survives a branch discard (the row stays
-- open, the object is gone, and the reviewer sees a dangling id rather than a
-- delete cascade silently removing the record of what the run proposed).
--
-- NULL for every pre-existing row and for a payload that was never written (the
-- `quarantine` and `drop` fallbacks, and a `thing` write the root definition
-- refused).
--
-- No index on the column: nothing reads quarantine rows by object_id yet, and
-- the admin surface lists by (project_id, status), which is already indexed. A
-- speculative index would also need CONCURRENTLY on a pre-existing table; add
-- one with the query that needs it.
ALTER TABLE kb.extraction_quarantine
    ADD COLUMN IF NOT EXISTS object_id UUID;

COMMENT ON COLUMN kb.extraction_quarantine.object_id IS
    'Graph object a retained payload was persisted as (the `thing` fallback); NULL when the payload was not written. Soft reference, not an FK: the object may live only on a branch';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE kb.extraction_quarantine DROP COLUMN IF EXISTS object_id;

-- +goose StatementEnd
