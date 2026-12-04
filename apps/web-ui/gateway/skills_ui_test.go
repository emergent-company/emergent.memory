package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
)

// --- MemoryClient skill methods (bare JSON, no {success,data} envelope) ---

func TestListSkills(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"skills":[
			{"id":"s1","name":"summarize-email","description":"Condenses threads","content":"You summarize…","metadata":{"source":"github","license":"MIT","version":"1.0.0"},"hasEmbedding":true,"projectId":"proj-1","scope":"project","createdAt":"2026-08-26T10:00:00Z","updatedAt":"2026-08-26T11:00:00Z"},
			{"id":"s2","name":"recall-memory","description":"Remembers things","content":"You recall…","scope":"global","createdAt":"2026-08-26T09:00:00Z","updatedAt":"2026-08-26T09:00:00Z"}
		]}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	skills, err := m.ListSkills(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/projects/proj-1/skills" {
		t.Errorf("path = %q", gotPath)
	}
	if len(skills) != 2 {
		t.Fatalf("got %d skills, want 2", len(skills))
	}
	s1 := skills[0]
	if s1.ID != "s1" || s1.Name != "summarize-email" || s1.Scope != "project" || !s1.HasEmbedding {
		t.Errorf("s1 = %+v", s1)
	}
	if s1.Metadata == nil || s1.Metadata.Source != "github" || s1.Metadata.License != "MIT" || s1.Metadata.Version != "1.0.0" {
		t.Errorf("s1 metadata = %+v", s1.Metadata)
	}
	if s2 := skills[1]; s2.ID != "s2" || s2.Scope != "global" || s2.Metadata != nil {
		t.Errorf("s2 = %+v", s2)
	}
}

func TestListSkillsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":{"code":"upstream","message":"down"}}`)
	}))
	defer srv.Close()
	m := NewMemoryClient(srv.URL, "proj")
	if _, err := m.ListSkills(context.Background()); err == nil {
		t.Fatal("want error, got nil")
	}
}

func TestListSkillsIncludingArchived(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"skills":[{"id":"s-arch","name":"diane.old","scope":"project","metadata":{"lifecycle_state":"archived"},"updatedAt":"2026-08-26T11:00:00Z"}]}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	skills, err := m.ListSkillsIncludingArchived(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if gotQuery != "includeArchived=true" {
		t.Errorf("query = %q, want includeArchived=true", gotQuery)
	}
	if len(skills) != 1 || !skills[0].Archived() {
		t.Fatalf("skills = %+v, want one archived skill", skills)
	}
}

func TestGetSkill(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"s1","name":"summarize-email","description":"Condenses","content":"You summarize…","scope":"project","updatedAt":"2026-08-26T11:00:00Z"}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	sk, err := m.GetSkill(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	// Get is global, not project-scoped.
	if gotPath != "/api/skills/s1" {
		t.Errorf("path = %q", gotPath)
	}
	if sk.Name != "summarize-email" || sk.Scope != "project" {
		t.Errorf("skill = %+v", sk)
	}
}

func TestCreateSkill(t *testing.T) {
	var gotPath, gotMethod string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"new-s1","name":"summarize-email","description":"Condenses","content":"You summarize…","scope":"project"}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	sk, err := m.CreateSkill(context.Background(), "summarize-email", "Condenses", "You summarize…")
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/projects/proj-1/skills" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if gotBody["name"] != "summarize-email" || gotBody["description"] != "Condenses" || gotBody["content"] != "You summarize…" {
		t.Errorf("body = %v", gotBody)
	}
	if _, ok := gotBody["metadata"]; ok {
		t.Errorf("create body should not send metadata: %v", gotBody)
	}
	if sk.ID != "new-s1" || sk.Name != "summarize-email" {
		t.Errorf("skill = %+v", sk)
	}
}

func TestUpdateSkill(t *testing.T) {
	var gotPath, gotMethod string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"s1","name":"summarize-email","description":"New desc","content":"New content","scope":"project"}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	sk, err := m.UpdateSkill(context.Background(), "s1", "New desc", "New content")
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPatch || gotPath != "/api/projects/proj-1/skills/s1" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if gotBody["description"] != "New desc" || gotBody["content"] != "New content" {
		t.Errorf("body = %v", gotBody)
	}
	// name and scope are NOT updatable — they must never be sent.
	if _, ok := gotBody["name"]; ok {
		t.Errorf("update body must not send name: %v", gotBody)
	}
	if _, ok := gotBody["scope"]; ok {
		t.Errorf("update body must not send scope: %v", gotBody)
	}
	if sk.Description != "New desc" || sk.Content != "New content" {
		t.Errorf("skill = %+v", sk)
	}
}

func TestDeleteSkill(t *testing.T) {
	var gotPath, gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	if err := m.DeleteSkill(context.Background(), "s1"); err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/api/projects/proj-1/skills/s1" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
}

func TestRestoreSkill(t *testing.T) {
	var gotPath, gotMethod string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"s1","name":"agent.triage","description":"d","content":"c","metadata":{"lifecycle_state":"active","pinned":true,"author":"diane"},"scope":"project"}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	sk, err := m.RestoreSkill(context.Background(), "s1", true)
	if err != nil {
		t.Fatal(err)
	}
	if gotMethod != http.MethodPost || gotPath != "/api/projects/proj-1/skills/s1/restore" {
		t.Errorf("request = %s %s", gotMethod, gotPath)
	}
	if gotBody["pin"] != true {
		t.Errorf("body = %v, want pin=true", gotBody)
	}
	if sk == nil || !sk.Metadata.Pinned || sk.LifecycleState() != "active" {
		t.Errorf("skill = %+v", sk)
	}
}

func TestRestoreSkillError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"skill not found"}}`)
	}))
	defer srv.Close()
	m := NewMemoryClient(srv.URL, "proj-1")
	if _, err := m.RestoreSkill(context.Background(), "missing", false); err == nil {
		t.Fatal("want error, got nil")
	}
}

// TestSkillLifecycleHelpers pins the defaults the UI relies on: a skill with no
// metadata is active, and only an explicit archived state hides it from agents.
func TestSkillLifecycleHelpers(t *testing.T) {
	if got := (Skill{}).LifecycleState(); got != "active" {
		t.Errorf("default lifecycle = %q, want active", got)
	}
	if (Skill{}).Archived() {
		t.Error("a skill without metadata must not read as archived")
	}
	skill := Skill{Metadata: &SkillMetadata{LifecycleState: "archived"}}
	if !skill.Archived() {
		t.Error("archived state not detected")
	}
	if skill.IsPinned() {
		t.Error("archived skill must not read as pinned")
	}
	if got := skillLifecycleLabel("archived"); got != "Archived" {
		t.Errorf("label = %q", got)
	}
}

// --- skill proposals (gateway client) ---

func TestListSkillCaptureProposals(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"proposals":[{"id":"p1","projectId":"proj-1","agentId":"a1","agentName":"diane","kind":"create","name":"diane.triage","description":"Sorts mail","content":"You triage…","confidence":0.82,"source":"capture","status":"pending","createdAt":"2026-08-26T10:00:00Z","findings":[{"severity":"warning","code":"missing_heading","message":"start the skill with a Markdown heading"}]}],"count":1}`)
	}))
	defer srv.Close()

	got, err := NewMemoryClient(srv.URL, "proj-1").ListSkillCaptureProposals(context.Background(), proposalStatusPending, defaultSkillProposalLimit)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/projects/proj-1/skills/proposals" {
		t.Errorf("path = %q", gotPath)
	}
	if gotQuery != "limit=50&status=pending" {
		t.Errorf("query = %q, want limit=50&status=pending", gotQuery)
	}
	if len(got) != 1 {
		t.Fatalf("got %d proposals, want 1", len(got))
	}
	p := got[0]
	if p.ID != "p1" || p.Kind != "create" || p.Name != "diane.triage" || p.AgentName != "diane" || p.Status != "pending" {
		t.Errorf("proposal = %+v", p)
	}
	if p.Confidence != 0.82 {
		t.Errorf("confidence = %v, want 0.82", p.Confidence)
	}
	if len(p.Findings) != 1 || p.Findings[0].Code != "missing_heading" || p.Findings[0].Severity != "warning" {
		t.Errorf("findings = %+v", p.Findings)
	}
}

