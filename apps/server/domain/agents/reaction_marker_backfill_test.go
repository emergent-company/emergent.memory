package agents

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type fakeReactionMarkerStore struct {
	defs    []*AgentDefinition
	agents  map[string][]*Agent
	updates []*Agent
}

func (f *fakeReactionMarkerStore) ListAgentDefinitionsWithWorkRules(context.Context) ([]*AgentDefinition, error) {
	return f.defs, nil
}

func (f *fakeReactionMarkerStore) FindAgentsByDefinitionID(_ context.Context, _, definitionID string) ([]*Agent, error) {
	return f.agents[definitionID], nil
}

func (f *fakeReactionMarkerStore) Update(_ context.Context, agent *Agent) error {
	f.updates = append(f.updates, agent)
	return nil
}

func newReactionMarkerFixture(agentConfig *ReactionConfig) (*fakeReactionMarkerStore, *Agent) {
	def := &AgentDefinition{
		ID:        "def-1",
		ProjectID: "proj-1",
		WorkConfig: AgentWorkConfig{ObjectRules: []AgentObjectRule{{
			ObjectType: "GitHubIssue",
			Triggers:   []AgentWorkTrigger{{Status: "ready"}},
		}}},
	}
	agent := &Agent{ID: "agent-1", ProjectID: "proj-1", ReactionConfig: agentConfig}
	store := &fakeReactionMarkerStore{
		defs:   []*AgentDefinition{def},
		agents: map[string][]*Agent{def.ID: {agent}},
	}
	return store, agent
}

// TestBackfillDerivedReactionMarkersMarksLegacyShapes pins the shapes a
// pre-#1898 hand-rolled derivation wrote: objectTypes from the rule rows,
// created + status_changed, concurrencyStrategy skip, no reviewer fields, with
// or without the single-status /status match (and in either event order).
func TestBackfillDerivedReactionMarkersMarksLegacyShapes(t *testing.T) {
	cases := map[string]*ReactionConfig{
		"blueprint apply without a status match": {
			ObjectTypes:         []string{"GitHubIssue"},
			Events:              []ReactionEventType{EventTypeStatusChanged, EventTypeCreated},
			ConcurrencyStrategy: ConcurrencySkip,
		},
		"older build with a status match": {
			ObjectTypes:         []string{"GitHubIssue"},
			Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged},
			Match:               []ReactionPropertyMatch{{Path: "/status", Operator: "equals", Value: "ready"}},
			ConcurrencyStrategy: ConcurrencySkip,
		},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			store, agent := newReactionMarkerFixture(cfg)

			marked, err := backfillDerivedReactionMarkers(context.Background(), store, nil)
			require.NoError(t, err)
			require.Equal(t, 1, marked)
			require.Len(t, store.updates, 1)
			require.True(t, ReactionConfigDerivedFromRules(agent),
				"a config equal to the legacy derivation must be marked")
		})
	}
}

// TestBackfillDerivedReactionMarkersLeavesAuthoredConfigs pins the property the
// marker exists to protect: a configuration an operator (or a blueprint
// manifest) supplied is not relabelled, so deleting the last rule leaves it
// alone.
func TestBackfillDerivedReactionMarkersLeavesAuthoredConfigs(t *testing.T) {
	cases := map[string]*ReactionConfig{
		"extra updated event for a review lane": {
			ObjectTypes:         []string{"GitHubIssue"},
			Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged, EventTypeUpdated},
			ConcurrencyStrategy: ConcurrencySkip,
		},
		"reviewer registration": {
			ObjectTypes:         []string{"GitHubIssue"},
			Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged},
			Reviewer:            true,
			ReviewSubjectType:   "GitHubPullRequest",
			ConcurrencyStrategy: ConcurrencySkip,
		},
		"property filter": {
			ObjectTypes:         []string{"GitHubIssue"},
			Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged},
			Properties:          []string{"/status"},
			ConcurrencyStrategy: ConcurrencySkip,
		},
		"authored object types": {
			ObjectTypes:         []string{"GitHubIssue", "Task"},
			Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged},
			ConcurrencyStrategy: ConcurrencySkip,
		},
		"no status match for a rule that names one": {
			ObjectTypes:         []string{"GitHubIssue"},
			Events:              []ReactionEventType{EventTypeCreated},
			ConcurrencyStrategy: ConcurrencySkip,
		},
		"different concurrency strategy": {
			ObjectTypes:         []string{"GitHubIssue"},
			Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged},
			ConcurrencyStrategy: ConcurrencyParallel,
		},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			store, agent := newReactionMarkerFixture(cfg)

			marked, err := backfillDerivedReactionMarkers(context.Background(), store, nil)
			require.NoError(t, err)
			require.Zero(t, marked)
			require.Empty(t, store.updates)
			require.False(t, ReactionConfigDerivedFromRules(agent),
				"an authored config must keep its subscription")
		})
	}
}

