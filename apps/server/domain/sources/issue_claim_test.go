package sources

import (
	"encoding/json"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/domain/githubapp"
)

func issueStateFromJSON(t *testing.T, raw string) *githubapp.IssueState {
	t.Helper()
	var issue githubapp.IssueState
	if err := json.Unmarshal([]byte(raw), &issue); err != nil {
		t.Fatalf("unmarshal issue: %v", err)
	}
	return &issue
}

func TestIssueClaimConflict(t *testing.T) {
	const (
		thisSource = "11111111-1111-1111-1111-111111111111"
		peerSource = "22222222-2222-2222-2222-222222222222"
	)
	tests := []struct {
		name      string
		labels    string
		assignees string
		ours      bool
		foreign   bool
	}{
		{name: "unclaimed", labels: `[]`, assignees: `[]`},
		{name: "our in-progress claim", labels: `[{"name":"status: in-progress"},{"name":"manager: memory-coding"},{"name":"claimed-by: ` + thisSource + `"}]`, assignees: `[{"login":"mkucharz"}]`, ours: true},
		{name: "our legacy claim without a source label", labels: `[{"name":"status: in-progress"},{"name":"manager: memory-coding"}]`, assignees: `[{"login":"mkucharz"}]`, ours: true},
		{name: "same-lane claim recorded by another source", labels: `[{"name":"status: in-progress"},{"name":"manager: memory-coding"},{"name":"claimed-by: ` + peerSource + `"}]`, assignees: `[{"login":"mkucharz"}]`, foreign: true},
		{name: "peer manager", labels: `[{"name":"manager: peer"}]`, assignees: `[]`, foreign: true},
		{name: "peer in-progress", labels: `[{"name":"status: in-progress"},{"name":"manager: peer"}]`, assignees: `[]`, foreign: true},
		{name: "legacy in-progress", labels: `[{"name":"status: in-progress"}]`, assignees: `[]`, foreign: true},
		{name: "blocked", labels: `[{"name":"status: blocked"},{"name":"manager: memory-coding"}]`, assignees: `[{"login":"mkucharz"}]`, foreign: true},
		{name: "foreign assignee", labels: `[]`, assignees: `[{"login":"someone-else"}]`, foreign: true},
		{name: "responsible assignee only", labels: `[]`, assignees: `[{"login":"mkucharz"}]`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			issue := issueStateFromJSON(t, `{"labels":`+tc.labels+`,"assignees":`+tc.assignees+`}`)
			ours, foreign := issueClaimConflict(issue, "mkucharz", thisSource)
			if ours != tc.ours || foreign != tc.foreign {
				t.Fatalf("ours=%v foreign=%v, want ours=%v foreign=%v", ours, foreign, tc.ours, tc.foreign)
			}
		})
	}
}