// TestListSkillCaptureProposalsStatusAndLimit pins the widened client contract:
// the status filter and the limit reach memory as the caller asked, nothing
// silently rewritten, and an empty status is simply omitted.
func TestListSkillCaptureProposalsStatusAndLimit(t *testing.T) {
	tests := []struct {
		name      string
		status    string
		limit     int
		wantQuery string
	}{
		{name: "applied with limit", status: proposalStatusApplied, limit: 25, wantQuery: "limit=25&status=applied"},
		{name: "all with max limit", status: proposalStatusAll, limit: maxSkillProposalLimit, wantQuery: "limit=200&status=all"},
		{name: "no status", status: "", limit: 50, wantQuery: "limit=50"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotQuery = r.URL.RawQuery
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"proposals":[]}`)
			}))
			defer srv.Close()

			if _, err := NewMemoryClient(srv.URL, "proj-1").ListSkillCaptureProposals(context.Background(), tt.status, tt.limit); err != nil {
				t.Fatal(err)
			}
			if gotQuery != tt.wantQuery {
				t.Errorf("query = %q, want %q", gotQuery, tt.wantQuery)
			}
		})
	}
}

// TestListSkillCaptureProposalsHistoryFields pins the fields the read-only
// history rows render: the outcome status, autoApplied, the base skill, source,
// evidence, findings and created time all survive the wire.
func TestListSkillCaptureProposalsHistoryFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"proposals":[{"id":"p2","kind":"patch","name":"diane.triage","baseSkillId":"s9","evidence":"three runs converged","confidence":0.91,"source":"capture","status":"applied","autoApplied":true,"createdAt":"2026-08-26T10:00:00Z","findings":[{"severity":"warning","code":"missing_heading","message":"add a heading"}]}]}`)
	}))
	defer srv.Close()

	got, err := NewMemoryClient(srv.URL, "proj-1").ListSkillCaptureProposals(context.Background(), proposalStatusApplied, 25)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d proposals, want 1", len(got))
	}
	p := got[0]
	if p.Status != proposalStatusApplied || !p.AutoApplied || p.BaseSkillID != "s9" {
		t.Errorf("outcome fields = %+v", p)
	}
	if p.Source != "capture" || p.Evidence != "three runs converged" || p.CreatedAt == "" {
		t.Errorf("provenance fields = %+v", p)
	}
	if len(p.Findings) != 1 || p.Findings[0].Code != "missing_heading" {
		t.Errorf("findings = %+v", p.Findings)
	}
}

func TestGetSkillCaptureProposal(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"p9","kind":"patch","name":"diane.triage","status":"pending"}`)
	}))
	defer srv.Close()

	p, err := NewMemoryClient(srv.URL, "proj-1").GetSkillCaptureProposal(context.Background(), "p9")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/projects/proj-1/skills/proposals/p9" {
		t.Errorf("path = %q", gotPath)
	}
	if p.ID != "p9" || p.Kind != "patch" {
		t.Errorf("proposal = %+v", p)
	}
}

func TestApproveRejectSkillCaptureProposal(t *testing.T) {
	type call struct{ method, path, contentType string }
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, call{r.Method, r.URL.Path, r.Header.Get("Content-Type")})
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	if err := m.ApproveSkillCaptureProposal(context.Background(), "p1"); err != nil {
		t.Fatal(err)
	}
	if err := m.RejectSkillCaptureProposal(context.Background(), "p1"); err != nil {
		t.Fatal(err)
	}
	want := []call{
		{http.MethodPost, "/api/projects/proj-1/skills/proposals/p1/approve", "application/json"},
		{http.MethodPost, "/api/projects/proj-1/skills/proposals/p1/reject", "application/json"},
	}
	if len(calls) != len(want) {
		t.Fatalf("calls = %+v", calls)
	}
	for i := range want {
		if calls[i] != want[i] {
			t.Errorf("call %d = %+v, want %+v", i, calls[i], want[i])
		}
	}
}

// TestSkillCaptureProposalPathEscaping pins that the proposal id is escaped on
// every route, so a malformed id cannot smuggle an extra path segment.
func TestSkillCaptureProposalPathEscaping(t *testing.T) {
	var uris []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uris = append(uris, r.RequestURI)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	_, _ = m.GetSkillCaptureProposal(context.Background(), "p/1")
	_ = m.ApproveSkillCaptureProposal(context.Background(), "p/1")
	_ = m.RejectSkillCaptureProposal(context.Background(), "p/1")

	want := []string{
		"/api/projects/proj-1/skills/proposals/p%2F1",
		"/api/projects/proj-1/skills/proposals/p%2F1/approve",
		"/api/projects/proj-1/skills/proposals/p%2F1/reject",
	}
	if len(uris) != len(want) {
		t.Fatalf("uris = %v", uris)
	}
	for i := range want {
		if uris[i] != want[i] {
			t.Errorf("uri %d = %q, want %q", i, uris[i], want[i])
		}
	}
}

func TestSkillCaptureProposalError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":{"code":"upstream","message":"down"}}`)
	}))
	defer srv.Close()
	m := NewMemoryClient(srv.URL, "proj-1")
	if _, err := m.ListSkillCaptureProposals(context.Background(), proposalStatusPending, defaultSkillProposalLimit); err == nil {
		t.Error("list: want error, got nil")
	}
	if _, err := m.GetSkillCaptureProposal(context.Background(), "p1"); err == nil {
		t.Error("get: want error, got nil")
	}
	if err := m.ApproveSkillCaptureProposal(context.Background(), "p1"); err == nil {
		t.Error("approve: want error, got nil")
	}
	if err := m.RejectSkillCaptureProposal(context.Background(), "p1"); err == nil {
		t.Error("reject: want error, got nil")
	}
}

// --- UI render ---

