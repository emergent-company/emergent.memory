package sources

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestReviewGateSelectsReviewersThroughRules pins the gate half of
// review-as-an-ordinary-rule: a reviewer is an agent whose rule names the review
// lane object type and whose conditions accept the lane the gate would mint. The
// rule is evaluated against the lane's own properties (the lane is offered in
// `ready`, or `draft` for a draft head), so a condition on `draft` decides
// whether that reviewer is required, and a ruleless agent still falls back to a
// legacy reviewer registration.
func TestReviewGateSelectsReviewersThroughRules(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "review_gate_rules")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))
	agentsRepo := agents.NewRepository(db.DB)

	orgID, projectID := uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "gate-rules-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "gate-rules-project")
	require.NoError(t, err)

	// insertAgent binds an enabled reaction agent to a definition carrying
	// rulesJSON, and returns the runtime agent id.
	insertAgent := func(name, rulesJSON string) string {
		t.Helper()
		defID := uuid.NewString()
		_, err := db.DB.ExecContext(ctx,
			`INSERT INTO kb.agent_definitions (id, project_id, name, visibility, work_config)
			 VALUES (?, ?, ?, 'project', ?::jsonb)`,
			defID, projectID, name, rulesJSON)
		require.NoError(t, err)
		agentID := uuid.NewString()
		_, err = db.DB.ExecContext(ctx,
			`INSERT INTO kb.agents (id, project_id, name, strategy_type, cron_schedule, enabled, trigger_type, agent_definition_id)
			 VALUES (?, ?, ?, ?, '0 0 * * *', true, 'reaction', ?)`,
			agentID, projectID, name, "agent-def:"+defID, defID)
		require.NoError(t, err)
		return agentID
	}

	defaultReviewer := insertAgent("default-reviewer", `{"objectRules":[{"objectType":"GitHubReviewLane","triggers":[{"status":"ready"}]}]}`)
	uiReviewer := insertAgent("ui-reviewer", `{"objectRules":[{"objectType":"GitHubReviewLane","triggers":[{"status":"ready"}],"match":[{"path":"/labels","operator":"contains","value":"review:ui"},{"path":"/draft","operator":"equals","value":false}]}]}`)
	otherType := insertAgent("issue-worker", `{"objectRules":[{"objectType":"GitHubIssue","triggers":[{"status":"ready"}],"match":[{"path":"/labels","operator":"contains","value":"review:ui"}]}]}`)

	// Legacy reviewer: no rules at all, so its stored reaction config is the
	// authority — the fallback path for a definition authored before the move.
	legacy := insertAgent("legacy-reviewer", `{}`)
	_, err = db.DB.ExecContext(ctx,
		`UPDATE kb.agents SET reaction_config = ?::jsonb WHERE id = ?`,
		`{"objectTypes":["GitHubReviewLane"],"events":["created","updated"],"reviewer":true,"reviewSubjectType":"GitHubPullRequest","concurrencyStrategy":"skip"}`,
		legacy)
	require.NoError(t, err)

	svc := NewReviewGateService(repo, agentsRepo, slog.New(slog.NewTextHandler(io.Discard, nil)))
	prProps := func(draft bool) map[string]any {
		return map[string]any{
			"author": "octocat", "author_type": "User", "draft": draft,
			"labels": []any{"review:ui"}, "status": "open",
		}
	}
	reviewers := func(gate *ReviewGate) []string {
		out := make([]string, 0, len(gate.RequiredReviewers))
		for _, r := range gate.RequiredReviewers {
			out = append(out, r.AgentID)
		}
		return out
	}

	gate, err := svc.Ensure(ctx, projectID, "GitHubPullRequest", "owner/repo#7", strings.Repeat("a", 40), prProps(false))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{defaultReviewer, uiReviewer, legacy}, reviewers(gate),
		"a rule, a conditional rule and a legacy registration are all required reviewers")
	require.NotContains(t, reviewers(gate), otherType, "a rule for another object type does not review a lane")

	// A draft head parks the lane, so a rule conditioned on a non-draft head does
	// not select; the unconditional rules still do, because the lane is
	// bookkept (its status is `draft`).
	draftGate, err := svc.Ensure(ctx, projectID, "GitHubPullRequest", "owner/repo#7", strings.Repeat("b", 40), prProps(true))
	require.NoError(t, err)
	draftReviewers := reviewers(draftGate)
	require.Contains(t, draftReviewers, defaultReviewer)
	require.Contains(t, draftReviewers, legacy)
	require.NotContains(t, draftReviewers, uiReviewer,
		"the reviewer's condition is evaluated against the lane it would take")
}

