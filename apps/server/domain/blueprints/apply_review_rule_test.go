package blueprints

import (
	"context"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestApplyAgents_DerivesReviewerFromRules pins the blueprint half of the move:
// a manifest that declares its reviewer on the rule row (no explicit
// reactionConfig) must produce the same runtime reaction config the agents
// handler derives, reviewer registration and the `updated` signal included.
// Both entry points previously carried hand-rolled derivations that silently
// dropped those fields.
func TestApplyAgents_DerivesReviewerFromRules(t *testing.T) {
	fake := newFakeAgentRepo()
	svc := &Service{agentRepo: fake, log: testLogger()}
	ctx := context.Background()

	am := AgentManifest{
		Name: "reviewer",
		WorkConfig: map[string]any{
			"objectRules": []map[string]any{{
				"objectType": "GitHubReviewLane",
				"triggers":   []map[string]any{{"status": "ready"}},
				"review":     map[string]any{"subjectType": "GitHubPullRequest"},
			}},
		},
	}

	counts, err := svc.applyAgents(ctx, "proj-1", "bp-1", "bp", []AgentManifest{am})
	require.NoError(t, err)
	assert.Equal(t, 1, counts.Created)

	def := fake.defsByName["reviewer"]
	require.NotNil(t, def)
	require.Len(t, def.WorkConfig.ObjectRules, 1)
	require.NotNil(t, def.WorkConfig.ObjectRules[0].Review)

	rt := fake.agentsByName["reviewer"]
	require.NotNil(t, rt, "a rules-only manifest must still create the runtime agent")
	assert.Equal(t, agents.TriggerTypeReaction, rt.TriggerType)
	require.NotNil(t, rt.ReactionConfig)
	assert.Equal(t, []string{"GitHubReviewLane"}, rt.ReactionConfig.ObjectTypes)
	assert.Equal(t, []agents.ReactionEventType{agents.EventTypeCreated, agents.EventTypeUpdated}, rt.ReactionConfig.Events)
	assert.True(t, rt.ReactionConfig.Reviewer)
	assert.Equal(t, "GitHubPullRequest", rt.ReactionConfig.ReviewSubjectType)
	assert.Equal(t, agents.ConcurrencySkip, rt.ReactionConfig.ConcurrencyStrategy)
	require.Len(t, rt.ReactionConfig.Match, 1)
	assert.Equal(t, "/status", rt.ReactionConfig.Match[0].Path)
	assert.Equal(t, "ready", rt.ReactionConfig.Match[0].Value)
	assert.True(t, agents.ReactionConfigDerivedFromRules(rt),
		"the apply must stamp the marker the definition sync uses, or deleting the rule leaves the listener registered")
}
