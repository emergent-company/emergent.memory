-- +goose Up
-- +goose StatementBegin

-- Bind an ancestry-only review approval to the evidence it was verified
-- against. An ancestry-only merge-back is approved because its tree is
-- byte-identical to the base tip's tree, so it adds no content to review. That
-- claim is only valid for one exact base tip: a retarget (for example dev ->
-- main) or a force-push moves the tip, and the same head then adds every commit
-- present in the old base but not the new one. Persisting the verified base SHA
-- and head tree lets Ensure reopen the gate and the dispatcher replace a stale
-- green reviewed check instead of reusing an approval computed for other
-- content (#1910 review).
ALTER TABLE kb.review_gates
    ADD COLUMN IF NOT EXISTS ancestry_base_sha TEXT NOT NULL DEFAULT '',
    ADD COLUMN IF NOT EXISTS ancestry_head_tree_sha TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

ALTER TABLE kb.review_gates
    DROP COLUMN IF EXISTS ancestry_base_sha,
    DROP COLUMN IF EXISTS ancestry_head_tree_sha;

-- +goose StatementEnd
