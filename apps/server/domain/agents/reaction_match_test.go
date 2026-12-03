package agents

import (
	"testing"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

func TestReactionMatchesProperties(t *testing.T) {
	props := map[string]any{
		"labels":   []any{"bug", "review:ui"},
		"head_sha": "abc",
		"draft":    false,
		"nested":   map[string]any{"kind": "pull_request"},
	}
	tests := []struct {
		name  string
		match []ReactionPropertyMatch
		ok    bool
	}{
		{"empty", nil, true},
		{"contains label", []ReactionPropertyMatch{{Path: "/labels", Operator: "contains", Value: "review:ui"}}, true},
		{"missing label", []ReactionPropertyMatch{{Path: "/labels", Operator: "contains", Value: "review:security"}}, false},
		{"equals string", []ReactionPropertyMatch{{Path: "/head_sha", Operator: "equals", Value: "abc"}}, true},
		{"equals false", []ReactionPropertyMatch{{Path: "/draft", Operator: "equals", Value: false}}, true},
		{"exists", []ReactionPropertyMatch{{Path: "/nested/kind", Operator: "exists"}}, true},
		{"missing exists", []ReactionPropertyMatch{{Path: "/nested/missing", Operator: "exists"}}, false},
		{"all predicates", []ReactionPropertyMatch{
			{Path: "/labels", Operator: "contains", Value: "review:ui"},
			{Path: "/head_sha", Operator: "equals", Value: "abc"},
		}, true},
		{"one fails", []ReactionPropertyMatch{
			{Path: "/labels", Operator: "contains", Value: "review:ui"},
			{Path: "/head_sha", Operator: "equals", Value: "other"},
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rc := &ReactionConfig{Match: tc.match}
			if got := ReactionMatchesProperties(rc, props); got != tc.ok {
				t.Fatalf("match = %v, want %v", got, tc.ok)
			}
		})
	}
}

// TestReactionPropertiesIncludesHeadColumns pins the fix for the pickup
// regression in #1898: the derived pickup rule matches `/status`, but a board
// item created through the API carries its status in the graph-object column, not
// in `properties`, so the predicate has to see the column.
func TestReactionPropertiesIncludesHeadColumns(t *testing.T) {
	head := &graph.WorkObjectHead{
		Type:       "GitHubIssue",
		Key:        "GH-1",
		Status:     "ready",
		Assignee:   "alice",
		Properties: map[string]any{"labels": []any{"bug"}},
	}
	props := reactionProperties(head)
	for _, tc := range []struct {
		path string
		want any
	}{
		{"/status", "ready"},
		{"/type", "GitHubIssue"},
		{"/key", "GH-1"},
		{"/assignee", "alice"},
	} {
		rc := &ReactionConfig{Match: []ReactionPropertyMatch{{Path: tc.path, Operator: "equals", Value: tc.want}}}
		if !ReactionMatchesProperties(rc, props) {
			t.Errorf("%s does not match the HEAD column %v (props = %#v)", tc.path, tc.want, props)
		}
	}

	t.Run("a nested property wins over the column", func(t *testing.T) {
		h := &graph.WorkObjectHead{Status: "ready", Properties: map[string]any{"status": "blocked"}}
		rc := &ReactionConfig{Match: []ReactionPropertyMatch{{Path: "/status", Operator: "equals", Value: "blocked"}}}
		if !ReactionMatchesProperties(rc, reactionProperties(h)) {
			t.Fatal("the authored property value must win over the column")
		}
	})

	t.Run("nil head yields no input", func(t *testing.T) {
		if got := reactionProperties(nil); got != nil {
			t.Fatalf("props = %#v, want nil", got)
		}
	})
}

// TestDerivedPickupMatchesTopLevelStatus is the regression test for the e2e
// failure that blocked the promotion: a definition whose single pickup status
// derives `status == "ready"` must still wake for an object created with the
// top-level `status` field and no `properties.status`.
func TestDerivedPickupMatchesTopLevelStatus(t *testing.T) {
	rc := DeriveReactionConfig(&AgentDefinition{WorkConfig: AgentWorkConfig{
		ObjectRules: []AgentObjectRule{{
			ObjectType: "GitHubIssue",
			Triggers:   []AgentWorkTrigger{{Status: "ready"}},
		}},
	}})
	if rc == nil || len(rc.Match) == 0 {
		t.Fatalf("expected a derived status match, got %+v", rc)
	}
	// This is what graph.Create leaves behind for `POST /api/graph/objects`
	// with a top-level status field: the column is set, properties is not.
	head := &graph.WorkObjectHead{Type: "GitHubIssue", Status: "ready", Properties: map[string]any{}}
	if !reactionMatchesHead(rc, head) {
		t.Fatal("a pickup rule cannot see a top-level status: queued pickup is dead for API-created items")
	}
	if reactionMatchesHead(rc, &graph.WorkObjectHead{Status: "blocked"}) {
		t.Fatal("a non-matching status must not wake the pickup")
	}
}
