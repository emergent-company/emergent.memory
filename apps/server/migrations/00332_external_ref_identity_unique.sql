-- +goose NO TRANSACTION
-- +goose Up
-- The external reference has to BE the identity, not a convention.
--
-- 00331 moved a source-synced object's identity out of the encoded `key` and
-- into typed properties, and added a lookup index. Three things were wrong with
-- that first pass, all caught in review before it had been deployed anywhere:
--
--   1. It only cancelled duplicate legacy review lanes, so several HEAD rows
--      kept the same (source, external coordinate, lane). The finder orders by
--      `version` and could therefore return a retired lane instead of the live
--      one — and the next webhook would update that retired row in place,
--      leaving two claimable lanes for one reviewer. Cancellation is a status,
--      not a retirement: a cancelled row is still HEAD.
--   2. It chose the survivor by `updated_at DESC`, which is the *retired* lane:
--      the old code touched a lane when it cancelled it for a new head, so the
--      most recently updated row in a group is usually the stale one. On a
--      migrated pull request that was mid-review this cancelled the live lane.
--   3. The index was partial on `properties ? 'external_id'`, which the
--      lookup's `properties->>'external_id' = ?` does not imply, so it was
--      never used and every webhook scanned the table.
--
-- This migration repairs (1) and (2) and replaces the index for (3).
--
-- It is safe whether or not 00331 ran, and it recovers what 00331 destroyed:
-- the live lane is the one whose `head_sha` equals the pull-request object's
-- current `head_sha` — a signal 00331 never touched — so a lane 00331 cancelled
-- at the current head is re-opened for a pull request that is still open. A
-- lane legitimately cancelled for a closed or draft pull request is left alone,
-- because the parent's status is `closed`.
--
-- NO TRANSACTION because the index is built CONCURRENTLY. Every statement is
-- idempotent, so a retry after a failed concurrent build completes cleanly.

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

-- ---- 2. Re-open the live lane 00331 cancelled ----------------------------
--
-- A review lane is cancelled when its pull request closes or goes to draft, and
-- that is the only legitimate same-head cancellation. So a cancelled lane that
-- sits at the current head of an *open* pull request was cancelled by 00331,
-- not by the provider: put it back to the claimable status the dispatcher uses,
-- which is what stops an in-flight review from stalling until the next push.
--
-- The properties mirror is written too: statusForWrite reads
-- properties["status"] in preference to the column, so a column-only repair
-- would flip back to cancelled on the next ordinary update.
UPDATE kb.graph_objects o
   SET status = 'ready',
       properties = jsonb_set(o.properties, '{status}', '"ready"', true)
  FROM (
        SELECT DISTINCT ON (
                   project_id,
                   properties->>'source_id',
                   properties->>'external_id'
               )
               project_id,
               properties->>'source_id' AS src,
               properties->>'external_id' AS ext,
               properties->>'head_sha' AS head_sha,
               COALESCE(properties->>'status', '') AS pr_status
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
       ) pr
 WHERE o.type = 'GitHubReviewLane'
   AND o.supersedes_id IS NULL
   AND o.branch_id IS NULL
   AND o.deleted_at IS NULL
   AND pr.project_id = o.project_id
   AND pr.src = o.properties->>'source_id'
   AND pr.ext = o.properties->>'external_id'
   AND pr.pr_status = 'open'
   AND COALESCE(o.status, '') = 'cancelled'
   AND COALESCE(pr.head_sha, '') <> ''
   AND pr.head_sha = COALESCE(o.properties->>'head_sha', '');

-- +goose StatementEnd

-- +goose StatementBegin

-- ---- 3. The identity, enforced -------------------------------------------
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
