-- +goose Up
-- +goose StatementBegin

-- Resolve the action-required rows whose branch no longer exists (#1944 review).
--
-- `extraction.review_ready` asks a member to review a staging branch. Merge has
-- resolved its rows since the row was introduced, but two other paths remove a
-- branch without touching notifications: the API delete route (now covered in
-- code) and the two background cleaners — the extraction branch sweep
-- (unmerged branches past retention) and the branch row GC (merged branches past
-- retention). Measured on the live deployment 2026-12-04: 757 unresolved
-- review-ready rows account-wide, 405 of them naming branches that were already
-- deleted (381 + 23 in Yggdrasil projects, 1 in mcj-kb). Those rows are already
-- orphaned, so no future resolver run can reach them; this migration is the
-- one-off repair, and the code change keeps new ones from accumulating.
--
-- Rows are resolved, not cleared: that is what the merge resolver already does,
-- so the row leaves the action-required count and the inbox's action filter
-- while the audit trail stays.
--
-- The predicate is by resource, not by event key: a row is only resolvable this
-- way when it names a `graph_branch` that is gone, whatever produced it. A row
-- whose branch still exists is untouched.
UPDATE kb.notifications AS n
SET action_status = 'resolved',
    action_status_at = now(),
    updated_at = now()
WHERE n.requires_action = true
  AND n.action_status IS NULL
  AND n.cleared_at IS NULL
  AND n.related_resource_type = 'graph_branch'
  AND n.related_resource_id IS NOT NULL
  AND NOT EXISTS (
      SELECT 1
      FROM kb.branches AS b
      WHERE b.id = n.related_resource_id
  );

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
-- No-op: the resolved rows named branches that no longer exist. Restoring the
-- action-required state would re-raise work nobody can do.
-- +goose StatementEnd
