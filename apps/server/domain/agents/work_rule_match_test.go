package agents

import (
	"strings"
	"testing"
)

// TestValidateWorkRulesRuleMatch pins the general condition: a rule may narrow
// its objects with value predicates, and a malformed predicate is refused with
// the type named so the operator can find the row.
func TestValidateWorkRulesRuleMatch(t *testing.T) {
	types := map[string]WorkRuleType{
		"Bug": {AllowedStatuses: []string{"open", "ready", "closed"}},
	}
	def := func(match []ReactionPropertyMatch) *AgentDefinition {
		return &AgentDefinition{WorkConfig: AgentWorkConfig{
			ObjectRules: []AgentObjectRule{{
				ObjectType: "Bug",
				Triggers:   []AgentWorkTrigger{{Status: "ready"}},
				Match:      match,
			}},
		}}
	}

	if err := ValidateWorkRules(def([]ReactionPropertyMatch{
		{Path: "severity", Operator: "equals", Value: "high"},
		{Path: "labels", Operator: "contains", Value: "bug"},
		{Path: "assignee", Operator: "exists"},
	}), types); err != nil {
		t.Fatalf("valid conditions rejected: %v", err)
	}

	for name, match := range map[string][]ReactionPropertyMatch{
		"no path":      {{Operator: "equals", Value: "x"}},
		"bad operator": {{Path: "severity", Operator: "greaterThan", Value: 3}},
		"no value":     {{Path: "severity", Operator: "equals"}},
	} {
		err := ValidateWorkRules(def(match), types)
		if err == nil {
			t.Fatalf("%s: malformed condition accepted", name)
		}
		if !strings.Contains(err.Error(), "Bug") {
			t.Fatalf("%s: error %q does not name the rule's type", name, err)
		}
	}
}

// TestRuleMatchesObject pins the reconciler's narrow filter: a rule's conditions
// are applied on top of the status check, and a definition or rule without
// conditions accepts every object (it is not a selection decision).
func TestRuleMatchesObject(t *testing.T) {
	matched := &AgentDefinition{WorkConfig: AgentWorkConfig{
		ObjectRules: []AgentObjectRule{{
			ObjectType: "Bug",
			Match:      []ReactionPropertyMatch{{Path: "severity", Operator: "equals", Value: "high"}},
		}},
	}}
	if !matched.RuleMatchesObject("Bug", map[string]any{"severity": "high"}) {
		t.Fatal("matching object was rejected")
	}
	if matched.RuleMatchesObject("Bug", map[string]any{"severity": "low"}) {
		t.Fatal("non-matching object was accepted")
	}
	if !matched.RuleMatchesObject("Task", map[string]any{"severity": "low"}) {
		t.Fatal("a type the definition has no rule for must not be filtered")
	}
	if !(&AgentDefinition{}).RuleMatchesObject("Bug", nil) {
		t.Fatal("a definition without rules must not filter")
	}
	var nilDef *AgentDefinition
	if !nilDef.RuleMatchesObject("Bug", nil) {
		t.Fatal("a nil definition must not filter")
	}
}
