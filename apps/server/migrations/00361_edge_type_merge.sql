-- +goose Up
-- +goose StatementBegin

-- Relationship-type (edge) retirement and merge (issue #2088).
--
-- Object types converge through Repository.MergeType (00357 records the
-- conversion). Relationship types are a separate registry and had no equivalent:
-- kb.project_edge_schema_registry had no retirement columns, so a project with a
-- legacy edge type beside its catalogue counterpart had no path to converge them.
-- This migration gives the edge registry the same retirement shape the object
-- registry got in 00330, and the merge ledger the object ledger got in 00357.

-- ---- 1. retirement bookkeeping ---------------------------------------------
--
-- `enabled` mirrors the object registry's column. It is not the liveness
-- predicate (`superseded_at IS NULL` is): it is the operator's own switch, kept
-- in step by a retirement so a retired row is not merely archived but visibly
-- off.
ALTER TABLE kb.project_edge_schema_registry
    ADD COLUMN enabled BOOLEAN NOT NULL DEFAULT true,
    ADD COLUMN superseded_by UUID NULL
        CONSTRAINT project_edge_schema_registry_superseded_by_fkey
        REFERENCES kb.project_edge_schema_registry (id) ON DELETE SET NULL,
    ADD COLUMN superseded_at TIMESTAMPTZ NULL,
    ADD COLUMN updated_at TIMESTAMPTZ NOT NULL DEFAULT now();

COMMENT ON COLUMN kb.project_edge_schema_registry.enabled IS
    'The operator switch for this edge-type declaration. A retirement clears it; liveness is decided by superseded_at, not this column.';
COMMENT ON COLUMN kb.project_edge_schema_registry.superseded_at IS
    'When set, this row is retired: it is never offered as a live relationship type. Retired rows are kept so their definition survives. `superseded_at IS NULL` is the definition of a live row.';
COMMENT ON COLUMN kb.project_edge_schema_registry.superseded_by IS
    'The live row that replaced this one. A plain retirement has no replacement and points at itself; a merge names the target row.';

-- ---- 2. the edge-merge ledger ----------------------------------------------
--
-- The object ledger's sibling. It is its own pair of tables rather than a
-- discriminator on kb.object_type_merges/…_objects because the member id space is
-- a different table (kb.graph_relationships) and sharing the membership table
-- would make its primary key ambiguous between two id spaces.
--
-- A merge retires every live row of the source name, which may be more than one
-- when several installed schemas declare it, so the registry ids are arrays.
CREATE TABLE IF NOT EXISTS kb.edge_type_merges (
    id                   uuid        PRIMARY KEY DEFAULT public.uuid_generate_v4(),
    project_id           uuid        NOT NULL,
    source_registry_ids  uuid[]      NOT NULL DEFAULT '{}'::uuid[],
    target_registry_ids  uuid[]      NOT NULL DEFAULT '{}'::uuid[],
    source_type_name     text        NOT NULL,
    target_type_name     text        NOT NULL,
    -- The spellings the source rows were archived under, so an unmerge can find
    -- them again.
    archived_type_names  text[]      NOT NULL DEFAULT '{}'::text[],
    -- The normalised mapping the merge applied: [{"from","to","drop"}].
    mapping              jsonb       NOT NULL DEFAULT '[]'::jsonb,
    relationship_count   integer     NOT NULL DEFAULT 0,
    history_row_count    integer     NOT NULL DEFAULT 0,
    created_at           timestamptz NOT NULL DEFAULT now(),
    -- NULL when the caller is not a user (an API token).
    created_by           uuid,
    CONSTRAINT edge_type_merges_names_check CHECK (
        btrim(source_type_name) <> '' AND btrim(target_type_name) <> ''
    )
);

COMMENT ON TABLE kb.edge_type_merges IS
    'One row per relationship-type merge: the applied property mapping and the counts it reported. With kb.edge_type_merge_relationships it is the record an unmerge reads, because the retyped edges are afterwards indistinguishable from edges of the target type.';

CREATE INDEX IF NOT EXISTS idx_edge_type_merges_project
    ON kb.edge_type_merges (project_id, created_at DESC);

-- One row per relationship a merge retyped, live or superseded. The pair is the
-- primary key: a merge retypes a row once, and a re-run is a new merge row.
CREATE TABLE IF NOT EXISTS kb.edge_type_merge_relationships (
    merge_id        uuid NOT NULL REFERENCES kb.edge_type_merges (id) ON DELETE CASCADE,
    relationship_id uuid NOT NULL,
    PRIMARY KEY (merge_id, relationship_id)
);

COMMENT ON TABLE kb.edge_type_merge_relationships IS
    'Membership of one relationship-type merge: the edges it retyped. An unmerge restores exactly these rows.';

CREATE INDEX IF NOT EXISTS idx_edge_type_merge_relationships_relationship
    ON kb.edge_type_merge_relationships (relationship_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS kb.edge_type_merge_relationships;
DROP TABLE IF EXISTS kb.edge_type_merges;

ALTER TABLE kb.project_edge_schema_registry
    DROP COLUMN IF EXISTS updated_at,
    DROP COLUMN IF EXISTS superseded_at,
    DROP COLUMN IF EXISTS superseded_by,
    DROP COLUMN IF EXISTS enabled;

-- +goose StatementEnd
