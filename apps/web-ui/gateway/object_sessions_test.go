package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

const (
	sessionTestObjectID  = "11111111-1111-1111-1111-111111111111"
	sessionTestCanonical = "22222222-2222-2222-2222-222222222222"
	sessionTestOther     = "33333333-3333-3333-3333-333333333333"
)

// TestObjectSessionsListsChatsAndRuns pins the loader's contract: the list is
// scoped to the object's canonical id (never the project's whole conversation
// page), archived chats stay visible with their marker, object-scoped runs are
// merged in, and rows are ordered by last activity. It also pins what each row
// says about its actor and its run state.
func TestObjectSessionsListsChatsAndRuns(t *testing.T) {
	canonical := sessionTestCanonical
	other := sessionTestOther
	f := &fakeMemory{
		convs: []Conversation{
			{ID: "c1", Title: "Deed chat", CanonicalID: canonical, UpdatedAt: "2026-01-02T00:00:00Z"},
			{ID: "c2", Title: "Spawned sub-chat", CanonicalID: canonical, ParentConversationID: "c1", AgentDefinitionID: "a1", UpdatedAt: "2026-01-03T00:00:00Z"},
			{ID: "c3", Title: "Archived chat", CanonicalID: canonical, IsArchived: true, UpdatedAt: "2026-01-01T00:00:00Z"},
			{ID: "c4", Title: "Another object", CanonicalID: other, UpdatedAt: "2026-01-09T00:00:00Z"},
		},
		agents: []AgentDefinitionSummary{{ID: "a1", Name: "Alfred"}},
		boardRuns: []BoardRun{
			{ID: "r1", AgentName: "Alfred", AgentDefinitionID: "a1", Status: "working", StartedAt: "2026-01-04T00:00:00Z", SubjectObjectID: &canonical},
			{ID: "r2", AgentName: "Someone", Status: "completed", StartedAt: "2026-01-08T00:00:00Z", SubjectObjectID: &other},
		},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}

	sessions, err := s.objectSessions(t.Context(), &GraphObject{ID: sessionTestObjectID, CanonicalID: canonical})
	if err != nil {
		t.Fatalf("objectSessions: %v", err)
	}
	if f.convCanonicalFilter != canonical {
		t.Errorf("conversation filter = %q, want %q (the loader must scope the read to the object)", f.convCanonicalFilter, canonical)
	}
	if !f.convIncludeArchived {
		t.Error("archived object chats must be requested: an archived chat is still a session about the object")
	}

	byID := make(map[string]objectSession, len(sessions))
	for _, sess := range sessions {
		byID[sess.ID] = sess
	}
	if len(sessions) != 4 || byID["c4"].ID != "" || byID["r2"].ID != "" {
		t.Fatalf("sessions = %v, want c1,c2,c3,r1 and nothing from another object", byID)
	}
	// Activity order: r1 (Jan 4), c2 (Jan 3), c1 (Jan 2), c3 (Jan 1).
	if got := []string{sessions[0].ID, sessions[1].ID, sessions[2].ID, sessions[3].ID}; strings.Join(got, ",") != "r1,c2,c1,c3" {
		t.Errorf("order = %v, want newest activity first (r1,c2,c1,c3)", got)
	}

	if got := byID["c1"]; got.Kind != "chat" || got.StartedBy != "a user" || got.Title != "Deed chat" || got.Href != "/chat?s=c1" || got.Status != runBucketDone {
		t.Errorf("c1 = %+v, want a user-started done chat linking to /chat?s=c1", got)
	}
	if got := byID["c2"]; got.StartedBy != "an agent" || got.AgentDefinitionID != "a1" || got.Status != runBucketDone {
		t.Errorf("c2 = %+v, want a spawned sub-chat attributed to an agent", got)
	}
	if got := byID["c3"]; !got.IsArchived {
		t.Errorf("c3 = %+v, want the archived marker", got)
	}
	if got := byID["r1"]; got.Kind != "run" || got.StartedBy != "Alfred" || got.Status != runBucketRunning || got.Href != "/chat?s=r1" {
		t.Errorf("r1 = %+v, want an Alfred run in the running bucket linking to /chat?s=r1", got)
	}
}