// TestReviewGateReporterConditionHoldsOnTheMintedLane pins the regression the
// review found: selection copied the pull request bag while the lane records the
// author as reporter, so a rule on the author selected a reviewer the lane then
// rejected. Both now go through one projection.
func TestReviewGateReporterConditionHoldsOnTheMintedLane(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	ctx := context.Background()
	db := testdb.SetupTestDBOrFail(t, ctx, "review_gate_reporter")
	defer db.Close()
	repo := NewRepository(db.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))
	agentsRepo := agents.NewRepository(db.DB)

	orgID, projectID := uuid.New(), uuid.New()
	_, err := db.DB.ExecContext(ctx, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "gate-reporter-org")
	require.NoError(t, err)
	_, err = db.DB.ExecContext(ctx, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "gate-reporter-project")
	require.NoError(t, err)

	defID := uuid.NewString()
	_, err = db.DB.ExecContext(ctx,
		`INSERT INTO kb.agent_definitions (id, project_id, name, visibility, work_config)
		 VALUES (?, ?, 'reporter-reviewer', 'project', ?::jsonb)`,
		defID, projectID,
		`{"objectRules":[{"objectType":"GitHubReviewLane","triggers":[{"status":"ready"}],"match":[{"path":"/reporter","operator":"equals","value":"octocat"}]}]}`)
	require.NoError(t, err)
	agentID := uuid.NewString()
	_, err = db.DB.ExecContext(ctx,
		`INSERT INTO kb.agents (id, project_id, name, strategy_type, cron_schedule, enabled, trigger_type, agent_definition_id)
		 VALUES (?, ?, 'reporter-reviewer', ?, '0 0 * * *', true, 'reaction', ?)`,
		agentID, projectID, "agent-def:"+defID, defID)
	require.NoError(t, err)

	svc := NewReviewGateService(repo, agentsRepo, slog.New(slog.NewTextHandler(io.Discard, nil)))
	subject := "acme/repo#11"
	head := strings.Repeat("c", 40)
	prProps := map[string]any{
		"repo": "acme/repo", "pr_number": 11, "title": "Fix the widget",
		"head_sha": head, "base_sha": "basesha", "state": "open",
		"labels": []any{}, "status": "open",
		"author": "octocat", "author_type": "User", "draft": false,
	}
	gate, err := svc.Ensure(ctx, projectID, "GitHubPullRequest", subject, head, prProps)
	require.NoError(t, err)
	require.Len(t, gate.RequiredReviewers, 1)
	require.Equal(t, agentID, gate.RequiredReviewers[0].AgentID,
		"a rule on the pull request author selects the reviewer")

	// The dispatcher mints the lane for the same subject; the rule that selected
	// the reviewer must still hold against the lane's own properties.
	src := &Source{ID: uuid.New(), ProjectID: projectID}
	p := &githubapp.WebhookPayload{Repository: githubapp.WebhookRepo{FullName: "acme/repo"}}
	p.PullRequest.Number = 11
	p.PullRequest.Title = "Fix the widget"
	p.PullRequest.Head.SHA = head
	p.PullRequest.User = githubapp.WebhookUser{Login: "octocat", Type: "User"}
	store := &reviewerLaneStore{objects: map[string]*graph.GraphObject{}}
	d := &SourceEventDispatcher{workObjects: store}
	require.NoError(t, d.ensureReviewLanes(ctx, src, p, nil, subject, head, gate))

	lane := store.objects[externalRefKey(githubRef(src.ID, "acme/repo", 11, "reporter-reviewer"))]
	require.NotNil(t, lane)
	require.Equal(t, "octocat", lane.Properties["reporter"])

	rule := agents.AgentObjectRule{Match: []agents.ReactionPropertyMatch{
		{Path: "/reporter", Operator: "equals", Value: "octocat"},
	}}
	require.True(t, rule.MatchesProperties(lane.Properties),
		"the lane the dispatcher mints must satisfy the rule that selected it")

	selected, err := agentsRepo.FindAgentsForObject(ctx, projectID.String(), agents.ReviewLaneObjectType, lane.Properties)
	require.NoError(t, err)
	ids := make([]string, 0, len(selected))
	for _, a := range selected {
		ids = append(ids, a.ID)
	}
	require.Contains(t, ids, agentID)
}
