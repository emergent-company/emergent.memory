package agents

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestBackfillDerivedReactionMarkers_EndToEnd covers the acceptance criteria of
// #1903 against a real repository: a pre-#1898 blueprint row is marked by the
// backfill and then cleared when its last rule is deleted, while a
// manifest-supplied config is left unmarked and survives.
func TestBackfillDerivedReactionMarkers_EndToEnd(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "reaction_marker_backfill")
	t.Cleanup(tdb.Close)

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	repo := NewRepository(tdb.DB)

	t.Run("legacy blueprint config is marked and cleared with the last rule", func(t *testing.T) {
		defID, agentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Legacy blueprint",
			`{"objectRules":[{"objectType":"GitHubIssue","triggers":[{"status":"ready"}]}]}`)
		_, err := tdb.DB.ExecContext(ctx,
			`UPDATE kb.agents SET reaction_config = ?::jsonb, config = ?::jsonb WHERE id = ?`,
			`{"objectTypes":["GitHubIssue"],"events":["status_changed","created"],"concurrencyStrategy":"skip"}`,
			`{"sourceBlueprintId":"bp-1"}`, agentID)
		require.NoError(t, err)

		marked, err := backfillDerivedReactionMarkers(ctx, repo, nil)
		require.NoError(t, err)
		require.Equal(t, 1, marked)

		got := &Agent{}
		require.NoError(t, tdb.DB.NewSelect().Model(got).Where("id = ?", agentID).Scan(ctx))
		require.True(t, ReactionConfigDerivedFromRules(got),
			"the backfill must stamp the marker on the legacy derivation")

		// A second startup must not rewrite the now-marked row.
		marked, err = backfillDerivedReactionMarkers(ctx, repo, nil)
		require.NoError(t, err)
		require.Zero(t, marked, "the backfill is idempotent")

		// Deleting the last rule now clears the subscription the rules created.
		_, err = tdb.DB.ExecContext(ctx,
			`UPDATE kb.agent_definitions SET work_config = '{}'::jsonb WHERE id = ?`, defID)
		require.NoError(t, err)
		syncer := &recordingTriggerSyncer{}
		h := &Handler{repo: repo, triggers: syncer}
		h.syncDefinitionWorkTriggers(ctx, loadDefinition(t, ctx, tdb, defID))

		// Re-read into a fresh struct: bun scans a NULL jsonb into an existing
		// *struct field without clearing it, so reusing `got` would assert on
		// the pre-clear pointer rather than on the row. The column is NULL
		// (verified directly), and a fresh scan reports it.
		cleared := &Agent{}
		require.NoError(t, tdb.DB.NewSelect().Model(cleared).Where("id = ?", agentID).Scan(ctx))
		require.Nil(t, cleared.ReactionConfig,
			"a marked legacy listener must be cleared when the last rule is deleted")
		require.False(t, ReactionConfigDerivedFromRules(cleared))
	})

	t.Run("manifest-supplied config is not marked and survives", func(t *testing.T) {
		defID, agentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "Manifest config",
			`{"objectRules":[{"objectType":"GitHubIssue","triggers":[{"status":"ready"}]}]}`)
		_, err := tdb.DB.ExecContext(ctx,
			`UPDATE kb.agents SET reaction_config = ?::jsonb, config = ?::jsonb WHERE id = ?`,
			`{"objectTypes":["GitHubIssue"],"events":["created","status_changed","updated"],"concurrencyStrategy":"skip"}`,
			`{"sourceBlueprintId":"bp-1"}`, agentID)
		require.NoError(t, err)

		marked, err := backfillDerivedReactionMarkers(ctx, repo, nil)
		require.NoError(t, err)
		require.Zero(t, marked, "an explicit manifest config is authored, not derived")

		_, err = tdb.DB.ExecContext(ctx,
			`UPDATE kb.agent_definitions SET work_config = '{}'::jsonb WHERE id = ?`, defID)
		require.NoError(t, err)
		syncer := &recordingTriggerSyncer{}
		h := &Handler{repo: repo, triggers: syncer}
		h.syncDefinitionWorkTriggers(ctx, loadDefinition(t, ctx, tdb, defID))

		got := &Agent{}
		require.NoError(t, tdb.DB.NewSelect().Model(got).Where("id = ?", agentID).Scan(ctx))
		require.NotNil(t, got.ReactionConfig, "the operator's subscription must survive")
		require.Equal(t, []ReactionEventType{EventTypeCreated, EventTypeStatusChanged, EventTypeUpdated},
			got.ReactionConfig.Events)
		require.False(t, ReactionConfigDerivedFromRules(got))
	})

	t.Run("definition with no rules is never touched", func(t *testing.T) {
		_, agentID := insertWorkRuleDefinition(t, ctx, tdb, projectID, "No rules", `{}`)
		_, err := tdb.DB.ExecContext(ctx,
			`UPDATE kb.agents SET reaction_config = ?::jsonb WHERE id = ?`,
			`{"objectTypes":["GitHubIssue"],"events":["status_changed","created"],"concurrencyStrategy":"skip"}`, agentID)
		require.NoError(t, err)

		marked, err := backfillDerivedReactionMarkers(ctx, repo, nil)
		require.NoError(t, err)
		require.Zero(t, marked)

		got := &Agent{}
		require.NoError(t, tdb.DB.NewSelect().Model(got).Where("id = ?", agentID).Scan(ctx))
		require.False(t, ReactionConfigDerivedFromRules(got))
	})
}