func TestRenderSkillsPage(t *testing.T) {
	skills := []Skill{
		{ID: "s1", Name: "summarize-email", Description: "Condenses threads", Scope: "project",
			Metadata:  &SkillMetadata{Source: "github", License: "MIT", Version: "1.0.0"},
			UpdatedAt: "2026-08-26T11:00:00Z"},
		{ID: "s2", Name: "recall-memory", Description: "Remembers things", Scope: "global",
			UpdatedAt: "2026-08-26T09:00:00Z"},
	}
	html := renderHTML(t, SkillsPage(skills, nil, nil, nil, newSkillProposalQuery("", ""), "", nil, "", map[string]int{"summarize-email": 2, "recall-memory": 0}, skillInsightsView{}))
	for _, want := range []string{
		"Skills", "summarize-email", "Condenses threads", "recall-memory", "Remembers things",
		"Assigned", "2 agents", "Unassigned",
		`href="/skills/s1"`, `href="/skills/s2"`,
		"Add skill", `href="/skills/new"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("skills page missing %q", want)
		}
	}
	for _, notWant := range []string{`action="/skills"`, `href="#new-skill"`, `name="name"`, "Create skill"} {
		if strings.Contains(html, notWant) {
			t.Errorf("skills page should not contain %q (create form moved to /skills/new)", notWant)
		}
	}
	if strings.Contains(html, "Add with assistant") {
		t.Error("assistant button rendered with no assistant configured")
	}

	// With an assistant agent configured the "Add with assistant" button shows.
	htmlWithAssistant := renderHTML(t, SkillsPage(skills, nil, nil, nil, newSkillProposalQuery("", ""), "", nil, "agent-1", nil, skillInsightsView{}))
	if !strings.Contains(htmlWithAssistant, "Add with assistant") {
		t.Error("assistant button missing when assistant configured")
	}

	htmlEmpty := renderHTML(t, SkillsPage(nil, nil, nil, nil, newSkillProposalQuery("", ""), "", nil, "", nil, skillInsightsView{}))
	if !strings.Contains(htmlEmpty, "No skills yet") {
		t.Error("empty state missing")
	}

	htmlErr := renderHTML(t, SkillsPage(nil, errTest, nil, nil, newSkillProposalQuery("", ""), "", nil, "", nil, skillInsightsView{}))
	if !strings.Contains(htmlErr, "Failed to load skills") {
		t.Error("error state missing")
	}

	htmlFlash := renderHTML(t, SkillsPage(nil, nil, nil, nil, newSkillProposalQuery("", ""), "Skill created.", nil, "", nil, skillInsightsView{}))
	if !strings.Contains(htmlFlash, "Skill created.") {
		t.Error("flash message missing")
	}
}

// TestRenderSkillsPageArchived pins #301 item 4: an archived skill renders in
// the skills list itself — lifecycle badge plus inline restore actions — not only
// on a detail page reached by typing the id.
func TestRenderSkillsPageArchived(t *testing.T) {
	skills := []Skill{
		{ID: "s-arch", Name: "diane.old", Description: "Aged out by the curator", Scope: "project",
			Metadata: &SkillMetadata{Source: "agent", LifecycleState: "archived"}, UpdatedAt: "2026-08-26T11:00:00Z"},
		{ID: "s-active", Name: "still-useful", Description: "Active skill", Scope: "project",
			UpdatedAt: "2026-08-26T11:00:00Z"},
	}
	html := renderHTML(t, SkillsPage(skills, nil, nil, nil, newSkillProposalQuery("", ""), "", nil, "", nil, skillInsightsView{}))
	for _, want := range []string{
		"diane.old", "Archived", "still-useful",
		`action="/skills/s-arch/restore"`, `name="pin" value="1"`, "Restore &amp; pin",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("skills page missing %q", want)
		}
	}
	// The active row has no restore affordance.
	if strings.Contains(html, `action="/skills/s-active/restore"`) {
		t.Error("an active skill must not offer restore in the list")
	}
}

// TestRenderSkillNewPage covers the standalone create form page.
func TestRenderSkillNewPage(t *testing.T) {
	html := renderHTML(t, SkillNewPage(nil))
	for _, want := range []string{
		"New skill", "A name, what it does, and the instructions that make it work.",
		`action="/skills"`, `name="name"`, `name="description"`, `name="content"`,
		"Create skill", `href="/skills"`, "Skills", "Lowercase letters, numbers, and dashes",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("new-skill page missing %q", want)
		}
	}

	htmlErr := renderHTML(t, SkillNewPage(errTest))
	if !strings.Contains(htmlErr, "backend unreachable") {
		t.Error("flash error missing on new-skill page")
	}
}

// TestRenderSkillProposalsPanel pins the review inbox: the pending row's
// identifying data, its live findings, both actions, and the distinct empty and
// failed-load states.
func TestRenderSkillProposalsPanel(t *testing.T) {
	html := renderHTML(t, skillProposalsPanel([]SkillCaptureProposal{
		{
			ID: "p1", Kind: "create", Name: "diane.triage", AgentName: "diane",
			Description: "Sorts mail", Confidence: 0.82, Status: "pending",
			Content:  "## Triage\n\nRead **every** message before replying.",
			Findings: []SkillCaptureFinding{{Severity: "error", Code: "github_token", Message: "content looks like it contains a GitHub token"}},
		},
		{ID: "p2", Kind: "delete", Name: "old-skill", AgentID: "a2", Confidence: 0.5, Status: "pending"},
	}, nil, newSkillProposalQuery("", "")))
	for _, want := range []string{
		"Proposed skills", "diane.triage", "Create", "diane", "82% confidence",
		"Pending", "github_token", "content looks like it contains a GitHub token",
		"Approve", "Reject",
		`action="/skills/proposals/p1/approve"`, `action="/skills/proposals/p1/reject"`,
		"old-skill", "Delete", "a2", "No findings",
		// The full skill body is reviewable in place, rendered as sanitized
		// markdown rather than its source.
		"Review full skill", `<h2>Triage</h2>`, "<strong>every</strong>",
		`data-testid="proposal-content-p1"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("proposals panel missing %q", want)
		}
	}
	if strings.Contains(html, "## Triage") {
		t.Error("the full skill must be rendered as markdown, not shown as source")
	}
	// Only the proposal that carries a body gets the disclosure.
	if got := strings.Count(html, "Review full skill"); got != 1 {
		t.Errorf("full-skill disclosure rendered %d times, want 1 (only for the body-bearing proposal)", got)
	}
	// The decision row follows the shared review layout: the destructive action
	// sits to the left of the primary one, and the row is right-aligned.
	if strings.Index(html, `action="/skills/proposals/p1/reject"`) > strings.Index(html, `action="/skills/proposals/p1/approve"`) {
		t.Error("reject must render before approve so the primary action is rightmost")
	}
	if !strings.Contains(html, "justify-end") {
		t.Error("review action row must be right-aligned")
	}

	empty := renderHTML(t, skillProposalsPanel(nil, nil, newSkillProposalQuery("", "")))
	if !strings.Contains(empty, "No skill proposals are waiting for review") {
		t.Error("empty inbox state missing")
	}

	failed := renderHTML(t, skillProposalsPanel(nil, errTest, newSkillProposalQuery("", "")))
	if !strings.Contains(failed, "Pending proposals could not be loaded") {
		t.Error("failed-load state missing")
	}
	if strings.Contains(failed, "No skill proposals are waiting") {
		t.Error("a failed load must not render as an empty inbox")
	}
}