// TestObjectSessionsNonUUIDCanonicalSkipsQuery pins the guard: an object that
// has no UUID canonical id cannot have a linked conversation, and asking memory
// would return a 400 the object page would render as an outage.
func TestObjectSessionsNonUUIDCanonicalSkipsQuery(t *testing.T) {
	f := &fakeMemory{}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	sessions, err := s.objectSessions(t.Context(), &GraphObject{ID: "o1", CanonicalID: "not-a-uuid"})
	if err != nil {
		t.Fatalf("objectSessions: %v", err)
	}
	if len(sessions) != 0 {
		t.Errorf("sessions = %v, want none", sessions)
	}
	if f.convCanonicalFilter != "" {
		t.Errorf("conversation filter = %q, want no query for a non-UUID canonical id", f.convCanonicalFilter)
	}
}

// TestObjectSessionsPageRenders pins the subpage markup: the rail tab is
// active, every row opens the session in the chat workspace, and the row names
// its status, its actor, its time and (when archived) its archive state.
func TestObjectSessionsPageRenders(t *testing.T) {
	data := objectDetailShellData{
		Obj:    &GraphObject{ID: "o1", CanonicalID: sessionTestCanonical, Type: "note", Key: "Deed"},
		Active: "sessions",
	}
	sessions := []objectSession{
		{ID: "c1", Kind: "chat", Title: "Deed chat", StartedBy: "a user", Status: runBucketDone, ActivityAt: "2026-01-02T00:00:00Z", Href: "/chat?s=c1"},
		{ID: "r1", Kind: "run", Title: "Agent run", StartedBy: "Alfred", AgentDefinitionID: "a1", Status: runBucketFailed, Failure: "provider quota exceeded", ActivityAt: "2026-01-04T00:00:00Z", Href: "/chat?s=r1"},
		{ID: "c3", Kind: "chat", Title: "Archived chat", StartedBy: "a user", Status: runBucketDone, IsArchived: true, ActivityAt: "2026-01-01T00:00:00Z", Href: "/chat?s=c3"},
	}
	html := renderHTML(t, objectSessionsPage(data, sessions, nil))

	for _, want := range []string{
		`href="/objects/o1/sessions"`,
		`aria-current="page"`,
		`data-testid="object-sessions-list"`,
		`data-testid="object-session-row"`,
		`href="/chat?s=c1"`,
		`href="/chat?s=r1"`,
		`Started by a user`,
		`Started by Alfred`,
		`Idle`,
		`Failed`,
		`provider quota exceeded`,
		`data-testid="object-session-archived"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("sessions page missing %q:\n%s", want, html)
		}
	}
}

// TestObjectSessionsPageEmptyState pins the zero-session page: it offers the
// object-chat action rather than rendering a blank card.
func TestObjectSessionsPageEmptyState(t *testing.T) {
	data := objectDetailShellData{
		Obj:    &GraphObject{ID: "o1", CanonicalID: sessionTestCanonical, Type: "note", Key: "Deed"},
		Active: "sessions",
	}
	html := renderHTML(t, objectSessionsPage(data, nil, nil))
	for _, want := range []string{"No sessions", `href="/objects/o1/chat"`, "Chat about object"} {
		if !strings.Contains(html, want) {
			t.Errorf("empty sessions page missing %q:\n%s", want, html)
		}
	}
}

// TestObjectSessionsSubpage pins the route: the handler loads the object shell,
// asks memory for the object's conversations and marks the Sessions rail item
// active.
func TestObjectSessionsSubpage(t *testing.T) {
	canonical := sessionTestCanonical
	f := &fakeMemory{
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "note", Label: "Note"},
		}},
		objects: []GraphObject{{ID: "o1", CanonicalID: canonical, Type: "note", Key: "Deed"}},
		convs: []Conversation{
			{ID: "c1", Title: "Deed chat", CanonicalID: canonical, UpdatedAt: "2026-01-02T00:00:00Z"},
		},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/objects/:id/sessions", s.uiObjectSessionsPage)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/objects/o1/sessions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`data-testid="object-sessions-page"`,
		`href="/objects/o1/sessions"`,
		`aria-current="page"`,
		`href="/chat?s=c1"`,
		"Deed chat",
		"Started by a user",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("sessions subpage missing %q:\n%s", want, body)
		}
	}
	if f.convCanonicalFilter != canonical {
		t.Errorf("conversation filter = %q, want %q", f.convCanonicalFilter, canonical)
	}
}
