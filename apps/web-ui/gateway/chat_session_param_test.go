package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// TestUiChatReadsCanonicalSessionParam is the guard for the server-side half of
// the canonical ?s= URL. The workspace's first paint carries the pending-work
// dock, the header's agent and the rail's active row, and no client fetch
// refreshes them, so a canonical URL the server ignored would silently reload a
// conversation with no approval cards, a stale header agent and no highlighted
// row. ?s= must render exactly what ?c= renders today.
func TestUiChatReadsCanonicalSessionParam(t *testing.T) {
	render := func(t *testing.T, query string) string {
		t.Helper()
		f := &fakeMemory{
			agents: []AgentDefinitionSummary{{ID: "a1", Name: "diane"}},
			convs:  []Conversation{{ID: "c1", Title: "Dock session", AgentDefinitionID: "a1"}},
			approvals: []ToolApprovalItem{{
				ConversationID: "c1",
				QuestionID:     "appr-1",
				ToolName:       "deploy",
				ArgsSummary:    map[string]any{"env": "prod"},
				Decision:       "pending",
			}},
		}
		s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
		e := echo.New()
		e.GET("/chat", s.uiChat)

		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/chat"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d: %s", query, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	legacy := render(t, "?c=c1")
	canonical := render(t, "?s=c1")

	if canonical != legacy {
		t.Errorf("?s=c1 render differs from ?c=c1\n--- ?s= ---\n%s\n--- ?c= ---\n%s", canonical, legacy)
	}
	for _, want := range []string{
		`data-conv="c1"`,              // the workspace opens the conversation
		`data-testid="chat-dock"`,     // the pending-work dock exists on first paint
		`data-testid="dock-approval"`, // …with the pending approval card
		`data-active="true"`,          // and its rail row is highlighted
		"diane",                       // the header names the conversation's agent
	} {
		if !strings.Contains(canonical, want) {
			t.Errorf("canonical ?s= render missing %q", want)
		}
	}

	// The rail partial reads the canonical parameter too, or a boosted rail
	// refresh would drop the highlight.
	f := &fakeMemory{convs: []Conversation{{ID: "c1", Title: "Dock session", AgentDefinitionID: "a1"}}}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/partial/chat-rail", s.uiChatRail)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/partial/chat-rail?s=c1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("rail status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `data-active="true"`) {
		t.Error("the rail partial must highlight the canonical ?s= row")
	}
}
