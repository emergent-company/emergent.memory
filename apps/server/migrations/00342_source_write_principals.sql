-- +goose Up
-- +goose StatementBegin

-- A source is an actor (#1702 follow-up, #1701).
--
-- Ownership (kb.graph_objects.data_class / owner_source_id) answers "whose
-- content is this"; actor_type / actor_id answer "who performed this write".
-- A source-synced object was attributed to whoever happened to hold the
-- credential — often 'user' with a NULL id, which is not an answer. The source
-- registration itself is the honest author of its own mirror, so it becomes a
-- first-class actor value and the dispatcher/changeset stamp it.
--
-- The value set stays a closed enum: NULL still passes the CHECK, so rows
-- written before provenance tracking are unaffected.
ALTER TABLE kb.graph_objects DROP CONSTRAINT IF EXISTS chk_graph_objects_actor_type;
ALTER TABLE kb.graph_objects
    ADD CONSTRAINT chk_graph_objects_actor_type
    CHECK (actor_type = ANY (ARRAY['user'::text, 'agent'::text, 'system'::text, 'source'::text]));

ALTER TABLE kb.graph_relationships DROP CONSTRAINT IF EXISTS chk_graph_relationships_actor_type;
ALTER TABLE kb.graph_relationships
    ADD CONSTRAINT chk_graph_relationships_actor_type
    CHECK (actor_type = ANY (ARRAY['user'::text, 'agent'::text, 'system'::text, 'source'::text]));

-- Who may write what a source owns (#1701).
--
-- write_policy is the preset: shared (everyone, the default) or exclusive
-- (owner only). This table is the escape hatch from the preset: under
-- exclusive, a listed principal may still write. It is deliberately
-- project-scoped data rather than configuration in the source's config blob, so
-- revoking a permission is a DELETE and auditing it is a query.
--
-- One capability today: 'write' covers every content change (properties, name,
-- labels, tombstone, restore, merge). Work state — status and assignee — is
-- platform-owned and is never gated, so a board item stays claimable and
-- completable even when its mirrored content is read-only.
--
-- principal_kind:
--   user / agent  — one project member or one agent, principal_id set
--   role          — every member holding that project role, principal_role set
--   project       — every project member and agent (the explicit "shared" case)
CREATE TABLE IF NOT EXISTS kb.source_write_principals (
    id             uuid PRIMARY KEY DEFAULT public.uuid_generate_v4(),
    project_id     uuid NOT NULL,
    source_id      uuid NOT NULL,
    principal_kind text NOT NULL,
    principal_id   uuid,
    principal_role text,
    capability     text NOT NULL DEFAULT 'write',
    created_at     timestamp with time zone NOT NULL DEFAULT now(),
    CONSTRAINT fk_source_write_principals_source
        FOREIGN KEY (source_id) REFERENCES kb.sources (id) ON DELETE CASCADE,
    CONSTRAINT chk_source_write_principals_kind
        CHECK (principal_kind = ANY (ARRAY['user'::text, 'agent'::text, 'role'::text, 'project'::text])),
    CONSTRAINT chk_source_write_principals_capability
        CHECK (capability = ANY (ARRAY['write'::text])),
    CONSTRAINT chk_source_write_principals_target CHECK (
        (principal_kind = ANY (ARRAY['user'::text, 'agent'::text])
            AND principal_id IS NOT NULL AND principal_role IS NULL)
        OR (principal_kind = 'role'
            AND principal_id IS NULL
            AND principal_role = ANY (ARRAY['project_admin'::text, 'project_user'::text, 'project_viewer'::text]))
        OR (principal_kind = 'project'
            AND principal_id IS NULL AND principal_role IS NULL)
    )
);

-- One row per (source, principal, capability). The COALESCEs let the unique
-- index cover the nullable columns of the role/project kinds without falling
-- back to a partial index per kind.
CREATE UNIQUE INDEX IF NOT EXISTS uq_source_write_principals
    ON kb.source_write_principals (
        source_id, principal_kind, capability,
        COALESCE(principal_id, '00000000-0000-0000-0000-000000000000'::uuid),
        COALESCE(principal_role, '')
    );

CREATE INDEX IF NOT EXISTS idx_source_write_principals_project
    ON kb.source_write_principals (project_id, source_id);

COMMENT ON TABLE kb.source_write_principals IS
    'Additional writers allowed on the objects a source owns under write_policy = exclusive (#1701). Work state (status/assignee) is never gated by this list.';

-- Backfill ownership of the objects a source already mirrors.
--
-- External-ref upserts predate ownership stamping: the identity lives in
-- properties (source_id / external_id) but the row is synthesized with no
-- owner, so write_policy has no subject. Stamp the HEAD rows the source
-- actually owns. Scoped to github_app — the only provider that writes through
-- CreateOrUpdateByExternalRef today — so an unrelated source_id property on an
-- extraction object is never claimed by a source.
--
-- This is permission-neutral while the source's policy stays 'shared' (the
-- default); it only makes the row eligible for exclusive enforcement when the
-- operator opts in.
UPDATE kb.graph_objects AS go
SET data_class = 'source',
    owner_source_id = s.id
FROM kb.sources AS s
WHERE go.supersedes_id IS NULL
  AND go.deleted_at IS NULL
  AND go.data_class = 'synthesized'
  AND go.owner_source_id IS NULL
  AND go.properties->>'source_id' = s.id::text
  AND s.project_id = go.project_id
  AND s.provider = 'github_app';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- Reverse the ownership backfill. The stamped rows are exactly the ones whose
-- data_class/owner pair is no longer needed when the feature is withdrawn; the
-- source_id property stays, so a re-apply recovers the same set.
UPDATE kb.graph_objects AS go
SET data_class = 'synthesized',
    owner_source_id = NULL
FROM kb.sources AS s
WHERE go.owner_source_id = s.id
  AND go.data_class = 'source'
  AND s.provider = 'github_app';

DROP TABLE IF EXISTS kb.source_write_principals;

-- A row written as 'source' cannot satisfy the old enum, so it degrades to the
-- value it would have had before this migration (the internal writer).
UPDATE kb.graph_objects SET actor_type = 'system' WHERE actor_type = 'source';
UPDATE kb.graph_relationships SET actor_type = 'system' WHERE actor_type = 'source';

ALTER TABLE kb.graph_objects DROP CONSTRAINT IF EXISTS chk_graph_objects_actor_type;
ALTER TABLE kb.graph_objects
    ADD CONSTRAINT chk_graph_objects_actor_type
    CHECK (actor_type = ANY (ARRAY['user'::text, 'agent'::text, 'system'::text]));

ALTER TABLE kb.graph_relationships DROP CONSTRAINT IF EXISTS chk_graph_relationships_actor_type;
ALTER TABLE kb.graph_relationships
    ADD CONSTRAINT chk_graph_relationships_actor_type
    CHECK (actor_type = ANY (ARRAY['user'::text, 'agent'::text, 'system'::text]));

-- +goose StatementEnd
