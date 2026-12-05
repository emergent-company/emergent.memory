package agents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestWorkObjectClaimAtEnqueueDB proves the object claim is taken by the run
// creation path itself: a second dispatch for one object is refused at enqueue,
// long before the live-subject index would fire at start, and the claim is
// released by the holder's terminal transition or by expiry.
func TestWorkObjectClaimAtEnqueueDB(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_work_object_claim")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	orgID := uuid.NewString()
	_, err := tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "claim-org-"+orgID)
	require.NoError(t, err)

	projectID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		projectID, orgID, "claim-project-"+projectID)
	require.NoError(t, err)

	agentID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id, trigger_type, config)
		 VALUES (?, ?, 'test', '*/10 * * * *', ?, 'schedule', '{}'::jsonb)`,
		agentID, "claim-agent-"+agentID, projectID)
	require.NoError(t, err)

	repo := NewRepository(tdb.DB)

	objectType := "BoardTask"
	// The object row itself is not required: subject_object_id is a plain UUID
	// column. The claim keys on the canonical id, which is what a run carries.
	newObject := func() string { return uuid.NewString() }
	workOpts := func(objectID string) CreateRunQueuedOptions {
		return CreateRunQueuedOptions{
			SubjectObjectID:   &objectID,
			SubjectObjectType: &objectType,
		}
	}

	objectID := newObject()
	first, err := repo.CreateRunQueued(ctx, agentID, 1, workOpts(objectID))
	require.NoError(t, err)
	require.NotNil(t, first)

	// The claim exists as a row naming the holder, not as an inferred property.
	var holder string
	require.NoError(t, tdb.DB.QueryRowContext(ctx, `
		SELECT holder_run_id
		FROM kb.work_leases
		WHERE project_id = ?::uuid AND scope = 'work_object' AND target_id = ?::uuid`,
		projectID, objectID).Scan(&holder))
	require.Equal(t, first.ID, holder)

	// A second dispatch for the same object loses at enqueue, creates neither a
	// run row nor a lease, and names the holding run.
	second, err := repo.CreateRunQueued(ctx, agentID, 1, workOpts(objectID))
	require.Nil(t, second)
	require.ErrorIs(t, err, ErrWorkItemBusy)
	require.Contains(t, err.Error(), first.ID,
		"a busy result must name the holding run, not just say the item is taken")

	var runCount int
	require.NoError(t, tdb.DB.QueryRowContext(ctx,
		`SELECT count(*) FROM kb.agent_runs WHERE subject_object_id = ?::uuid`, objectID).Scan(&runCount))
	require.Equal(t, 1, runCount, "the losing dispatch must not create a run row")

	// The dispatch job is inserted after the claim, so the losing transaction
	// must leave no job behind either.
	var jobCount int
	require.NoError(t, tdb.DB.QueryRowContext(ctx, `
		SELECT count(*)
		FROM kb.agent_run_jobs j
		JOIN kb.agent_runs r ON r.id = j.run_id
		WHERE r.subject_object_id = ?::uuid`, objectID).Scan(&jobCount))
	require.Equal(t, 1, jobCount, "the losing dispatch must not create a dispatch job")

	var leaseCount int
	require.NoError(t, tdb.DB.QueryRowContext(ctx,
		`SELECT count(*) FROM kb.work_leases WHERE project_id = ?::uuid AND scope = 'work_object'`,
		projectID).Scan(&leaseCount))
	require.Equal(t, 1, leaseCount)

	// The claim is per object, not project-wide: another object is claimable
	// while the first is held.
	other := newObject()
	otherRun, err := repo.CreateRunQueued(ctx, agentID, 1, workOpts(other))
	require.NoError(t, err)
	require.NotNil(t, otherRun)
	require.NotEqual(t, first.ID, otherRun.ID)

	// A run with no subject is not a work run and takes no claim: two of them
	// coexist, so the claim cannot over-reach into ordinary queued runs.
	plainA, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{})
	require.NoError(t, err)
	plainB, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{})
	require.NoError(t, err)
	require.NotNil(t, plainA)
	require.NotNil(t, plainB)

	// A terminal transition releases the claim, so the object is dispatchable
	// again without waiting for expiry.
	require.NoError(t, repo.CompleteRun(ctx, first.ID, map[string]any{}))
	retaken, err := repo.CreateRunQueued(ctx, agentID, 1, workOpts(objectID))
	require.NoError(t, err)
	require.NotNil(t, retaken)

	// A claim leaked by a holder that finalized without releasing — a process
	// killed between the terminal write and the release hook — is dead by fact,
	// not by time: the next dispatch sweeps it immediately rather than waiting
	// out the TTL. Leave expires_at in the future to prove liveness, not expiry,
	// is what frees it.
	_, err = tdb.DB.ExecContext(ctx,
		`UPDATE kb.agent_runs SET status = 'completed', completed_at = now() WHERE id = ?`, retaken.ID)
	require.NoError(t, err)
	require.NoError(t, tdb.DB.QueryRowContext(ctx, `
		SELECT count(*) FROM kb.work_leases
		WHERE project_id = ?::uuid AND scope = 'work_object' AND target_id = ?::uuid`,
		projectID, objectID).Scan(&leaseCount))
	require.Equal(t, 1, leaseCount, "the leaked claim is still there before the next dispatch")
	afterLeak, err := repo.CreateRunQueued(ctx, agentID, 1, workOpts(objectID))
	require.NoError(t, err)
	require.NotNil(t, afterLeak)

	// A live holder keeps its claim even past the TTL: a run parked on a human
	// can outlive any expiry, and the claim is the record of who holds the
	// object. The dispatch is refused by the live-run invariant, and the claim
	// row is not swept out from under the live holder. `input-required` is the
	// status that most often outlives a TTL, so it is the one seeded here.
	_, err = tdb.DB.ExecContext(ctx,
		`UPDATE kb.agent_runs SET status = 'input-required' WHERE id = ?`, afterLeak.ID)
	require.NoError(t, err)
	_, err = tdb.DB.ExecContext(ctx, `
		UPDATE kb.work_leases
		SET expires_at = now() - interval '1 second'
		WHERE project_id = ?::uuid AND scope = 'work_object' AND target_id = ?::uuid`,
		projectID, objectID)
	require.NoError(t, err)
	pastTTL, err := repo.CreateRunQueued(ctx, agentID, 1, workOpts(objectID))
	require.Nil(t, pastTTL)
	require.ErrorIs(t, err, ErrWorkItemBusy)
	require.Contains(t, err.Error(), afterLeak.ID)
	require.NoError(t, tdb.DB.QueryRowContext(ctx, `
		SELECT count(*) FROM kb.work_leases
		WHERE project_id = ?::uuid AND scope = 'work_object' AND target_id = ?::uuid`,
		projectID, objectID).Scan(&leaseCount))
	require.Equal(t, 1, leaseCount, "a live holder's claim must survive its TTL")

	// A `cancelling` holder is still executing while the stop is acknowledged.
	// It is deliberately not in runstatus.Live(), so the live-subject index does
	// NOT cover it — the claim is the only gate. Treating "not live" as "dead"
	// would sweep this claim and let a second run execute the same object.
	cancelObject := uuid.NewString()
	cancellingHolder, err := repo.CreateRunQueued(ctx, agentID, 1, workOpts(cancelObject))
	require.NoError(t, err)
	require.NotNil(t, cancellingHolder)
	_, err = tdb.DB.ExecContext(ctx,
		`UPDATE kb.agent_runs SET status = 'cancelling' WHERE id = ?`, cancellingHolder.ID)
	require.NoError(t, err)
	_, err = tdb.DB.ExecContext(ctx, `
		UPDATE kb.work_leases SET expires_at = now() - interval '1 second'
		WHERE project_id = ?::uuid AND scope = 'work_object' AND target_id = ?::uuid`,
		projectID, cancelObject)
	require.NoError(t, err)

	blocked, err := repo.CreateRunQueued(ctx, agentID, 1, workOpts(cancelObject))
	require.Nil(t, blocked)
	require.ErrorIs(t, err, ErrWorkItemBusy)
	require.Contains(t, err.Error(), cancellingHolder.ID)
	var cancelHolderID string
	require.NoError(t, tdb.DB.QueryRowContext(ctx, `
		SELECT holder_run_id::text FROM kb.work_leases
		WHERE project_id = ?::uuid AND scope = 'work_object' AND target_id = ?::uuid`,
		projectID, cancelObject).Scan(&cancelHolderID))
	require.Equal(t, cancellingHolder.ID, cancelHolderID,
		"a cancelling holder still executing must keep its claim")
}

// TestEnsureWorkObjectClaimDB covers the resume hook: a successor run inherits
// the object claim from a finalized holder, takes it when it is free, and never
// displaces a claim held by a live run.
func TestEnsureWorkObjectClaimDB(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_ensure_object_claim")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	orgID := uuid.NewString()
	_, err := tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "ensure-org-"+orgID)
	require.NoError(t, err)

	projectID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		projectID, orgID, "ensure-project-"+projectID)
	require.NoError(t, err)

	agentID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id, trigger_type, config)
		 VALUES (?, ?, 'test', '*/10 * * * *', ?, 'schedule', '{}'::jsonb)`,
		agentID, "ensure-agent-"+agentID, projectID)
	require.NoError(t, err)

	repo := NewRepository(tdb.DB)

	insertRun := func(status string) string {
		runID := uuid.NewString()
		_, err := tdb.DB.ExecContext(ctx,
			`INSERT INTO kb.agent_runs (id, agent_id, status, started_at, created_at) VALUES (?, ?, ?, now(), now())`,
			runID, agentID, status)
		require.NoError(t, err)
		return runID
	}
	holderOf := func(objectID string) string {
		var holder string
		err := tdb.DB.QueryRowContext(ctx, `
			SELECT holder_run_id FROM kb.work_leases
			 WHERE project_id = ?::uuid AND scope = 'work_object' AND target_id = ?::uuid`,
			projectID, objectID).Scan(&holder)
		if err != nil {
			return ""
		}
		return holder
	}

	// No claim yet: the resumed run takes it.
	objectID := uuid.NewString()
	fresh := insertRun("working")
	require.NoError(t, repo.EnsureWorkObjectClaim(ctx, projectID, objectID, fresh))
	require.Equal(t, fresh, holderOf(objectID))

	// A terminal holder's claim is inherited by the successor.
	objectB := uuid.NewString()
	deadHolder := insertRun("completed")
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.work_leases (project_id, scope, target_id, slot, holder_run_id, expires_at)
		 VALUES (?::uuid, 'work_object', ?::uuid, 0, ?::uuid, now() + interval '1 hour')`,
		projectID, objectB, deadHolder)
	require.NoError(t, err)
	successor := insertRun("working")
	require.NoError(t, repo.EnsureWorkObjectClaim(ctx, projectID, objectB, successor))
	require.Equal(t, successor, holderOf(objectB))

	// A holder that may still execute is left alone and the caller learns it
	// was refused. `cancelling` is the adversarial case: it is absent from
	// runstatus.Live() and the live-subject index does not cover it, so only
	// this claim keeps a second run off the object. The lease is seeded already
	// expired: for an object claim expiry is not a release path.
	objectC := uuid.NewString()
	liveHolder := insertRun("cancelling")
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.work_leases (project_id, scope, target_id, slot, holder_run_id, expires_at)
		 VALUES (?::uuid, 'work_object', ?::uuid, 0, ?::uuid, now() - interval '1 hour')`,
		projectID, objectC, liveHolder)
	require.NoError(t, err)
	contender := insertRun("working")
	err = repo.EnsureWorkObjectClaim(ctx, projectID, objectC, contender)
	require.True(t, IsWorkLeaseHeld(err), "a live holder must not be displaced, got: %v", err)
	require.Equal(t, liveHolder, holderOf(objectC))
}
