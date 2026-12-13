-- +goose Up
-- +goose StatementBegin

-- A permanent record of every object-type merge.
--
-- Merging one live type onto another (schemaregistry.Repository.MergeType) is not
-- a rename: it rewrites each object's type and its properties through an
-- operator-authored mapping, then retires the source row. That is a data
-- conversion, and the operator who ran it must be able to undo it. The registry
-- alone cannot answer "which objects did that merge touch?" after the fact — they
-- are ordinary objects of the target type — so the conversion records itself.
--
-- Two tables:
--
--   object_type_merges         one row per merge: the conversion's identity, the
--                              mapping that was applied, and the counts it
--                              reported. `archived_type_name` is the spelling the
--                              source row now holds, which is how an unmerge
--                              finds the retired row again.
--   object_type_merge_objects  one row per retyped object, so an unmerge restores
--                              exactly the rows this merge moved and nothing a
--                              later merge or an ordinary write touched.
--                              `previous_key` is set only for an object whose key
--                              the merge renamed to resolve a collision, so the
--                              key can be put back.
--
-- No foreign keys to kb.project_object_schema_registry: a retired row can be
-- hard-deleted later, and the conversion's record must survive it (the names and
-- ids it stores are history, not references). The project FK follows the sibling
-- kb.work_leases table, which also scopes by project_id without one.
CREATE TABLE IF NOT EXISTS kb.object_type_merges (
    id                 uuid        PRIMARY KEY DEFAULT public.uuid_generate_v4(),
    project_id         uuid        NOT NULL,
    source_registry_id uuid        NOT NULL,
    target_registry_id uuid        NOT NULL,
    source_type_name   text        NOT NULL,
    target_type_name   text        NOT NULL,
    -- The spelling the source row was archived under, so an unmerge can find it.
    archived_type_name text        NOT NULL,
    -- The normalised mapping the merge applied: [{"from","to","drop"}].
    mapping            jsonb       NOT NULL DEFAULT '[]'::jsonb,
    object_count       integer     NOT NULL DEFAULT 0,
    history_row_count  integer     NOT NULL DEFAULT 0,
    created_at         timestamptz NOT NULL DEFAULT now(),
    -- NULL when the caller is not a user (an API token).
    created_by         uuid,
    CONSTRAINT object_type_merges_names_check CHECK (
        btrim(source_type_name) <> '' AND btrim(target_type_name) <> ''
    )
);

COMMENT ON TABLE kb.object_type_merges IS
    'One row per object-type merge: the applied property mapping and the counts it reported. With kb.object_type_merge_objects it is the record an unmerge reads, because the retyped objects are afterwards indistinguishable from objects of the target type.';

CREATE INDEX IF NOT EXISTS idx_object_type_merges_project
    ON kb.object_type_merges (project_id, created_at DESC);

-- One row per object a merge retyped, live or superseded. The pair is the
-- primary key: a merge retypes a row once, and a re-run against the same object
-- is a new merge row.
CREATE TABLE IF NOT EXISTS kb.object_type_merge_objects (
    merge_id     uuid NOT NULL REFERENCES kb.object_type_merges (id) ON DELETE CASCADE,
    object_id    uuid NOT NULL,
    -- Set only when the merge renamed this object's key.
    previous_key text,
    PRIMARY KEY (merge_id, object_id)
);

COMMENT ON TABLE kb.object_type_merge_objects IS
    'Membership of one object-type merge: the rows it retyped and any key it renamed. An unmerge restores exactly these objects.';

-- "Which merge moved this object?" and the page an unmerge walks in reverse.
CREATE INDEX IF NOT EXISTS idx_object_type_merge_objects_object
    ON kb.object_type_merge_objects (object_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS kb.object_type_merge_objects;
DROP TABLE IF EXISTS kb.object_type_merges;

-- +goose StatementEnd
