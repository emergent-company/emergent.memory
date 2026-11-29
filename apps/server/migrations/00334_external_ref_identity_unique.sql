-- +goose NO TRANSACTION
-- +goose Up
-- The external reference has to BE the identity, not a convention.
--
-- 00331 moved a source-synced object's identity out of the encoded `key` and
-- into typed properties. 00332 repaired the two ways its review-lane collapse
-- was wrong (a cancelled row is still HEAD; `updated_at` ranked the retired
-- lane first) and made the finder repeat the index's existence predicate so the
-- shipped lookup is not a sequential scan.
--
-- Neither migration makes the identity an invariant. 00332 is scoped to
-- `GitHubReviewLane`, so a duplicate HEAD for any other source-synced type is
-- still possible; and nothing stops a writer from inserting a second HEAD for
-- one reference. A future webhook then updates whichever row the finder returns
-- and the other stays claimable — the failure 00332 repaired by hand, one
-- provider event away from recurring.
--
-- This migration generalises the collapse to every type the identity covers and
-- enforces it in the database:
--
--   1. Retire duplicate HEAD rows, on the exact scope the index below will
--      constrain. The survivor is the live row (a deleted one is never
--      resurrected over it) and, among live rows, the one whose `head_sha`
--      equals its pull request's current head — the signal 00331 never
--      overwrote — then a non-terminal status, then recency.
--   2. Replace the lookup index with a partial UNIQUE one, mirroring
--      IDX_graph_objects_upsert_main for the keyed identity.
--
-- Re-opening a lane 00331 cancelled at an open pull request's head is NOT
-- repeated here: 00332 owns it, and 00332 always runs before this migration, so
-- no cancelled HEAD lane can survive at an open head by the time step 1 runs.
-- Step 1 is still load-bearing after 00332, which is scoped to review lanes: an
-- issue or pull-request HEAD row duplicated by the old key convention would make
-- step 2's unique build fail.
--
-- NO TRANSACTION because the index is built CONCURRENTLY. Every statement is
-- idempotent, so a retry after a failed concurrent build completes cleanly.
-- The swap drops the old index before building the new one, so a build that
-- fails leaves the external-reference lookup without an index until the retry
-- (goose records the version only on success, and the deploy is blocked by the
-- failure). The alternative — create under a temporary name, then rename — buys
-- nothing a retry does not, and costs a second full concurrent build.

-- +goose StatementBegin

-- ---- 1. One HEAD row per external identity -------------------------------
--
-- A legacy per-head review lane is a separate object for the same logical lane;
-- marking it as superseded by the survivor retires it from the HEAD set while
-- keeping the row (deleting it would erase the audit trail, and a tombstone
-- would keep occupying the identity).
--
-- Survivor order, most significant first: not tombstoned, then the lane whose
-- `head_sha` equals the pull request's current head, then a non-terminal status,
-- then most recently touched, then id for determinism.
--
-- Live before tombstoned is first on purpose: a deleted object is never
-- resurrected over a live one, and it keeps occupying the identity slot until a
-- restore supersedes it. The head signal therefore decides among live
-- candidates, which is the case 00331 got wrong; it is only as good as the
-- `head_sha` properties either side carries, and with neither present the order
-- falls back to status and recency.
--
-- Only rows the unique index can actually constrain take part: those whose
-- `source_id` and `external_id` expressions are non-NULL. The index is a btree,
-- so a NULL expression is distinct and never refuses a second row; collapsing
-- such a group would retire HEAD rows the identity never covered (an
-- `external_id` property on an unrelated imported object is not a source
-- reference). The predicate is IS NOT NULL rather than non-empty on purpose: an
-- empty string is a *value*, two rows sharing it collide in the index, and
-- excluding them would let the CREATE UNIQUE INDEX below fail on a shape this
-- statement was meant to repair.
WITH pr AS (
    SELECT DISTINCT ON (
               project_id,
               properties->>'source_id',
               properties->>'external_id'
           )
           project_id,
           properties->>'source_id' AS src,
           properties->>'external_id' AS ext,
           properties->>'head_sha' AS head_sha
      FROM kb.graph_objects
     WHERE type = 'GitHubPullRequest'
       AND supersedes_id IS NULL
       AND branch_id IS NULL
     ORDER BY project_id,
              properties->>'source_id',
              properties->>'external_id',
              (deleted_at IS NOT NULL),
              version DESC,
              id
),
ranked AS (
    SELECT o.id,
           first_value(o.id) OVER w AS survivor,
           row_number() OVER w AS rn
      FROM kb.graph_objects o
      LEFT JOIN pr
             ON pr.project_id = o.project_id
            AND pr.src = o.properties->>'source_id'
            AND pr.ext = o.properties->>'external_id'
     WHERE o.supersedes_id IS NULL
       AND o.branch_id IS NULL
       AND o.properties->>'source_id' IS NOT NULL
       AND o.properties->>'external_id' IS NOT NULL
    WINDOW w AS (
        PARTITION BY o.project_id,
                     o.type,
                     o.properties->>'source_id',
                     o.properties->>'external_id',
                     COALESCE(o.properties->>'lane', '')
        ORDER BY (o.deleted_at IS NOT NULL),
                 (COALESCE(pr.head_sha, '') = COALESCE(o.properties->>'head_sha', '')) DESC,
                 (COALESCE(o.status, '') IN ('cancelled', 'done', 'failed')),
                 o.updated_at DESC,
                 o.id
    )
)
UPDATE kb.graph_objects o
   SET supersedes_id = r.survivor
  FROM ranked r
 WHERE o.id = r.id
   AND r.rn > 1
   AND r.survivor <> o.id;

-- +goose StatementEnd


-- +goose StatementBegin

-- ---- 2. The identity, enforced -------------------------------------------
--
-- Partial on the HEAD predicates alone, which the lookup also filters on, so
-- the planner can use it. Unique: the advisory lock serializes concurrent
-- upserts for one reference, and this is what makes a second HEAD for the same
-- reference impossible rather than merely unlikely — the same guarantee
-- IDX_graph_objects_upsert_main gives the keyed identity.
--
-- Deliberately NO `deleted_at IS NULL` in the predicate: a tombstoned HEAD must
-- keep its slot, so a restore supersedes it before inserting (which it does).
--
-- One statement per block: a CONCURRENTLY build cannot run inside an implicit
-- transaction, and goose sends a block as a single Exec.
DROP INDEX CONCURRENTLY IF EXISTS kb.idx_graph_objects_external_ref;

-- +goose StatementEnd

-- +goose StatementBegin

CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS idx_graph_objects_external_ref
    ON kb.graph_objects (
        project_id,
        type,
        (properties->>'source_id'),
        (properties->>'external_id'),
        COALESCE(properties->>'lane', '')
    )
    WHERE supersedes_id IS NULL
      AND branch_id IS NULL;

-- +goose StatementEnd

-- +goose Down
-- The superseded duplicates cannot be told apart from rows superseded by the
-- ordinary version chain, and a re-opened lane cannot be told from one the
-- provider re-opened, so the down path only restores 00331's index shape.
-- Nothing depends on that shape: a non-unique index answers the same lookups,
-- just without the guarantee.
-- +goose StatementBegin
DROP INDEX CONCURRENTLY IF EXISTS kb.idx_graph_objects_external_ref;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_graph_objects_external_ref
    ON kb.graph_objects (
        project_id,
        type,
        (properties->>'source_id'),
        (properties->>'external_id')
    )
    WHERE supersedes_id IS NULL
      AND branch_id IS NULL
      AND properties ? 'external_id';
-- +goose StatementEnd
