package agents

import (
	"encoding/json"
	"reflect"
	"testing"
)

// reviewLaneDerivedConfig is the reaction config an ordinary review-lane rule
// derives: one lane per pull request per reviewer, woken when the lane is
// created and when a new head updates it in place. Review is no longer a field
// on the config — the rule's own conditions and its lane object type are the
// whole registration.
const reviewLaneDerivedConfig = `{
  "objectTypes": ["GitHubReviewLane"],
  "events": ["created", "updated"],
  "match": [{"path": "/status", "operator": "equals", "value": "ready"}],
  "concurrencyStrategy": "skip"
}`

// reactionJSON decodes a reaction config into a generic map so equivalence is
// about the JSON shape a client sees, not struct field order.
func reactionJSON(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("decode reaction config: %v", err)
	}
	return out
}

func derivedJSON(t *testing.T, rc *ReactionConfig) map[string]any {
	t.Helper()
	if rc == nil {
		return nil
	}
	raw, err := json.Marshal(rc)
	if err != nil {
		t.Fatalf("encode derived reaction config: %v", err)
	}
	return reactionJSON(t, string(raw))
}

// TestDeriveReactionConfigReviewLaneWakesOnUpdated pins the one signal that is
// still producer-specific: a review lane is updated in place when a new head
// lands, so the rule must subscribe to `updated` as well as `created`/`status_changed`.
func TestDeriveReactionConfigReviewLaneWakesOnUpdated(t *testing.T) {
	def := &AgentDefinition{WorkConfig: AgentWorkConfig{
		ObjectRules: []AgentObjectRule{{
			ObjectType: ReviewLaneObjectType,
			Triggers:   []AgentWorkTrigger{{Status: "ready"}},
		}},
	}}
	got := derivedJSON(t, DeriveReactionConfig(def))
	want := reactionJSON(t, reviewLaneDerivedConfig)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("derived reaction config = %#v, want %#v", got, want)
	}
}

func TestDeriveReactionConfig(t *testing.T) {
	t.Run("issue pickup keeps created + status_changed", func(t *testing.T) {
		def := &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{{
				ObjectType: "GitHubIssue",
				Triggers:   []AgentWorkTrigger{{Status: "ready"}},
			}},
		}}
		got := derivedJSON(t, DeriveReactionConfig(def))
		want := map[string]any{
			"objectTypes":         []any{"GitHubIssue"},
			"events":              []any{"created", "status_changed"},
			"match":               []any{map[string]any{"path": "/status", "operator": "equals", "value": "ready"}},
			"concurrencyStrategy": "skip",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("derived = %#v, want %#v", got, want)
		}
	})

	t.Run("several pickup statuses drop the equality match", func(t *testing.T) {
		def := &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{{
				ObjectType: "Bug",
				Triggers:   []AgentWorkTrigger{{Status: "ready"}, {Status: "revision"}},
			}},
		}}
		rc := DeriveReactionConfig(def)
		if rc == nil {
			t.Fatal("expected a derived config")
		}
		if len(rc.Match) != 0 {
			t.Fatalf("match = %#v, want none: AND-only predicates cannot express a status set", rc.Match)
		}
	})

	t.Run("mixed rules subscribe to updated for the review lane", func(t *testing.T) {
		def := &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{
				{ObjectType: "GitHubIssue", Triggers: []AgentWorkTrigger{{Status: "ready"}}},
				{ObjectType: ReviewLaneObjectType, Triggers: []AgentWorkTrigger{{Status: "ready"}}},
			},
		}}
		rc := DeriveReactionConfig(def)
		if rc == nil {
			t.Fatal("expected a derived config")
		}
		if got, want := rc.ObjectTypes, []string{"GitHubIssue", ReviewLaneObjectType}; !reflect.DeepEqual(got, want) {
			t.Fatalf("object types = %#v, want %#v", got, want)
		}
		if got, want := rc.Events, []ReactionEventType{EventTypeCreated, EventTypeStatusChanged, EventTypeUpdated}; !reflect.DeepEqual(got, want) {
			t.Fatalf("events = %#v, want %#v", got, want)
		}
		if rc.Reviewer || rc.ReviewSubjectType != "" || len(rc.ReviewMatch) != 0 {
			t.Fatalf("review is not a rule concept, but the derived config carries %+v", rc)
		}
	})

	t.Run("property-conditioned rule subscribes to updated", func(t *testing.T) {
		def := &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{{
				ObjectType: "GitHubIssue",
				Triggers:   []AgentWorkTrigger{{Status: "review"}},
				Match:      []ReactionPropertyMatch{{Path: "/checks_state", Operator: "equals", Value: "failure"}},
			}},
		}}
		rc := DeriveReactionConfig(def)
		if rc == nil {
			t.Fatal("expected a derived config")
		}
		if got, want := rc.Events, []ReactionEventType{EventTypeCreated, EventTypeStatusChanged, EventTypeUpdated}; !reflect.DeepEqual(got, want) {
			t.Fatalf("events = %#v, want %#v", got, want)
		}
	})

	t.Run("a lane rule without a trigger derives nothing", func(t *testing.T) {
		def := &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{{
				ObjectType: ReviewLaneObjectType,
			}},
		}}
		if rc := DeriveReactionConfig(def); rc != nil {
			t.Fatalf("derived = %#v, want nil: no pickup trigger wakes anything", rc)
		}
	})

	t.Run("no rules derives nothing", func(t *testing.T) {
		if rc := DeriveReactionConfig(&AgentDefinition{}); rc != nil {
			t.Fatalf("derived = %#v, want nil", rc)
		}
		if rc := DeriveReactionConfig(nil); rc != nil {
			t.Fatalf("derived = %#v, want nil", rc)
		}
	})
}

