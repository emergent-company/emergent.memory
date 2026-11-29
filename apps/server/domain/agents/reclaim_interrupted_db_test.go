package agents

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// reclaimFixture is the minimal graph a run needs (org → project → agent), plus
// the agent id every inserted run references.
type reclaimFixture struct {
	db      *bun.DB
	ctx     context.Context
	agentID string
}

func newReclaimFixture(t *testing.T, label string) *reclaimFixture {
	t.Helper()
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), label)
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	db := tdb.DB

	orgID := uuid.NewString()
	_, err := db.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "reclaim-org")
	require.NoError(t, err)

	projectID := uuid.NewString()
	_, err = db.ExecContext(ctx,
		`INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		projectID, orgID, "reclaim-project")
	require.NoError(t, err)

	agentID := uuid.NewString()
	_, err = db.ExecContext(ctx,
		`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id) VALUES (?,?,?,?,?)`,
		agentID, "reclaim-agent", "graph", "", projectID)
	require.NoError(t, err)

	return &reclaimFixture{db: db, ctx: ctx, agentID: agentID}
}

// insertRun inserts a run and returns its id. lease/instance/interrupted values
// are passed through so each case can describe its own state.
func (f *reclaimFixture) insertRun(t *testing.T, status AgentRunStatus, startedAt, lastStepAt time.Time, lease *time.Time, instanceID *string, resumeAttempts int) string {
	t.Helper()
	id := uuid.NewString()
	_, err := f.db.ExecContext(f.ctx,
		`INSERT INTO kb.agent_runs
		   (id, agent_id, status, started_at, last_step_at, lease_expires_at, executor_instance_id, resume_attempts)
		 VALUES (?,?,?,?,?,?,?,?)`,
		id, f.agentID, string(status), startedAt, lastStepAt, lease, instanceID, resumeAttempts)
	require.NoError(t, err)
	return id
}

// insertJob inserts the dispatch row that marks a run as worker-dispatched.
func (f *reclaimFixture) insertJob(t *testing.T, runID, status string, attemptCount int) string {
	t.Helper()
	id := uuid.NewString()
	_, err := f.db.ExecContext(f.ctx,
		`INSERT INTO kb.agent_run_jobs (id, run_id, status, attempt_count, max_attempts, next_run_at)
		 VALUES (?,?,?,?,?,now())`,
		id, runID, status, attemptCount, 3)
	require.NoError(t, err)
	return id
}

func (f *reclaimFixture) runStatus(t *testing.T, runID string) (status string, attempts int, interrupted bool, lease *time.Time, instance *string) {
	t.Helper()
	var row struct {
		Status         string     `bun:"status"`
		ResumeAttempts int        `bun:"resume_attempts"`
		InterruptedAt  *time.Time `bun:"interrupted_at"`
		Lease          *time.Time `bun:"lease_expires_at"`
		InstanceID     *string    `bun:"executor_instance_id"`
	}
	require.NoError(t, f.db.NewRaw(
		`SELECT status, resume_attempts, interrupted_at, lease_expires_at, executor_instance_id
		   FROM kb.agent_runs WHERE id = ?`, runID).Scan(f.ctx, &row))
	return row.Status, row.ResumeAttempts, row.InterruptedAt != nil, row.Lease, row.InstanceID
}

func (f *reclaimFixture) jobRow(t *testing.T, jobID string) (status string, attempts int) {
	t.Helper()
	var row struct {
		Status       string `bun:"status"`
		AttemptCount int    `bun:"attempt_count"`
	}
	require.NoError(t, f.db.NewRaw(
		`SELECT status, attempt_count FROM kb.agent_run_jobs WHERE id = ?`, jobID).Scan(f.ctx, &row))
	return row.Status, row.AttemptCount
}

func (f *reclaimFixture) errorMessage(t *testing.T, runID string) *string {
	t.Helper()
	var msg *string
	require.NoError(t, f.db.NewRaw(
		`SELECT error_message FROM kb.agent_runs WHERE id = ?`, runID).Scan(f.ctx, &msg))
	return msg
}

func expiredLease() *time.Time {
	v := time.Now().Add(-2 * time.Minute)
	return &v
}

// A run dispatched through the worker pool that lost its executor is put back
// on the queue with its lease cleared, and its stranded "processing" job is
// reset so a worker can claim it again.
func TestReclaimInterruptedRuns_ResumesJobBackedRun(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_resume")
	runID := f.insertRun(t, RunStatusRunning, time.Now().Add(-10*time.Minute), time.Now().Add(-8*time.Minute), expiredLease(), nil, 0)
	jobID := f.insertJob(t, runID, string(JobStatusProcessing), 1)

	repo := NewRepository(f.db)
	res, err := repo.ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{Grace: 6 * time.Minute, MaxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, 1, res.Resumed)
	require.Equal(t, 0, res.Failed)
	require.Equal(t, []string{runID}, res.ResumedRunIDs)

	status, attempts, interrupted, lease, instance := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusQueued), status)
	require.Equal(t, 1, attempts)
	require.True(t, interrupted, "the continuation turn is driven by interrupted_at")
	require.Nil(t, lease)
	require.Nil(t, instance)

	jobStatus, jobAttempts := f.jobRow(t, jobID)
	require.Equal(t, string(JobStatusPending), jobStatus)
	require.Equal(t, 0, jobAttempts, "a restart must not consume the run's retry budget")
}

// A run whose lease is still fresh belongs to a live executor on another
// instance and must not be touched.
func TestReclaimInterruptedRuns_LeavesLiveLeaseAlone(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_live_lease")
	future := time.Now().Add(5 * time.Minute)
	runID := f.insertRun(t, RunStatusRunning, time.Now().Add(-10*time.Minute), time.Now(), &future, nil, 0)
	f.insertJob(t, runID, string(JobStatusProcessing), 1)

	res, err := NewRepository(f.db).ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{Grace: 6 * time.Minute, MaxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, 0, res.Resumed)
	require.Equal(t, 0, res.Failed)

	status, _, _, _, _ := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusRunning), status)
}

// The own-instance fast path reclaims a run of the previous process on this
// host immediately, but only when that run began before this process did.
func TestReclaimInterruptedRuns_OwnInstanceFastPath(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_own_instance")
	instance := "pod-abc"
	processStart := time.Now()

	orphanID := f.insertRun(t, RunStatusRunning, processStart.Add(-5*time.Minute), time.Now().Add(-1*time.Minute), nil, &instance, 0)
	f.insertJob(t, orphanID, string(JobStatusProcessing), 1)
	// Same instance id but started after this process: a live run, not an
	// orphan of the predecessor.
	liveID := f.insertRun(t, RunStatusRunning, processStart.Add(time.Minute), time.Now(), nil, &instance, 0)
	f.insertJob(t, liveID, string(JobStatusProcessing), 1)

	res, err := NewRepository(f.db).ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{
		InstanceID:       instance,
		ProcessStartedAt: processStart,
		Grace:            6 * time.Minute,
		MaxAttempts:      3,
	})
	require.NoError(t, err)
	require.Equal(t, 1, res.Resumed)
	require.Equal(t, []string{orphanID}, res.ResumedRunIDs)

	status, _, _, _, _ := f.runStatus(t, liveID)
	require.Equal(t, string(RunStatusRunning), status)
}

// A run whose executor was interrupted by a deploy is not finalized: it keeps
// its status, its progress and its durable session, and the sweep resumes that
// same run so the work continues from the step it reached instead of a fresh run
// replaying the task from step 0.
func TestReclaimInterruptedRuns_ResumesDeployInterruptedRun(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_deploy_interrupt")
	runID := f.insertRun(t, RunStatusRunning, time.Now().Add(-30*time.Minute), time.Now().Add(-20*time.Minute), expiredLease(), nil, 0)
	jobID := f.insertJob(t, runID, string(JobStatusProcessing), 1)

	repo := NewRepository(f.db)
	require.NoError(t, repo.MarkRunInterrupted(f.ctx, runID, "queue_teardown", 37))

	var steps int
	var interruptedAt *time.Time
	var summary []byte
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		`SELECT step_count, interrupted_at, coalesce(summary,'{}'::jsonb)::text FROM kb.agent_runs WHERE id = ?`, runID).
		Scan(&steps, &interruptedAt, &summary))
	require.Equal(t, 37, steps, "the interruption records the progress the run reached")
	require.NotNil(t, interruptedAt, "the interruption is timestamped without finalizing the run")
	require.Contains(t, string(summary), "queue_teardown", "the cause is kept so the board can say why it stopped")

	status, _, _, _, _ := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusRunning), status, "the run must stay reclaimable, not finalized")

	res, err := repo.ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{Grace: 6 * time.Minute, MaxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, 1, res.Resumed)
	require.Equal(t, 0, res.Failed)
	require.Equal(t, []string{runID}, res.ResumedRunIDs)

	status, attempts, interrupted, lease, instance := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusQueued), status)
	require.Equal(t, 1, attempts)
	require.True(t, interrupted)
	require.Nil(t, lease)
	require.Nil(t, instance)

	jobStatus, jobAttempts := f.jobRow(t, jobID)
	require.Equal(t, string(JobStatusPending), jobStatus)
	require.Equal(t, 0, jobAttempts)
}

// The real shape of a deploy casualty: the graceful stop retired the run's
// dispatch job (status completed) while the run itself was left unfinished. The
// run must still be resumed — a fresh claimable job is minted rather than the
// retired row resurrected — because that is what makes a routine deploy
// continue the work instead of discarding it.
func TestReclaimInterruptedRuns_ResumesRunWhoseJobWasRetired(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_retired_job")
	runID := f.insertRun(t, RunStatusRunning, time.Now().Add(-30*time.Minute), time.Now().Add(-20*time.Minute), expiredLease(), nil, 0)
	retiredJobID := f.insertJob(t, runID, string(JobStatusCompleted), 1)

	repo := NewRepository(f.db)
	require.NoError(t, repo.MarkRunInterrupted(f.ctx, runID, "cancelled", 39))

	res, err := repo.ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{Grace: 6 * time.Minute, MaxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, 1, res.Resumed)
	require.Equal(t, 0, res.Failed)

	status, attempts, interrupted, _, _ := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusQueued), status)
	require.Equal(t, 1, attempts)
	require.True(t, interrupted)

	// The retired row is left as history; a fresh claimable row is created.
	retiredStatus, _ := f.jobRow(t, retiredJobID)
	require.Equal(t, string(JobStatusCompleted), retiredStatus)

	var live int
	require.NoError(t, f.db.NewRaw(
		`SELECT count(*) FROM kb.agent_run_jobs WHERE run_id = ? AND status = ?`,
		runID, string(JobStatusPending)).Scan(f.ctx, &live))
	require.Equal(t, 1, live, "the resumed run needs one claimable dispatch job")
}

// A second teardown during a resumed run must not reset the progress it already
// carried: provisioning reports zero steps, and the row must keep the higher
// figure so the resumed turn is not handed a fresh step budget.
func TestMarkRunInterrupted_KeepsTheHigherStepCount(t *testing.T) {
	f := newReclaimFixture(t, "agents_mark_interrupted_steps")
	runID := f.insertRun(t, RunStatusRunning, time.Now().Add(-20*time.Minute), time.Now().Add(-15*time.Minute), expiredLease(), nil, 0)
	_, err := f.db.ExecContext(f.ctx, `UPDATE kb.agent_runs SET step_count = 37 WHERE id = ?`, runID)
	require.NoError(t, err)

	repo := NewRepository(f.db)
	require.NoError(t, repo.MarkRunInterrupted(f.ctx, runID, "cancelled", 0))
	require.NoError(t, repo.MarkRunInterrupted(f.ctx, runID, "cancelled", 41))

	var steps int
	require.NoError(t, f.db.QueryRowContext(f.ctx, `SELECT step_count FROM kb.agent_runs WHERE id = ?`, runID).Scan(&steps))
	require.Equal(t, 41, steps, "the recorded progress is the highest reached, never a reset")
}

// A durable user cancel must win over a teardown: if the row is already
// "cancelling" the interruption write is a no-op, so the cancel's owner
// finalizes it as cancelled instead of leaving a run the user stopped queued
// for the sweep to resume.
func TestMarkRunInterrupted_DoesNotTouchCancellingRun(t *testing.T) {
	f := newReclaimFixture(t, "agents_mark_interrupted_cancelling")
	runID := f.insertRun(t, RunStatusCancelling, time.Now().Add(-10*time.Minute), time.Now().Add(-9*time.Minute), expiredLease(), nil, 0)

	require.NoError(t, NewRepository(f.db).MarkRunInterrupted(f.ctx, runID, "cancelled", 12))

	status, _, interrupted, _, _ := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusCancelling), status)
	require.False(t, interrupted, "a cancelled run must not be marked for resumption")
}

// A run with no dispatch job at all has no durable background origin and cannot
// be re-dispatched, so it keeps the historical outcome: failed, with a reason.
func TestReclaimInterruptedRuns_FailsRunWithoutJob(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_no_job")
	runID := f.insertRun(t, RunStatusRunning, time.Now().Add(-10*time.Minute), time.Now().Add(-9*time.Minute), expiredLease(), nil, 0)

	res, err := NewRepository(f.db).ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{Grace: 6 * time.Minute, MaxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, 0, res.Resumed)
	require.Equal(t, 1, res.Failed)

	status, _, _, _, _ := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusError), status)
	msg := f.errorMessage(t, runID)
	require.NotNil(t, msg)
	require.Contains(t, *msg, "server restarted while run was in progress")
	require.Contains(t, *msg, "no dispatch job")
}

// A run that has already survived the attempt cap is failed for good and its
// dispatch row is retired, so the ledger never keeps a claimable job for a
// terminal run.
func TestReclaimInterruptedRuns_FailsAtAttemptCap(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_cap")
	runID := f.insertRun(t, RunStatusRunning, time.Now().Add(-10*time.Minute), time.Now().Add(-9*time.Minute), expiredLease(), nil, 3)
	jobID := f.insertJob(t, runID, string(JobStatusProcessing), 1)

	res, err := NewRepository(f.db).ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{Grace: 6 * time.Minute, MaxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, 0, res.Resumed)
	require.Equal(t, 1, res.Failed)

	status, _, _, _, _ := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusError), status)
	msg := f.errorMessage(t, runID)
	require.NotNil(t, msg)
	require.Contains(t, *msg, "interrupted 3 times")

	jobStatus, _ := f.jobRow(t, jobID)
	require.Equal(t, string(JobStatusCompleted), jobStatus)
}

// Two sweeps, or two instances sweeping at once, must not double-handle a run.
func TestReclaimInterruptedRuns_IsIdempotent(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_idempotent")
	runID := f.insertRun(t, RunStatusRunning, time.Now().Add(-10*time.Minute), time.Now().Add(-9*time.Minute), expiredLease(), nil, 0)
	f.insertJob(t, runID, string(JobStatusProcessing), 1)

	repo := NewRepository(f.db)
	first, err := repo.ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{Grace: 6 * time.Minute, MaxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, 1, first.Resumed)

	second, err := repo.ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{Grace: 6 * time.Minute, MaxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, 0, second.Resumed)
	require.Equal(t, 0, second.Failed)

	_, attempts, _, _, _ := f.runStatus(t, runID)
	require.Equal(t, 1, attempts, "a second sweep must not spend another attempt")
}

// A committed cancel must win over recovery: a run in "cancelling" is never
// rewritten to the queue.
func TestReclaimInterruptedRuns_NeverResurrectsCancellingRun(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_cancelling")
	runID := f.insertRun(t, RunStatusCancelling, time.Now().Add(-10*time.Minute), time.Now().Add(-9*time.Minute), expiredLease(), nil, 0)
	f.insertJob(t, runID, string(JobStatusProcessing), 1)

	res, err := NewRepository(f.db).ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{Grace: 6 * time.Minute, MaxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, 0, res.Resumed)
	require.Equal(t, 0, res.Failed)

	status, _, _, _, _ := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusCancelling), status)
}

// Runs written before leases existed have no lease row; the idle grace decides
// whether they are abandoned. A run that is heartbeating (or too young to tell)
// is left alone.
func TestReclaimInterruptedRuns_NullLeaseUsesIdleGrace(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_null_lease")
	staleID := f.insertRun(t, RunStatusRunning, time.Now().Add(-40*time.Minute), time.Now().Add(-40*time.Minute), nil, nil, 0)
	f.insertJob(t, staleID, string(JobStatusProcessing), 1)
	youngID := f.insertRun(t, RunStatusRunning, time.Now().Add(-2*time.Minute), time.Now().Add(-2*time.Minute), nil, nil, 0)
	f.insertJob(t, youngID, string(JobStatusProcessing), 1)

	res, err := NewRepository(f.db).ReclaimInterruptedRuns(f.ctx, ReclaimPolicy{Grace: 6 * time.Minute, MaxAttempts: 3})
	require.NoError(t, err)
	require.Equal(t, 1, res.Resumed)
	require.Equal(t, []string{staleID}, res.ResumedRunIDs)

	status, _, _, _, _ := f.runStatus(t, youngID)
	require.Equal(t, string(RunStatusRunning), status)
}

// The heartbeat is the lease: while the executor goroutine is alive the run is
// protected, and a run that has stopped heartbeating loses its lease.
func TestTouchRun_RenewsLease(t *testing.T) {
	f := newReclaimFixture(t, "agents_touch_run_lease")
	runID := f.insertRun(t, RunStatusRunning, time.Now().Add(-10*time.Minute), time.Now().Add(-9*time.Minute), nil, nil, 0)

	require.NoError(t, NewRepository(f.db).TouchRun(f.ctx, runID))

	_, _, _, lease, _ := f.runStatus(t, runID)
	require.NotNil(t, lease)
	require.True(t, lease.After(time.Now().Add(time.Minute)), "the renewed lease must be in the future")

	// A terminal run is not kept alive by a late heartbeat.
	_, err := f.db.ExecContext(f.ctx, `UPDATE kb.agent_runs SET status = ?, lease_expires_at = NULL WHERE id = ?`, string(RunStatusError), runID)
	require.NoError(t, err)
	require.NoError(t, NewRepository(f.db).TouchRun(f.ctx, runID))
	_, _, _, lease, _ = f.runStatus(t, runID)
	require.Nil(t, lease)
}

// Claiming a job records which process owns the run and starts its lease, which
// is what lets a restarted instance recognise its predecessor's runs.
func TestClaimNextJobInQueue_StampsExecutorAndLease(t *testing.T) {
	f := newReclaimFixture(t, "agents_claim_stamps_lease")
	runID := f.insertRun(t, RunStatusQueued, time.Now(), time.Now(), nil, nil, 0)
	f.insertJob(t, runID, string(JobStatusPending), 0)

	repo := NewRepository(f.db)
	repo.SetRunRecoveryIdentity("pod-xyz", 6*time.Minute)

	job, err := repo.ClaimNextJobInQueue(f.ctx, "", "")
	require.NoError(t, err)
	require.NotNil(t, job)
	require.Equal(t, runID, job.RunID)

	status, _, _, lease, instance := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusRunning), status)
	require.NotNil(t, lease)
	require.True(t, lease.After(time.Now().Add(time.Minute)))
	require.NotNil(t, instance)
	require.Equal(t, "pod-xyz", *instance)
}

// A run that came back to life between the candidate query and the write must
// not be requeued from the stale snapshot: that would fork a second execution
// of a run a worker is already running.
func TestReclaimRun_RefusesStaleCandidate(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_stale_candidate")
	repo := NewRepository(f.db)

	// Case 1: another sweep already requeued it and a worker claimed it again —
	// resume_attempts moved on, the lease is fresh.
	future := time.Now().Add(5 * time.Minute)
	revived := f.insertRun(t, RunStatusRunning, time.Now().Add(-10*time.Minute), time.Now(), &future, nil, 1)
	revivedJob := f.insertJob(t, revived, string(JobStatusProcessing), 1)

	resumed, err := repo.reclaimRun(f.ctx, revived, 3, reclaimGuard{Attempts: 0})
	require.NoError(t, err)
	require.False(t, resumed, "a run whose attempt count moved on is another sweep's")

	status, attempts, _, lease, _ := f.runStatus(t, revived)
	require.Equal(t, string(RunStatusRunning), status)
	require.Equal(t, 1, attempts)
	require.NotNil(t, lease, "a refused reclaim must not clear a live lease")
	jobStatus, _ := f.jobRow(t, revivedJob)
	require.Equal(t, string(JobStatusProcessing), jobStatus, "a live worker's job must not be reset")

	// Case 2: same attempt count, but the heartbeat renewed the lease after the
	// candidate was read — a briefly stalled run, not an abandoned one.
	stalled := f.insertRun(t, RunStatusRunning, time.Now().Add(-10*time.Minute), time.Now(), &future, nil, 0)
	f.insertJob(t, stalled, string(JobStatusProcessing), 1)
	resumed, err = repo.reclaimRun(f.ctx, stalled, 3, reclaimGuard{Attempts: 0})
	require.NoError(t, err)
	require.False(t, resumed, "a live lease is proof of life")
	status, _, _, _, _ = f.runStatus(t, stalled)
	require.Equal(t, string(RunStatusRunning), status)

	// The give-up path is guarded the same way.
	failed, err := repo.failInterruptedRun(f.ctx, stalled, "stale candidate", reclaimGuard{Attempts: 0})
	require.NoError(t, err)
	require.False(t, failed)
	status, _, _, _, _ = f.runStatus(t, stalled)
	require.Equal(t, string(RunStatusRunning), status)
}

// The own-instance fast path is the one case where a lease in the future is not
// proof of life: the run began before this process started, so its owner is the
// predecessor, whose lease has not expired yet.
func TestReclaimRun_OwnInstanceOverridesFutureLease(t *testing.T) {
	f := newReclaimFixture(t, "agents_reclaim_fastpath_lease")
	instance := "pod-abc"
	processStart := time.Now()
	future := processStart.Add(4 * time.Minute)
	runID := f.insertRun(t, RunStatusRunning, processStart.Add(-5*time.Minute), processStart.Add(-time.Minute), &future, &instance, 0)
	f.insertJob(t, runID, string(JobStatusProcessing), 1)

	resumed, err := NewRepository(f.db).reclaimRun(f.ctx, runID, 3, reclaimGuard{
		Attempts:         0,
		InstanceID:       instance,
		ProcessStartedAt: processStart,
	})
	require.NoError(t, err)
	require.True(t, resumed)
	status, attempts, _, lease, _ := f.runStatus(t, runID)
	require.Equal(t, string(RunStatusQueued), status)
	require.Equal(t, 1, attempts)
	require.Nil(t, lease)
}
