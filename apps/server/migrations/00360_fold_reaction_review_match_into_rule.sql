-- Review used to be two things: a rule-level `review` block on the definition
-- and, before #2076, an agent-level reviewer registration stored on the runtime
-- row as kb.agents.reaction_config.{reviewer,reviewSubjectType,reviewMatch}.
-- 00356 folded the rule-level block into the rule's own `match`; it could not
-- see the older agent-level key, which lives on the runtime row rather than on
-- the definition.
--
-- Selection is rules-first now: Repository.FindAgentsForObject ->
-- AgentDefinition.SelectsObject consults the definition's authored rules, and
-- the legacy reaction config is read only when the definition has no rules at
-- all (legacyReactionConfigSelects). A definition that carries BOTH an authored
-- GitHubReviewLane rule and a leftover reaction_config.reviewMatch therefore
-- silently loses the narrowing whenever that rule has no `match`: the empty
-- rule accepts every lane, so the reviewer becomes required on lanes whose
-- label it was never meant to take. This is the shape the old review panel left
-- behind by default -- the rule it authored plus the reviewMatch it wrote.
--
-- This migration folds the legacy predicate list into the definition's empty
-- GitHubReviewLane rule(s), then drops the key from the runtime config. The
-- predicates carry over unchanged: selection has always evaluated
-- reviewMatch against the lane's properties (sources.reviewLaneProperties),
-- exactly the input the rule's own `match` now receives, and the rule already
-- names the lane object type, so reviewSubjectType needs no translation.
--
-- Scope is deliberate:
--   * only a GitHubReviewLane rule with no conditions is folded into; a rule
--     that already carries conditions keeps the operator's authored narrowing
--     rather than having the legacy list merged into it;
--   * a definition with no lane rule is untouched -- the legacy fallback still
--     consults its reaction config, so its reviewMatch is not dead data;
--   * the legacy key is dropped only after a fold, so a definition that did
--     not fold keeps the behavior it had.
--
-- One definition can be bound to several runtime agents, and the schema places
-- no uniqueness constraint on them. The rule carries a single `match`, so a
-- fold is deterministic only when every linked agent that still carries the
-- key carries the SAME predicate list. When they disagree (say one agent
-- narrowed on review:ui and another on review:security) there is no correct
-- choice: folding one list silently discards the other agent's narrowing, and
-- the Down section cannot restore it because the folded predicate cannot be
-- attributed. Such a definition is left entirely alone -- rule and keys both --
-- and the migration raises a NOTICE naming how many were skipped. Leaving the
-- legacy registration in place is recoverable by hand; guessing is not.
--
-- Idempotent: the first run removes reviewMatch from every folded runtime row,
-- so a second run has no candidates.

-- +goose Up
-- +goose StatementBegin
DROP TABLE IF EXISTS _00360_review_match_candidate;
DROP TABLE IF EXISTS _00360_ambiguous_review_match;
DROP TABLE IF EXISTS _00360_fold_review_match;

-- Every (definition, agent) pair that still carries a legacy narrowing and
-- whose definition has an empty GitHubReviewLane rule to receive it.
CREATE TEMP TABLE _00360_review_match_candidate AS
SELECT
    d.id AS definition_id,
    a.id AS agent_id,
    a.reaction_config -> 'reviewMatch' AS review_match
FROM kb.agent_definitions d
JOIN kb.agents a ON a.agent_definition_id = d.id
WHERE a.reaction_config ? 'reviewMatch'
  AND jsonb_typeof(a.reaction_config -> 'reviewMatch') = 'array'
  AND jsonb_array_length(a.reaction_config -> 'reviewMatch') > 0
  AND jsonb_typeof(d.work_config -> 'objectRules') = 'array'
  AND EXISTS (
          SELECT 1
            FROM jsonb_array_elements(d.work_config -> 'objectRules') AS rr(rule)
           WHERE (rr.rule ->> 'objectType') = 'GitHubReviewLane'
             AND CASE
                     WHEN rr.rule -> 'match' IS NULL THEN true
                     WHEN jsonb_typeof(rr.rule -> 'match') = 'array'
                         THEN jsonb_array_length(rr.rule -> 'match') = 0
                     WHEN jsonb_typeof(rr.rule -> 'match') = 'null' THEN true
                     ELSE false
                 END
      );

-- Definitions whose linked agents carry diverging predicate lists. Their fold
-- would depend on row order, so they are excluded from both updates below.
CREATE TEMP TABLE _00360_ambiguous_review_match AS
SELECT definition_id
  FROM _00360_review_match_candidate
 GROUP BY definition_id
HAVING count(DISTINCT review_match) > 1;

CREATE TEMP TABLE _00360_fold_review_match AS
SELECT
    c.definition_id,
    c.agent_id,
    COALESCE(
        (
            SELECT jsonb_agg(
                       CASE
                           WHEN (r.rule ->> 'objectType') = 'GitHubReviewLane'
                                AND CASE
                                        WHEN r.rule -> 'match' IS NULL THEN true
                                        WHEN jsonb_typeof(r.rule -> 'match') = 'array'
                                            THEN jsonb_array_length(r.rule -> 'match') = 0
                                        WHEN jsonb_typeof(r.rule -> 'match') = 'null' THEN true
                                        ELSE false
                                    END
                           THEN r.rule || jsonb_build_object(
                                    'match',
                                    COALESCE(
                                        CASE
                                            WHEN jsonb_typeof(r.rule -> 'match') = 'array'
                                                THEN r.rule -> 'match'
                                        END,
                                        '[]'::jsonb
                                    ) || c.review_match
                                )
                           ELSE r.rule
                       END
                       ORDER BY r.ord
                   )
              FROM jsonb_array_elements(d.work_config -> 'objectRules')
                   WITH ORDINALITY AS r(rule, ord)
        ),
        '[]'::jsonb
    ) AS object_rules
FROM _00360_review_match_candidate c
JOIN kb.agent_definitions d ON d.id = c.definition_id
WHERE NOT EXISTS (
          SELECT 1
            FROM _00360_ambiguous_review_match amb
           WHERE amb.definition_id = c.definition_id
      );

DO $$
DECLARE
    skipped_definition_count integer;
BEGIN
    SELECT count(*) INTO skipped_definition_count
      FROM _00360_ambiguous_review_match;
    IF skipped_definition_count > 0 THEN
        RAISE NOTICE '00360: % agent definition(s) have linked agents carrying different reaction_config.reviewMatch lists; left their lane rules and legacy keys unchanged', skipped_definition_count;
    END IF;
END $$;

-- One row per definition: DISTINCT keeps a definition with several equally
-- narrowed agents from being updated once per agent.
UPDATE kb.agent_definitions d
   SET work_config = jsonb_set(d.work_config, '{objectRules}', f.object_rules, false)
  FROM (
        SELECT DISTINCT definition_id, object_rules
          FROM _00360_fold_review_match
       ) f
 WHERE d.id = f.definition_id;

UPDATE kb.agents a
   SET reaction_config = a.reaction_config - 'reviewMatch'
  FROM _00360_fold_review_match f
 WHERE a.id = f.agent_id;

DROP TABLE IF EXISTS _00360_fold_review_match;
DROP TABLE IF EXISTS _00360_ambiguous_review_match;
DROP TABLE IF EXISTS _00360_review_match_candidate;
-- +goose StatementEnd

-- +goose Down
-- The folded predicate cannot be attributed reliably on the way back: a rule
-- may already have carried conditions and the merge has no record of which
-- predicate came from where, and the runtime rows no longer carry the key.
-- The read path accepts the folded shape, so Down is deliberately a no-op.