// TestGitHubIssueStartAllowed pins the ingest start gate: a delivery may only
// start work on a lane the bound agent's work rule picks up. A new issue lands
// in the pack's initial `backlog` lane, and the shipped `coding` rule triggers on
// `ready`, so ingest starts nothing until a human moves the item. A rule that
// names `backlog` is the explicit opt-in to the old auto-start-on-ingest
// behaviour, and a definition that cannot be read must fail closed: the method's
// own nil default is "allowed", so the guard is what keeps a missing definition
// from starting work.
func TestGitHubIssueStartAllowed(t *testing.T) {
	rule := func(objectType string, statuses ...string) agents.AgentObjectRule {
		r := agents.AgentObjectRule{ObjectType: objectType}
		for _, s := range statuses {
			r.Triggers = append(r.Triggers, agents.AgentWorkTrigger{Status: s})
		}
		return r
	}
	def := func(rules ...agents.AgentObjectRule) *agents.AgentDefinition {
		return &agents.AgentDefinition{WorkConfig: agents.AgentWorkConfig{ObjectRules: rules}}
	}
	tests := []struct {
		name  string
		def   *agents.AgentDefinition
		lane  string
		props map[string]any
		want  bool
	}{
		{name: "no definition starts nothing", def: nil, lane: GitHubIssueInitialStatus},
		{name: "no definition starts nothing in ready", def: nil, lane: GitHubIssueReadyStatus},
		{name: "shipped rule waits in backlog", def: def(rule("GitHubIssue", "ready")), lane: GitHubIssueInitialStatus},
		{name: "shipped rule starts a ready item", def: def(rule("GitHubIssue", "ready")), lane: GitHubIssueReadyStatus, want: true},
		{name: "shipped rule starts nothing in progress", def: def(rule("GitHubIssue", "ready")), lane: "in_progress"},
		{name: "backlog rule auto-starts on ingest", def: def(rule("GitHubIssue", "backlog")), lane: GitHubIssueInitialStatus, want: true},
		{name: "backlog rule does not start ready", def: def(rule("GitHubIssue", "backlog")), lane: GitHubIssueReadyStatus},
		{name: "backlog and ready rule starts both", def: def(rule("GitHubIssue", "backlog", "ready")), lane: GitHubIssueInitialStatus, want: true},
		// A rule for another type says nothing about issues: the per-type rule
		// replaces the agent-level default rather than adding to it.
		{name: "other type only does not start issues", def: def(rule("GitHubReviewLane", "ready")), lane: GitHubIssueInitialStatus},
		{name: "other type only does not start issues in ready", def: def(rule("GitHubReviewLane", "ready")), lane: GitHubIssueReadyStatus},
		{name: "rule without triggers starts nothing", def: def(rule("GitHubIssue")), lane: GitHubIssueReadyStatus},
		// The rule's conditions are part of the start decision: an issue that
		// fails them is not claimed or routed at ingest, because the reconciler
		// would skip it and leave a claimed-but-never-run board card.
		{
			name: "condition that matches starts the item",
			def: def(agents.AgentObjectRule{
				ObjectType: "GitHubIssue",
				Triggers:   []agents.AgentWorkTrigger{{Status: "ready"}},
				Match:      []agents.ReactionPropertyMatch{{Path: "repo", Operator: "equals", Value: "acme/widgets"}},
			}),
			lane:  GitHubIssueReadyStatus,
			props: map[string]any{"repo": "acme/widgets"},
			want:  true,
		},
		{
			name: "condition that rejects does not start the item",
			def: def(agents.AgentObjectRule{
				ObjectType: "GitHubIssue",
				Triggers:   []agents.AgentWorkTrigger{{Status: "ready"}},
				Match:      []agents.ReactionPropertyMatch{{Path: "repo", Operator: "equals", Value: "acme/widgets"}},
			}),
			lane:  GitHubIssueReadyStatus,
			props: map[string]any{"repo": "other/project"},
		},
		// Legacy definitions keep the agent-level triggerStatuses behaviour, which
		// defaults to the ready lane — unchanged for a project with no per-type
		// rules.
		{name: "legacy definition defaults to ready", def: &agents.AgentDefinition{}, lane: GitHubIssueReadyStatus, want: true},
		{name: "legacy definition does not start backlog", def: &agents.AgentDefinition{}, lane: GitHubIssueInitialStatus},
		{name: "legacy definition respects triggerStatuses", def: &agents.AgentDefinition{WorkConfig: agents.AgentWorkConfig{TriggerStatuses: []string{"backlog"}}}, lane: GitHubIssueInitialStatus, want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := githubIssueStartAllowed(tc.def, tc.lane, tc.props); got != tc.want {
				t.Fatalf("githubIssueStartAllowed(lane=%q) = %v, want %v", tc.lane, got, tc.want)
			}
		})
	}
}

func TestSourceAssigneeLogin(t *testing.T) {
	if got := sourceAssigneeLogin(&Source{Config: map[string]any{"assignee_login": " mkucharz "}}); got != "mkucharz" {
		t.Fatalf("assignee = %q", got)
	}
	if got := sourceAssigneeLogin(&Source{Config: map[string]any{}}); got != "" {
		t.Fatalf("empty assignee = %q", got)
	}
}

// TestIssueClaimLaneMatchesAgentsDomain guards the one value both dispatch paths
// must agree on: the manager label the platform writes when it claims an issue.
// The issue-trigger path (this package) and the board path (agents) each carry
// it, and a divergence would make one path dispatch work the other refuses.
func TestIssueClaimLaneMatchesAgentsDomain(t *testing.T) {
	if want := "manager: " + agents.IssueClaimLane; issueClaimManagerLabel != want {
		t.Fatalf("issueClaimManagerLabel = %q, want %q (agents.IssueClaimLane)", issueClaimManagerLabel, want)
	}
}
