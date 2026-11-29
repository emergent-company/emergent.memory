-- +goose NO TRANSACTION
-- +goose Up
-- GitHub work objects stop encoding their provider identity into the internal
-- `key` column. The key is dedup plumbing, not something a user sets or reads;
-- the identity now lives where every other object keeps its metadata — typed
-- properties (`source_id` + `external_id`, plus `lane` for a review lane) — and
-- `name` carries the title.
--
-- The dispatcher derives the same identity directly, so this migration exists
-- only to convert rows written by the previous release. It is idempotent: the
-- properties are only filled when absent, the title only when the row is
-- nameless, and the key is only cleared when it still has the encoded shape.
--
-- Deploy window: our deployments recreate the container (compose), so there is
-- no old writer. A rolling upgrade that briefly runs the previous release
-- alongside this one can still write a keyed row without the new properties;
-- the new code cannot see such a row by external reference, so it would create
-- the new-shape object beside it. That stray row is inert (it carries a key and
-- no `external_id`) and can be retired by an operator; nothing reads it.
--
-- +goose StatementBegin

-- ---- 1. Lift the source registration id into properties -------------------
UPDATE kb.graph_objects
   SET properties = properties || jsonb_build_object(
           'source_id', substring(key from '^github:([0-9a-fA-F-]{36}):')
       )
 WHERE type IN ('GitHubIssue', 'GitHubPullRequest', 'GitHubReviewLane')
   AND key ~ '^github:[0-9a-fA-F-]{36}:'
   AND properties->>'source_id' IS NULL;

-- ---- 2. Lift the provider coordinate into properties ----------------------
-- `owner/repo#123` is everything up to the first colon after the source id.
-- A review-lane key appends `:review:<agent>:<sha>` (or `:<lane>`), which is
-- deliberately not part of the external coordinate: the lane is a property.
UPDATE kb.graph_objects
   SET properties = properties || jsonb_build_object(
           'external_id', substring(key from '^github:[0-9a-fA-F-]{36}:([^:]+#[0-9]+)')
       )
 WHERE type IN ('GitHubIssue', 'GitHubPullRequest', 'GitHubReviewLane')
   AND key ~ '^github:[0-9a-fA-F-]{36}:'
   AND properties->>'external_id' IS NULL;

-- ---- 3. Collapse the legacy per-head review lanes -------------------------
-- The previous release put the head SHA in a lane's key, so one (pull request,
-- lane) could hold several rows: the live one plus the cancelled ones it
-- replaced. The identity is now (pull request, lane) with the head as a mutable
-- property, so only the most recently touched row may stay live. The others are
-- cancelled in place — never deleted — because a leftover `ready` row would be
-- picked up by the work reconciler and dispatched as a second review.
WITH ranked AS (
    SELECT id,
           row_number() OVER (
               PARTITION BY project_id,
                            properties->>'source_id',
                            properties->>'external_id',
                            COALESCE(properties->>'lane', '')
               ORDER BY updated_at DESC, version DESC, id DESC
           ) AS rn
      FROM kb.graph_objects
     WHERE type = 'GitHubReviewLane'
       AND supersedes_id IS NULL
       AND properties ? 'external_id'
)
UPDATE kb.graph_objects o
   SET status = 'cancelled',
       properties = o.properties || jsonb_build_object('status', 'cancelled')
  FROM ranked r
 WHERE o.id = r.id
   AND r.rn > 1
   AND COALESCE(o.status, '') <> 'cancelled';

-- ---- 4. A nameless row takes its title from properties --------------------
-- The dispatcher has always written properties.title, so a row whose column is
-- empty can be titled from it without guessing. No machine string is invented.
UPDATE kb.graph_objects
   SET name = NULLIF(btrim(properties->>'title'), '')
 WHERE type IN ('GitHubIssue', 'GitHubPullRequest', 'GitHubReviewLane')
   AND NULLIF(btrim(COALESCE(name, '')), '') IS NULL
   AND NULLIF(btrim(COALESCE(properties->>'title', '')), '') IS NOT NULL;

-- ---- 5. Retire the encoded key -------------------------------------------
-- `key` is nullable, and the only uniqueness constraint is partial on
-- `key IS NOT NULL`, so clearing it is safe. The external reference above is
-- now the identity the dispatcher resolves.
UPDATE kb.graph_objects
   SET key = NULL
 WHERE type IN ('GitHubIssue', 'GitHubPullRequest', 'GitHubReviewLane')
   AND key ~ '^github:[0-9a-fA-F-]{36}:';

-- +goose StatementEnd

-- +goose StatementBegin
-- The lookup the dispatcher performs: HEAD row by (project, type, source,
-- external coordinate). Partial on the property the row is identified by, so
-- only source-synced objects pay for it. Built CONCURRENTLY, hence the
-- NO TRANSACTION header: each statement above commits on its own and all four
-- are idempotent, so a retry completes cleanly.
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

-- +goose Down
-- The encoded key cannot be reconstructed faithfully (the lane suffix carried
-- the head SHA, which the object may since have moved past), so the down path
-- only drops the index. Rows keep their properties; the previous release would
-- simply fail to find them by key.
-- +goose StatementBegin
DROP INDEX IF EXISTS kb.idx_graph_objects_external_ref;
-- +goose StatementEnd
