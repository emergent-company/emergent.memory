package agents

import (
	"context"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

func headWithProps(props map[string]any) *graph.WorkObjectHead {
	return &graph.WorkObjectHead{Type: "GitHubIssue", Properties: props}
}

// triggerRowResolver is the fake authority for kb.source_triggers: only the
// trigger ids it lists are real server-owned rows, and each is bound to the
// given lane.
func triggerRowResolver(agentName string, triggerIDs ...string) fakeWorkInvocationResolver {
	rows := make(map[string]*SourceTriggerRow, len(triggerIDs))
	for _, id := range triggerIDs {
		rows[id] = &SourceTriggerRow{TriggerID: id, SourceID: "source-1", AgentName: agentName}
	}
	return fakeWorkInvocationResolver{rows: rows}
}

func TestSkipUnassignedIssue(t *testing.T) {
	resolver := triggerRowResolver("coding")
	if !skipUnassignedIssue(context.Background(), resolver, "project-1", "GitHubIssue", "", headWithProps(nil)) {
		t.Fatal("unassigned backfilled issue must stay idle")
	}
	if skipUnassignedIssue(context.Background(), resolver, "project-1", "GitHubIssue", "coding", headWithProps(nil)) {
		t.Fatal("assigned auto-start issue must dispatch")
	}
	if skipUnassignedIssue(context.Background(), resolver, "project-1", "ResearchRequest", "", headWithProps(nil)) {
		t.Fatal("other object types are not suppressed")
	}
}

// TestSkipUnassignedIssueKeepsSourceDispatchedItems covers issue #1438: a board
// item a source trigger created is ours even when the mirrored GitHub assignee
// was lost, so the reconciler must not treat it as an unassigned backfill. The
// proof is the server-owned trigger row the writable property points at.
func TestSkipUnassignedIssueKeepsSourceDispatchedItems(t *testing.T) {
	head := headWithProps(map[string]any{"source_trigger_id": "trigger-1"})
	if skipUnassignedIssue(context.Background(), triggerRowResolver("coding", "trigger-1"), "project-1", "GitHubIssue", "", head) {
		t.Fatal("an item a source trigger dispatched must not be skipped as an unassigned backfill")
	}
	if !skipUnassignedIssue(context.Background(), triggerRowResolver("coding", "trigger-2"), "project-1", "GitHubIssue", "", head) {
		t.Fatal("a property-only trigger id with no backing row must stay idle")
	}
	if !skipUnassignedIssue(context.Background(), triggerRowResolver("coding"), "project-1", "GitHubIssue", "", headWithProps(map[string]any{"source_trigger_id": "  "})) {
		t.Fatal("a blank marker is not a dispatch marker")
	}
	// A resolver that errors proves nothing: fail closed and wait for a human.
	if !skipUnassignedIssue(context.Background(), fakeWorkInvocationResolver{err: context.Canceled}, "project-1", "GitHubIssue", "", head) {
		t.Fatal("an unproven trigger id must not dispatch")
	}
	if !skipUnassignedIssue(context.Background(), nil, "project-1", "GitHubIssue", "", head) {
		t.Fatal("without a resolver no property can prove a dispatch")
	}
}

// TestPropertyOnlyMarkerDoesNotDispatch pins the trust boundary: the
// `source_trigger_id` and `dispatched_by` properties are writable by project
// users, so a writer who sets them without a real kb.source_triggers row must
// not make an unassigned backfilled issue dispatch (review on #1438).
func TestPropertyOnlyMarkerDoesNotDispatch(t *testing.T) {
	for _, tc := range []struct {
		name  string
		props map[string]any
	}{
		{"trigger id only", map[string]any{"source_trigger_id": "forged-trigger"}},
		{"lane only", map[string]any{SourceDispatchedByProperty: "coding"}},
		{"both markers", map[string]any{"source_trigger_id": "forged-trigger", SourceDispatchedByProperty: "coding"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			head := headWithProps(tc.props)
			if !skipUnassignedIssue(ctx, triggerRowResolver("coding"), "project-1", "GitHubIssue", "", head) {
				t.Fatal("a property-only dispatch marker must not bypass the unassigned backfill skip")
			}
			if got := workObjectDispatchAssignee(ctx, triggerRowResolver("coding"), "project-1", head); got != "" {
				t.Fatalf("lane = %q, want empty: a forged marker must not route a dispatch", got)
			}
			if unrouteableSourceDispatch(ctx, triggerRowResolver("coding"), "project-1", head) {
				t.Fatal("an unproven marker is a backfill, not a source dispatch")
			}
		})
	}
}

func TestUnrouteableSourceDispatch(t *testing.T) {
	ctx := context.Background()
	resolver := triggerRowResolver("coding", "trigger-1")
	noLane := headWithProps(map[string]any{"source_trigger_id": "trigger-1"})
	if !unrouteableSourceDispatch(ctx, triggerRowResolver("", "trigger-1"), "project-1", noLane) {
		t.Fatal("a source-dispatched item with no lane must be skipped, not fanned out to every listener")
	}
	withLane := headWithProps(map[string]any{"source_trigger_id": "trigger-1", SourceDispatchedByProperty: "coding"})
	if unrouteableSourceDispatch(ctx, resolver, "project-1", withLane) {
		t.Fatal("an item whose trigger row resolves to a lane is routable")
	}
	noAgent := headWithProps(map[string]any{"source_trigger_id": "trigger-1", SourceDispatchedByProperty: "coding"})
	if !unrouteableSourceDispatch(ctx, triggerRowResolver("", "trigger-1"), "project-1", noAgent) {
		t.Fatal("an unbound trigger row leaves no lane: the item must be skipped, not fanned out")
	}
}

func TestWorkObjectDispatchAssignee(t *testing.T) {
	ctx := context.Background()
	resolver := triggerRowResolver("coding", "trigger-1")
	if got := workObjectDispatchAssignee(ctx, resolver, "project-1", headWithProps(nil)); got != "" {
		t.Fatalf("assignee = %q, want empty", got)
	}
	head := &graph.WorkObjectHead{Assignee: ""}
	if got := workObjectDispatchAssignee(ctx, resolver, "project-1", head); got != "" {
		t.Fatalf("assignee = %q, want empty", got)
	}
	head.Properties = map[string]any{SourceDispatchedByProperty: "coding"}
	if got := workObjectDispatchAssignee(ctx, resolver, "project-1", head); got != "" {
		t.Fatalf("assignee = %q, want empty: dispatched_by needs a backing trigger row", got)
	}
	head.Properties = map[string]any{"source_trigger_id": "trigger-1", SourceDispatchedByProperty: "coding"}
	if got := workObjectDispatchAssignee(ctx, resolver, "project-1", head); got != "coding" {
		t.Fatalf("assignee = %q, want coding (the trigger row's lane)", got)
	}
	// The lane comes from the server-owned trigger row, so a writable
	// dispatched_by cannot redirect the dispatch to another agent.
	head.Properties = map[string]any{"source_trigger_id": "trigger-1", SourceDispatchedByProperty: "attacker"}
	if got := workObjectDispatchAssignee(ctx, resolver, "project-1", head); got != "coding" {
		t.Fatalf("assignee = %q, want coding: dispatched_by must not choose the lane", got)
	}
	head.Assignee = "reviewer"
	if got := workObjectDispatchAssignee(ctx, resolver, "project-1", head); got != "reviewer" {
		t.Fatalf("assignee = %q, want the explicit assignee to win", got)
	}
}
