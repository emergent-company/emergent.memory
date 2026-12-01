package agents

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// headWithProperties is fakeWorkObjectStore with a board item that carries
// properties, so the requeue path can resolve a source trigger from the item
// (the fake's own head has none).
type headWithProperties struct {
	*fakeWorkObjectStore
	head *graph.WorkObjectHead
}

func (s headWithProperties) GetHeadObject(context.Context, string, string) (*graph.WorkObjectHead, error) {
	return s.head, nil
}

// TestReenqueueWorkUsesCurrentStepBudget is the #1719 regression at the enqueue
// boundary. `kb.agent_runs.max_steps` is a snapshot taken when a run is queued,
// and the requeue path used to copy the previous attempt's whole invocation — so
// an item first dispatched at 120 steps kept 120 on every retry, even after the
// trigger and the definition both said 200.
func TestReenqueueWorkUsesCurrentStepBudget(t *testing.T) {
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	defID := insertWorkDefinition(t, db, ctx, projectID, "coding", `{}`)
	_, err := db.ExecContext(ctx, `UPDATE kb.agent_definitions SET max_steps = 200 WHERE id = ?`, defID)
	require.NoError(t, err)
	agentID := insertWorkAgent(t, db, ctx, projectID, "coding", defID)
	agent, err := repo.FindByID(ctx, agentID, nil)
	require.NoError(t, err)
	def, err := repo.ResolveDefinitionForAgent(ctx, agent)
	require.NoError(t, err)

	// firstAttempt queues the run the retry follows: dispatched under the given
	// step budget, carrying the credential its lane was minted for.
	firstAttempt := func(t *testing.T, subjectType string, steps int) (subject, runID string) {
		t.Helper()
		subject = uuid.NewString()
		stale := steps
		run, err := repo.CreateRunQueued(ctx, agentID, 1, CreateRunQueuedOptions{
			SubjectObjectID:   &subject,
			SubjectObjectType: strPtr(subjectType),
			Invocation: &AgentInvocation{
				MaxSteps:   &stale,
				Credential: &AgentCredentialRef{Kind: CredentialKindGitHubApp, Permissions: map[string]string{PermissionContents: "write"}},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, run.MaxSteps)
		require.Equal(t, steps, *run.MaxSteps)
		require.NoError(t, repo.FailRunWithSteps(ctx, run.ID, "first attempt failed", 3))
		return subject, run.ID
	}

	latestAfterRequeue := func(t *testing.T, subject, prevRunID string) *AgentRun {
		t.Helper()
		latest, err := repo.FindLatestRunForSubject(ctx, subject)
		require.NoError(t, err)
		require.NotNil(t, latest)
		require.NotEqual(t, prevRunID, latest.ID, "the requeue must have created a new run")
		require.Equal(t, RunStatusQueued, latest.Status)
		return latest
	}

	t.Run("a raised trigger budget reaches the retry", func(t *testing.T) {
		subject, prevRunID := firstAttempt(t, "ResearchRequest", 120)
		fresh := 200
		pool := &WorkerPool{
			repo: repo,
			log:  log,
			workObjects: headWithProperties{
				fakeWorkObjectStore: &fakeWorkObjectStore{},
				head: &graph.WorkObjectHead{
					CanonicalID: subject,
					Type:        "ResearchRequest",
					Properties:  map[string]any{"source_trigger_id": uuid.NewString(), "source_id": uuid.NewString()},
				},
			},
			workInvocation: fakeWorkInvocationResolver{inv: &AgentInvocation{MaxSteps: &fresh}},
		}
		pool.reenqueueWork(ctx, log, agent, def, subject, projectID, "ResearchRequest", time.Now())

		latest := latestAfterRequeue(t, subject, prevRunID)
		require.NotNil(t, latest.MaxSteps)
		require.Equal(t, 200, *latest.MaxSteps, "the retry runs under the budget in force now, not the snapshot")
		// The credential the lane was minted for survives a requeue whose fresh
		// resolution is only the invocation the resolver returned.
		require.NotNil(t, latest.RunInvocation)
		require.NotNil(t, latest.RunInvocation.Credential)
		require.Equal(t, "write", latest.RunInvocation.Credential.Permissions[PermissionContents])
	})

	t.Run("no resolvable trigger falls back to the live definition", func(t *testing.T) {
		subject, prevRunID := firstAttempt(t, "ResearchRequest", 120)
		pool := &WorkerPool{
			repo:        repo,
			log:         log,
			workObjects: headWithProperties{fakeWorkObjectStore: &fakeWorkObjectStore{}},
		}
		pool.reenqueueWork(ctx, log, agent, def, subject, projectID, "ResearchRequest", time.Now())

		latest := latestAfterRequeue(t, subject, prevRunID)
		require.Nil(t, latest.MaxSteps, "an unresolved budget must fall through to the live definition, never the snapshot")
		require.NotNil(t, latest.RunInvocation)
		require.NotNil(t, latest.RunInvocation.Credential, "a source-dispatched item keeps its push credential across a retry")
	})

	t.Run("a review lane is never re-sized down", func(t *testing.T) {
		// A 56-file diff sized this lane at 116 steps. A same-head source event
		// then re-upserted it with `changed_files` cleared (its live read failed),
		// so the fresh sizing falls back to the definition base of 60. Re-sizing
		// the retry down would review the diff under a budget that no longer
		// reflects it — the false changes-requested verdict of #1078.
		subject, prevRunID := firstAttempt(t, ReviewLaneObjectType, 116)
		reviewDef := *def
		sixty := 60
		reviewDef.MaxSteps = &sixty
		pool := &WorkerPool{
			repo: repo,
			log:  log,
			workObjects: headWithProperties{
				fakeWorkObjectStore: &fakeWorkObjectStore{},
				head: &graph.WorkObjectHead{
					CanonicalID: subject,
					Type:        ReviewLaneObjectType,
					Properties:  map[string]any{},
				},
			},
		}
		pool.reenqueueWork(ctx, log, agent, &reviewDef, subject, projectID, ReviewLaneObjectType, time.Now())

		latest := latestAfterRequeue(t, subject, prevRunID)
		require.NotNil(t, latest.MaxSteps)
		require.Equal(t, 116, *latest.MaxSteps, "a review lane's previous budget is a floor, not an inherited budget (#1078)")
	})
}
