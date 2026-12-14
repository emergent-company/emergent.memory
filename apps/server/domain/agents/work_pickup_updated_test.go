package agents

import "testing"

// TestMatchWorkPickupUpdatedIsReviewOnly pins the `updated` signal: it exists so
// a new pull-request head wakes the reviewer without a status change, and it must
// not become a general content-edit trigger for every other type the definition
// works. A lane parked out of the rule's pickup status (a draft head, #1822) must
// stay parked.
func TestMatchWorkPickupUpdatedIsReviewOnly(t *testing.T) {
	def := &AgentDefinition{WorkConfig: AgentWorkConfig{
		ObjectRules: []AgentObjectRule{
			{ObjectType: "GitHubIssue", Triggers: []AgentWorkTrigger{{Status: "ready"}}},
			{ObjectType: ReviewLaneObjectType, Triggers: []AgentWorkTrigger{{Status: "ready", Prompt: "review it"}}},
		},
	}}

	t.Run("issue content edit does not wake", func(t *testing.T) {
		if tr, ok := matchWorkPickup(EventTypeUpdated, nil, def, "GitHubIssue", map[string]any{
			"status": "ready", "properties": []any{"/title"},
		}); ok {
			t.Fatalf("updated issue woke a run with %#v", tr)
		}
	})

	t.Run("ready lane head change wakes with the rule prompt", func(t *testing.T) {
		tr, ok := matchWorkPickup(EventTypeUpdated, nil, def, ReviewLaneObjectType, map[string]any{
			"status": "ready", "properties": []any{"/head_sha"},
		})
		if !ok || tr == nil {
			t.Fatal("updated ready lane must wake the reviewer")
		}
		if tr.Prompt != "review it" {
			t.Fatalf("prompt = %q", tr.Prompt)
		}
	})

	t.Run("draft lane stays parked", func(t *testing.T) {
		if tr, ok := matchWorkPickup(EventTypeUpdated, nil, def, ReviewLaneObjectType, map[string]any{
			"status": "draft", "properties": []any{"/head_sha"},
		}); ok {
			t.Fatalf("updated draft lane woke a run with %#v", tr)
		}
	})

	t.Run("created lane still wakes", func(t *testing.T) {
		if _, ok := matchWorkPickup(EventTypeCreated, nil, def, ReviewLaneObjectType, map[string]any{"status": "ready"}); !ok {
			t.Fatal("created ready lane must wake the reviewer")
		}
	})

	t.Run("status change on the issue still wakes", func(t *testing.T) {
		if _, ok := matchWorkPickup(EventTypeStatusChanged, nil, def, "GitHubIssue", map[string]any{"status": "ready"}); !ok {
			t.Fatal("issue moving to ready must wake")
		}
	})

	t.Run("definition with no review rule ignores updated", func(t *testing.T) {
		issueOnly := &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{{ObjectType: "GitHubIssue", Triggers: []AgentWorkTrigger{{Status: "ready"}}}},
		}}
		if tr, ok := matchWorkPickup(EventTypeUpdated, nil, issueOnly, "GitHubIssue", map[string]any{
			"status": "ready", "properties": []any{"/body"},
		}); ok {
			t.Fatalf("updated woke a rules definition with no review rule: %#v", tr)
		}
	})

	t.Run("property-conditioned issue rule wakes on its fact change, not a content edit", func(t *testing.T) {
		ciRule := &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{{
				ObjectType: "GitHubIssue",
				Triggers:   []AgentWorkTrigger{{Status: "review", Prompt: "fix ci"}},
				Match:      []ReactionPropertyMatch{{Path: "/checks_state", Operator: "equals", Value: "failure"}},
			}},
		}}
		tr, ok := matchWorkPickup(EventTypeUpdated, nil, ciRule, "GitHubIssue", map[string]any{
			"status": "review", "properties": []any{"/checks_state"},
		})
		if !ok || tr == nil || tr.Prompt != "fix ci" {
			t.Fatalf("checks_state update = %#v, %v; want the rule trigger", tr, ok)
		}
		if tr, ok := matchWorkPickup(EventTypeUpdated, nil, ciRule, "GitHubIssue", map[string]any{
			"status": "review", "properties": []any{"/title"},
		}); ok {
			t.Fatalf("unrelated property edit woke the rule with %#v", tr)
		}
		if tr, ok := matchWorkPickup(EventTypeUpdated, nil, ciRule, "GitHubIssue", map[string]any{
			"status": "ready", "properties": []any{"/checks_state"},
		}); ok {
			t.Fatalf("update outside the rule's pickup status woke it with %#v", tr)
		}
	})

	// Several pickup statuses leave the config-wide status Match empty (the
	// predicates are AND-only), so the per-rule status check in the `updated`
	// branch is the only thing keeping a parked lane parked.
	t.Run("multi-status review rule wakes only its own statuses", func(t *testing.T) {
		multi := &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{{
				ObjectType: ReviewLaneObjectType,
				Triggers:   []AgentWorkTrigger{{Status: "ready", Prompt: "review"}, {Status: "revision", Prompt: "re-review"}},
			}},
		}}
		if rc := DeriveReactionConfig(multi); len(rc.Match) != 0 {
			t.Fatalf("two statuses must leave the config match empty, got %#v", rc.Match)
		}
		for _, status := range []string{"ready", "revision"} {
			tr, ok := matchWorkPickup(EventTypeUpdated, nil, multi, ReviewLaneObjectType, map[string]any{"status": status})
			if !ok || tr == nil || tr.Status != status {
				t.Fatalf("updated lane at %q = %#v, %v; want that status's trigger", status, tr, ok)
			}
		}
		if tr, ok := matchWorkPickup(EventTypeUpdated, nil, multi, ReviewLaneObjectType, map[string]any{"status": "draft"}); ok {
			t.Fatalf("updated lane outside the rule's statuses woke a run with %#v", tr)
		}
	})
}
