-- +goose NO TRANSACTION
-- +goose Up
-- Type-name uniqueness is a rule about LIVE rows, and the index now says so.
--
-- 00330 enforces one registry row per (project, lower(type_name)) with a
-- whole-table unique index. Its retirement paths rename the row they archive
-- (`<name>~superseded-<id>`), so the whole-table index and the live-row reads
-- agree in the common case. A superseded row that keeps its declared spelling
-- is still reachable, though: pruning or a soft delete that only stamps
-- `superseded_at`, or a repair written against an older schema, leaves one
-- behind. Every planner reads live rows only (`superseded_at IS NULL`), so such
-- a row is invisible to the install plan: the type is planned as `install`,
-- the INSERT is attempted, and the whole-table index rejects it with a 23505
-- (#1803). The same mismatch silently defeats `ON CONFLICT DO NOTHING` in the
-- projected-ancestor writer, which then leaves a declared parent with no live
-- row.
--
-- The fix is to make the uniqueness predicate match the reads that rely on it:
-- unique among live rows, exactly like idx_object_schema_registry_live_project.
-- A superseded row is history, not a claim on the spelling, so re-installing a
-- pack after its rows were superseded writes a fresh live row beside the
-- archived one instead of failing. Creating a type again after a soft delete
-- recovers the same way.
--
-- NO TRANSACTION because the index is replaced CONCURRENTLY: a plain build on
-- this table would hold a SHARE lock over every registry write for the whole
-- build. Every statement is idempotent, so a retry after a failed concurrent
-- build completes. The swap drops the old index before building the new one,
-- so a build that fails leaves the uniqueness rule unenforced until the retry;
-- goose records the version only on success, and the deploy is blocked by the
-- failure.

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS kb.uq_object_schema_registry_project_type_lower;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_object_schema_registry_project_type_lower
    ON kb.project_object_schema_registry (project_id, lower(type_name))
    WHERE superseded_at IS NULL;
-- +goose StatementEnd

-- Post-migration guard. With NO TRANSACTION each statement commits on its own,
-- so a run whose concurrent build did not take effect can still leave the old
-- index dropped and the version unrecorded. Re-derive the expected catalog
-- state and refuse to let goose record the version when it is not met; the
-- idempotent drop-then-create above makes the retry safe. The equivalent
-- read-only check is:
--
--   SELECT c.relname, i.indisvalid, i.indisready, i.indisunique,
--          pg_get_expr(i.indpred, i.indrelid)
--   FROM pg_index i
--   JOIN pg_class c ON c.oid = i.indexrelid
--   JOIN pg_namespace n ON n.oid = c.relnamespace
--   WHERE n.nspname = 'kb'
--     AND c.relname = 'uq_object_schema_registry_project_type_lower';
--
-- StatementBegin/End is required because goose's NO TRANSACTION splitter does
-- not understand dollar-quoted bodies and would otherwise truncate at the first
-- semicolon.
-- +goose StatementBegin
DO $$
DECLARE
    bad text;
BEGIN
    SELECT string_agg(e.name, ', ') INTO bad
    FROM (VALUES ('uq_object_schema_registry_project_type_lower')) AS e(name)
    WHERE NOT EXISTS (
        SELECT 1
        FROM pg_index i
        JOIN pg_class c ON c.oid = i.indexrelid
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'kb'
          AND c.relname = e.name
          AND i.indisvalid
          AND i.indisready
          AND i.indisunique
          AND pg_get_expr(i.indpred, i.indrelid) LIKE '%superseded_at IS NULL%'
    );
    IF bad IS NOT NULL THEN
        RAISE EXCEPTION '00352: live type-name uniqueness index missing, invalid, or not partial on superseded_at IS NULL: %', bad;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- Restore 00330's whole-table uniqueness so a rollback returns the schema to
-- its pre-00352 shape. A live row and a superseded row of the same spelling can
-- exist while this migration is applied, so the collisions are resolved the way
-- 00330 resolves one: the row without a claim on the spelling is renamed to a
-- free archived spelling (`<name>~superseded-<id>`) and keeps its
-- `superseded_at`, so its version history stays intact. Within a folded
-- spelling the live row wins; among superseded rows the most recently touched
-- one keeps the name. That leaves exactly one row per spelling for the index.
--
-- As in Up, the index is replaced CONCURRENTLY (NO TRANSACTION), the target is
-- dropped first so a retry rebuilds an interrupted build, and a post-condition
-- guard refuses to record a version whose index did not take effect.

-- +goose StatementBegin
DO $$
DECLARE
    dup RECORD;
    candidate text;
    suffix_len int;
    nonce int;
BEGIN
    FOR dup IN
        SELECT id, project_id, type_name
        FROM (
            SELECT id, project_id, type_name,
                   row_number() OVER (
                       PARTITION BY project_id, lower(type_name)
                       ORDER BY (superseded_at IS NOT NULL), updated_at DESC, id
                   ) AS rn
            FROM kb.project_object_schema_registry
        ) ranked
        WHERE rn > 1
        ORDER BY project_id, lower(type_name), rn
    LOOP
        suffix_len := 8;
        nonce := 0;
        LOOP
            candidate := dup.type_name || '~superseded-' ||
                         left(replace(dup.id::text, '-', ''), suffix_len);
            IF nonce > 0 THEN
                candidate := candidate || '-' || nonce;
            END IF;
            EXIT WHEN NOT EXISTS (
                SELECT 1
                FROM kb.project_object_schema_registry
                WHERE project_id = dup.project_id
                  AND lower(type_name) = lower(candidate)
            );
            IF suffix_len < 32 THEN
                suffix_len := suffix_len + 4;
            ELSE
                nonce := nonce + 1;
                IF nonce > 1000 THEN
                    RAISE EXCEPTION
                        '00352 down: cannot find a free archived spelling for type % (id %) in project %; rename the duplicate by hand, then retry',
                        dup.type_name, dup.id, dup.project_id;
                END IF;
            END IF;
        END LOOP;

        UPDATE kb.project_object_schema_registry
        SET type_name = candidate,
            superseded_at = COALESCE(superseded_at, now()),
            enabled = false
        WHERE id = dup.id;
    END LOOP;
END
$$;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS kb.uq_object_schema_registry_project_type_lower;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_object_schema_registry_project_type_lower
    ON kb.project_object_schema_registry (project_id, lower(type_name));
-- +goose StatementEnd

-- +goose StatementBegin
DO $$
DECLARE
    bad text;
BEGIN
    SELECT string_agg(e.name, ', ') INTO bad
    FROM (VALUES ('uq_object_schema_registry_project_type_lower')) AS e(name)
    WHERE NOT EXISTS (
        SELECT 1
        FROM pg_index i
        JOIN pg_class c ON c.oid = i.indexrelid
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'kb'
          AND c.relname = e.name
          AND i.indisvalid
          AND i.indisready
          AND i.indisunique
          AND i.indpred IS NULL
    );
    IF bad IS NOT NULL THEN
        RAISE EXCEPTION '00352 down: whole-table type-name uniqueness index missing, invalid, or still partial: %', bad;
    END IF;
END
$$;
-- +goose StatementEnd
