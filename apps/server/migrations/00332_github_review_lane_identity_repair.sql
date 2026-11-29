-- +goose Up
-- Repair the review-lane collapse that 00331 performed, and make the identity
-- it promised real: exactly one HEAD row per (pull request, lane).
--
-- 00331 cannot be amended once it has landed on dev (the migration-immutability
-- gate forbids editing an applied migration), so this forward migration carries
-- the two corrections. It is idempotent and safe on an environment that has not
-- run 00331 yet: it only touches rows whose external reference is already in
-- properties, and it re-derives the same shape 00331 should have written.
--
-- The two defects being repaired:
--
--   A. 00331 cancelled the losing lane but left it in the HEAD set, so one
--      (source_id, external_id, lane) could match two HEAD rows. Because
--      FindHeadByExternalRef ordered by version DESC, the cancelled stale-head
--      lane won and the next webhook revived it beside the real live lane,
--      leaving two claimable lanes for one reviewer.
--
--   B. 00331 ranked by updated_at DESC, so an already-cancelled sibling that
--      had been touched later won the partition and cancelled the live lane.
--      Nothing re-enqueued it, so the review never ran and the gate stayed
--      pending.
--
-- Both are fixed structurally here: a non-cancelled row always outranks a
-- cancelled one, and every loser is tied out of the HEAD set with
-- supersedes_id instead of merely being cancelled.

-- ---- 1. Re-open a lane 00331 cancelled by mistake --------------------------
-- Defect B can leave an identity with no live lane at all. Recover the row that
-- still carries the pull request's current head — that is the lane 00331's
-- updated_at ranking cancelled — but only for an open pull request. A closed or
-- draft pull request keeps its lanes cancelled, as dispatch wrote them.
WITH lane_heads AS (
    SELECT id,
           project_id,
           properties->>'source_id' AS source_id,
           properties->>'external_id' AS external_id,
           COALESCE(properties->>'lane', '') AS lane,
           properties->>'head_sha' AS head_sha,
           version,
           status
      FROM kb.graph_objects
     WHERE type = 'GitHubReviewLane'
       AND supersedes_id IS NULL
       AND branch_id IS NULL
       AND properties ? 'source_id'
       AND properties ? 'external_id'
),
parent_heads AS (
    SELECT DISTINCT ON (
               project_id,
               properties->>'source_id',
               properties->>'external_id'
           )
           project_id,
           properties->>'source_id' AS source_id,
           properties->>'external_id' AS external_id,
           properties->>'head_sha' AS head_sha,
           COALESCE(properties->>'status', '') AS parent_status
      FROM kb.graph_objects
     WHERE type = 'GitHubPullRequest'
       AND supersedes_id IS NULL
       AND branch_id IS NULL
       AND properties ? 'source_id'
       AND properties ? 'external_id'
     ORDER BY project_id,
              properties->>'source_id',
              properties->>'external_id',
              version DESC,
              id DESC
),
revived AS (
    SELECT DISTINCT ON (lh.project_id, lh.source_id, lh.external_id, lh.lane)
           lh.id
      FROM lane_heads lh
      JOIN parent_heads p
        ON p.project_id = lh.project_id
       AND p.source_id = lh.source_id
       AND p.external_id = lh.external_id
     WHERE p.parent_status = 'open'
       AND lh.head_sha IS NOT NULL
       AND lh.head_sha = p.head_sha
       AND NOT EXISTS (
               SELECT 1
                 FROM lane_heads live
                WHERE live.project_id = lh.project_id
                  AND live.source_id = lh.source_id
                  AND live.external_id = lh.external_id
                  AND live.lane = lh.lane
                  AND COALESCE(live.status, '') <> 'cancelled'
           )
     ORDER BY lh.project_id,
              lh.source_id,
              lh.external_id,
              lh.lane,
              lh.version DESC,
              lh.id DESC
)
UPDATE kb.graph_objects o
   SET status = 'ready',
       properties = o.properties || jsonb_build_object('status', 'ready')
  FROM revived r
 WHERE o.id = r.id
   AND COALESCE(o.status, '') = 'cancelled';

-- ---- 2. Retire every duplicate HEAD under the identity ---------------------
-- The winner is the most recently touched *live* row; an already-cancelled row
-- only wins when it is the only kind left (a closed pull request). Every other
-- HEAD row is superseded by the winner, so the identity matches exactly one
-- HEAD row and FindHeadByExternalRef cannot return a stale lane.
WITH ranked AS (
    SELECT id,
           first_value(id) OVER w AS head_id,
           row_number() OVER w AS rn
      FROM kb.graph_objects
     WHERE type = 'GitHubReviewLane'
       AND supersedes_id IS NULL
       AND branch_id IS NULL
       AND properties ? 'source_id'
       AND properties ? 'external_id'
    WINDOW w AS (
        PARTITION BY project_id,
                     properties->>'source_id',
                     properties->>'external_id',
                     COALESCE(properties->>'lane', '')
        ORDER BY (COALESCE(status, '') = 'cancelled') ASC,
                 updated_at DESC,
                 version DESC,
                 id DESC
    )
)
UPDATE kb.graph_objects o
   SET supersedes_id = r.head_id,
       status = 'cancelled',
       properties = o.properties || jsonb_build_object('status', 'cancelled')
  FROM ranked r
 WHERE o.id = r.id
   AND r.rn > 1
   AND o.supersedes_id IS NULL;

-- +goose Down
-- The duplicate rows and their original statuses cannot be reconstructed (the
-- stale row's pre-collapse status is the one this migration overwrote), so the
-- down path is deliberately a no-op. Dropping the properties would be worse:
-- the identity would disappear with them.