// TestRenderSkillInstallProposal pins the install plan a reviewer sees: the
// provenance, the staged file list with sizes, an executable called out, and the
// same approve/reject controls as any other proposal.
func TestRenderSkillInstallProposal(t *testing.T) {
	html := renderHTML(t, skillProposalsPanel([]SkillCaptureProposal{{
		ID: "p9", Kind: "install", Name: "deploy-checklist", AgentName: "diane",
		Description: "Steps to run before deploying a service", Status: "pending",
		SourceRef: "https://example.com/skills/deploy-checklist",
		Evidence:  "the run is stuck on a deploy",
		Files: []SkillCaptureFile{
			{Path: "scripts/deploy.sh", Size: 1200, Mode: 493, Executable: true},
			{Path: "references/api.md", Size: 42, Mode: 420},
		},
	}}, nil, newSkillProposalQuery("", "")))
	for _, want := range []string{
		"Install", "deploy-checklist", "https://example.com/skills/deploy-checklist",
		"scripts/deploy.sh", "1.2 KiB", "executable",
		"references/api.md", "42 B",
		"Approve", `action="/skills/proposals/p9/approve"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("install proposal panel missing %q", want)
		}
	}
	// An install has no capture confidence; showing "0% confidence" would be
	// noise that reads like a judgement of the proposal.
	if strings.Contains(html, "0% confidence") {
		t.Error("install proposal should not render a capture confidence")
	}
}

func TestRenderSkillDetailPage(t *testing.T) {
	sk := &Skill{
		ID:           "s1",
		Name:         "summarize-email",
		Description:  "Condenses threads",
		Content:      "You summarize email threads.\nRead every message.",
		Scope:        "org",
		HasEmbedding: true,
		Metadata:     &SkillMetadata{Source: "github", License: "MIT", Version: "1.0.0"},
		UpdatedAt:    "2026-08-26T11:00:00Z",
	}
	files := []SkillFileMeta{
		{Path: "scripts/run.sh", Size: 1536, Mode: 0o755, SHA256: "abc"},
		{Path: "references/api.md", Size: 512, Mode: 0o644, SHA256: "def"},
	}
	html := renderHTML(t, SkillDetailPage(sk, files, nil, nil, "", nil, skillInsightsView{}))
	for _, want := range []string{
		"summarize-email", "Condenses threads",
		"You summarize email threads.", "Read every message.",
		"org", "github", "MIT", "v1.0.0", "embedded",
		`action="/skills/s1/update"`, `name="description"`, `name="content"`,
		"can't be changed", "Save changes",
		`action="/skills/s1/delete"`, "Delete skill?",
		`href="/skills"`, "Skills", "breadcrumbs text-sm",
		// Files panel: rows, sizes, a download and the preview wiring.
		"Files", "scripts/run.sh", "references/api.md", "1.5 KiB", "512 B", "exec",
		`href="/skills/s1/files/scripts/run.sh"`, `download="scripts/run.sh"`,
		`hx-get="/skills/s1/file-preview/scripts/run.sh"`,
		`hx-target="#skill-file-preview"`, `hx-swap="outerHTML"`,
		`hx-indicator="#skill-file-preview-loading"`,
		`id="skill-file-preview"`, `data-testid="skill-file-preview"`, `aria-live="polite"`,
		"Preview", "Download",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("detail page missing %q", want)
		}
	}

	htmlErr := renderHTML(t, SkillDetailPage(nil, nil, nil, errTest, "", nil, skillInsightsView{}))
	if !strings.Contains(htmlErr, "Skill unavailable") {
		t.Error("error state missing")
	}

	htmlFlash := renderHTML(t, SkillDetailPage(sk, files, nil, nil, "Skill updated.", nil, skillInsightsView{}))
	if !strings.Contains(htmlFlash, "Skill updated.") {
		t.Error("flash message missing")
	}
}

// TestScopeIntent covers the badge mapping for known and unknown scopes.
func TestScopeIntent(t *testing.T) {
	if scopeIntent("global") == scopeIntent("project") {
		t.Error("global and project must map to different intents")
	}
	if scopeIntent("org") == scopeIntent("project") {
		t.Error("org and project must map to different intents")
	}
	if scopeIntent("mystery") == scopeIntent("global") {
		t.Error("unknown scope should not map to global")
	}
	if scopeLabel("") != "project" {
		t.Errorf("empty scope should display as project, got %q", scopeLabel(""))
	}
}

func TestProvenanceLabel(t *testing.T) {
	if got := provenanceLabel(nil); got != "" {
		t.Errorf("nil metadata should be empty, got %q", got)
	}
	if got := provenanceLabel(&SkillMetadata{}); got != "" {
		t.Errorf("empty metadata should be empty, got %q", got)
	}
	got := provenanceLabel(&SkillMetadata{Source: "github", License: "MIT", Version: "1.0.0"})
	if got != "github · MIT · v1.0.0" {
		t.Errorf("provenance = %q", got)
	}
	// version prefix is normalized (v1.0.0 input → v1.0.0 output)
	got = provenanceLabel(&SkillMetadata{Version: "v2.0.0"})
	if got != "v2.0.0" {
		t.Errorf("version-only provenance = %q", got)
	}
}

// --- UI routes ---

// TestUIRouteSkills exercises the /skills page routes against the fake
// backend: list, detail, and the create/update/delete PRG redirects.
func TestUIRouteSkills(t *testing.T) {
	f := &fakeMemory{
		skills: []Skill{
			{ID: "s1", Name: "meeting-notes", Description: "Condenses threads", Content: "You summarize…", Scope: "project", UpdatedAt: "2026-08-26T11:00:00Z"},
		},
		agents: []AgentDefinitionSummary{{ID: "a1", Name: "memory", Skills: []string{"meeting-notes"}}},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/skills", s.uiSkills)
	e.GET("/skills/new", s.uiNewSkill)
	e.GET("/skills/:id", s.uiSkill)
	e.POST("/skills", s.uiCreateSkill)
	e.POST("/skills/:id/update", s.uiUpdateSkill)
	e.POST("/skills/:id/delete", s.uiDeleteSkill)

	// list page
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "meeting-notes") {
		t.Fatalf("list page: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "1 agent") {
		t.Error("usage count missing on list page (meeting-notes used by one agent)")
	}

	// new-skill page: create form, no list
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills/new", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("new-skill status = %d", rec.Code)
	}
	newBody := rec.Body.String()
	for _, want := range []string{`action="/skills"`, `name="name"`, "Create skill", `href="/skills"`} {
		if !strings.Contains(newBody, want) {
			t.Errorf("new-skill page missing %q", want)
		}
	}
	if strings.Contains(newBody, "meeting-notes") {
		t.Error("new-skill page should not list skills")
	}

	// detail page: content + edit form + delete affordance
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills/s1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"You summarize…", `action="/skills/s1/update"`, `action="/skills/s1/delete"`, "Save changes"} {
		if !strings.Contains(body, want) {
			t.Errorf("detail page missing %q", want)
		}
	}

	// unknown skill id → whole-page error, not a broken render
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills/nope", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Skill unavailable") {
		t.Fatalf("unknown skill: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// create redirect + forwarded fields
	form := url.Values{"name": {"triage-inbox"}, "description": {"Sorts the inbox"}, "content": {"You sort messages by priority."}}
	rec = httptest.NewRecorder()
	createReq := httptest.NewRequest(http.MethodPost, "/skills", strings.NewReader(form.Encode()))
	createReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	e.ServeHTTP(rec, createReq)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("create redirect status = %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/skills?created=1" {
		t.Errorf("create location = %q", loc)
	}
	if len(f.createdSkills) != 1 {
		t.Fatalf("created = %+v", f.createdSkills)
	}
	if c := f.createdSkills[0]; c.Name != "triage-inbox" || c.Description != "Sorts the inbox" || c.Content != "You sort messages by priority." {
		t.Errorf("created skill = %+v", c)
	}

	// create failure → ?err=1
	f2 := &fakeMemory{skillErr: errTest}
	s2 := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f2}
	e2 := echo.New()
	e2.POST("/skills", s2.uiCreateSkill)
	rec = httptest.NewRecorder()
	errReq := httptest.NewRequest(http.MethodPost, "/skills", strings.NewReader(form.Encode()))
	errReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	e2.ServeHTTP(rec, errReq)
	if loc := rec.Header().Get("Location"); rec.Code != http.StatusSeeOther || loc != "/skills/new?err=backend+unreachable" {
		t.Fatalf("create failure: status=%d location=%q", rec.Code, loc)
	}

	// update redirect (name is not sent by the form, only description/content)
	form = url.Values{"description": {"New desc"}, "content": {"New content"}}
	rec = httptest.NewRecorder()
	updateReq := httptest.NewRequest(http.MethodPost, "/skills/s1/update", strings.NewReader(form.Encode()))
	updateReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	e.ServeHTTP(rec, updateReq)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("update redirect status = %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/skills/s1?updated=1" {
		t.Errorf("update location = %q", loc)
	}
	if f.updatedSkillID != "s1" {
		t.Errorf("updated id = %q, want s1", f.updatedSkillID)
	}

	// updated flash renders on the detail page
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills/s1?updated=1", nil))
	if !strings.Contains(rec.Body.String(), "Skill updated.") {
		t.Error("updated flash missing on detail page")
	}

	// delete redirect
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/skills/s1/delete", nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("delete redirect status = %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/skills?deleted=1" {
		t.Errorf("delete location = %q", loc)
	}
	if f.deletedSkillID != "s1" {
		t.Errorf("deleted id = %q, want s1", f.deletedSkillID)
	}

	// deleted flash renders on the list page
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills?deleted=1", nil))
	if !strings.Contains(rec.Body.String(), "Skill deleted.") {
		t.Error("deleted flash missing on list page")
	}
}

// TestUIRouteSkillRestore pins the un-archive surface: an archived skill shows
// its lifecycle state and both restore actions, the POST forwards the pin flag
// and redirects with a flash, and an active skill shows no restore affordance.
func TestUIRouteSkillRestore(t *testing.T) {
	f := &fakeMemory{skills: []Skill{{
		ID: "s1", Name: "agent.triage", Description: "aged out", Content: "body", Scope: "project",
		UpdatedAt: "2026-08-26T11:00:00Z",
		Metadata:  &SkillMetadata{Source: "agent", LifecycleState: "archived", Version: "1.0.0"},
	}}}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/skills/:id", s.uiSkill)
	e.GET("/skills", s.uiSkills)
	e.POST("/skills/:id/restore", s.uiRestoreSkill)

	// The archived skill is reachable from the list page itself: it renders with
	// its lifecycle badge and inline restore actions, so no id has to be typed.
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("skills list status = %d", rec.Code)
	}
	listBody := rec.Body.String()
	for _, want := range []string{"agent.triage", "Archived", `action="/skills/s1/restore"`, "Restore &amp; pin"} {
		if !strings.Contains(listBody, want) {
			t.Errorf("skills list missing %q", want)
		}
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills/s1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"Archived", "This skill is archived", `action="/skills/s1/restore"`, `name="pin"`} {
		if !strings.Contains(body, want) {
			t.Errorf("archived detail page missing %q", want)
		}
	}

	// Restore & pin: the form flag reaches memory, then PRG back to the detail page.
	form := url.Values{"pin": {"1"}}
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/skills/s1/restore", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("restore redirect status = %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/skills/s1?restored=1" {
		t.Errorf("restore location = %q", loc)
	}
	if f.restoredSkillID != "s1" || !f.restoredPinned {
		t.Errorf("restore call = id %q pin %v, want s1/true", f.restoredSkillID, f.restoredPinned)
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills/s1?restored=1", nil))
	if !strings.Contains(rec.Body.String(), "Skill restored.") {
		t.Error("restored flash missing on the detail page")
	}

	// A plain restore sends pin=false.
	f.restoredPinned = true
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/skills/s1/restore", nil))
	if f.restoredPinned {
		t.Error("restore without the pin flag must not pin")
	}

	// Restore failure: the detail page returns with the backend error, and the
	// skill is not reported as restored.
	bad := &fakeMemory{skillErr: errTest}
	sbad := &Server{cfg: Config{DefaultAgent: "memory"}, memory: bad}
	ebad := echo.New()
	ebad.POST("/skills/:id/restore", sbad.uiRestoreSkill)
	rec = httptest.NewRecorder()
	ebad.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/skills/s1/restore", nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("failed restore status = %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/skills/s1?err=backend+unreachable" {
		t.Errorf("failed restore location = %q", loc)
	}

	// An active skill has no un-archive affordance.
	active := &fakeMemory{skills: []Skill{{ID: "s2", Name: "manual", Description: "d", Content: "c", Scope: "project"}}}
	sactive := &Server{cfg: Config{DefaultAgent: "memory"}, memory: active}
	eactive := echo.New()
	eactive.GET("/skills/:id", sactive.uiSkill)
	rec = httptest.NewRecorder()
	eactive.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills/s2", nil))
	if strings.Contains(rec.Body.String(), "This skill is archived") {
		t.Error("an active skill must not show the restore section")
	}
}

// TestUIRouteSkillProposalReview exercises the review actions end to end against
// the fake backend: the panel renders, each action posts the proposal id, and
// the PRG flash confirms the outcome.
func TestUIRouteSkillProposalReview(t *testing.T) {
	f := &fakeMemory{
		skills:         []Skill{{ID: "s1", Name: "meeting-notes", Scope: "project"}},
		skillProposals: []SkillCaptureProposal{{ID: "p1", Kind: "create", Name: "diane.triage", AgentName: "diane", Status: "pending"}},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/skills", s.uiSkills)
	e.POST("/skills/proposals/:id/approve", s.uiApproveSkillCaptureProposal)
	e.POST("/skills/proposals/:id/reject", s.uiRejectSkillCaptureProposal)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "diane.triage") {
		t.Fatalf("list page: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `action="/skills/proposals/p1/approve"`) {
		t.Error("approve action missing on the list page")
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/skills/proposals/p1/approve", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/skills?proposalApproved=1" {
		t.Fatalf("approve: status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
	if f.approvedProposalID != "p1" {
		t.Errorf("approved id = %q, want p1", f.approvedProposalID)
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills?proposalApproved=1", nil))
	if !strings.Contains(rec.Body.String(), "Proposal approved and applied.") {
		t.Error("approved flash missing on the list page")
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/skills/proposals/p1/reject", nil))
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/skills?proposalRejected=1" {
		t.Fatalf("reject: status=%d location=%q", rec.Code, rec.Header().Get("Location"))
	}
	if f.rejectedProposalID != "p1" {
		t.Errorf("rejected id = %q, want p1", f.rejectedProposalID)
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills?proposalRejected=1", nil))
	if !strings.Contains(rec.Body.String(), "Proposal rejected.") {
		t.Error("rejected flash missing on the list page")
	}
}

// TestSkillProposalApproveFailureStaysPending pins the failure contract: a
// failed approve (the security scan can still block it server-side) redirects
// with an error and the re-rendered panel still shows the proposal as pending —
// never as approved.
func TestSkillProposalApproveFailureStaysPending(t *testing.T) {
	f := &fakeMemory{
		skillProposals:     []SkillCaptureProposal{{ID: "p1", Kind: "create", Name: "diane.triage", Status: "pending"}},
		approveProposalErr: errTest,
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/skills", s.uiSkills)
	e.POST("/skills/proposals/:id/approve", s.uiApproveSkillCaptureProposal)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/skills/proposals/p1/approve", nil))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if loc != "/skills?err=backend+unreachable" {
		t.Fatalf("location = %q, want the error redirect", loc)
	}
	if strings.Contains(loc, "proposalApproved") {
		t.Error("a failed approve must not redirect to the approved flash")
	}
	if f.approvedProposalID != "" {
		t.Errorf("approved id = %q, want none", f.approvedProposalID)
	}

	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, loc, nil))
	body := rec.Body.String()
	if !strings.Contains(body, "diane.triage") || !strings.Contains(body, "Pending") {
		t.Error("failed approve: proposal must still render as pending")
	}
	if !strings.Contains(body, "backend unreachable") {
		t.Error("failed approve: the error must be surfaced")
	}
	if strings.Contains(body, "Proposal approved") {
		t.Error("failed approve: the page must not claim the proposal was approved")
	}
}

// --- status filter + limit (history view, honest counts) ---

// TestNewSkillProposalQuery pins the filter validation: an absent or unknown
// status is the pending inbox, and every unusable limit is replaced before the
// request and explained rather than silently swapped.
func TestNewSkillProposalQuery(t *testing.T) {
	tests := []struct {
		name      string
		status    string
		limit     string
		wantStat  string
		wantLimit int
		wantNote  string // substring of the note; "" means no note
	}{
		{name: "defaults", wantStat: proposalStatusPending, wantLimit: 50},
		{name: "applied 25", status: "applied", limit: "25", wantStat: proposalStatusApplied, wantLimit: 25},
		{name: "all 100", status: "all", limit: "100", wantStat: proposalStatusAll, wantLimit: 100},
		{name: "status upper and padded", status: " FAILED ", wantStat: proposalStatusFailed, wantLimit: 50},
		{name: "unknown status is pending", status: "bogus", wantStat: proposalStatusPending, wantLimit: 50},
		{name: "limit not a number", limit: "abc", wantStat: proposalStatusPending, wantLimit: 50, wantNote: "not a number"},
		{name: "limit zero", limit: "0", wantStat: proposalStatusPending, wantLimit: 50, wantNote: "showing up to 50"},
		{name: "limit negative", limit: "-5", wantStat: proposalStatusPending, wantLimit: 50, wantNote: "showing up to 50"},
		{name: "limit above the server ceiling", limit: "500", wantStat: proposalStatusPending, wantLimit: 200, wantNote: "at most 200"},
		{name: "limit at the server ceiling", limit: "200", wantStat: proposalStatusPending, wantLimit: 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q := newSkillProposalQuery(tt.status, tt.limit)
			if q.Status != tt.wantStat || q.Limit != tt.wantLimit {
				t.Fatalf("query = %+v, want status=%s limit=%d", q, tt.wantStat, tt.wantLimit)
			}
			if tt.wantNote == "" && q.LimitNote != "" {
				t.Errorf("unexpected limit note %q", q.LimitNote)
			}
			if tt.wantNote != "" && !strings.Contains(q.LimitNote, tt.wantNote) {
				t.Errorf("limit note = %q, want it to contain %q", q.LimitNote, tt.wantNote)
			}
		})
	}
}

// TestSkillProposalsHrefKeepsFilterState pins that both filter dimensions ride
// in the query string, so switching status cannot drop the limit and vice
// versa.
func TestSkillProposalsHrefKeepsFilterState(t *testing.T) {
	if got, want := skillProposalsHref(proposalStatusApplied, 25), "/skills?limit=25&status=applied"; got != want {
		t.Errorf("href = %q, want %q", got, want)
	}
}

// TestSkillProposalCountLabel pins the honest count line. memory returns no
// total, so a full page must say "the most recent N" and point at the filter —
// "showing all 50" would be a lie whenever more proposals exist.
func TestSkillProposalCountLabel(t *testing.T) {
	full := skillProposalCountLabel(50, 50)
	if !strings.Contains(full, "the most recent 50") {
		t.Errorf("full page label = %q, want the most-recent wording", full)
	}
	if !strings.Contains(full, "narrow the status filter") {
		t.Errorf("full page label = %q, want the narrowing hint", full)
	}
	if strings.Contains(full, "Showing all") {
		t.Errorf("a full page must not claim it shows everything: %q", full)
	}

	short := skillProposalCountLabel(3, 50)
	if want := "Showing all 3 proposals."; short != want {
		t.Errorf("short page label = %q, want %q", short, want)
	}
	if strings.Contains(short, "narrow") {
		t.Errorf("a short page needs no narrowing hint: %q", short)
	}
	if got := skillProposalCountLabel(1, 50); got != "Showing all 1 proposal." {
		t.Errorf("singular label = %q", got)
	}
}

// TestRenderSkillProposalsPanelFilters pins the control strip: every status
// filter and every page size is a link, each link carries the other filter's
// current value, and the active choices are marked.
func TestRenderSkillProposalsPanelFilters(t *testing.T) {
	q := newSkillProposalQuery("applied", "25")
	html := renderHTML(t, skillProposalsPanel(nil, nil, q))

	for _, want := range []string{
		// Every status filter, each keeping limit=25.
		`href="/skills?limit=25&amp;status=pending"`,
		`href="/skills?limit=25&amp;status=applied"`,
		`href="/skills?limit=25&amp;status=rejected"`,
		`href="/skills?limit=25&amp;status=failed"`,
		`href="/skills?limit=25&amp;status=all"`,
		// Every page size, each keeping status=applied.
		`href="/skills?limit=25&amp;status=applied"`,
		`href="/skills?limit=50&amp;status=applied"`,
		`href="/skills?limit=100&amp;status=applied"`,
		`href="/skills?limit=200&amp;status=applied"`,
		"Per page",
		`aria-current="page"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("filter strip missing %q", want)
		}
	}

	// The empty applied history names its own filter instead of borrowing the
	// pending inbox copy.
	if !strings.Contains(html, "No proposals have been applied yet") {
		t.Error("applied empty state missing")
	}
	if strings.Contains(html, "No skill proposals are waiting for review") {
		t.Error("the applied filter must not render the pending empty copy")
	}
}

