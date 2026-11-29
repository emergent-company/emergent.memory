package agents

import (
	"testing"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

func headWithProps(props map[string]any) *graph.WorkObjectHead {
	return &graph.WorkObjectHead{Type: "GitHubIssue", Properties: props}
}

func TestSkipUnassignedIssue(t *testing.T) {
	if !skipUnassignedIssue("GitHubIssue", "", headWithProps(nil)) {
		t.Fatal("unassigned backfilled issue must stay idle")
	}
	if skipUnassignedIssue("GitHubIssue", "coding", headWithProps(nil)) {
		t.Fatal("assigned auto-start issue must dispatch")
	}
	if skipUnassignedIssue("ResearchRequest", "", headWithProps(nil)) {
		t.Fatal("other object types are not suppressed")
	}
}

// TestSkipUnassignedIssueKeepsSourceDispatchedItems covers issue #1438: a board
// item a source trigger created is ours even when the mirrored GitHub assignee
// was lost, so the reconciler must not treat it as an unassigned backfill.
func TestSkipUnassignedIssueKeepsSourceDispatchedItems(t *testing.T) {
	for _, tc := range []struct {
		name  string
		props map[string]any
	}{
		{"source trigger id", map[string]any{"source_trigger_id": "trigger-1"}},
		{"dispatched by lane", map[string]any{SourceDispatchedByProperty: "coding"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if skipUnassignedIssue("GitHubIssue", "", headWithProps(tc.props)) {
				t.Fatal("an item a source trigger dispatched must not be skipped as an unassigned backfill")
			}
		})
	}
	if !skipUnassignedIssue("GitHubIssue", "", headWithProps(map[string]any{"source_trigger_id": "  "})) {
		t.Fatal("a blank marker is not a dispatch marker")
	}
}

func TestWorkObjectDispatchAssignee(t *testing.T) {
	if got := workObjectDispatchAssignee(headWithProps(nil)); got != "" {
		t.Fatalf("assignee = %q, want empty", got)
	}
	head := &graph.WorkObjectHead{Assignee: ""}
	if got := workObjectDispatchAssignee(head); got != "" {
		t.Fatalf("assignee = %q, want empty", got)
	}
	head.Properties = map[string]any{SourceDispatchedByProperty: "coding"}
	if got := workObjectDispatchAssignee(head); got != "coding" {
		t.Fatalf("assignee = %q, want coding (the dispatched_by lane)", got)
	}
	head.Assignee = "reviewer"
	if got := workObjectDispatchAssignee(head); got != "reviewer" {
		t.Fatalf("assignee = %q, want the explicit assignee to win", got)
	}
}