// TestBackfillDerivedReactionMarkersIsIdempotent pins the one-time contract:
// once a row is marked a second pass writes nothing.
func TestBackfillDerivedReactionMarkersIsIdempotent(t *testing.T) {
	store, agent := newReactionMarkerFixture(&ReactionConfig{
		ObjectTypes:         []string{"GitHubIssue"},
		Events:              []ReactionEventType{EventTypeStatusChanged, EventTypeCreated},
		ConcurrencyStrategy: ConcurrencySkip,
	})

	first, err := backfillDerivedReactionMarkers(context.Background(), store, nil)
	require.NoError(t, err)
	require.Equal(t, 1, first)
	require.True(t, ReactionConfigDerivedFromRules(agent))

	second, err := backfillDerivedReactionMarkers(context.Background(), store, nil)
	require.NoError(t, err)
	require.Zero(t, second)
	require.Len(t, store.updates, 1, "the second pass must not rewrite the row")
}

// TestBackfillDerivedReactionMarkersDoesNothingWithoutRules pins the guard for
// legacy definitions: their pickup config is authored on the runtime row, so
// the backfill must never mark it even if its shape happens to match.
func TestBackfillDerivedReactionMarkersDoesNothingWithoutRules(t *testing.T) {
	cfg := &ReactionConfig{
		ObjectTypes:         []string{"GitHubIssue"},
		Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged},
		ConcurrencyStrategy: ConcurrencySkip,
	}
	store, agent := newReactionMarkerFixture(cfg)
	store.defs[0].WorkConfig = AgentWorkConfig{}

	marked, err := backfillDerivedReactionMarkers(context.Background(), store, nil)
	require.NoError(t, err)
	require.Zero(t, marked)
	require.Empty(t, store.updates)
	require.False(t, ReactionConfigDerivedFromRules(agent))
}

// TestLegacyReactionConfigsDistinguishesTypeSets pins that the definition-save
// variant (only rules with a trigger count) is accepted alongside the blueprint
// variant (every rule with an object type).
func TestLegacyReactionConfigsDistinguishesTypeSets(t *testing.T) {
	def := &AgentDefinition{WorkConfig: AgentWorkConfig{ObjectRules: []AgentObjectRule{
		{ObjectType: "GitHubIssue", Triggers: []AgentWorkTrigger{{Status: "ready"}}},
		{ObjectType: "Task"},
	}}}

	variants := legacyReactionConfigs(def)
	require.NotEmpty(t, variants)

	require.True(t, matchesAnyLegacyReactionConfig(&ReactionConfig{
		ObjectTypes:         []string{"GitHubIssue", "Task"},
		Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged},
		ConcurrencyStrategy: ConcurrencySkip,
	}, variants), "the blueprint variant included every rule type")

	require.True(t, matchesAnyLegacyReactionConfig(&ReactionConfig{
		ObjectTypes:         []string{"GitHubIssue"},
		Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged},
		ConcurrencyStrategy: ConcurrencySkip,
	}, variants), "the definition-save variant skipped the triggerless rule")

	require.False(t, matchesAnyLegacyReactionConfig(&ReactionConfig{
		ObjectTypes:         []string{"Task"},
		Events:              []ReactionEventType{EventTypeCreated, EventTypeStatusChanged},
		ConcurrencyStrategy: ConcurrencySkip,
	}, variants), "a type set the rules never derived is authored")
}
