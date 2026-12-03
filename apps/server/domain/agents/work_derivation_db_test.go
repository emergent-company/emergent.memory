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

// TestSyncDefinitionWorkTriggersDerivesReviewerFromRules pins the end-to-end
// definition save: the authored review rule is what persists on the runtime
// agent, so the source review gate (which reads the runtime row) selects this
// agent without any direct edit of reaction_config.
func TestSyncDefinitionWorkTriggersDerivesReviewerFromRules(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "sync_review_rule")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)
	defID, agentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Reviewer",
		`{"objectRules":[{"objectType":"GitHubReviewLane","triggers":[{"status":"ready"}],"review":{"subjectType":"GitHubPullRequest"}}]}`)

	syncer := &recordingTriggerSyncer{}
	h := &Handler{repo: repo, triggers: syncer}
	h.syncDefinitionWorkTriggers(ctx, loadDefinition(t, ctx, tdb, defID))

	got := &Agent{}
	require.NoError(t, tdb.DB.NewSelect().Model(got).Where("id = ?", agentID).Scan(ctx))
	require.NotNil(t, got.ReactionConfig)
	require.Equal(t, []string{"GitHubReviewLane"}, got.ReactionConfig.ObjectTypes)
	require.Equal(t, []ReactionEventType{EventTypeCreated, EventTypeUpdated}, got.ReactionConfig.Events)
	require.True(t, got.ReactionConfig.Reviewer)
	require.Equal(t, "GitHubPullRequest", got.ReactionConfig.ReviewSubjectType)
	require.Len(t, got.ReactionConfig.Match, 1)
	require.Equal(t, "/status", got.ReactionConfig.Match[0].Path)
	require.Equal(t, "ready", got.ReactionConfig.Match[0].Value)
	require.True(t, ReactionConfigDerivedFromRules(got), "the runtime config must be marked as derived")
	require.Len(t, syncer.synced, 1)

	// End to end of the claim this PR makes: the gate selects reviewers by
	// reading the runtime row, so the derived config must be what it sees.
	reviewers, err := repo.FindReviewerAgentsForObject(ctx, projectID, "GitHubPullRequest", map[string]any{"status": "ready"})
	require.NoError(t, err)
	require.Len(t, reviewers, 1, "the derived reviewer must be selected by the gate")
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
