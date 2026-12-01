-- +goose Up
-- +goose StatementBegin

-- An accepted quarantine row is no longer just "resolved": the payload it held
-- was written to the graph as an object of the row's proposed type. Recording
-- which object it produced makes the accepted state point at its result, so a
-- reviewer can follow the row into the object page instead of searching by name
-- (#1587). Rows resolved by dismiss keep this NULL.
--
-- Distinct from `object_id`, which the `thing` fallback sets when it persists the
-- payload as a root-typed object: that column is written when the row is
-- created, this one only when a reviewer accepts it. No index and no FK, for the
-- same reason as `object_id`: the accepted object is the live head and may be
-- deleted, and nothing reads rows by this column.
ALTER TABLE kb.extraction_quarantine
    ADD COLUMN IF NOT EXISTS resolved_object_id UUID;

COMMENT ON COLUMN kb.extraction_quarantine.resolved_object_id IS
    'Graph object produced by accepting this row; NULL for an open or dismissed row. Soft reference, not an FK: the row keeps its accepted state if the object is later deleted';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE kb.extraction_quarantine
    DROP COLUMN IF EXISTS resolved_object_id;

-- +goose StatementEnd
