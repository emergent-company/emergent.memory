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

// TestOnRunTerminalReleasesBoundClaim drives the listener the agents repository
// notifies when a run reaches a terminal status: the claim the run bound must be
// released so a later delivery for the subject is not swallowed as a duplicate
// of a run that already ended (issue #1768).
func TestOnRunTerminalReleasesBoundClaim(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "source_terminal_run_claim")
	defer db.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := NewRepository(db.DB, log)

	orgID, projectID := uuid.New(), uuid.New()
	sourceID := uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "terminal-run-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "terminal-run-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name) VALUES (?, ?, 'github_app', 'bot')`, sourceID, projectID)
	require.NoError(t, err)

	claim, _, err := repo.ClaimSourceSubject(ctx, projectID, sourceID, "owner/repo#7", "aaaa", "aaaa")
	require.NoError(t, err)
	runID := uuid.New()
	ok, err := repo.SetSourceEventClaimRun(ctx, projectID, claim.ID, runID, SourceClaimRunning)
	require.NoError(t, err)
	require.True(t, ok)

	// No agents repository and no GitHub client: the listener must still release
	// the claim and must not attempt a check publication.
	d := &SourceEventDispatcher{repo: repo, log: log}
	d.OnRunTerminal(ctx, agents.RunTerminalEvent{
		ProjectID: projectID.String(),
		RunID:     runID.String(),
		AgentID:   uuid.NewString(),
		Status:    agents.RunStatusCancelled,
	})

	require.Equal(t, SourceClaimCancelled, sourceClaimState(t, db, claim.ID))

	// The released claim is re-claimable, which is what lets the next delivery
	// dispatch a review run instead of being suppressed as a duplicate.
	reclaimed, _, err := repo.ClaimSourceSubject(ctx, projectID, sourceID, "owner/repo#7", "aaaa", "aaaa")
	require.NoError(t, err)
	require.Equal(t, claim.ID, reclaimed.ID)
	require.Equal(t, SourceClaimPending, reclaimed.State)
}

// TestReleaseUnboundSourceEventClaimForSubject pins the scope of the terminal
// review-lane repair (issue #1823): only a claim with run_id NULL is released. A
// claim bound to a run is another run's lease and must survive.
func TestReleaseUnboundSourceEventClaimForSubject(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "source_unbound_claim")
	defer db.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := NewRepository(db.DB, log)

	orgID, projectID, sourceID := uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "unbound-claim-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "unbound-claim-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name) VALUES (?, ?, 'github_app', 'bot')`, sourceID, projectID)
	require.NoError(t, err)

	bound, _, err := repo.ClaimSourceSubject(ctx, projectID, sourceID, "owner/repo#7", "aaaa", "aaaa")
	require.NoError(t, err)
	ok, err := repo.SetSourceEventClaimRun(ctx, projectID, bound.ID, uuid.New(), SourceClaimRunning)
	require.NoError(t, err)
	require.True(t, ok)
	released, err := repo.ReleaseUnboundSourceEventClaimForSubject(ctx, projectID, sourceID, "owner/repo#7", "aaaa")
	require.NoError(t, err)
	require.False(t, released, "a claim bound to a live run is that run's lease")
	require.Equal(t, SourceClaimRunning, sourceClaimState(t, db, bound.ID))

	unbound, _, err := repo.ClaimSourceSubject(ctx, projectID, sourceID, "owner/repo#7", "bbbb", "bbbb")
	require.NoError(t, err)
	released, err = repo.ReleaseUnboundSourceEventClaimForSubject(ctx, projectID, sourceID, "owner/repo#7", "bbbb")
	require.NoError(t, err)
	require.True(t, released)
	require.Equal(t, SourceClaimCancelled, sourceClaimState(t, db, unbound.ID))
}

// TestOnRunTerminalReleasesUnboundReviewLaneClaim drives the listener for a
// board-dispatched review lane run, which never binds its delivery's claim. The
// delivery's claim must be released when the run ends, instead of sitting
// pending with run_id NULL for ever (issue #1823).
func TestOnRunTerminalReleasesUnboundReviewLaneClaim(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "source_terminal_lane_claim")
	defer db.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := NewRepository(db.DB, log)

	orgID, projectID, sourceID := uuid.New(), uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "terminal-lane-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "terminal-lane-project")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.sources (id, project_id, provider, display_name) VALUES (?, ?, 'github_app', 'bot')`, sourceID, projectID)
	require.NoError(t, err)

	claim, _, err := repo.ClaimSourceSubject(ctx, projectID, sourceID, "owner/repo#7", "aaaa", "aaaa")
	require.NoError(t, err)
	require.Nil(t, claim.RunID)

	d := &SourceEventDispatcher{repo: repo, log: log}
	d.OnRunTerminal(ctx, agents.RunTerminalEvent{
		ProjectID:    projectID.String(),
		RunID:        uuid.NewString(),
		AgentID:      uuid.NewString(),
		Status:       agents.RunStatusSuccess,
		ObjectType:   agents.ReviewLaneObjectType,
		FailureClass: string(agents.FailureClassNoArtifact),
		SourceSubject: &agents.SourceSubject{
			SourceID: sourceID.String(), Repo: "owner/repo", Kind: "pull_request", PRNumber: 7, HeadSHA: "aaaa",
		},
	})

	require.Equal(t, SourceClaimCancelled, sourceClaimState(t, db, claim.ID),
		"a terminal review lane run must retire the unbound claim of its head")
}