// TestRenderSkillProposalsPanelHistory pins the read-only history rows: the
// outcome and its provenance render, and no review control does.
func TestRenderSkillProposalsPanelHistory(t *testing.T) {
	q := newSkillProposalQuery("applied", "50")
	html := renderHTML(t, skillProposalsPanel([]SkillCaptureProposal{{
		ID: "p7", Kind: "patch", Name: "diane.triage", AgentName: "diane",
		Description: "Adds a triage step", BaseSkillID: "s9", Source: "capture",
		Status: proposalStatusApplied, AutoApplied: true, Confidence: 0.91,
		Evidence: "three runs converged", CreatedAt: "2026-08-26T10:00:00Z",
		Findings: []SkillCaptureFinding{{Severity: "warning", Code: "missing_heading", Message: "add a heading"}},
	}}, nil, q))

	for _, want := range []string{
		"diane.triage", "Patch", "Applied", "Auto-applied",
		"diane", "source capture", `proposal <span class="font-mono">p7`, `base skill <span class="font-mono">s9`,
		"2026-08-26", // created time
		"three runs converged", "missing_heading", "add a heading",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("history row missing %q", want)
		}
	}
	// History is read-only: no approve/reject affordance anywhere in the panel.
	for _, notWant := range []string{`action="/skills/proposals/`, ">Approve</button>", ">Reject</button>"} {
		if strings.Contains(html, notWant) {
			t.Errorf("history rows must not offer %q", notWant)
		}
	}

	// A full page of history reports "the most recent N", and the status filter
	// is the documented way to go deeper.
	rows := make([]SkillCaptureProposal, 0, 50)
	for i := 0; i < 50; i++ {
		rows = append(rows, SkillCaptureProposal{ID: "p" + strconv.Itoa(i), Status: proposalStatusApplied, Name: "s"})
	}
	full := renderHTML(t, skillProposalsPanel(rows, nil, q))
	if !strings.Contains(full, "the most recent 50 proposals") || !strings.Contains(full, "narrow the status filter") {
		t.Error("a full history page must not claim to show everything")
	}
}

