package agents

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/emergent-company/emergent.memory/internal/migrate"
	"github.com/emergent-company/emergent.memory/internal/testdb"
	"github.com/emergent-company/emergent.memory/migrations"
)

// migration00360Up returns the shipped Up SQL with goose annotations stripped,
// so the test exercises the exact migration rather than a paraphrase.
func migration00360Up(t *testing.T) string {
	t.Helper()
	b, err := migrations.FS.ReadFile("00360_fold_reaction_review_match_into_rule.sql")
	require.NoError(t, err)
	up := strings.SplitN(string(b), "-- +goose Down", 2)[0]
	up = strings.ReplaceAll(up, "-- +goose StatementBegin", "")
	up = strings.ReplaceAll(up, "-- +goose StatementEnd", "")
	up = strings.ReplaceAll(up, "-- +goose Up", "")
	return up
}

type reviewMatchFixture struct {
	definitionID   string
	agentID        string
	workConfig     string
	reactionConfig string
}

// seedAgentOnDefinition inserts one runtime agent bound to an existing
// definition. A definition may have several, and the migration has to cope.
func seedAgentOnDefinition(t *testing.T, ctx context.Context, db *bun.DB, projectID, definitionID, name, reactionConfig string) string {
	t.Helper()
	agentID := uuid.NewString()
	_, err := db.ExecContext(ctx, `
		INSERT INTO kb.agents
			(id, project_id, name, strategy_type, cron_schedule, enabled, trigger_type, agent_definition_id, reaction_config)
		VALUES (?, ?, ?, 'agent-def:'||?, '0 0 * * *', true, 'reaction', ?, ?::jsonb)
	`, agentID, projectID, name, definitionID, definitionID, reactionConfig)
	require.NoError(t, err)
	return agentID
}

func seedReviewMatchFixture(t *testing.T, ctx context.Context, db *bun.DB, projectID, name, workConfig, reactionConfig string) reviewMatchFixture {
	t.Helper()
	defID := insertAgentDefinition(t, db, ctx, projectID, name, "project")
	_, err := db.ExecContext(ctx, `UPDATE kb.agent_definitions SET work_config = ?::jsonb WHERE id = ?`, workConfig, defID)
	require.NoError(t, err)
	agentID := seedAgentOnDefinition(t, ctx, db, projectID, defID, name, reactionConfig)
	return reviewMatchFixture{definitionID: defID, agentID: agentID, workConfig: workConfig, reactionConfig: reactionConfig}
}

