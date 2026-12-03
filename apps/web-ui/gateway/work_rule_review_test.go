package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// TestParseRuleRowReviewBlock pins the authored side of the reviewer move: the
// review toggle, its subject type and its gate conditions travel on the rule
// row, not on the agent's reaction config.
func TestParseRuleRowReviewBlock(t *testing.T) {
	form := url.Values{
		"ruleTriggers":          {"ready"},
		"ruleReview":            {"false", "true"},
		"ruleReviewSubjectType": {"GitHubPullRequest"},
		"ruleReviewMatch":       {"draft equals false\nbaseRepo exists\nlabels contains bug"},
	}
	req := httptest.NewRequest(http.MethodPost, "/work/settings/rules", strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	rule, err := parseRuleRow(echo.New().NewContext(req, httptest.NewRecorder()), "GitHubReviewLane")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if rule.Review == nil {
		t.Fatal("review block missing")
	}
	if rule.Review.SubjectType != "GitHubPullRequest" {
		t.Fatalf("subject type = %q", rule.Review.SubjectType)
	}
	want := []ReactionPropertyMatch{
		{Path: "draft", Operator: "equals", Value: "false"},
		{Path: "baseRepo", Operator: "exists"},
		{Path: "labels", Operator: "contains", Value: "bug"},
	}
	if len(rule.Review.Match) != len(want) {
		t.Fatalf("match = %#v", rule.Review.Match)
	}
	for i, m := range rule.Review.Match {
		if m.Path != want[i].Path || m.Operator != want[i].Operator || m.Value != want[i].Value {
			t.Fatalf("match[%d] = %#v, want %#v", i, m, want[i])
		}
	}
}

// TestParseRuleRowReviewOff clears a previously set review block when the toggle
// is unticked, so turning the reviewer off is possible from the same form.
func TestParseRuleRowReviewOff(t *testing.T) {
	form := url.Values{"ruleTriggers": {"ready"}, "ruleReview": {"false"}}
	req := httptest.NewRequest(http.MethodPost, "/work/settings/rules", strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	rule, err := parseRuleRow(echo.New().NewContext(req, httptest.NewRecorder()), "GitHubReviewLane")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if rule.Review != nil {
		t.Fatalf("review = %#v, want nil", rule.Review)
	}
}

// TestReviewMatchTextRoundTrips pins the edit-form rendering: what the textarea
// shows parses back to the same predicates, including `exists` with no value.
func TestReviewMatchTextRoundTrips(t *testing.T) {
	rule := AgentObjectRule{Review: &AgentObjectRuleReview{
		SubjectType: "GitHubPullRequest",
		Match: []ReactionPropertyMatch{
			{Path: "/status", Operator: "equals", Value: "ready"},
			{Path: "/labels", Operator: "contains", Value: "needs review"},
			{Path: "/draft", Operator: "exists"},
		},
	}}
	text := reviewMatchText(rule)
	if text != "/status equals ready\n/labels contains needs review\n/draft exists" {
		t.Fatalf("text = %q", text)
	}
	back := parseReviewMatchLines(text)
	if len(back) != 3 {
		t.Fatalf("round trip = %#v", back)
	}
	if back[1].Value != "needs review" {
		t.Fatalf("value with spaces lost: %#v", back[1])
	}
	if back[2].Operator != "exists" || back[2].Value != nil {
		t.Fatalf("exists predicate = %#v", back[2])
	}
}

// TestParseReviewMatchLinesDefaultOperator treats a bare "path value" line as
// equality, which is how the placeholder suggests it.
func TestParseReviewMatchLinesDefaultOperator(t *testing.T) {
	got := parseReviewMatchLines("status ready")
	if len(got) != 1 || got[0].Path != "status" || got[0].Operator != "equals" || got[0].Value != "ready" {
		t.Fatalf("parsed = %#v", got)
	}
}

// TestParseReviewMatchLinesBarePathIsPresence pins the one-token line: a bare
// property name asks "is it set", not "equals null" (which would never match).
func TestParseReviewMatchLinesBarePathIsPresence(t *testing.T) {
	got := parseReviewMatchLines("/draft")
	if len(got) != 1 || got[0].Path != "/draft" || got[0].Operator != "exists" || got[0].Value != nil {
		t.Fatalf("parsed = %#v", got)
	}
	if text := reviewMatchText(AgentObjectRule{Review: &AgentObjectRuleReview{Match: got}}); text != "/draft exists" {
		t.Fatalf("rendered = %q", text)
	}
}

// TestValidateGatewayWorkRulesReviewLaneType pins that a review rule is authored
// on the type the gate actually mints lanes of.
func TestValidateGatewayWorkRulesReviewLaneType(t *testing.T) {
	compiled := &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "GitHubReviewLane", AllowedStatuses: []string{"ready", "draft"}},
		{Name: "Bug", AllowedStatuses: []string{"ready"}},
	}}
	def := &AgentDefinition{WorkConfig: &AgentWorkConfig{ObjectRules: []AgentObjectRule{{
		ObjectType: "Bug",
		Triggers:   []AgentWorkTrigger{{Status: "ready"}},
		Review:     &AgentObjectRuleReview{SubjectType: "GitHubPullRequest"},
	}}}}
	err := validateGatewayWorkRules(def, compiled)
	if err == nil || !strings.Contains(err.Error(), "GitHubReviewLane") {
		t.Fatalf("review rule on Bug = %v, want the review lane type named", err)
	}

	def.WorkConfig.ObjectRules[0].ObjectType = "GitHubReviewLane"
	if err := validateGatewayWorkRules(def, compiled); err != nil {
		t.Fatalf("valid review rule rejected: %v", err)
	}
}

