-- +goose Up
-- +goose StatementBegin

-- Duplicate objects can survive the whole extraction pipeline. Write-time
-- identity resolution is scoped to (project_id, type, name), and branch merge
-- only ever probes candidates of the same type, so one real-world thing that
-- different documents typed differently (Ignis the burner brand vs Ignis the
-- product line) stays two entities forever — no later pass ever looks at it
-- again.
--
-- This table is both the work queue and the verdict log for the pass that fixes
-- that. Discovery (deterministic SQL, no model) materialises candidate pairs;
-- an agent drains them by deciding `merged` or `distinct`. Storing the negative
-- decisions is what stops night two re-litigating the same 1,819 names, and
-- storing the head versions at decision time is what lets a genuinely new
-- extraction reopen a `distinct` verdict without re-asking every night.
--
-- Pair identity is canonical ids (they survive re-extraction, versioning and
-- branch merge), ordered a < b so a pair has one row however it was found.
CREATE TABLE IF NOT EXISTS kb.consolidation_pairs (
    id                 uuid        PRIMARY KEY DEFAULT public.uuid_generate_v4(),
    project_id         uuid        NOT NULL,
    a_canonical_id     uuid        NOT NULL,
    b_canonical_id     uuid        NOT NULL,
    -- exact_same_type is the invariant-violated band (the write key is
    -- (project, type, name), so a hit means a manual write and an extracted one
    -- overlapped); exact_cross_type is the fragmentation band this table exists
    -- for; similar_same_type is reserved for the embedding pass.
    band               text        NOT NULL,
    similarity         real,
    -- name_key is the normalised name that produced the pair (empty for bands
    -- that are not name-derived). Kept so the queue can group and explain.
    name_key           text        NOT NULL DEFAULT '',
    status             text        NOT NULL DEFAULT 'proposed',
    keep_type          text,
    strategy           text,
    reason             text,
    -- plan is the preview document the decider was shown, so the audit trail
    -- records what the decision was made against, not just its outcome.
    plan               jsonb,
    -- merge_canonical_id is the survivor. The absorbed canonical id is this
    -- row's other side.
    merge_canonical_id uuid,
    decided_by         text,
    decided_at         timestamptz,
    -- Head versions at decision time. A `distinct` verdict is reopened only
    -- when one of them advances, i.e. when there is new evidence to judge.
    a_version          integer,
    b_version          integer,
    a_head_updated_at  timestamptz,
    b_head_updated_at  timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now(),
    updated_at         timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT consolidation_pairs_band_check CHECK (
        band IN ('exact_same_type', 'exact_cross_type', 'similar_same_type')
    ),
    CONSTRAINT consolidation_pairs_status_check CHECK (
        status IN ('proposed', 'merged', 'distinct', 'deferred', 'stale')
    ),
    CONSTRAINT consolidation_pairs_order_check CHECK (a_canonical_id < b_canonical_id),
    CONSTRAINT consolidation_pairs_pair_key UNIQUE (project_id, a_canonical_id, b_canonical_id)
);

COMMENT ON TABLE kb.consolidation_pairs IS
    'Duplicate object pairs: the work queue an agent drains and the terminal verdict log (distinct stays suppressed until a head advances).';

-- The queue read: one project's proposed pairs, oldest first.
CREATE INDEX IF NOT EXISTS idx_consolidation_pairs_queue
    ON kb.consolidation_pairs (project_id, created_at, id)
    WHERE status = 'proposed';

-- Absorbing one side invalidates every other proposed pair naming it; both
-- endpoints need an index so that sweep is cheap.
CREATE INDEX IF NOT EXISTS idx_consolidation_pairs_a
    ON kb.consolidation_pairs (project_id, a_canonical_id);

CREATE INDEX IF NOT EXISTS idx_consolidation_pairs_b
    ON kb.consolidation_pairs (project_id, b_canonical_id);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS kb.consolidation_pairs;

-- +goose StatementEnd
