package agents

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

func reviewLaneHead(changedFiles int) *graph.WorkObjectHead {
	props := map[string]any{"repo": "owner/repo", "pr_number": 1076}
	if changedFiles > 0 {
		props["changed_files"] = changedFiles
	}
	return &graph.WorkObjectHead{Type: ReviewLaneObjectType, Properties: props}
}

// TestReviewStepBudget_SizesFromTheChangedSet pins the derivation from #1078: a
// review lane's budget is the definition's base plus one step per changed file,
// bounded by the hard per-run cap. The 56-file production pull request needed 32
// steps against the 30-step agent default; four consecutive lanes stopped one or
// two steps short and recorded a false changes-requested verdict.
func TestReviewStepBudget_SizesFromTheChangedSet(t *testing.T) {
	maxSteps := func(n int) *AgentDefinition { return &AgentDefinition{MaxSteps: &n} }

	require.Equal(t, DefaultReviewMaxStepsPerRun, reviewStepBudget(nil, 0),
		"a review lane with no definition budget gets the review floor, not the 30-step agent default")
	require.Equal(t, DefaultReviewMaxStepsPerRun+56, reviewStepBudget(nil, 56),
		"each changed file adds a step")
	require.Equal(t, 30+56, reviewStepBudget(maxSteps(30), 56),
		"the definition's explicit budget is the base")
	require.Equal(t, 250, reviewStepBudget(maxSteps(250), 0),
		"an explicit budget larger than the floor is kept")
	require.Equal(t, MaxTotalStepsPerRun, reviewStepBudget(maxSteps(400), 400),
		"the derived budget is clipped to the hard per-run cap")
}

// TestWithReviewStepBudget_OntoTheInvocationSnapshot pins the dispatch wiring:
// the executor reads the run's invocation snapshot (an object-driven run carries
// no max_steps of its own), so the sized budget must land there.
func TestWithReviewStepBudget_OntoTheInvocationSnapshot(t *testing.T) {
	maxSteps := 30
	def := &AgentDefinition{MaxSteps: &maxSteps}

	inv := withReviewStepBudget(nil, reviewLaneHead(56), def)
	require.NotNil(t, inv, "a review lane gets an invocation to carry the budget even without a trigger")
	require.NotNil(t, inv.MaxSteps)
	require.Equal(t, 86, *inv.MaxSteps)

	// A trigger invocation is preserved, not replaced: the budget is merged in.
	triggered := &AgentInvocation{Model: "trigger/model"}
	merged := withReviewStepBudget(triggered, reviewLaneHead(56), def)
	require.Equal(t, "trigger/model", merged.Model)
	require.NotNil(t, merged.MaxSteps)
	require.Equal(t, 86, *merged.MaxSteps)
	require.Nil(t, triggered.MaxSteps, "the caller's invocation must not be mutated")

	// A budget the caller set higher is kept: dispatch only raises the limit.
	high := 400
	kept := withReviewStepBudget(&AgentInvocation{MaxSteps: &high}, reviewLaneHead(10), def)
	require.Equal(t, 400, *kept.MaxSteps)

	floor := withReviewStepBudget(nil, reviewLaneHead(0), nil)
	require.NotNil(t, floor)
	require.Equal(t, DefaultReviewMaxStepsPerRun, *floor.MaxSteps,
		"a lane whose changed-file count is unknown still gets the review floor")
}

// TestWithReviewStepBudget_LeavesOtherWorkAlone keeps the derivation scoped to
// review lanes: an issue's coding run keeps the definition/trigger budget.
func TestWithReviewStepBudget_LeavesOtherWorkAlone(t *testing.T) {
	head := &graph.WorkObjectHead{Type: "GitHubIssue", Properties: map[string]any{"changed_files": 56}}
	require.Nil(t, withReviewStepBudget(nil, head, nil))

	maxSteps := 8
	triggered := &AgentInvocation{Model: "m"}
	kept := withReviewStepBudget(triggered, head, &AgentDefinition{MaxSteps: &maxSteps})
	require.Nil(t, kept.MaxSteps, "a non-review work object must not get a derived budget")
}

// TestWorkRunInvocation_SizesReviewLaneBudget is the end-to-end dispatch helper:
// a review lane head with a changed-file count yields an invocation carrying a
// budget large enough to read the change.
func TestWorkRunInvocation_SizesReviewLaneBudget(t *testing.T) {
	inv := workRunInvocation(t.Context(), nil, "project-1", reviewLaneHead(56), nil, nil)
	require.NotNil(t, inv)
	require.NotNil(t, inv.MaxSteps)
	require.Equal(t, DefaultReviewMaxStepsPerRun+56, *inv.MaxSteps)
}
