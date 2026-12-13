-- Review is no longer a rule concept: a reviewer is an ordinary work rule over
-- the review lane object type, with its selection conditions on the rule's own
-- `match` list. Definitions authored before the move carry a `review` block
-- (`{subjectType, match}`) on the rule row.
--
-- The read path already folds the block while unmarshalling (AgentObjectRule's
-- UnmarshalJSON), so selection keeps working without this. The backfill exists
-- so the stored shape matches the authored one: a rule's conditions live in
-- `match`, and nothing re-authors `review` from a stale row. `subjectType` is
-- dropped rather than translated: the rule already names the lane object type
-- as its ObjectType, and the old validation required exactly that, so the
-- subject was only an indirection to the item the agent takes.
--
-- Idempotent: it only rewrites rules that still carry a `review` key.
--
-- One consequence is not mechanically repairable: a folded condition is now
-- evaluated against the review lane instead of the parent pull request. The lane
-- carries the same identity properties (repo, pr_number, head_sha, base_sha,
-- title, state, labels, draft, changed_files) and records the pull request's
-- author as `reporter`/`reporter_type`, so an author condition must name
-- `reporter` rather than the subject's `author`. The lane's `status` is its own
-- pickup status (ready, or draft for a draft head), not the pull request's
-- state. The read alias cannot translate those paths, so such a rule is
-- re-saved (or corrected by hand).

-- +goose Up
-- +goose StatementBegin
UPDATE kb.agent_definitions d
   SET work_config = jsonb_set(
           d.work_config,
           '{objectRules}',
           COALESCE(
               (
                   SELECT jsonb_agg(
                              CASE
                                  WHEN r.rule ? 'review'
                                  THEN (r.rule - 'review')
                                       || jsonb_build_object(
                                              'match',
                                              COALESCE(r.rule -> 'match', '[]'::jsonb)
                                              || COALESCE(r.rule -> 'review' -> 'match', '[]'::jsonb)
                                          )
                                  ELSE r.rule
                              END
                              ORDER BY r.ord
                          )
                     FROM jsonb_array_elements(d.work_config -> 'objectRules')
                          WITH ORDINALITY AS r(rule, ord)
               ),
               '[]'::jsonb
           ),
           false
       )
 WHERE jsonb_typeof(d.work_config -> 'objectRules') = 'array'
   AND EXISTS (
           SELECT 1
             FROM jsonb_array_elements(d.work_config -> 'objectRules') AS rr(rule)
            WHERE rr.rule ? 'review'
       );
-- +goose StatementEnd

-- +goose Down
-- The original `review` block cannot be reconstructed reliably: a rule that
-- already carried conditions has them merged with the folded ones, and there is
-- no record of which predicate came from where. The read path still accepts the
-- folded shape, so the down path is deliberately a no-op.
