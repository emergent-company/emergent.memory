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
