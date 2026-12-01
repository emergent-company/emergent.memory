-- +goose Up
-- +goose StatementBegin

-- An agent may propose installing a skill from a source, but it may not write
-- one: a skill is executable code (its scripts/ run in a sandbox), so the
-- proposal carries the exact bundle it wants installed and a human approves it.
--
-- files is the staged bundle (path, mode, sha256 and base64 bytes), captured at
-- propose time. Approval writes these bytes, not whatever the source resolves
-- to later. source_ref records where the agent found the skill so the reviewer
-- can judge it; it is provenance only and is never fetched at approval time.
ALTER TABLE kb.skill_proposals DROP CONSTRAINT IF EXISTS skill_proposals_kind_check;
ALTER TABLE kb.skill_proposals ADD CONSTRAINT skill_proposals_kind_check
    CHECK (kind IN ('create', 'patch', 'delete', 'install'));

ALTER TABLE kb.skill_proposals
    ADD COLUMN IF NOT EXISTS source_ref text NOT NULL DEFAULT '';
ALTER TABLE kb.skill_proposals
    ADD COLUMN IF NOT EXISTS files jsonb NOT NULL DEFAULT '[]'::jsonb;

COMMENT ON COLUMN kb.skill_proposals.source_ref IS
    'Where an install proposal''s bundle came from (URL, repo, catalog ref). Provenance only; never fetched at approval.';
COMMENT ON COLUMN kb.skill_proposals.files IS
    'Staged bundle for an install proposal: [{path, mode, size, sha256, content_base64}]. Approval writes exactly these bytes.';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- A downgrade cannot represent an install proposal, so it removes the staged
-- ones rather than leaving rows whose kind the old CHECK rejects. An applied
-- install is an ordinary skill row and is not touched.
DELETE FROM kb.skill_proposals WHERE kind = 'install';

ALTER TABLE kb.skill_proposals DROP COLUMN IF EXISTS files;
ALTER TABLE kb.skill_proposals DROP COLUMN IF EXISTS source_ref;

ALTER TABLE kb.skill_proposals DROP CONSTRAINT IF EXISTS skill_proposals_kind_check;
ALTER TABLE kb.skill_proposals ADD CONSTRAINT skill_proposals_kind_check
    CHECK (kind IN ('create', 'patch', 'delete'));
-- +goose StatementEnd
