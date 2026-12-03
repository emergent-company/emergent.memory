package agents

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// prodReviewReactionConfig is the reaction config the deployed `review`
// definition carries today, authored directly on its runtime agent. Deriving it
// from the definition's rules must reproduce it exactly: one reviewer lane per
// pull request, woken when the lane is created and when a new head updates it.
const prodReviewReactionConfig = `{
  "objectTypes": ["GitHubReviewLane"],
  "events": ["created", "updated"],
  "match": [{"path": "/status", "operator": "equals", "value": "ready"}],
  "reviewer": true,
  "reviewSubjectType": "GitHubPullRequest",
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

// TestDeriveReactionConfigReproducesProdReview pins the behaviour-preserving
// move: the authored review rule derives the exact reaction config the source
// review gate reads from the runtime agent today.
func TestDeriveReactionConfigReproducesProdReview(t *testing.T) {
	def := &AgentDefinition{WorkConfig: AgentWorkConfig{
		ObjectRules: []AgentObjectRule{{
			ObjectType: "GitHubReviewLane",
			Triggers:   []AgentWorkTrigger{{Status: "ready"}},
			Review:     &AgentObjectRuleReview{SubjectType: "GitHubPullRequest"},
		}},
	}}
	got := derivedJSON(t, DeriveReactionConfig(def))
	want := reactionJSON(t, prodReviewReactionConfig)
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
				{ObjectType: "GitHubReviewLane", Triggers: []AgentWorkTrigger{{Status: "ready"}},
					Review: &AgentObjectRuleReview{SubjectType: "GitHubPullRequest"}},
			},
		}}
		rc := DeriveReactionConfig(def)
		if rc == nil {
			t.Fatal("expected a derived config")
		}
		if got, want := rc.ObjectTypes, []string{"GitHubIssue", "GitHubReviewLane"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("object types = %#v, want %#v", got, want)
		}
		if got, want := rc.Events, []ReactionEventType{EventTypeCreated, EventTypeStatusChanged, EventTypeUpdated}; !reflect.DeepEqual(got, want) {
			t.Fatalf("events = %#v, want %#v", got, want)
		}
		if !rc.Reviewer || rc.ReviewSubjectType != "GitHubPullRequest" {
			t.Fatalf("reviewer registration lost: %+v", rc)
		}
	})

	t.Run("a review rule without a trigger derives nothing", func(t *testing.T) {
		def := &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{{
				ObjectType: "GitHubReviewLane",
				Review:     &AgentObjectRuleReview{SubjectType: "GitHubPullRequest"},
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

// TestValidateWorkRulesReview pins the review-block constraints: one reviewer
// per definition (a reaction config carries one reviewer identity), a trigger to
// wake it, a subject type, and only the match operators the gate evaluates.
func TestValidateWorkRulesReview(t *testing.T) {
	valid := func() *AgentDefinition {
		return &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{
				{ObjectType: "GitHubIssue", Triggers: []AgentWorkTrigger{{Status: "ready"}}},
				{ObjectType: "GitHubReviewLane", Triggers: []AgentWorkTrigger{{Status: "ready"}},
					Review: &AgentObjectRuleReview{SubjectType: "GitHubPullRequest"}},
			},
		}}
	}
	if err := ValidateWorkRules(valid(), nil); err != nil {
		t.Fatalf("valid review rule rejected: %v", err)
	}

	badValue := valid()
	badValue.WorkConfig.ObjectRules[1].Review.Match = []ReactionPropertyMatch{{Path: "/draft", Operator: "equals"}}
	if err := ValidateWorkRules(badValue, nil); err == nil {
		t.Fatal("an equals condition with no value must be rejected; it can never match")
	}

	two := valid()
	two.WorkConfig.ObjectRules[0].Review = &AgentObjectRuleReview{SubjectType: "GitHubPullRequest"}
	if err := ValidateWorkRules(two, nil); err == nil {
		t.Fatal("a review rule on a non-lane object type must be rejected")
	}

	wrongType := &AgentDefinition{WorkConfig: AgentWorkConfig{
		ObjectRules: []AgentObjectRule{{
			ObjectType: "Bug",
			Triggers:   []AgentWorkTrigger{{Status: "ready"}},
			Review:     &AgentObjectRuleReview{SubjectType: "GitHubPullRequest"},
		}},
	}}
	err := ValidateWorkRules(wrongType, nil)
	if err == nil || !strings.Contains(err.Error(), ReviewLaneObjectType) {
		t.Fatalf("review rule on %q rejected with %v, want a %s lane-type error", "Bug", err, ReviewLaneObjectType)
	}

	noTrigger := valid()
	noTrigger.WorkConfig.ObjectRules[1].Triggers = nil
	if err := ValidateWorkRules(noTrigger, nil); err == nil {
		t.Fatal("a review rule with no trigger must be rejected")
	}

	noSubject := valid()
	noSubject.WorkConfig.ObjectRules[1].Review = &AgentObjectRuleReview{}
	if err := ValidateWorkRules(noSubject, nil); err == nil {
		t.Fatal("a review rule with no subject type must be rejected")
	}

	badOp := valid()
	badOp.WorkConfig.ObjectRules[1].Review.Match = []ReactionPropertyMatch{{Path: "/labels", Operator: "matches", Value: "bug"}}
	if err := ValidateWorkRules(badOp, nil); err == nil {
		t.Fatal("an unsupported review match operator must be rejected")
	}

	withMatch := valid()
	withMatch.WorkConfig.ObjectRules[1].Review.Match = []ReactionPropertyMatch{
		{Path: "/draft", Operator: "equals", Value: "false"},
		{Path: "/callers", Operator: "exists"},
	}
	if err := ValidateWorkRules(withMatch, nil); err != nil {
		t.Fatalf("valid review match rejected: %v", err)
	}
}

// TestValidateWorkPickupForDefinitionDerivesRules guards the store path: a rules
// definition with no explicit reaction config is validated against the config
// its rules imply, so a reviewer registration cannot persist in a shape the
// pickup path would refuse.
func TestValidateWorkPickupForDefinitionDerivesRules(t *testing.T) {
	def := &AgentDefinition{WorkConfig: AgentWorkConfig{
		ObjectRules: []AgentObjectRule{{
			ObjectType: "GitHubReviewLane",
			Triggers:   []AgentWorkTrigger{{Status: "ready"}},
			Review:     &AgentObjectRuleReview{SubjectType: "GitHubPullRequest"},
		}},
	}}
	if err := ValidateWorkPickupForDefinition(def, nil); err != nil {
		t.Fatalf("rules definition with no explicit config rejected: %v", err)
	}
}
