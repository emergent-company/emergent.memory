package sources

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestReleaseSourceEventClaimsForRun pins the recovery half of #1699: a run
// skipped because its agent was disabled must give its claim back in a state
// ClaimSourceSubject can re-claim. A pending claim was never re-claimed, so
// every later delivery for the same head was suppressed as a duplicate.
func TestReleaseSourceEventClaimsForRun(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "source_disabled_skip_claim_run")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	orgID, projectID := uuid.New(), uuid.New()
	sourceID := uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "disabled-skip-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "disabled-skip-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name) VALUES (?, ?, 'github_app', 'bot')`, sourceID, projectID)
	require.NoError(t, err)

	claim, _, err := repo.ClaimSourceSubject(ctx, projectID, sourceID, "owner/repo#7", "aaaa", "aaaa")
	require.NoError(t, err)
	runID := uuid.New()
	ok, err := repo.SetSourceEventClaimRun(ctx, projectID, claim.ID, runID, SourceClaimRunning)
	require.NoError(t, err)
	require.True(t, ok)

	released, err := repo.ReleaseSourceEventClaimsForRun(ctx, projectID, runID)
	require.NoError(t, err)
	require.Equal(t, 1, released)
	require.Equal(t, SourceClaimCancelled, sourceClaimState(t, db, claim.ID))

	// A cancelled claim is re-claimable: the next delivery is not swallowed.
	reclaimed, _, err := repo.ClaimSourceSubject(ctx, projectID, sourceID, "owner/repo#7", "aaaa", "aaaa")
	require.NoError(t, err)
	require.Equal(t, claim.ID, reclaimed.ID)
	require.Equal(t, SourceClaimPending, reclaimed.State)

	// A terminal claim is left alone.
	released, err = repo.ReleaseSourceEventClaimsForRun(ctx, projectID, runID)
	require.NoError(t, err)
	require.Zero(t, released)
}

// TestReleaseSourceEventClaimForSubject covers the claim a disabled agent never
// bound to a run (the work-object dispatch path): it stays pending with
// run_id NULL, so it must be released by subject/head instead.
func TestReleaseSourceEventClaimForSubject(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "source_disabled_skip_claim_subject")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	orgID, projectID := uuid.New(), uuid.New()
	sourceID := uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "disabled-skip-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "disabled-skip-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name) VALUES (?, ?, 'github_app', 'bot')`, sourceID, projectID)
	require.NoError(t, err)

	claim, _, err := repo.ClaimSourceSubject(ctx, projectID, sourceID, "owner/repo#7", "aaaa", "aaaa")
	require.NoError(t, err)
	require.Nil(t, claim.RunID)

	released, err := repo.ReleaseSourceEventClaimForSubject(ctx, projectID, sourceID, "owner/repo#7", "aaaa")
	require.NoError(t, err)
	require.True(t, released)
	require.Equal(t, SourceClaimCancelled, sourceClaimState(t, db, claim.ID))

	// Releasing a different head does not touch this claim.
	released, err = repo.ReleaseSourceEventClaimForSubject(ctx, projectID, sourceID, "owner/repo#7", "bbbb")
	require.NoError(t, err)
	require.False(t, released)
}

// TestOnAgentDisabledSkipReleasesBoundClaim drives the listener the worker
// notifies: it must release the run-bound claim, and must do so without a
// review-lane head (no GitHub call is made here, newClient is nil).
func TestOnAgentDisabledSkipReleasesBoundClaim(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "source_disabled_skip_listener")
	defer db.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := NewRepository(db.DB, log)

	orgID, projectID := uuid.New(), uuid.New()
	sourceID := uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "disabled-skip-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "disabled-skip-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name) VALUES (?, ?, 'github_app', 'bot')`, sourceID, projectID)
	require.NoError(t, err)

	claim, _, err := repo.ClaimSourceSubject(ctx, projectID, sourceID, "owner/repo#7", "aaaa", "aaaa")
	require.NoError(t, err)
	runID := uuid.New()
	ok, err := repo.SetSourceEventClaimRun(ctx, projectID, claim.ID, runID, SourceClaimRunning)
	require.NoError(t, err)
	require.True(t, ok)

	d := &SourceEventDispatcher{repo: repo, log: log}
	d.OnAgentDisabledSkip(ctx, agents.AgentDisabledSkipEvent{
		ProjectID: projectID.String(),
		RunID:     runID.String(),
		AgentID:   uuid.NewString(),
		AgentName: "review",
		SourceSubject: &agents.SourceSubject{
			SourceID: sourceID.String(), Repo: "owner/repo", Kind: "pull_request", PRNumber: 7, HeadSHA: "aaaa",
		},
	})
	require.Equal(t, SourceClaimCancelled, sourceClaimState(t, db, claim.ID))
}
