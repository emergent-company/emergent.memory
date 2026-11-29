-- +goose Up
-- +goose StatementBegin

-- A kb.project_schemas row is live only when active = true AND removed_at IS
-- NULL. Installing a newer version of a pack retired the older assignment by
-- setting removed_at but left active = true, so readers that filter active alone
-- (graph validation, MCP, project counters) kept consuming the superseded pack,
-- and extraction merged its types alongside the new version's (#1246).
--
-- The writers now clear active whenever they set removed_at. This backfills the
-- rows they left behind, so the invariant holds for every already-retired
-- assignment rather than only for the ones retired from now on. updated_at is
-- deliberately left alone: the retirement timestamp is the last real change to
-- the row, and this only corrects the flag that should have been set with it.
UPDATE kb.project_schemas
SET active = false
WHERE removed_at IS NOT NULL
  AND active = true;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- Not reversible: rows this migration deactivated cannot be distinguished from
-- assignments an operator disabled through UpdateAssignment before removal.
SELECT 1; -- No-op

-- +goose StatementEnd
