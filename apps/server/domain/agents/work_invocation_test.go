package agents

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

type fakeWorkInvocationResolver struct {
	inv  *AgentInvocation
	err  error
	rows map[string]*SourceTriggerRow
}

func (f fakeWorkInvocationResolver) ResolveSourceTriggerInvocation(context.Context, string, string, string) (*AgentInvocation, error) {
	return f.inv, f.err
}

func (f fakeWorkInvocationResolver) ResolveSourceTriggerRow(_ context.Context, _, _, triggerID string) (*SourceTriggerRow, error) {
	if f.err != nil {
		return nil, f.err
	}
	if row, ok := f.rows[triggerID]; ok {
		return row, nil
	}
	return nil, nil
}

func TestWorkRunInvocationPrefersSourceTrigger(t *testing.T) {
	head := &graph.WorkObjectHead{Type: "GitHubIssue", Properties: map[string]any{
		"source_trigger_id": "trigger-1",
		"source_id":         "source-1",
	}}
	resolver := fakeWorkInvocationResolver{inv: &AgentInvocation{Model: "trigger/model"}}
	trigger := &AgentWorkTrigger{Invocation: &AgentInvocation{Model: "work-rule/model"}}
	inv := workRunInvocation(context.Background(), resolver, "project-1", head, trigger, nil)
	require.NotNil(t, inv)
	require.Equal(t, "trigger/model", inv.Model)
}

func TestWorkRunInvocationIgnoresWritableSnapshot(t *testing.T) {
	head := &graph.WorkObjectHead{Type: "GitHubIssue", Properties: map[string]any{
		"run_invocation": map[string]any{"model": "attacker/model"},
	}}
	inv := workRunInvocation(context.Background(), nil, "project-1", head, nil, nil)
	require.Nil(t, inv, "invocation must not be read from writable graph properties")
}

func TestWorkRunInvocationFallsBackToWorkTrigger(t *testing.T) {
	inv := workRunInvocation(context.Background(), nil, "project-1", &graph.WorkObjectHead{}, &AgentWorkTrigger{
		Invocation: &AgentInvocation{Model: "work-rule/model"},
	}, nil)
	require.NotNil(t, inv)
	require.Equal(t, "work-rule/model", inv.Model)
}

func TestWorkRunTrustedExternalIssue(t *testing.T) {
	require.False(t, workRunTrusted(&graph.WorkObjectHead{Type: "GitHubIssue"}))
	require.True(t, workRunTrusted(&graph.WorkObjectHead{Type: "GitHubReviewLane"}))
}

// requeueInvocation is the #1719 regression: a retried item must run under the
// step budget in force now, not the one snapshotted on its first attempt. The
// production symptom was an item dispatched at 120 steps that kept 120 on every
// requeue after the trigger was raised to 200, while both the definition and the
// trigger row said 200.
func TestRequeueInvocationDropsPreviousStepBudget(t *testing.T) {
	stale := 120
	prev := &AgentInvocation{
		MaxSteps: &stale,
		Model:    "agent/model",
		Credential: &AgentCredentialRef{
			Kind:        CredentialKindGitHubApp,
			Permissions: map[string]string{PermissionContents: "write"},
		},
	}

	t.Run("fresh configuration wins over the snapshot", func(t *testing.T) {
		fresh := 200
		inv := requeueInvocation(&AgentInvocation{MaxSteps: &fresh}, prev, false)
		require.NotNil(t, inv)
		require.NotNil(t, inv.MaxSteps)
		require.Equal(t, 200, *inv.MaxSteps)
		// Fields the fresh resolution could not carry survive the retry, so a
		// source-dispatched item keeps its push credential.
		require.Equal(t, "agent/model", inv.Model)
		require.NotNil(t, inv.Credential)
		require.Equal(t, "write", inv.Credential.Permissions[PermissionContents])
	})

	t.Run("the previous budget is never inherited", func(t *testing.T) {
		inv := requeueInvocation(nil, prev, false)
		require.NotNil(t, inv)
		require.Nil(t, inv.MaxSteps, "an unresolved invocation must fall back to the live definition, not the snapshot")
		require.NotNil(t, inv.Credential)
	})

	t.Run("no previous run leaves the fresh invocation alone", func(t *testing.T) {
		fresh := 200
		inv := requeueInvocation(&AgentInvocation{MaxSteps: &fresh}, nil, false)
		require.NotNil(t, inv.MaxSteps)
		require.Equal(t, 200, *inv.MaxSteps)
		require.Nil(t, requeueInvocation(nil, nil, false))
	})

	t.Run("a review lane keeps its sized budget", func(t *testing.T) {
		// workRunInvocation has already applied the review sizing to fresh;
		// the requeue merge must not replace it with the snapshot's lower one.
		defMax := 250
		head := &graph.WorkObjectHead{Type: ReviewLaneObjectType, Properties: map[string]any{"changed_files": float64(5)}}
		fresh := workRunInvocation(context.Background(), nil, "project-1", head, nil, &AgentDefinition{MaxSteps: &defMax})
		inv := requeueInvocation(fresh, prev, true)
		require.NotNil(t, inv.MaxSteps)
		require.Equal(t, 255, *inv.MaxSteps)
	})

	t.Run("a review lane is never re-sized down", func(t *testing.T) {
		// A same-head source event re-upserts the lane with `changed_files`
		// cleared when its live read fails, which sizes the fresh budget down to
		// the definition base. Dropping the previous attempt's larger budget
		// would review a 56-file diff under 60 steps — the false
		// changes-requested verdict of #1078.
		sized := 116
		defMax := 60
		head := &graph.WorkObjectHead{Type: ReviewLaneObjectType, Properties: map[string]any{}}
		fresh := workRunInvocation(context.Background(), nil, "project-1", head, nil, &AgentDefinition{MaxSteps: &defMax})
		require.NotNil(t, fresh)
		require.Equal(t, 60, *fresh.MaxSteps, "the cleared changed-file count sizes the fresh budget down")

		inv := requeueInvocation(fresh, &AgentInvocation{MaxSteps: &sized}, true)
		require.NotNil(t, inv.MaxSteps)
		require.Equal(t, 116, *inv.MaxSteps, "a review lane's previous budget is a floor, not an inherited budget")

		// The floor is the review lane's alone: an ordinary lane in the same
		// shape takes the fresh budget, because a raised or lowered definition
		// must reach the retry (#1719).
		ordinary := requeueInvocation(fresh, &AgentInvocation{MaxSteps: &sized}, false)
		require.NotNil(t, ordinary.MaxSteps)
		require.Equal(t, 60, *ordinary.MaxSteps)
	})
}
