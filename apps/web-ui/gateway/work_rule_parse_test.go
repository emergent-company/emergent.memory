package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

func TestParseRuleRowCarriesInvocation(t *testing.T) {
	form := url.Values{
		"ruleCreate":                  {"true"},
		"ruleUpdate":                  {"true"},
		"ruleDelete":                  {"true"},
		"ruleTriggers":                {"ready | do it"},
		"rule-GitHubIssue-invocation": {`{"max_steps":80,"credential":{"kind":"github_app","permissions":{"contents":"write"}}}`},
	}
	req := httptest.NewRequest(http.MethodPost, "/work/settings/rules", strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	rule, err := parseRuleRow(echo.New().NewContext(req, httptest.NewRecorder()), "GitHubIssue")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(rule.Triggers) != 1 || rule.Triggers[0].Invocation == nil {
		t.Fatalf("triggers = %#v", rule.Triggers)
	}
	if rule.Triggers[0].Invocation["max_steps"] != float64(80) {
		t.Fatalf("invocation = %#v", rule.Triggers[0].Invocation)
	}
}

func TestParseRuleRowCarriesClaimActions(t *testing.T) {
	form := url.Values{"ruleClaimActions": {"take, hold, hand_off"}}
	req := httptest.NewRequest(http.MethodPost, "/work/settings/rules", strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	rule, err := parseRuleRow(echo.New().NewContext(req, httptest.NewRecorder()), "GitHubIssue")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(rule.ClaimActions) != 3 || rule.ClaimActions[2] != "hand_off" {
		t.Fatalf("claim actions = %#v", rule.ClaimActions)
	}
	if got := ruleClaimActionsText(rule); got != "take, hold, hand_off" {
		t.Fatalf("rendered claim actions = %q", got)
	}
}

func TestParseRuleRowRejectsBadInvocationJSON(t *testing.T) {
	form := url.Values{"ruleInvocation": {"[not an object"}}
	req := httptest.NewRequest(http.MethodPost, "/work/settings/rules", strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	if _, err := parseRuleRow(echo.New().NewContext(req, httptest.NewRecorder()), "GitHubIssue"); err == nil {
		t.Fatal("invalid invocation JSON accepted")
	}
}

func TestRuleInvocationFieldNameUsesSelectedTypeOnCreate(t *testing.T) {
	if got := ruleInvocationFieldName(AgentObjectRule{}, "GitHubIssue"); got != "rule-GitHubIssue-invocation" {
		t.Fatalf("field = %q", got)
	}
	if got := ruleInvocationFieldName(AgentObjectRule{ObjectType: "GitHubIssue"}, ""); got != "rule-GitHubIssue-invocation" {
		t.Fatalf("field = %q", got)
	}
	if got := ruleInvocationFieldName(AgentObjectRule{}, ""); got != "ruleInvocation" {
		t.Fatalf("fallback = %q", got)
	}
}

// TestParseRuleRowCarriesMatch pins the general condition: a rule's own value
// predicates travel on the rule row, read from the same "property operator
// value" text shape as every other predicate list.
func TestParseRuleRowCarriesMatch(t *testing.T) {
	form := url.Values{
		"ruleTriggers": {"ready"},
		"ruleMatch":    {"severity equals high\nlabels contains bug\nassignee"},
	}
	req := httptest.NewRequest(http.MethodPost, "/work/settings/rules", strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	rule, err := parseRuleRow(echo.New().NewContext(req, httptest.NewRecorder()), "Bug")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []ReactionPropertyMatch{
		{Path: "severity", Operator: "equals", Value: "high"},
		{Path: "labels", Operator: "contains", Value: "bug"},
		{Path: "assignee", Operator: "exists"},
	}
	if len(rule.Match) != len(want) {
		t.Fatalf("match = %#v", rule.Match)
	}
	for i, m := range rule.Match {
		if m.Path != want[i].Path || m.Operator != want[i].Operator || m.Value != want[i].Value {
			t.Fatalf("match[%d] = %#v, want %#v", i, m, want[i])
		}
	}
}

// TestValidateGatewayWorkRulesRuleMatch pins that a malformed general condition
// is refused with the rule's type named, and a valid one is accepted.
func TestValidateGatewayWorkRulesRuleMatch(t *testing.T) {
	compiled := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Bug", AllowedStatuses: []string{"open", "ready", "done"}},
	}}
	def := func(match []ReactionPropertyMatch) *AgentDefinition {
		return &AgentDefinition{WorkConfig: &AgentWorkConfig{ObjectRules: []AgentObjectRule{{
			ObjectType: "Bug",
			Triggers:   []AgentWorkTrigger{{Status: "ready"}},
			Match:      match,
		}}}}
	}
	if err := validateGatewayWorkRules(def([]ReactionPropertyMatch{
		{Path: "severity", Operator: "equals", Value: "high"},
		{Path: "assignee", Operator: "exists"},
	}), compiled); err != nil {
		t.Fatalf("valid conditions rejected: %v", err)
	}
	err := validateGatewayWorkRules(def([]ReactionPropertyMatch{{Operator: "equals", Value: "x"}}), compiled)
	if err == nil || !strings.Contains(err.Error(), "Bug") {
		t.Fatalf("condition without a path = %v, want the rule's type named", err)
	}
	if err := validateGatewayWorkRules(def([]ReactionPropertyMatch{{Path: "severity", Operator: "greaterThan", Value: 3}}), compiled); err == nil {
		t.Fatal("unsupported operator accepted")
	}
	if err := validateGatewayWorkRules(def([]ReactionPropertyMatch{{Path: "severity", Operator: "equals"}}), compiled); err == nil {
		t.Fatal("equals with no value accepted")
	}
}

// TestWorkRulePageRendersConditions pins the form: the rule's own conditions are
// edited in review-free language, beside the triggers they narrow.
func TestWorkRulePageRendersConditions(t *testing.T) {
	rule := AgentObjectRule{
		ObjectType: "Bug",
		Triggers:   []AgentWorkTrigger{{Status: "ready"}},
		Match:      []ReactionPropertyMatch{{Path: "severity", Operator: "equals", Value: "high"}},
	}
	html := renderHTML(t, WorkRulePage(workRuleFormData{
		Mode:         "edit",
		ObjectTypes:  []CompiledType{{Name: "Bug"}},
		SelectedType: "Bug",
		Rule:         rule,
	}))
	for _, want := range []string{"Conditions", `name="ruleMatch"`, "severity equals high", "Only objects that satisfy every condition"} {
		if !strings.Contains(html, want) {
			t.Fatalf("rule form missing %q", want)
		}
	}
}