// TestAgentObjectRuleUnmarshalFoldsLegacyReview is the read alias for a stored
// definition written before review became an ordinary rule: the `review` block's
// conditions are folded into the rule's own Match so selection still works.
func TestAgentObjectRuleUnmarshalFoldsLegacyReview(t *testing.T) {
	const stored = `{
		"objectType": "GitHubReviewLane",
		"triggers": [{"status": "ready"}],
		"match": [{"path": "/status", "operator": "equals", "value": "ready"}],
		"review": {
			"subjectType": "GitHubPullRequest",
			"match": [{"path": "/draft", "operator": "equals", "value": "false"}]
		}
	}`
	var rule AgentObjectRule
	if err := json.Unmarshal([]byte(stored), &rule); err != nil {
		t.Fatalf("unmarshal stored rule: %v", err)
	}
	if rule.ObjectType != ReviewLaneObjectType {
		t.Fatalf("object type = %q, want %q", rule.ObjectType, ReviewLaneObjectType)
	}
	want := []ReactionPropertyMatch{
		{Path: "/status", Operator: "equals", Value: "ready"},
		{Path: "/draft", Operator: "equals", Value: "false"},
	}
	if !reflect.DeepEqual(rule.Match, want) {
		t.Fatalf("folded match = %#v, want %#v", rule.Match, want)
	}
}

// TestSelectsObject pins selection through a rule: the type and a declared
// pickup trigger are required, and the rule's conditions must accept the item.
func TestSelectsObject(t *testing.T) {
	def := &AgentDefinition{WorkConfig: AgentWorkConfig{
		ObjectRules: []AgentObjectRule{{
			ObjectType: ReviewLaneObjectType,
			Triggers:   []AgentWorkTrigger{{Status: "ready"}},
			Match:      []ReactionPropertyMatch{{Path: "/draft", Operator: "equals", Value: "false"}},
		}},
	}}

	cases := []struct {
		name       string
		objectType string
		properties map[string]any
		want       bool
	}{
		{"matching type and condition", ReviewLaneObjectType, map[string]any{"draft": "false"}, true},
		{"condition fails", ReviewLaneObjectType, map[string]any{"draft": "true"}, false},
		{"different type", "GitHubIssue", map[string]any{"draft": "false"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := def.SelectsObject(tc.objectType, tc.properties); got != tc.want {
				t.Fatalf("SelectsObject(%q, %#v) = %v, want %v", tc.objectType, tc.properties, got, tc.want)
			}
		})
	}

	noTrigger := &AgentDefinition{WorkConfig: AgentWorkConfig{
		ObjectRules: []AgentObjectRule{{ObjectType: ReviewLaneObjectType}},
	}}
	if noTrigger.SelectsObject(ReviewLaneObjectType, nil) {
		t.Fatal("a rule with no pickup trigger must select nothing")
	}
}

// TestValidateWorkPickupForDefinitionDerivesRules guards the store path: a rules
// definition with no explicit reaction config is validated against the config
// its rules imply, so a reviewer lane rule cannot persist in a shape the pickup
// path would refuse.
func TestValidateWorkPickupForDefinitionDerivesRules(t *testing.T) {
	def := &AgentDefinition{WorkConfig: AgentWorkConfig{
		ObjectRules: []AgentObjectRule{{
			ObjectType: ReviewLaneObjectType,
			Triggers:   []AgentWorkTrigger{{Status: "ready"}},
		}},
	}}
	if err := ValidateWorkPickupForDefinition(def, nil); err != nil {
		t.Fatalf("rules definition with no explicit config rejected: %v", err)
	}
}