func readJSONBColumn(t *testing.T, ctx context.Context, db *bun.DB, table, column, id string) map[string]any {
	t.Helper()
	var raw []byte
	require.NoError(t, db.NewRaw(
		`SELECT COALESCE(`+column+`, '{}'::jsonb) FROM `+table+` WHERE id = ?`, id,
	).Scan(ctx, &raw))
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func objectRules(t *testing.T, workConfig map[string]any) []any {
	t.Helper()
	rules, ok := workConfig["objectRules"].([]any)
	require.True(t, ok, "objectRules missing from %#v", workConfig)
	return rules
}

func ruleAt(t *testing.T, rules []any, index int) map[string]any {
	t.Helper()
	require.Greater(t, len(rules), index)
	rule, ok := rules[index].(map[string]any)
	require.True(t, ok)
	return rule
}

// reviewMatchJSON renders a runtime row's still-present legacy narrowing.
func reviewMatchJSON(t *testing.T, reactionConfig map[string]any) string {
	t.Helper()
	match, ok := reactionConfig["reviewMatch"]
	require.True(t, ok, "reviewMatch missing from %#v", reactionConfig)
	b, err := json.Marshal(match)
	require.NoError(t, err)
	return string(b)
}

// TestMigration00360FoldsLegacyReviewMatchIntoRule pins the migration for
// #2081. A definition with an authored GitHubReviewLane rule (which makes the
// legacy reaction config stop being consulted) and a leftover
// reaction_config.reviewMatch used to select the reviewer for every lane,
// because the rule had no `match`. The migration writes the legacy predicate
// list into that rule and drops the key from the runtime row.
//
// It also pins the boundaries: an authored rule that already carries
// conditions is left alone (and keeps the legacy key), a definition with no
// lane rule is left alone because its legacy config is still read, and a
// second run is a no-op. A definition bound to several agents folds only when
// every agent that still carries the key carries the same predicate list; when
// they disagree the definition and all of its keys are left untouched, because
// folding one agent's narrowing would silently discard another's.
func TestMigration00360FoldsLegacyReviewMatchIntoRule(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	tdb := testdb.SetupTestDBOrFail(t, ctx, "agents_fold_review_match")
	t.Cleanup(tdb.Close)
	db := tdb.DB

	mig := migrate.NewMigrator(db, zap.NewNop())
	// The test database is migrated to head; roll back the data migration so
	// the legacy rows can be seeded before it runs.
	require.NoError(t, mig.DownTo(ctx, 359))

	_, projectID := insertOrgAndProject(t, db, ctx)

	emptyRule := `{"objectRules":[{"objectType":"GitHubReviewLane","triggers":[{"status":"ready"}]}]}`
	reviewMatch := `{"objectTypes":["GitHubReviewLane"],"events":["created","updated"],"reviewer":true,"reviewSubjectType":"GitHubPullRequest","reviewMatch":[{"path":"/labels","operator":"contains","value":"review:ui"}],"concurrencyStrategy":"skip"}`
	securityMatch := `{"objectTypes":["GitHubReviewLane"],"events":["created","updated"],"reviewer":true,"reviewSubjectType":"GitHubPullRequest","reviewMatch":[{"path":"/labels","operator":"contains","value":"review:security"}],"concurrencyStrategy":"skip"}`

	emptyRuleFolded := seedReviewMatchFixture(t, ctx, db, projectID, "ui-reviewer", emptyRule, reviewMatch)

	authoredRule := `{"objectRules":[{"objectType":"GitHubReviewLane","triggers":[{"status":"ready"}],"match":[{"path":"/draft","operator":"equals","value":false}]}]}`
	authoredRuleKept := seedReviewMatchFixture(t, ctx, db, projectID, "draft-reviewer", authoredRule, reviewMatch)

	noLaneRule := `{"objectRules":[{"objectType":"GitHubIssue","triggers":[{"status":"ready"}]}]}`
	noLaneKept := seedReviewMatchFixture(t, ctx, db, projectID, "issue-worker", noLaneRule, reviewMatch)

	noLegacy := seedReviewMatchFixture(t, ctx, db, projectID, "no-legacy", emptyRule, `{"objectTypes":["GitHubReviewLane"],"events":["created"],"concurrencyStrategy":"skip"}`)

	// Two agents on one definition with the same narrowing: deterministic,
	// because both describe the same predicate list.
	sharedNarrowing := seedReviewMatchFixture(t, ctx, db, projectID, "shared-narrowing-a", emptyRule, reviewMatch)
	sharedSecondAgent := seedAgentOnDefinition(t, ctx, db, projectID, sharedNarrowing.definitionID, "shared-narrowing-b", reviewMatch)

	// Two agents on one definition narrowed differently: no single match can
	// represent both, so the migration must leave the definition alone instead
	// of picking a winner by row order.
	conflictingNarrowing := seedReviewMatchFixture(t, ctx, db, projectID, "conflicting-narrowing-a", emptyRule, reviewMatch)
	conflictingSecondAgent := seedAgentOnDefinition(t, ctx, db, projectID, conflictingNarrowing.definitionID, "conflicting-narrowing-b", securityMatch)

	up := migration00360Up(t)
	_, err := db.ExecContext(ctx, up)
	require.NoError(t, err)
	// Rerun: idempotent, no candidate row is left carrying the legacy key.
	_, err = db.ExecContext(ctx, up)
	require.NoError(t, err)

	foldedRules := objectRules(t, readJSONBColumn(t, ctx, db, "kb.agent_definitions", "work_config", emptyRuleFolded.definitionID))
	foldedRule := ruleAt(t, foldedRules, 0)
	matchJSON, err := json.Marshal(foldedRule["match"])
	require.NoError(t, err)
	assert.JSONEq(t, `[{"path":"/labels","operator":"contains","value":"review:ui"}]`, string(matchJSON),
		"the legacy reviewMatch must become the lane rule's own conditions")
	foldedAgent := readJSONBColumn(t, ctx, db, "kb.agents", "reaction_config", emptyRuleFolded.agentID)
	assert.NotContains(t, foldedAgent, "reviewMatch", "the folded legacy key must be dropped")
	reviewer, ok := foldedAgent["reviewer"].(bool)
	require.True(t, ok)
	assert.True(t, reviewer, "the unrelated legacy registration flag is preserved")

	keptRules := objectRules(t, readJSONBColumn(t, ctx, db, "kb.agent_definitions", "work_config", authoredRuleKept.definitionID))
	keptRule := ruleAt(t, keptRules, 0)
	keptMatch, err := json.Marshal(keptRule["match"])
	require.NoError(t, err)
	assert.JSONEq(t, `[{"path":"/draft","operator":"equals","value":false}]`, string(keptMatch),
		"an authored rule's conditions must not be rewritten")
	keptAgent := readJSONBColumn(t, ctx, db, "kb.agents", "reaction_config", authoredRuleKept.agentID)
	assert.Contains(t, keptAgent, "reviewMatch",
		"no fold happened, so the legacy key is left where it was")

	noLaneWork := readJSONBColumn(t, ctx, db, "kb.agent_definitions", "work_config", noLaneKept.definitionID)
	assert.JSONEq(t, noLaneRule, mustJSON(t, noLaneWork))
	noLaneAgent := readJSONBColumn(t, ctx, db, "kb.agents", "reaction_config", noLaneKept.agentID)
	assert.Contains(t, noLaneAgent, "reviewMatch",
		"a definition with no lane rule still reads its legacy config")

	noLegacyAgent := readJSONBColumn(t, ctx, db, "kb.agents", "reaction_config", noLegacy.agentID)
	assert.NotContains(t, noLegacyAgent, "reviewMatch")
	noLegacyWork := readJSONBColumn(t, ctx, db, "kb.agent_definitions", "work_config", noLegacy.definitionID)
	assert.JSONEq(t, noLegacy.workConfig, mustJSON(t, noLegacyWork))

	sharedRules := objectRules(t, readJSONBColumn(t, ctx, db, "kb.agent_definitions", "work_config", sharedNarrowing.definitionID))
	assert.JSONEq(t, `[{"path":"/labels","operator":"contains","value":"review:ui"}]`,
		mustJSON(t, ruleAt(t, sharedRules, 0)["match"]),
		"agents that agree fold deterministically")
	sharedFirst := readJSONBColumn(t, ctx, db, "kb.agents", "reaction_config", sharedNarrowing.agentID)
	assert.NotContains(t, sharedFirst, "reviewMatch")
	sharedSecond := readJSONBColumn(t, ctx, db, "kb.agents", "reaction_config", sharedSecondAgent)
	assert.NotContains(t, sharedSecond, "reviewMatch")

	conflictingWork := readJSONBColumn(t, ctx, db, "kb.agent_definitions", "work_config", conflictingNarrowing.definitionID)
	assert.JSONEq(t, emptyRule, mustJSON(t, conflictingWork),
		"an ambiguous definition's rule must not be rewritten")
	conflictingFirst := readJSONBColumn(t, ctx, db, "kb.agents", "reaction_config", conflictingNarrowing.agentID)
	assert.JSONEq(t, `[{"path":"/labels","operator":"contains","value":"review:ui"}]`, reviewMatchJSON(t, conflictingFirst),
		"the first agent's narrowing is preserved when the fold is ambiguous")
	conflictingSecond := readJSONBColumn(t, ctx, db, "kb.agents", "reaction_config", conflictingSecondAgent)
	assert.JSONEq(t, `[{"path":"/labels","operator":"contains","value":"review:security"}]`, reviewMatchJSON(t, conflictingSecond),
		"the second agent's narrowing is preserved when the fold is ambiguous")
}
