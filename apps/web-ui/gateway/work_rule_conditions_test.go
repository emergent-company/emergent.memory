package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// TestParseRuleRowConditions pins the authored side of review-as-a-rule: the
// conditions travel on the rule row's own match list, not on a separate review
// block. A reviewer is a rule over the lane object type like any other.
func TestParseRuleRowConditions(t *testing.T) {
	form := url.Values{
		"ruleTriggers": {"ready"},
		"ruleMatch":    {"draft equals false\nbaseRepo exists\nlabels contains bug"},
	}
	req := httptest.NewRequest(http.MethodPost, "/work/settings/rules", strings.NewReader(form.Encode()))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	rule, err := parseRuleRow(echo.New().NewContext(req, httptest.NewRecorder()), "GitHubReviewLane")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	want := []ReactionPropertyMatch{
		{Path: "draft", Operator: "equals", Value: "false"},
		{Path: "baseRepo", Operator: "exists"},
		{Path: "labels", Operator: "contains", Value: "bug"},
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

// TestRuleMatchTextRoundTrips pins the edit-form rendering: what the textarea
// shows parses back to the same predicates, including `exists` with no value.
func TestRuleMatchTextRoundTrips(t *testing.T) {
	rule := AgentObjectRule{
		Match: []ReactionPropertyMatch{
			{Path: "/status", Operator: "equals", Value: "ready"},
			{Path: "/labels", Operator: "contains", Value: "needs review"},
			{Path: "/draft", Operator: "exists"},
		},
	}
	text := ruleMatchText(rule)
	if text != "/status equals ready\n/labels contains needs review\n/draft exists" {
		t.Fatalf("text = %q", text)
	}
	back := parseMatchLines(text)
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

// TestParseMatchLinesDefaultOperator treats a bare "path value" line as
// equality, which is how the placeholder suggests it.
func TestParseMatchLinesDefaultOperator(t *testing.T) {
	got := parseMatchLines("status ready")
	if len(got) != 1 || got[0].Path != "status" || got[0].Operator != "equals" || got[0].Value != "ready" {
		t.Fatalf("parsed = %#v", got)
	}
}

// TestParseMatchLinesBarePathIsPresence pins the one-token line: a bare property
// name asks "is it set", not "equals null" (which would never match).
func TestParseMatchLinesBarePathIsPresence(t *testing.T) {
	got := parseMatchLines("/draft")
	if len(got) != 1 || got[0].Path != "/draft" || got[0].Operator != "exists" || got[0].Value != nil {
		t.Fatalf("parsed = %#v", got)
	}
	if text := ruleMatchText(AgentObjectRule{Match: got}); text != "/draft exists" {
		t.Fatalf("rendered = %q", text)
	}
}

// TestWorkRulePageRendersConditionsPanel pins the form: the reviewer's
// conditions are authored in the ordinary Conditions field, pre-filled from the
// rule, and the removed review panel is gone.
func TestWorkRulePageRendersConditionsPanel(t *testing.T) {
	rule := AgentObjectRule{
		ObjectType: "GitHubReviewLane",
		Triggers:   []AgentWorkTrigger{{Status: "ready"}},
		Match:      []ReactionPropertyMatch{{Path: "/draft", Operator: "equals", Value: "false"}},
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
		`name="ruleMatch"`,
		`/draft equals false`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("rule page missing %q", want)
		}
	}
	for _, gone := range []string{
		`name="ruleReview"`,
		`name="ruleReviewSubjectType"`,
		`name="ruleReviewMatch"`,
		"Reviews another object type",
	} {
		if strings.Contains(html, gone) {
			t.Errorf("rule page still renders the removed review field %q", gone)
		}
	}
}

// TestWorkRuleTableHasNoReviewBadge pins that a lane rule is marked like any
// other rule: there is no review badge to distinguish it.
func TestWorkRuleTableHasNoReviewBadge(t *testing.T) {
	rule := AgentObjectRule{
		ObjectType: "GitHubReviewLane",
		Triggers:   []AgentWorkTrigger{{Status: "ready"}},
	}
	row := renderHTML(t, workRuleTableRow(workRuleRow{AgentID: "a1", AgentName: "reviewer", ObjectType: "GitHubReviewLane", Rule: rule}))
	if strings.Contains(row, ">review<") {
		t.Error("the rules table must not mark a reviewer row with a review badge")
	}
	if !strings.Contains(row, "GitHubReviewLane") {
		t.Error("the rule row must still show its object type")
	}
}

// TestWorkRuleTableRendersConditions pins the summary column: a rule's match
// predicates are visible in the table, so a gated rule and an open one read
// differently without opening the form.
func TestWorkRuleTableRendersConditions(t *testing.T) {
	rule := AgentObjectRule{
		ObjectType: "GitHubPullRequest",
		Fields:     []string{"title"},
		Triggers:   []AgentWorkTrigger{{Status: "ready"}},
		Match: []ReactionPropertyMatch{
			{Path: "/labels", Operator: "contains", Value: "review:ui"},
			{Path: "/assignee", Operator: "exists"},
		},
	}
	row := renderHTML(t, workRuleTableRow(workRuleRow{AgentID: "a1", AgentName: "reviewer", ObjectType: "GitHubPullRequest", Rule: rule}))
	for _, want := range []string{
		`data-testid="rule-conditions-a1-GitHubPullRequest"`,
		"/labels contains review:ui",
		"/assignee exists",
	} {
		if !strings.Contains(row, want) {
			t.Errorf("rule row missing %q", want)
		}
	}
}

// TestWorkRuleTableMarksUnconditionedRule pins the empty state: a rule with no
// conditions says "all", so "unconditioned" is visibly different from "gated".
func TestWorkRuleTableMarksUnconditionedRule(t *testing.T) {
	rule := AgentObjectRule{ObjectType: "GitHubPullRequest", Fields: []string{"title"}}
	row := renderHTML(t, workRuleTableRow(workRuleRow{AgentID: "a1", AgentName: "reviewer", ObjectType: "GitHubPullRequest", Rule: rule}))
	if !strings.Contains(row, `data-testid="rule-conditions-a1-GitHubPullRequest"`) {
		t.Fatal("rule row missing the conditions cell")
	}
	if !strings.Contains(row, "all") {
		t.Error("an unconditioned rule must render the all empty state")
	}
	if strings.Contains(row, "contains") || strings.Contains(row, "exists") {
		t.Error("an unconditioned rule must not render a predicate")
	}
}

// TestWorkRulesTableHasConditionsHeader pins the column itself.
func TestWorkRulesTableHasConditionsHeader(t *testing.T) {
	html := renderHTML(t, workRulesTable(nil))
	if !strings.Contains(html, "Conditions") {
		t.Error("rules table missing the Conditions header")
	}
}

// TestWorkRuleMobileCardRendersConditions pins that the narrow-screen card
// carries the same selection policy as the desktop table.
func TestWorkRuleMobileCardRendersConditions(t *testing.T) {
	rule := AgentObjectRule{
		ObjectType: "GitHubPullRequest",
		Match:      []ReactionPropertyMatch{{Path: "labels", Operator: "contains", Value: "review:ui"}},
	}
	card := renderHTML(t, workRuleMobileCard(workRuleRow{AgentID: "a1", AgentName: "reviewer", ObjectType: "GitHubPullRequest", Rule: rule}))
	if !strings.Contains(card, "labels contains review:ui") {
		t.Error("mobile rule card missing its conditions")
	}
}
