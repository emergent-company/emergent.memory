-- +goose Up
-- +goose StatementBegin

-- A hard, shared claim on the work a run owns (#1951).
--
-- The single-flight guard in front of a scheduled tick is check-then-act: it
-- reads kb.agent_runs for a non-terminal run and then the executor creates a
-- new run afterwards. Two scheduler replicas that dispatch the same agent in
-- the same instant can both observe no active run and both start one. The
-- window is small but real, and run creation happens after the read.
--
-- This table is the atomic half. Run creation and the claim happen in one
-- transaction: the claim row is inserted with holder_run_id already set, and a
-- unique index makes a second holder for the same claim impossible. A losing
-- dispatch records a terminal `skipped` run naming the holder instead of
-- starting a model run.
--
-- The key is (project_id, scope, COALESCE(target_id, zero-uuid), slot): target_id
-- is NULL for project-wide scopes and named (the agent id) for the first scope,
-- `agent_run`. slot is the concurrent-run slot, so a claim honours
-- maxConcurrentRuns > 1 while still enforcing the invariant in the database
-- rather than in a read.
--
-- Rows are deleted when the holder reaches a terminal status (Repository.
-- finalizeRunSideEffects), and expired rows are removed by the next claim for
-- the same key. expires_at is the crash backstop, not the normal release path.
CREATE TABLE IF NOT EXISTS kb.work_leases (
    id             uuid        PRIMARY KEY DEFAULT public.uuid_generate_v4(),
    project_id     uuid        NOT NULL,
    scope          text        NOT NULL,
    -- NULL means the scope is project-wide; a non-NULL value names the target
    -- the claim is over (e.g. the agent id for scope `agent_run`).
    target_id      uuid,
    -- Concurrent slot within the claim. 0 for single-flight claims.
    slot           integer     NOT NULL DEFAULT 0,
    holder_run_id  uuid        NOT NULL,
    acquired_at    timestamptz NOT NULL DEFAULT now(),
    expires_at     timestamptz NOT NULL,
    CONSTRAINT work_leases_scope_check CHECK (btrim(scope) <> ''),
    CONSTRAINT work_leases_slot_check CHECK (slot >= 0),
    -- Deleting an agent cascades its runs; the claim must go with them instead
    -- of waiting for expiry.
    CONSTRAINT work_leases_holder_run_fkey FOREIGN KEY (holder_run_id)
        REFERENCES kb.agent_runs (id) ON DELETE CASCADE
);

COMMENT ON TABLE kb.work_leases IS
    'Atomic work claims: run creation takes a slot under a unique index so overlapping dispatches cannot both start. Deleted on terminal transition; expires_at is the crash backstop.';

-- The one-holder-per-slot invariant. An expression unique index (rather than a
-- constraint) is required because target_id NULL must collapse to one key
-- value, not to the many NULLs a plain unique constraint would allow.
CREATE UNIQUE INDEX IF NOT EXISTS uq_work_leases_claim
    ON kb.work_leases (project_id, scope, COALESCE(target_id, '00000000-0000-0000-0000-000000000000'::uuid), slot);

-- Claim reads and the expired-row sweep both address one key.
CREATE INDEX IF NOT EXISTS idx_work_leases_key
    ON kb.work_leases (project_id, scope, COALESCE(target_id, '00000000-0000-0000-0000-000000000000'::uuid));

-- The expiry backstop is a range delete; keep it cheap on a busy project.
CREATE INDEX IF NOT EXISTS idx_work_leases_expiry
    ON kb.work_leases (expires_at);

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

DROP TABLE IF EXISTS kb.work_leases;

-- +goose StatementEnd
