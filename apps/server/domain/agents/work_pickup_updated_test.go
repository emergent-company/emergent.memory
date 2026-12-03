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
			{ObjectType: ReviewLaneObjectType, Triggers: []AgentWorkTrigger{{Status: "ready", Prompt: "review it"}},
				Review: &AgentObjectRuleReview{SubjectType: "GitHubPullRequest"}},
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
}
