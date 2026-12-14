-- +goose Up
-- Organization plan entitlements (issue #2100).
--
-- The product server has no billing system yet, so this table is the
-- entitlement seam between a plan/billing provider (future) and feature gates
-- (starting with agent sandboxes). One row per organization:
--
--   plan      free-form plan name; "free" is the only plan that denies paid
--             features by default, any other plan ("paid", ...) grants them.
--   features  per-feature overrides, e.g. {"agent_sandboxes": true}. An explicit
--             entry wins over the plan default, which is how an operator grants
--             a single feature to a free org without recording a paid plan.
--   source    how the row came to be: signup (default free tier),
--             grandfathered (existing org at the plan-gate cutover),
--             operator_grant (superadmin write), or default.
--
-- Resolution is fail-closed: an organization with no row is treated as the
-- free plan with no features. Existing organizations are backfilled below as
-- grandfathered (plan free + agent_sandboxes override) so the cutover does not
-- silently cut off tenants that already use agent sandboxes. New signups get an
-- explicit free row with no overrides from the auto-provision path.
CREATE TABLE IF NOT EXISTS kb.org_entitlements (
    org_id     uuid PRIMARY KEY REFERENCES kb.orgs(id) ON DELETE CASCADE,
    plan       text NOT NULL DEFAULT 'free',
    features   jsonb NOT NULL DEFAULT '{}'::jsonb,
    source     text NOT NULL DEFAULT 'default',
    note       text,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

-- Grandfather tenants that existed before agent sandboxes became plan-gated.
-- ON CONFLICT DO NOTHING keeps the migration idempotent and never overwrites a
-- row an operator already wrote.
INSERT INTO kb.org_entitlements (org_id, plan, features, source, note)
SELECT o.id,
       'free',
       '{"agent_sandboxes": true}'::jsonb,
       'grandfathered',
       'Existing organization granted agent sandboxes before plan gating (issue #2100)'
FROM kb.orgs o
WHERE o.deleted_at IS NULL
ON CONFLICT (org_id) DO NOTHING;

-- +goose Down
DROP TABLE IF EXISTS kb.org_entitlements;