// chipHrefRE matches a rendered filter/limit chip link, e.g.
// href="/skills?limit=25&amp;status=applied".
var chipHrefRE = regexp.MustCompile(`href="(/skills\?limit=\d+&amp;status=[a-z]+)"`)

// TestSkillProposalFilterChipsDriveTheList is the affordance test for the
// control strip: every chip rendered on the page is pulled back out of the HTML
// and driven through the real handler, and the client must receive exactly that
// status and limit. Deleting a chip shrinks the rendered set (the expected set
// below is hardcoded, not derived from the production slice, so a missing chip
// fails), and a chip whose href the handler ignores fails the navigation
// assertion — which is the failure mode a markup-only test cannot see.
func TestSkillProposalFilterChipsDriveTheList(t *testing.T) {
	f := &fakeMemory{
		skills: []Skill{{ID: "s1", Name: "meeting-notes", Scope: "project"}},
		skillProposals: []SkillCaptureProposal{
			{ID: "p1", Name: "pending-one", Status: proposalStatusPending},
			{ID: "p2", Name: "applied-one", Status: proposalStatusApplied},
			{ID: "p3", Name: "rejected-one", Status: proposalStatusRejected},
			{ID: "p4", Name: "failed-one", Status: proposalStatusFailed},
		},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/skills", s.uiSkills)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills?status=applied&limit=25", nil))
	page := rec.Body.String()

	// key is "<limit>/<status>"; value is the href the page rendered.
	chips := map[string]string{}
	for _, m := range chipHrefRE.FindAllStringSubmatch(page, -1) {
		href := strings.ReplaceAll(m[1], "&amp;", "&")
		q, err := url.Parse(href)
		if err != nil {
			t.Fatalf("rendered href %q: %v", href, err)
		}
		chips[q.Query().Get("limit")+"/"+q.Query().Get("status")] = href
	}

	// Hardcoded on purpose: 5 status chips carrying limit=25, plus the four
	// page sizes carrying status=applied (25/applied is the overlap).
	want := []string{
		"25/pending", "25/applied", "25/rejected", "25/failed", "25/all",
		"50/applied", "100/applied", "200/applied",
	}
	for _, key := range want {
		if _, ok := chips[key]; !ok {
			t.Errorf("no chip drives %s (rendered: %v)", key, chips)
		}
	}
	if len(chips) != len(want) {
		t.Errorf("rendered %d distinct chips, want %d: %v", len(chips), len(want), chips)
	}

	// Navigation seam: follow each rendered href through the handler and assert
	// it reaches memory as exactly that filter state.
	for _, key := range want {
		href, ok := chips[key]
		if !ok {
			continue
		}
		parts := strings.SplitN(key, "/", 2)
		wantLimit, err := strconv.Atoi(parts[0])
		if err != nil {
			t.Fatalf("bad key %q: %v", key, err)
		}
		wantStatus := parts[1]

		f.proposalListStatus, f.proposalListLimit = "", 0
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, href, nil))
		if f.proposalListStatus != wantStatus || f.proposalListLimit != wantLimit {
			t.Errorf("%s (href %s): client saw status=%q limit=%d, want %q/%d",
				key, href, f.proposalListStatus, f.proposalListLimit, wantStatus, wantLimit)
		}
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", key, rec.Code)
		}
	}
}

