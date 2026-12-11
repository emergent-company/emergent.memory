-- +goose NO TRANSACTION
-- +goose Up
-- Make the relationship HEAD uniqueness indexes exempt tombstoned HEAD rows
-- (issue #2038).
--
-- uq_graph_relationships_head_main was
--
--   (project_id, type, src_id, dst_id) WHERE supersedes_id IS NULL AND branch_id IS NULL
--
-- with no deleted_at predicate. A soft-deleted relationship is still a HEAD
-- (nothing sets supersedes_id on a tombstone), so the tombstone occupied the key
-- just like a live row. Two consequences:
--
--   * a duplicate HEAD could not be retired by versioning a tombstone: once a
--     second chain's tombstone (or the repointed live row) sat on the same key,
--     the index rejected it, so `repair-relationship-endpoints` had to skip
--     ~55k colliding dangling rows on the largest project;
--   * a create over a soft-deleted edge could only conflict and restore, never
--     start a fresh chain.
--
-- Exempting deleted rows lets one tombstoned HEAD and one live HEAD share a key.
-- The fold in repair-relationship-endpoints uses exactly that shape: it versions
-- the head that holds the destination key as a tombstone, then repoints the
-- dangling duplicate onto the now tombstone-only key. App-side, "HEAD" lookups
-- that need the live row (GetRelationshipHead, CreateRelationship's occupancy
-- check) prefer/exclude deleted rows; readers that show tombstones already
-- filter deleted_at.
--
-- The predicate stays identical for the branch index so branch-scoped folding
-- has the same latitude. Both indexes keep their names: nothing references the
-- predicate, only the constraint.
--
-- Built CONCURRENTLY (NO TRANSACTION): kb.graph_relationships holds hundreds of
-- thousands of rows on production projects and a plain build would take an
-- access-exclusive lock. A failed CONCURRENTLY build leaves an INVALID index
-- behind, so the target name is dropped first and a retry rebuilds from scratch
-- (same pattern as 00190/00161/00170). Dropping and recreating with a looser
-- predicate cannot fail on existing data: every row the old index allowed is
-- still allowed.

DROP INDEX CONCURRENTLY IF EXISTS kb.uq_graph_relationships_head_main;

CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_graph_relationships_head_main
    ON kb.graph_relationships (project_id, type, src_id, dst_id)
    WHERE supersedes_id IS NULL AND branch_id IS NULL AND deleted_at IS NULL;

DROP INDEX CONCURRENTLY IF EXISTS kb.uq_graph_relationships_head_branch;

CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_graph_relationships_head_branch
    ON kb.graph_relationships (project_id, branch_id, type, src_id, dst_id)
    WHERE supersedes_id IS NULL AND branch_id IS NOT NULL AND deleted_at IS NULL;

-- Post-migration guard: with NO TRANSACTION each statement commits on its own,
-- so a run whose CONCURRENTLY build did not take effect can still leave the DROP
-- committed. A version recorded while the new index is missing, INVALID or still
-- carries the old predicate is the silent-partial-application failure mode
-- CONCURRENTLY migrations must guard against (issue #734, 00170). Raise so goose
-- refuses to record the version; the idempotent drop-then-create above makes the
-- retry safe.
--
-- Operator read-only equivalent:
--
--   SELECT c.relname, i.indisvalid, i.indisready, pg_get_indexdef(i.indexrelid)
--   FROM pg_index i
--   JOIN pg_class c ON c.oid = i.indexrelid
--   JOIN pg_namespace n ON n.oid = c.relnamespace
--   WHERE n.nspname = 'kb'
--     AND c.relname IN ('uq_graph_relationships_head_main',
--                       'uq_graph_relationships_head_branch');
--
-- +goose StatementBegin
DO $$
DECLARE
    bad text;
BEGIN
    SELECT string_agg(e.name, ', ') INTO bad
    FROM (VALUES ('uq_graph_relationships_head_main'),
                 ('uq_graph_relationships_head_branch')) AS e(name)
    WHERE NOT EXISTS (
        SELECT 1
        FROM pg_index i
        JOIN pg_class c ON c.oid = i.indexrelid
        JOIN pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'kb'
          AND c.relname = e.name
          AND i.indisunique
          AND i.indisvalid
          AND i.indisready
          AND pg_get_indexdef(i.indexrelid) LIKE '%deleted_at IS NULL%'
    );
    IF bad IS NOT NULL THEN
        RAISE EXCEPTION 'relationship head index(es) missing, invalid or not tombstone-exempt: %', bad;
    END IF;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- Restores the pre-00354 predicate. This fails if a fold has left a tombstoned
-- HEAD and a live HEAD on one key: the rollback cannot represent that state, and
-- the duplicates must be folded away (or the migration re-applied) first. That
-- is deliberate — silently dropping the looser index is fine, but failing to
-- rebuild the strict one would leave the key unenforced.
DROP INDEX CONCURRENTLY IF EXISTS kb.uq_graph_relationships_head_main;

CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_graph_relationships_head_main
    ON kb.graph_relationships (project_id, type, src_id, dst_id)
    WHERE supersedes_id IS NULL AND branch_id IS NULL;

DROP INDEX CONCURRENTLY IF EXISTS kb.uq_graph_relationships_head_branch;

CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS uq_graph_relationships_head_branch
    ON kb.graph_relationships (project_id, branch_id, type, src_id, dst_id)
    WHERE supersedes_id IS NULL AND branch_id IS NOT NULL;
