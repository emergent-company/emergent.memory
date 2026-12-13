package agents

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/pkg/runstatus"
)

// TestWorkLeaseClaimDB is the load test for the hard mutual-exclusion claim
// (#1951): N concurrent dispatches of one agent start exactly maxConcurrentRuns
// runs, every loser is a WorkLeaseHeldError naming a live holder, and a
// terminal transition releases the claim instead of leaking it.
func TestWorkLeaseClaimDB(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_work_lease")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	orgID := uuid.NewString()
	_, err := tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "lease-org-"+orgID)
	require.NoError(t, err)

	projectID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`,
		projectID, orgID, "lease-project-"+projectID)
	require.NoError(t, err)

	agentID := uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id, trigger_type, config)
		 VALUES (?, ?, 'test', '*/10 * * * *', ?, 'schedule', '{}'::jsonb)`,
		agentID, "lease-agent-"+agentID, projectID)
	require.NoError(t, err)

	repo := NewRepository(tdb.DB)
	agent, err := repo.FindByID(ctx, agentID, &projectID)
	require.NoError(t, err)
	require.NotNil(t, agent)

	const maxConcurrent = 3
	const dispatches = 9
	claim := func() *WorkLeaseRequest {
		return &WorkLeaseRequest{
			ProjectID:     projectID,
			Scope:         WorkLeaseScopeAgentRun,
			TargetID:      agentID,
			MaxConcurrent: maxConcurrent,
		}
	}

	type outcome struct {
		run *AgentRun
		err error
	}
	results := make(chan outcome, dispatches)
	var wg sync.WaitGroup
	for i := 0; i < dispatches; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run, err := repo.CreateRunWithOptions(ctx, CreateRunOptions{
				AgentID:   agentID,
				WorkLease: claim(),
			})
			results <- outcome{run: run, err: err}
		}()
	}
	wg.Wait()
	close(results)

	var winners []*AgentRun
	var losers []error
	for res := range results {
		if res.err == nil {
			require.NotNil(t, res.run)
			winners = append(winners, res.run)
			continue
		}
		losers = append(losers, res.err)
	}
	require.Len(t, winners, maxConcurrent)
	require.Len(t, losers, dispatches-maxConcurrent)

	for _, loss := range losers {
		require.True(t, IsWorkLeaseHeld(loss), "expected a lost claim, got: %v", loss)
		held, ok := errors.AsType[*WorkLeaseHeldError](loss)
		require.True(t, ok)
		require.NotEmpty(t, held.HolderRunID)
		require.Equal(t, maxConcurrent, held.MaxConcurrent)
	}

	// The database, not an in-process counter, holds the invariant: exactly one
	// lease per started run and exactly maxConcurrent live runs.
	var leases int
	require.NoError(t, tdb.DB.QueryRowContext(ctx,
		`SELECT count(*) FROM kb.work_leases WHERE project_id = ?`, projectID).Scan(&leases))
	require.Equal(t, maxConcurrent, leases)

	// Take the live statuses from runstatus rather than spelling them: the
	// canonical values are submitted/working/input-required (renamed in 00113),
	// so literals written against the old names silently match nothing. A
	// cancelling run has not finalized yet either and still owns its slot.
	live := append(runstatus.LiveStrings(), string(runstatus.Cancelling))
	args := make([]any, 0, len(live)+1)
	args = append(args, agentID)
	for _, s := range live {
		args = append(args, s)
	}
	placeholders := make([]string, len(live))
	for i := range placeholders {
		placeholders[i] = "?"
	}
	var activeRuns int
	require.NoError(t, tdb.DB.QueryRowContext(ctx,
		"SELECT count(*) FROM kb.agent_runs WHERE agent_id = ? AND status IN ("+
			strings.Join(placeholders, ", ")+")", args...).Scan(&activeRuns))
	require.Equal(t, maxConcurrent, activeRuns)

	// A losing dispatch records an already-terminal skipped run naming the
	// holder it lost to.
	held, ok := errors.AsType[*WorkLeaseHeldError](losers[0])
	require.True(t, ok)
	skip := recordWorkLeaseSkip(ctx, repo, agent, "schedule", held, testLogger())
	require.True(t, skip.Suppressed)
	require.Contains(t, skip.Reason, held.HolderRunID)
	require.NotEmpty(t, skip.RunID)

	var skipStatus, skipReason string
	require.NoError(t, tdb.DB.QueryRowContext(ctx,
		`SELECT status, COALESCE(skip_reason, '') FROM kb.agent_runs WHERE id = ?`, skip.RunID).
		Scan(&skipStatus, &skipReason))
	require.Equal(t, "skipped", skipStatus)
	require.Contains(t, skipReason, held.HolderRunID)

	// Reaching a terminal status releases the lease: no leak, no expiry needed.
	for _, run := range winners {
		require.NoError(t, repo.CompleteRun(ctx, run.ID, map[string]any{}))
	}
	require.NoError(t, tdb.DB.QueryRowContext(ctx,
		`SELECT count(*) FROM kb.work_leases WHERE project_id = ?`, projectID).Scan(&leases))
	require.Zero(t, leases)

	// With the claim released, a fresh dispatch is admitted.
	next, err := repo.CreateRunWithOptions(ctx, CreateRunOptions{
		AgentID:   agentID,
		WorkLease: claim(),
	})
	require.NoError(t, err)
	require.NotNil(t, next)
	require.NoError(t, repo.CompleteRun(ctx, next.ID, map[string]any{}))

	// Expiry is the crash backstop: a holder that never releases cannot pin a
	// slot for ever. Backdate the live claims and prove a new dispatch sweeps
	// them and starts.
	for i := 0; i < maxConcurrent; i++ {
		run, claimErr := repo.CreateRunWithOptions(ctx, CreateRunOptions{
			AgentID:   agentID,
			WorkLease: claim(),
		})
		require.NoError(t, claimErr)
		require.NotNil(t, run)
	}
	_, err = tdb.DB.ExecContext(ctx,
		`UPDATE kb.work_leases SET expires_at = now() - interval '1 second' WHERE project_id = ?`, projectID)
	require.NoError(t, err)

	expired, err := repo.CreateRunWithOptions(ctx, CreateRunOptions{
		AgentID:   agentID,
		WorkLease: claim(),
	})
	require.NoError(t, err)
	require.NotNil(t, expired)

	require.NoError(t, tdb.DB.QueryRowContext(ctx,
		`SELECT count(*) FROM kb.work_leases WHERE project_id = ?`, projectID).Scan(&leases))
	require.Equal(t, 1, leases, "the expired claims should have been swept and replaced by one new claim")
	require.NoError(t, repo.CompleteRun(ctx, expired.ID, map[string]any{}))
}
