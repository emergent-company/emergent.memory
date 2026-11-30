-- +goose Up
-- +goose StatementBegin

-- An accepted quarantine row is no longer just "resolved": the payload it held
-- was written to the graph as an object of the row's proposed type. Recording
-- which object it produced makes the accepted state point at its result, so a
-- reviewer can follow the row into the object page instead of searching by name
-- (#1587). Rows resolved by dismiss keep this NULL.
ALTER TABLE kb.extraction_quarantine
    ADD COLUMN IF NOT EXISTS resolved_object_id UUID;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE kb.extraction_quarantine
    DROP COLUMN IF EXISTS resolved_object_id;

-- +goose StatementEnd
