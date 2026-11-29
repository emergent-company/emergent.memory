package agents

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// TestWorkReconciler_ResumesLegacyClasslessStepLimitPark pins the reconciler
// wiring, not only the helper. The parks created before the failure class
// existed (see TestStepLimitPark_DerivesTheClassFromTheRun) carry
// failure_class NULL, so isStepLimitBlock(block) is false. If the enqueue switch
// is reverted to that call, the reconciler takes its default branch and leaves
// the item parked for ever — but a test that calls rc.stepLimitPark directly
// stays green. Drive rc.reconcile instead, as production does, and assert a
// fresh run is queued and the park cleared.
func TestWorkReconciler_ResumesLegacyClasslessStepLimitPark(t *testing.T) {
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "coder",
		`{"status":{"ready":"ready"},"objectRules":[{"objectType":"GitHubIssue","triggers":[{"status":"ready"}]}]}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "coder", defID)
	_, err := db.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type='reaction', reaction_config='{"objectTypes":["GitHubIssue"],"events":["created","status_changed"]}'::jsonb WHERE id=?`,
		agentID)
	require.NoError(t, err)

	canonicalID := uuid.NewString()
	insertGitHubIssueObject(t, db, ctx, projectID, canonicalID, "issue-legacy-park", "coder")

	// The legacy park: no failure_class, and the run named on the row used its
	// whole step budget. The reconciler must derive that verdict and resume.
	exhaustedRun := seedWorkRun(t, ctx, db, agentID, canonicalID, RunStatusCancelled, 120, 120, string(SuspendReasonStepLimit))
	insertWorkBlock(t, ctx, db, projectID, canonicalID, "Agent run exhausted its step limit", "", exhaustedRun)

	store := &fakeListStore{heads: []*graph.WorkObjectHead{
		{ProjectID: projectID, CanonicalID: canonicalID, Status: "ready", Type: "GitHubIssue", Assignee: "coder"},
	}}
	rc := NewWorkReconciler(repo, testAgentLogger(), time.Minute)
	rc.SetWorkObjectStore(store)

	rc.reconcile(ctx)

	require.Equal(t, 1, countQueuedRuns(t, db, ctx, agentID, canonicalID),
		"a classless step-limit park must be resumed by the reconciler, not left for a human")
	block, err := repo.GetWorkBlock(ctx, canonicalID)
	require.NoError(t, err)
	require.Nil(t, block, "the park must be cleared so the continuation is dispatchable")
}
