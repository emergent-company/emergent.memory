package agents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// insertWorkRuleDefinition inserts a definition whose work config is the given
// object-rules JSON, and a runtime agent bound to it.
func insertWorkRuleDefinition(t *testing.T, ctx context.Context, tdb *testdb.TestDB, projectID, name string, rulesJSON string) (defID, agentID string) {
	t.Helper()
	defID = uuid.NewString()
	_, err := tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.agent_definitions (id, project_id, name, visibility, work_config)
		 VALUES (?, ?, ?, 'project', ?::jsonb)`,
		defID, projectID, name, rulesJSON)
	require.NoError(t, err)
	agentID = uuid.NewString()
	_, err = tdb.DB.ExecContext(ctx,
		`INSERT INTO kb.agents (id, project_id, name, strategy_type, cron_schedule, enabled, trigger_type, agent_definition_id)
		 VALUES (?, ?, ?, ?, '0 0 * * *', true, 'reaction', ?)`,
		agentID, projectID, name, "agent-def:"+defID, defID)
	require.NoError(t, err)
	return defID, agentID
}

func loadDefinition(t *testing.T, ctx context.Context, tdb *testdb.TestDB, defID string) *AgentDefinition {
	t.Helper()
	def := &AgentDefinition{}
	require.NoError(t, tdb.DB.NewSelect().Model(def).Where("id = ?", defID).Scan(ctx))
	return def
}

// TestSyncDefinitionWorkTriggersDerivesReviewLaneFromRules pins the end-to-end
// definition save: the authored lane rule is what persists on the runtime agent.
// Review is not a field on that config any more — selection is answered from the
// rule itself (FindAgentsForObject), so the gate no longer needs a reviewer
// registration on the runtime row.
func TestSyncDefinitionWorkTriggersDerivesReviewLaneFromRules(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "sync_review_rule")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)
	defID, agentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Reviewer",
		`{"objectRules":[{"objectType":"GitHubReviewLane","triggers":[{"status":"ready"}],"match":[{"path":"/draft","operator":"equals","value":"false"}]}]}`)

	syncer := &recordingTriggerSyncer{}
	h := &Handler{repo: repo, triggers: syncer}
	h.syncDefinitionWorkTriggers(ctx, loadDefinition(t, ctx, tdb, defID))

	got := &Agent{}
	require.NoError(t, tdb.DB.NewSelect().Model(got).Where("id = ?", agentID).Scan(ctx))
	require.NotNil(t, got.ReactionConfig)
	require.Equal(t, []string{ReviewLaneObjectType}, got.ReactionConfig.ObjectTypes)
	require.Equal(t, []ReactionEventType{EventTypeCreated, EventTypeUpdated}, got.ReactionConfig.Events)
	require.False(t, got.ReactionConfig.Reviewer, "review is not a rule concept any more")
	require.True(t, ReactionConfigDerivedFromRules(got), "the runtime config must be marked as derived")
	require.Len(t, syncer.synced, 1)

	// The gate selects a reviewer by asking which agent's rule wants a lane with
	// these properties. The stored rule's condition is what decides it.
	reviewers, err := repo.FindAgentsForObject(ctx, projectID, ReviewLaneObjectType, map[string]any{
		"status": "ready", "draft": false,
	})
	require.NoError(t, err)
	require.Len(t, reviewers, 1, "the lane rule must select its reviewer")
	require.Equal(t, agentID, reviewers[0].ID)
}

// TestSyncDefinitionWorkTriggersClearsDerivedListenerWhenRulesRemoved pins the
// other half: deleting the last rule stops pickup. The listener the rules
// derived is cleared, while a legacy definition with no rules (its pickup
// authored directly on the runtime row) is left alone.
func TestSyncDefinitionWorkTriggersClearsDerivedListenerWhenRulesRemoved(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "sync_rules_removed")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)

	t.Run("derived subscription is cleared", func(t *testing.T) {
		defID, agentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Rules then none", `{}`)
		_, err := tdb.DB.ExecContext(ctx,
			`UPDATE kb.agents SET reaction_config = ?::jsonb, config = ?::jsonb WHERE id = ?`,
			`{"objectTypes":["GitHubReviewLane"],"events":["created","updated"],"reviewer":true,"concurrencyStrategy":"skip"}`,
			`{"reactionConfigDerived":true}`, agentID)
		require.NoError(t, err)

		syncer := &recordingTriggerSyncer{}
		h := &Handler{repo: repo, triggers: syncer}
		h.syncDefinitionWorkTriggers(ctx, loadDefinition(t, ctx, tdb, defID))

		got := &Agent{}
		require.NoError(t, tdb.DB.NewSelect().Model(got).Where("id = ?", agentID).Scan(ctx))
		require.Nil(t, got.ReactionConfig, "the derived listener must be cleared, not left waking the legacy path")
		require.False(t, ReactionConfigDerivedFromRules(got))
	})

	t.Run("legacy authored subscription is untouched", func(t *testing.T) {
		defID, agentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Legacy authored", `{}`)
		_, err := tdb.DB.ExecContext(ctx,
			`UPDATE kb.agents SET reaction_config = ?::jsonb WHERE id = ?`,
			`{"objectTypes":["GitHubIssue"],"events":["status_changed"],"concurrencyStrategy":"skip"}`, agentID)
		require.NoError(t, err)

		syncer := &recordingTriggerSyncer{}
		h := &Handler{repo: repo, triggers: syncer}
		h.syncDefinitionWorkTriggers(ctx, loadDefinition(t, ctx, tdb, defID))

		got := &Agent{}
		require.NoError(t, tdb.DB.NewSelect().Model(got).Where("id = ?", agentID).Scan(ctx))
		require.NotNil(t, got.ReactionConfig, "a config authored on the runtime row is not the rules' to rewrite")
		require.Equal(t, []string{"GitHubIssue"}, got.ReactionConfig.ObjectTypes)
	})

	// A rule row may exist only to restrict permissions or fields (no trigger).
	// That derives nothing, which must not be read as "clear the authored
	// config": before the guard, saving such a rule silently stopped pickup.
	t.Run("triggerless rule keeps a legacy authored config", func(t *testing.T) {
		defID, agentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Triggerless rule",
			`{"objectRules":[{"objectType":"GitHubIssue","canCreate":false}]}`)
		_, err := tdb.DB.ExecContext(ctx,
			`UPDATE kb.agents SET reaction_config = ?::jsonb WHERE id = ?`,
			`{"objectTypes":["GitHubIssue"],"events":["status_changed"],"concurrencyStrategy":"skip"}`, agentID)
		require.NoError(t, err)

		syncer := &recordingTriggerSyncer{}
		h := &Handler{repo: repo, triggers: syncer}
		h.syncDefinitionWorkTriggers(ctx, loadDefinition(t, ctx, tdb, defID))

		got := &Agent{}
		require.NoError(t, tdb.DB.NewSelect().Model(got).Where("id = ?", agentID).Scan(ctx))
		require.NotNil(t, got.ReactionConfig, "a triggerless rule derives nothing and must not wipe the runtime config")
		require.Equal(t, []string{"GitHubIssue"}, got.ReactionConfig.ObjectTypes)
	})

	// The same rule on a *marked* row is the rules' to clear: the rules once
	// declared a pickup, and now they declare none.
	t.Run("triggerless rule clears a derived config", func(t *testing.T) {
		defID, agentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Derived then triggerless",
			`{"objectRules":[{"objectType":"GitHubIssue"}]}`)
		_, err := tdb.DB.ExecContext(ctx,
			`UPDATE kb.agents SET reaction_config = ?::jsonb, config = ?::jsonb WHERE id = ?`,
			`{"objectTypes":["GitHubIssue"],"events":["status_changed"],"concurrencyStrategy":"skip"}`,
			`{"reactionConfigDerived":true}`, agentID)
		require.NoError(t, err)

		syncer := &recordingTriggerSyncer{}
		h := &Handler{repo: repo, triggers: syncer}
		h.syncDefinitionWorkTriggers(ctx, loadDefinition(t, ctx, tdb, defID))

		got := &Agent{}
		require.NoError(t, tdb.DB.NewSelect().Model(got).Where("id = ?", agentID).Scan(ctx))
		require.Nil(t, got.ReactionConfig)
		require.False(t, ReactionConfigDerivedFromRules(got))
	})
}

// TestFindAgentsForObject pins the one selection query: a definition with rules
// selects through them (type, a declared pickup trigger, and the rule's own
// conditions), a definition with no rules falls back to its legacy reaction
// config, and a property that does not match excludes the agent in both paths.
func TestFindAgentsForObject(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "find_agents_for_object")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)

	// Rules path: a lane rule whose condition requires a non-draft head.
	rulesDefID, rulesAgentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Rules reviewer",
		`{"objectRules":[{"objectType":"GitHubReviewLane","triggers":[{"status":"ready"}],"match":[{"path":"/draft","operator":"equals","value":"false"}]}]}`)
	_ = rulesDefID

	// Legacy path: no rules at all, so the runtime reaction config is the
	// authority. It is a reviewer registration narrowed by ReviewMatch.
	legacyDefID, legacyAgentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Legacy reviewer", `{}`)
	_ = legacyDefID
	_, err := tdb.DB.ExecContext(ctx,
		`UPDATE kb.agents SET reaction_config = ?::jsonb WHERE id = ?`,
		`{"objectTypes":["GitHubReviewLane"],"events":["created","updated"],"reviewer":true,"reviewSubjectType":"GitHubPullRequest","reviewMatch":[{"path":"/draft","operator":"equals","value":"false"}],"concurrencyStrategy":"skip"}`,
		legacyAgentID)
	require.NoError(t, err)

	t.Run("rules select on type and matching conditions", func(t *testing.T) {
		got, err := repo.FindAgentsForObject(ctx, projectID, ReviewLaneObjectType, map[string]any{
			"status": "ready", "draft": false,
		})
		require.NoError(t, err)
		require.Contains(t, ids(got), rulesAgentID)
	})

	t.Run("rules do not select a non-matching property", func(t *testing.T) {
		got, err := repo.FindAgentsForObject(ctx, projectID, ReviewLaneObjectType, map[string]any{
			"status": "ready", "draft": true,
		})
		require.NoError(t, err)
		require.NotContains(t, ids(got), rulesAgentID, "a draft lane must not match a non-draft condition")
	})

	t.Run("rules do not select a different type", func(t *testing.T) {
		got, err := repo.FindAgentsForObject(ctx, projectID, "GitHubIssue", map[string]any{
			"status": "ready", "draft": false,
		})
		require.NoError(t, err)
		require.NotContains(t, ids(got), rulesAgentID)
	})

	t.Run("legacy config selects without rules", func(t *testing.T) {
		got, err := repo.FindAgentsForObject(ctx, projectID, ReviewLaneObjectType, map[string]any{
			"status": "ready", "draft": false,
		})
		require.NoError(t, err)
		require.Contains(t, ids(got), legacyAgentID, "a ruleless definition falls back to its reaction config")
	})

	t.Run("legacy config rejects a non-matching property", func(t *testing.T) {
		got, err := repo.FindAgentsForObject(ctx, projectID, ReviewLaneObjectType, map[string]any{
			"status": "ready", "draft": true,
		})
		require.NoError(t, err)
		require.NotContains(t, ids(got), legacyAgentID, "ReviewMatch must gate the legacy registration")
	})

	// A ruleless agent that merely subscribes to the lane type is not a
	// reviewer: the legacy fallback keeps requiring the registration, so moving
	// review onto rules cannot silently enroll a bystander as a required
	// reviewer and block every pull request.
	_, bystanderID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Lane bystander", `{}`)
	_, err = tdb.DB.ExecContext(ctx,
		`UPDATE kb.agents SET reaction_config = ?::jsonb WHERE id = ?`,
		`{"objectTypes":["GitHubReviewLane"],"events":["created","updated"],"match":[{"path":"/status","operator":"equals","value":"ready"}],"concurrencyStrategy":"skip"}`,
		bystanderID)
	require.NoError(t, err)
	t.Run("legacy config without a reviewer registration is not selected", func(t *testing.T) {
		got, err := repo.FindAgentsForObject(ctx, projectID, ReviewLaneObjectType, map[string]any{
			"status": "ready", "draft": false,
		})
		require.NoError(t, err)
		require.NotContains(t, ids(got), bystanderID)
	})
}

func ids(agents []*Agent) []string {
	out := make([]string, 0, len(agents))
	for _, a := range agents {
		if a != nil {
			out = append(out, a.ID)
		}
	}
	return out
}