// TestWorkRulePageRendersReviewPanel pins the form: the reviewer toggle, its
// subject type and its conditions are rendered, pre-filled from the rule, and
// the rules table marks a reviewer row so the operator sees who reviews.
func TestWorkRulePageRendersReviewPanel(t *testing.T) {
	rule := AgentObjectRule{
		ObjectType: "GitHubReviewLane",
		Triggers:   []AgentWorkTrigger{{Status: "ready"}},
		Review: &AgentObjectRuleReview{
			SubjectType: "GitHubPullRequest",
			Match:       []ReactionPropertyMatch{{Path: "/draft", Operator: "equals", Value: "false"}},
		},
	}
	html := renderHTML(t, WorkRulePage(workRuleFormData{
		Mode:            "edit",
		Agents:          []AgentDefinitionSummary{{ID: "a1", Name: "reviewer"}},
		ObjectTypes:     []CompiledType{{Name: "GitHubReviewLane"}, {Name: "GitHubPullRequest"}},
		SelectedAgentID: "a1",
		SelectedType:    "GitHubReviewLane",
		Rule:            rule,
	}))
	for _, want := range []string{
		`name="ruleReview"`,
		`name="ruleReviewSubjectType"`,
		`value="GitHubPullRequest" selected`,
		`name="ruleReviewMatch"`,
		`/draft equals false`,
		"Reviews another object type",
		"{ review: true }",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("rule page missing %q", want)
		}
	}

	// A new rule starts with the review panel collapsed.
	newHTML := renderHTML(t, WorkRulePage(workRuleFormData{
		Mode:        "new",
		Agents:      []AgentDefinitionSummary{{ID: "a1", Name: "reviewer"}},
		ObjectTypes: []CompiledType{{Name: "Task"}},
		Rule:        AgentObjectRule{},
	}))
	if !strings.Contains(newHTML, "{ review: false }") {
		t.Error("new rule must render with the review fields hidden")
	}

	row := renderHTML(t, workRuleTableRow(workRuleRow{AgentID: "a1", AgentName: "reviewer", ObjectType: "GitHubReviewLane", Rule: rule}))
	if !strings.Contains(row, ">review<") {
		t.Error("the rules table must mark a reviewer row")
	}
}