// TestSkillProposalHistoryRowRendersReadOnly is the inverse affordance check at
// the page level: rendering a settled row through the shipped panel must not
// surface a review form. Deleting the read-only branch (rendering every row as
// reviewable) fails here.
func TestSkillProposalHistoryRowRendersReadOnly(t *testing.T) {
	q := newSkillProposalQuery("rejected", "50")
	html := renderHTML(t, skillProposalsPanel([]SkillCaptureProposal{{
		ID: "p3", Kind: "create", Name: "diane.old", Status: proposalStatusRejected, Source: "capture",
	}}, nil, q))
	if !strings.Contains(html, "Rejected") {
		t.Error("rejected row missing its outcome badge")
	}
	if strings.Contains(html, `action="/skills/proposals/`) {
		t.Error("a settled row must not render a review form")
	}
}

// TestUIRouteSkillsProposalFilterAndLimit drives the page end to end: the
// validated filter reaches the client exactly as asked (asserted on the fake's
// recorded arguments, i.e. the outgoing request), the history view is
// read-only, and every limit fallback is both applied before the call and said
// out loud on the page.
func TestUIRouteSkillsProposalFilterAndLimit(t *testing.T) {
	f := &fakeMemory{
		skills: []Skill{{ID: "s1", Name: "meeting-notes", Scope: "project"}},
		skillProposals: []SkillCaptureProposal{
			{ID: "p1", Kind: "create", Name: "diane.triage", Status: proposalStatusPending},
			{ID: "p2", Kind: "patch", Name: "diane.summary", BaseSkillID: "s1", Status: proposalStatusApplied},
			{ID: "p3", Kind: "create", Name: "diane.old", Status: proposalStatusRejected},
		},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/skills", s.uiSkills)

	// Default: the pending inbox at memory's own default limit.
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills", nil))
	if f.proposalListStatus != proposalStatusPending || f.proposalListLimit != defaultSkillProposalLimit {
		t.Fatalf("default request = status %q limit %d, want pending/%d", f.proposalListStatus, f.proposalListLimit, defaultSkillProposalLimit)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `action="/skills/proposals/p1/approve"`) {
		t.Error("pending inbox lost its review controls")
	}
	if strings.Contains(body, "diane.summary") {
		t.Error("the pending filter must not render applied history")
	}

	// status=applied&limit=25 reaches the client verbatim.
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills?status=applied&limit=25", nil))
	if f.proposalListStatus != proposalStatusApplied || f.proposalListLimit != 25 {
		t.Fatalf("filtered request = status %q limit %d, want applied/25", f.proposalListStatus, f.proposalListLimit)
	}
	body = rec.Body.String()
	if !strings.Contains(body, "diane.summary") || !strings.Contains(body, `base skill <span class="font-mono">s1`) {
		t.Error("applied history row missing")
	}
	if strings.Contains(body, `action="/skills/proposals/`) {
		t.Error("history rows must not carry review controls")
	}
	if strings.Contains(body, "diane.triage") {
		t.Error("the applied filter must not render pending rows")
	}
	// Switching status keeps the chosen limit.
	if !strings.Contains(body, `href="/skills?limit=25&amp;status=pending"`) {
		t.Error("status links must keep the limit")
	}

	// Limits: an unusable value is replaced before the request and announced.
	tests := []struct {
		raw  string
		want int
		note string
	}{
		{"abc", 50, "not a number"},
		{"0", 50, "showing up to 50"},
		{"-5", 50, "showing up to 50"},
		{"500", 200, "at most 200"},
	}
	for _, tt := range tests {
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills?status=all&limit="+url.QueryEscape(tt.raw), nil))
		if f.proposalListLimit != tt.want {
			t.Errorf("limit %q: client saw %d, want %d", tt.raw, f.proposalListLimit, tt.want)
		}
		if !strings.Contains(rec.Body.String(), tt.note) {
			t.Errorf("limit %q: page does not say %q", tt.raw, tt.note)
		}
	}
}

// --- Load insights ---

func TestGetSkillInsights(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"since":"2026-11-05T00:00:00Z","until":"2026-12-04T23:59:59.999999999Z",
			"totals":{"loads":7,"skillsLoaded":1,"agents":1},
			"daily":[{"day":"2026-12-03","loads":4},{"day":"2026-12-04","loads":3}],
			"bySkill":[{"skillId":"s1","name":"code-review","loads":7,"agents":1,"lastLoadedAt":"2026-12-04T10:00:00Z"}],
			"byAgent":[
				{"agentDefinitionId":"a1","agentName":"review","loads":5,"skills":1},
				{"agentDefinitionId":"","agentName":"","loads":2,"skills":1}
			],
			"bySource":[{"source":"agent-tool","loads":5},{"source":"mcp-get","loads":2}],
			"neverLoaded":[{"skillId":"s2","name":"house-style"}]
		}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	report, err := m.GetSkillInsights(context.Background(), "s1", 30)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/projects/proj-1/skills/insights" {
		t.Errorf("path = %q", gotPath)
	}
	q, err := url.ParseQuery(gotQuery)
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("skillId") != "s1" {
		t.Errorf("skillId = %q, want s1", q.Get("skillId"))
	}
	since, err := time.Parse(time.RFC3339, q.Get("since"))
	if err != nil {
		t.Fatalf("since = %q: %v", q.Get("since"), err)
	}
	until, err := time.Parse(time.RFC3339, q.Get("until"))
	if err != nil {
		t.Fatalf("until = %q: %v", q.Get("until"), err)
	}
	// A 30-day window is 29 days of difference, inclusive of both ends.
	if got := until.Sub(since); got != 29*24*time.Hour {
		t.Errorf("window = %v, want 29 days", got)
	}

	if report.Totals.Loads != 7 || report.Totals.SkillsLoaded != 1 || report.Totals.Agents != 1 {
		t.Errorf("totals = %+v", report.Totals)
	}
	if len(report.BySkill) != 1 || report.BySkill[0].Name != "code-review" || report.BySkill[0].LastLoadedAt == "" {
		t.Errorf("bySkill = %+v", report.BySkill)
	}
	if len(report.ByAgent) != 2 || report.ByAgent[1].AgentDefinitionID != "" {
		t.Errorf("byAgent = %+v", report.ByAgent)
	}
	if len(report.NeverLoaded) != 1 || report.NeverLoaded[0].Name != "house-style" {
		t.Errorf("neverLoaded = %+v", report.NeverLoaded)
	}

	// The project-wide read omits skillId entirely.
	gotQuery = ""
	if _, err := m.GetSkillInsights(context.Background(), "", 7); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(gotQuery, "skillId") {
		t.Errorf("project read must not send skillId: %q", gotQuery)
	}
}

func TestGetSkillInsightsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":{"code":"upstream","message":"down"}}`)
	}))
	defer srv.Close()
	if _, err := NewMemoryClient(srv.URL, "proj").GetSkillInsights(context.Background(), "", 30); err == nil {
		t.Fatal("want error, got nil")
	}
}

// TestSkillInsightsWindow pins the page-side normalisation: the API rejects a
// window it does not understand, so the page never forwards one a person could
// produce by editing the URL.
func TestSkillInsightsWindow(t *testing.T) {
	if got := parseSkillInsightsDays(""); got != 30 {
		t.Errorf("default = %d, want 30", got)
	}
	for _, ok := range []int{7, 30, 90} {
		if got := parseSkillInsightsDays(strconv.Itoa(ok)); got != ok {
			t.Errorf("parse %d = %d", ok, got)
		}
	}
	for _, bad := range []string{"abc", "0", "-7", "366", "1000"} {
		if got := parseSkillInsightsDays(bad); got != skillInsightsDefaultDays {
			t.Errorf("parse %q = %d, want the default", bad, got)
		}
	}

	// The switcher keeps the proposals filter, so changing the window does not
	// silently reset the panel above the table.
	href := skillInsightsHref("/skills", 7, newSkillProposalQuery("applied", "100"))
	for _, want := range []string{"days=7", "status=applied", "limit=100"} {
		if !strings.Contains(href, want) {
			t.Errorf("href %q missing %q", href, want)
		}
	}
	// The default state adds nothing but the window.
	if got := skillInsightsHref("/skills", 30, newSkillProposalQuery("", "")); got != "/skills?days=30" {
		t.Errorf("href = %q", got)
	}
}

// TestVisibleSkillCount pins the strip's denominator: archived skills stay in
// the table but are not part of the set the report counts over.
func TestVisibleSkillCount(t *testing.T) {
	skills := []Skill{
		{Name: "active"},
		{Name: "archived", Metadata: &SkillMetadata{LifecycleState: "archived"}},
		{Name: "another"},
	}
	if got := visibleSkillCount(skills); got != 2 {
		t.Errorf("visibleSkillCount = %d, want 2", got)
	}
	if got := visibleSkillCount(nil); got != 0 {
		t.Errorf("visibleSkillCount(nil) = %d, want 0", got)
	}
}

// TestUIRouteSkillsInsights exercises the two pages that carry the numbers: the
// list page's project report and the detail page's scoped one. The report is the
// fake's, so these pin the plumbing (which skill each page asks for, what it
// renders) rather than arithmetic the server owns.
func TestUIRouteSkillsInsights(t *testing.T) {
	report := &SkillInsights{
		Since:  "2026-11-05T00:00:00Z",
		Until:  "2026-12-04T23:59:59Z",
		Totals: SkillLoadTotals{Loads: 412, SkillsLoaded: 1, Agents: 2},
		Daily: []SkillLoadDay{
			{Day: "2026-12-03", Loads: 4},
			{Day: "2026-12-04", Loads: 9},
		},
		BySkill: []SkillLoadBySkill{
			{SkillID: "s1", Name: "meeting-notes", Loads: 412, Agents: 2, LastLoadedAt: "2026-12-04T10:00:00Z"},
		},
		ByAgent: []SkillLoadByAgent{
			{AgentDefinitionID: "a1", AgentName: "review", Loads: 380, Skills: 1},
			{AgentDefinitionID: "", AgentName: "", Loads: 32, Skills: 1},
		},
		BySource: []SkillLoadBySource{
			{Source: "agent-tool", Loads: 380},
			{Source: "mcp-get", Loads: 32},
		},
		NeverLoaded: []SkillNeverLoaded{{SkillID: "s2", Name: "house-style"}},
	}
	f := &fakeMemory{
		skills: []Skill{
			{ID: "s1", Name: "meeting-notes", Description: "Condenses threads", Scope: "project", UpdatedAt: "2026-08-26T11:00:00Z"},
			{ID: "s2", Name: "house-style", Description: "Voice rules", Scope: "global", UpdatedAt: "2026-08-26T11:00:00Z"},
			// Archived, so it is listed but not part of the report's visible set
			// (the same selection neverLoaded uses): "1 of 2", not "1 of 3".
			{ID: "s3", Name: "old-checklist", Scope: "project", UpdatedAt: "2026-08-01T11:00:00Z",
				Metadata: &SkillMetadata{LifecycleState: "archived"}},
		},
		agents:        []AgentDefinitionSummary{{ID: "a1", Name: "review", Skills: []string{"meeting-notes"}}},
		skillInsights: report,
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/skills", s.uiSkills)
	e.GET("/skills/:id", s.uiSkill)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills?days=7", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`data-testid="skills-insights"`,
		`data-testid="skills-insights-stats"`,
		"412",         // the window total
		"1 of 2",      // skills loaded of visible
		"last 7 days", // the window the report was asked for
		`data-testid="skills-never-loaded"`,
		"house-style",               // the never-loaded name
		`data-window="7"`,           // the switcher
		`data-testid="skill-loads"`, // the table column
		"+32 external MCP loads",    // the unattributed bucket, named
	} {
		if !strings.Contains(body, want) {
			t.Errorf("list page missing %q", want)
		}
	}
	// The list page asks for the project, never a skill.
	if len(f.insightsCalls) != 1 || f.insightsCalls[0] != "" {
		t.Errorf("insights calls = %v, want one project-wide read", f.insightsCalls)
	}

	// Detail page: the panel is scoped to this skill, and the by-agent split
	// labels the unattributed bucket instead of dropping it.
	f.insightsCalls = nil
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills/s1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status = %d", rec.Code)
	}
	body = rec.Body.String()
	for _, want := range []string{
		`data-testid="skill-loads-panel"`,
		`data-testid="skill-loads-total"`,
		"External MCP / system",
		"agent-tool",
		"mcp-get",
		`data-testid="skill-loads-by-agent"`,
		`data-testid="skill-loads-by-source"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("detail page missing %q", want)
		}
	}
	if len(f.insightsCalls) != 1 || f.insightsCalls[0] != "s1" {
		t.Errorf("detail insights calls = %v, want the skill's id", f.insightsCalls)
	}

	// A failed insights read degrades its panel: the list and its rows still
	// render, and the page says the numbers are missing rather than looking
	// like a skill nobody loads.
	f.insightsCalls = nil
	f.insightsErr = errTest
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("degraded list status = %d", rec.Code)
	}
	body = rec.Body.String()
	if !strings.Contains(body, `data-testid="skills-insights-error"`) {
		t.Error("degraded list missing the insights error notice")
	}
	if !strings.Contains(body, "meeting-notes") || !strings.Contains(body, "house-style") {
		t.Error("degraded list must still render the skills")
	}
	if strings.Contains(body, `data-testid="skills-never-loaded"`) {
		t.Error("a failed read must not claim skills are never loaded")
	}
	// Same for the per-row number: an unanswered read is a dash, never "Never"
	// and never a zero, so no row reads as a skill nobody loads.
	if !strings.Contains(body, `data-loads="unknown"`) {
		t.Error("degraded list should mark the loads cell unknown")
	}
	if strings.Contains(body, `data-loads="0"`) {
		t.Error("a failed read must not mark any row as never loaded")
	}

	// A failed SKILLS list hides the strip entirely: "N of M visible skills" is
	// a claim about a set the page could not read.
	f.insightsErr = nil
	f.skillErr = errTest
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills", nil))
	body = rec.Body.String()
	if strings.Contains(body, `data-testid="skills-insights"`) {
		t.Error("a failed skills list must not render the load strip")
	}
	if !strings.Contains(body, "Failed to load skills") {
		t.Error("a failed skills list should still render the page error")
	}
}
