package blueprints

import (
	"context"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestApplyAgents_DerivesReviewLaneFromRules pins the blueprint half of the move:
// a manifest that declares its reviewer as an ordinary rule over the lane object
// type (no explicit reactionConfig) must produce the runtime reaction config the
// agents handler derives — the `updated` signal included — and must not carry a
// review registration any more. Review is a rule, not a field.
func TestApplyAgents_DerivesReviewLaneFromRules(t *testing.T) {
	fake := newFakeAgentRepo()
	svc := &Service{agentRepo: fake, log: testLogger()}
	ctx := context.Background()

	am := AgentManifest{
		Name: "reviewer",
		WorkConfig: map[string]any{
			"objectRules": []map[string]any{{
				"objectType": "GitHubReviewLane",
				"triggers":   []map[string]any{{"status": "ready"}},
				"match":      []map[string]any{{"path": "/labels", "operator": "contains", "value": "review:ui"}},
			}},
		},
	}

	counts, err := svc.applyAgents(ctx, "proj-1", "bp-1", "bp", []AgentManifest{am})
	require.NoError(t, err)
	assert.Equal(t, 1, counts.Created)

	def := fake.defsByName["reviewer"]
	require.NotNil(t, def)
	require.Len(t, def.WorkConfig.ObjectRules, 1)
	require.Len(t, def.WorkConfig.ObjectRules[0].Match, 1)
	assert.Equal(t, "/labels", def.WorkConfig.ObjectRules[0].Match[0].Path)

	rt := fake.agentsByName["reviewer"]
	require.NotNil(t, rt, "a rules-only manifest must still create the runtime agent")
	assert.Equal(t, agents.TriggerTypeReaction, rt.TriggerType)
	require.NotNil(t, rt.ReactionConfig)
	assert.Equal(t, []string{"GitHubReviewLane"}, rt.ReactionConfig.ObjectTypes)
	assert.Equal(t, []agents.ReactionEventType{agents.EventTypeCreated, agents.EventTypeUpdated}, rt.ReactionConfig.Events)
	assert.False(t, rt.ReactionConfig.Reviewer, "review is not a rule concept any more")
	assert.Equal(t, agents.ConcurrencySkip, rt.ReactionConfig.ConcurrencyStrategy)
	require.Len(t, rt.ReactionConfig.Match, 1)
	assert.Equal(t, "/status", rt.ReactionConfig.Match[0].Path)
	assert.Equal(t, "ready", rt.ReactionConfig.Match[0].Value)
	assert.True(t, agents.ReactionConfigDerivedFromRules(rt),
		"the apply must stamp the marker the definition sync uses, or deleting the rule leaves the listener registered")
}

// TestApplyAgents_FoldsLegacyReviewBlock pins the read alias through the
// blueprint applier: a manifest written before review became a rule still
// carries `objectRules[].review.match`, and its conditions must land on the
// rule's own match so selection keeps working.
func TestApplyAgents_FoldsLegacyReviewBlock(t *testing.T) {
	fake := newFakeAgentRepo()
	svc := &Service{agentRepo: fake, log: testLogger()}
	ctx := context.Background()

	am := AgentManifest{
		Name: "legacy reviewer",
		WorkConfig: map[string]any{
			"objectRules": []map[string]any{{
				"objectType": "GitHubReviewLane",
				"triggers":   []map[string]any{{"status": "ready"}},
				"review": map[string]any{
					"subjectType": "GitHubPullRequest",
					"match":       []map[string]any{{"path": "/draft", "operator": "equals", "value": "false"}},
				},
			}},
		},
	}

	_, err := svc.applyAgents(ctx, "proj-1", "bp-1", "bp", []AgentManifest{am})
	require.NoError(t, err)

	def := fake.defsByName["legacy reviewer"]
	require.NotNil(t, def)
	require.Len(t, def.WorkConfig.ObjectRules, 1)
	require.Len(t, def.WorkConfig.ObjectRules[0].Match, 1)
	assert.Equal(t, "/draft", def.WorkConfig.ObjectRules[0].Match[0].Path)
}
