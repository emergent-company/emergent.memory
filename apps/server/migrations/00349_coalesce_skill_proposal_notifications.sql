-- +goose Up
-- +goose StatementBegin

-- Collapse the per-proposal `skill.proposal.staged` rows into the one-per-project
-- queue row the notifier now writes (#1944 review).
--
-- Before this change every staged proposal created its own action-required row,
-- so one project accumulated 106 rows for 99 pending proposals in five days. The
-- notifier now writes a single row per project keyed `skill.proposals:<project>`;
-- the old rows carry group_key IS NULL and nothing would ever rewrite or resolve
-- them. The pending-queue cap also stops new stagings at 50, so a future staging
-- cannot absorb them either: without this backfill the deploy leaves every old
-- row in place and adds one more.
--
-- Rows are cleared rather than deleted, so the audit trail survives (the same
-- choice as 00219). Clearing also frees the active (user_id, group_key) unique
-- slot for the coalesced row. Per member and project the newest row is kept and
-- becomes the queue row; the rest are cleared. A project with nothing left to
-- review has no queue to point at, so all of its legacy rows are cleared.
--
-- The title is written here only for the rows this migration converts: it is a
-- one-off data fix, not a second source of truth. Every later title comes from
-- the notifier's skillProposalQueueTitle.

-- 1. A project with no pending proposals has no queue to point at.
UPDATE kb.notifications AS n
SET cleared_at = now(),
    read = true,
    read_at = COALESCE(n.read_at, now()),
    updated_at = now()
WHERE n.event_key = 'skill.proposal.staged'
  AND n.group_key IS NULL
  AND n.action_status IS NULL
  AND n.cleared_at IS NULL
  AND NOT EXISTS (
      SELECT 1
      FROM kb.skill_proposals AS p
      WHERE p.project_id = n.project_id
        AND p.status IN ('pending', 'applying')
  );

-- 2. Keep the newest legacy row per (member, project); clear the rest.
UPDATE kb.notifications AS n
SET cleared_at = now(),
    read = true,
    read_at = COALESCE(n.read_at, now()),
    updated_at = now()
WHERE n.event_key = 'skill.proposal.staged'
  AND n.group_key IS NULL
  AND n.action_status IS NULL
  AND n.cleared_at IS NULL
  AND EXISTS (
      SELECT 1
      FROM kb.notifications AS newer
      WHERE newer.event_key = n.event_key
        AND newer.group_key IS NULL
        AND newer.action_status IS NULL
        AND newer.cleared_at IS NULL
        AND newer.user_id = n.user_id
        AND newer.project_id = n.project_id
        AND (newer.created_at, newer.id) > (n.created_at, n.id)
  );

-- 3. A member who already holds a live queue row (a re-run of this migration, or
--    a staging after the new notifier deployed) needs no legacy duplicate.
UPDATE kb.notifications AS n
SET cleared_at = now(),
    read = true,
    read_at = COALESCE(n.read_at, now()),
    updated_at = now()
WHERE n.event_key = 'skill.proposal.staged'
  AND n.group_key IS NULL
  AND n.action_status IS NULL
  AND n.cleared_at IS NULL
  AND EXISTS (
      SELECT 1
      FROM kb.notifications AS g
      WHERE g.user_id = n.user_id
        AND g.group_key = 'skill.proposals:' || n.project_id::text
        AND g.cleared_at IS NULL
  );

-- 4. Turn the surviving legacy row into the project's queue row, carrying the
--    depth the notifier would have written. The depth counts `applying` too: an
--    apply is not a decision yet, and the notifier's count does the same (see
--    Repository.CountUndecidedProposals — not CountPendingProposals, which is
--    the staging cap and deliberately counts only queued work).
--
--    A snooze is dropped: it was placed on one proposal, and letting it silence
--    the whole queue would hide work the member never deferred. The read mark is
--    kept, because it describes whether this member already looked at the row
--    that survives.
UPDATE kb.notifications AS n
SET group_key = 'skill.proposals:' || n.project_id::text,
    title = CASE
                WHEN d.depth = 1 THEN '1 skill proposal waiting for review'
                ELSE d.depth::text || ' skill proposals waiting for review'
            END,
    details = COALESCE(n.details, '{}'::jsonb) || jsonb_build_object('pending', d.depth),
    action_label = 'Review proposals',
    snoozed_until = NULL,
    updated_at = now()
FROM (
    SELECT project_id, count(*) AS depth
    FROM kb.skill_proposals
    WHERE status IN ('pending', 'applying')
    GROUP BY project_id
) AS d
WHERE n.project_id = d.project_id
  AND n.project_id IS NOT NULL
  AND n.event_key = 'skill.proposal.staged'
  AND n.group_key IS NULL
  AND n.action_status IS NULL
  AND n.cleared_at IS NULL;

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- No-op: the cleared rows were duplicates of one queue row, and the pre-fix
-- state (106 rows for 99 proposals) is not something to restore. Reverting the
-- code leaves the queue row readable rather than harmful.
-- +goose StatementEnd
