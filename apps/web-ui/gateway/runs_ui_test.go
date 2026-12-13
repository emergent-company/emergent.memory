package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
)

func TestRunMessageText(t *testing.T) {
	cases := []struct {
		name    string
		content map[string]any
		want    string
	}{
		{"nil content", nil, ""},
		{"empty", map[string]any{}, ""},
		{"plain text", map[string]any{"text": "  hello world  "}, "hello world"},
		{"text with function_calls keeps the text", map[string]any{"text": "searching…", "function_calls": []any{map[string]any{"name": "web_search"}}}, "searching…"},
		{"adk parts with text", map[string]any{"parts": []any{map[string]any{"text": "part one"}, map[string]any{"text": "part two"}}}, "part one\npart two"},
		{"adk parts with functionCall", map[string]any{"parts": []any{map[string]any{"functionCall": map[string]any{"name": "read_file", "args": "{}"}}}}, "called read_file"},
		{"parts with functionResponse", map[string]any{"parts": []any{map[string]any{"functionResponse": map[string]any{"name": "read_file"}}}}, ""},
		{"non-text keys only", map[string]any{"function_responses": []any{map[string]any{"name": "read_file"}}}, ""},
	}
	for _, c := range cases {
		if got := runMessageText(c.content); got != c.want {
			t.Errorf("%s: runMessageText = %q, want %q", c.name, got, c.want)
		}
	}
}

// sampleRunFull builds a realistic AgentRunFull for render tests.
func sampleRunFull() *AgentRunFull {
	completed := time.Now().Add(-25 * time.Minute).Format(time.RFC3339)
	now := time.Now()
	t1 := now.Add(-3 * time.Minute).Format(time.RFC3339)
	t2 := now.Add(-2 * time.Minute).Format(time.RFC3339)
	t3 := now.Add(-time.Minute).Format(time.RFC3339)
	msg := "API key invalid"
	return &AgentRunFull{
		Run: &ScheduledAgentRun{
			ID:           "run-42",
			AgentID:      "a1",
			AgentName:    "Daily briefing",
			Status:       "failed",
			StartedAt:    now.Add(-30 * time.Minute).Format(time.RFC3339),
			CompletedAt:  &completed,
			Summary:      map[string]any{"summary": "digest ready"},
			ErrorMessage: &msg,
		},
		Messages: []*AgentRunMessage{
			{ID: "m1", Role: "user", Content: map[string]any{"text": "Summarize yesterday"}, CreatedAt: t1},
			{ID: "m2", Role: "assistant", Content: map[string]any{"text": "Let me check", "function_calls": []any{map[string]any{"name": "web_search"}}}, CreatedAt: t2},
			{ID: "m3", Role: "tool", Content: map[string]any{"function_responses": []any{map[string]any{"name": "web_search"}}}, CreatedAt: t3},
		},
		ToolCalls: []*AgentRunToolCall{
			{ID: "tc1", ToolName: "web_search", Status: "completed", Output: map[string]any{"result": "3 hits"}, CreatedAt: t3},
		},
	}
}

func TestRenderRunPage(t *testing.T) {
	html := renderHTML(t, RunPage(runPageData{Run: sampleRunFull()}))
	for _, want := range []string{
		"Session", "Daily briefing",
		"failed", // status badge
		"This run failed: API key invalid",
		"digest ready",
		"run-42",
		`href="/agents/a1"`, // breadcrumb back to the run's agent
		`data-run="run-42"`, // transcript shell handed to chat.js
		`id="chat-messages"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("run page missing %q", want)
		}
	}
	// Chat client scripts load once from the shell (ui.templ) — never inside
	// the swapped #chat-root fragment, so RunPage must not emit chat.js.
	if strings.Contains(html, `src="/assets/js/chat.js`) {
		t.Error("run page must not emit the chat client scripts (they load once from the shell)")
	}
	// The transcript body is client-rendered: no server chat bubbles, and no
	// question/respond flow or old debug transcript chrome.
	for _, gone := range []string{
		"chat chat-end", "chat-bubble", "memory-md", ">no text</p>",
		"Continue", "Answered questions", "respond",
		"Transcript", "Summary", "Run unavailable", "tracking-wide uppercase",
	} {
		if strings.Contains(html, gone) {
			t.Errorf("run page must not contain %q", gone)
		}
	}
}

// TestRenderRunPageMetadata asserts the trace-derived header metadata renders
// when present (model, tokens, trigger source, parent run, trace link) and is
// hidden when absent.
func TestRenderRunPageMetadata(t *testing.T) {
	full := sampleRunFull()
	full.Run.TriggerSource = strPtr("manual")
	full.ParentRun = &ScheduledAgentRun{ID: "run-41", AgentName: "Daily briefing"}
	data := runPageData{
		Run: full,
		Trace: runTraceMeta{
			TraceID:      "tr_1",
			Model:        "deepseek-v4",
			InputTokens:  10,
			OutputTokens: 20,
		},
	}
	html := renderHTML(t, RunPage(data))
	for _, want := range []string{
		"deepseek-v4", "10 in · 20 out",
		"manual", // trigger source
		"Resumed from", `href="/runs/run-41"`,
		"View trace", `href="/sessions/run-42"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("run metadata header missing %q", want)
		}
	}

	// Without a trace (and without trigger/parent), those badges vanish.
	htmlBare := renderHTML(t, RunPage(runPageData{Run: sampleRunFull()}))
	for _, gone := range []string{
		"deepseek-v4", " in · ", "manual", "Resumed from", "View trace",
	} {
		if strings.Contains(htmlBare, gone) {
			t.Errorf("bare run page must not contain %q", gone)
		}
	}
}

func TestRenderRunPageError(t *testing.T) {
	html := renderHTML(t, RunPage(runPageData{LoadErr: errTest}))
	if !strings.Contains(html, "Run unavailable") {
		t.Error("load error state missing")
	}
}

// TestUIRunRoute exercises GET /runs/:runId against the fake backend: the run
// page shell renders (metadata header + client-rendered transcript mount), and
// an unknown run renders the whole-page error.
func TestUIRunRoute(t *testing.T) {
	f := &fakeMemory{
		runFull: sampleRunFull(),
		agentRuns: map[string]*AgentRun{
			"run-42": {TraceID: "tr_1", Spans: []TraceSpan{{Model: "deepseek-v4", InputTokens: 10, OutputTokens: 20}}},
		},
	}
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/runs/:runId", s.uiRun)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/runs/run-42", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Session", "Daily briefing",
		`data-run="run-42"`, `id="chat-messages"`,
		"deepseek-v4", "10 in · 20 out", "View trace",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("run route missing %q", want)
		}
	}

	// unknown run → whole-page error state, not a broken render
	f2 := &fakeMemory{runFullErr: errTest}
	s2 := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f2}
	e2 := echo.New()
	e2.GET("/runs/:runId", s2.uiRun)
	rec = httptest.NewRecorder()
	e2.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/runs/nope", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Run unavailable") {
		t.Fatalf("unknown run: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestRunTraceMetaFromRun(t *testing.T) {
	cases := []struct {
		name string
		run  *AgentRun
		want runTraceMeta
	}{
		{"nil run", nil, runTraceMeta{}},
		{"empty run", &AgentRun{}, runTraceMeta{}},
		{"trace id only", &AgentRun{TraceID: "tr_1"}, runTraceMeta{TraceID: "tr_1"}},
		{"model from first span naming one", &AgentRun{
			TraceID: "tr_1",
			Spans: []TraceSpan{
				{Name: "root"}, // no model
				{Name: "call_llm", Model: "deepseek-v4", InputTokens: 10, OutputTokens: 20}, // first with a model
				{Name: "call_llm", Model: "gpt-x", InputTokens: 30, OutputTokens: 40},       // later model ignored
			},
		}, runTraceMeta{TraceID: "tr_1", Model: "deepseek-v4", InputTokens: 40, OutputTokens: 60}},
	}
	for _, c := range cases {
		if got := runTraceMetaFromRun(c.run); got != c.want {
			t.Errorf("%s: runTraceMetaFromRun = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestRunDurationSeconds(t *testing.T) {
	start := "2026-08-26T08:00:00Z"
	finished := "2026-08-26T08:05:30Z"
	cases := []struct {
		name string
		run  *ScheduledAgentRun
		want float64
	}{
		{"nil run", nil, 0},
		{"valid pair", &ScheduledAgentRun{StartedAt: start, CompletedAt: &finished}, 330},
		{"missing completed", &ScheduledAgentRun{StartedAt: start}, 0},
		{"empty completed", &ScheduledAgentRun{StartedAt: start, CompletedAt: strPtr("")}, 0},
		{"missing started", &ScheduledAgentRun{CompletedAt: &finished}, 0},
		{"unparseable started", &ScheduledAgentRun{StartedAt: "yesterday", CompletedAt: &finished}, 0},
		{"unparseable completed", &ScheduledAgentRun{StartedAt: start, CompletedAt: strPtr("tomorrow")}, 0},
	}
	for _, c := range cases {
		if got := runDurationSeconds(c.run); got != c.want {
			t.Errorf("%s: runDurationSeconds = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestRenderScheduleDetailRunsSection asserts the schedule detail page lists
// recent runs linking to /runs/{id}, with an empty state before any run.
func TestRenderScheduleDetailRunsSection(t *testing.T) {
	data := scheduleDetailData{
		Agent: &ScheduledAgent{ID: "a1", Name: "Daily briefing", CronSchedule: "0 0 8 * * *", Enabled: true, UpdatedAt: time.Now().Add(-time.Hour).Format(time.RFC3339)},
		Runs: []ScheduledAgentRun{
			{ID: "run-1", AgentID: "a1", Status: "completed", StartedAt: time.Now().Add(-30 * time.Minute).Format(time.RFC3339), CompletedAt: strPtr(time.Now().Add(-28 * time.Minute).Format(time.RFC3339)), Summary: map[string]any{"summary": "digest"}},
			{ID: "run-2", AgentID: "a1", Status: "failed", StartedAt: time.Now().Add(-2 * time.Hour).Format(time.RFC3339), ErrorMessage: strPtr("boom")},
		},
	}
	html := renderHTML(t, ScheduleDetailPage(data))
	for _, want := range []string{
		"Latest runs",
		`href="/runs/run-1"`, `href="/runs/run-2"`,
		"completed", "failed",
		"digest",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("runs section missing %q", want)
		}
	}

	// empty state
	htmlEmpty := renderHTML(t, ScheduleDetailPage(scheduleDetailData{Agent: data.Agent}))
	if !strings.Contains(htmlEmpty, "No runs yet") {
		t.Error("empty runs state missing")
	}
	if strings.Contains(htmlEmpty, `href="/runs/`) {
		t.Error("empty runs state must not render run rows")
	}
}

// TestRenderRunPageFailureClassFallback asserts the run page explains a failure
// even when the run has no error_message and only a failure class.
func TestRenderRunPageFailureClassFallback(t *testing.T) {
	full := sampleRunFull()
	full.Run.ErrorMessage = nil
	full.Run.FailureClass = strPtr("deterministic")
	html := renderHTML(t, RunPage(runPageData{Run: full}))
	if !strings.Contains(html, "This run failed: The agent hit an unrecoverable error") {
		t.Errorf("run page missing failure-class fallback:\n%s", html)
	}
}

// TestRenderRunPageCancelledHasNoFailureAlert pins that a cancelled run never
// renders "This run failed": its status badge already says cancelled, even when
// the executor recorded an error message for the cancellation.
func TestRenderRunPageCancelledHasNoFailureAlert(t *testing.T) {
	full := sampleRunFull()
	full.Run.Status = "cancelled"
	full.Run.ErrorMessage = strPtr("cancelled by the user")
	html := renderHTML(t, RunPage(runPageData{Run: full}))
	if strings.Contains(html, "This run failed") {
		t.Errorf("cancelled run must not render a failure alert:\n%s", html)
	}
	if strings.Contains(html, "cancelled by the user") {
		t.Errorf("cancelled run must not render the recorded error:\n%s", html)
	}
}

// TestRunViewTraceTargetRendersTheRun pins the link's destination, not just its
// label: the run page's "View trace" href is /sessions/<run id>, and that route
// serves a run id, so following it renders that run's timeline and trace rather
// than a conversation-shaped page that cannot resolve the id.
func TestRunViewTraceTargetRendersTheRun(t *testing.T) {
	f := (&fakeMemory{
		runFull: sampleRunFull(),
		agentRuns: map[string]*AgentRun{
			"run-42": {TraceID: "tr_1", Spans: []TraceSpan{{SpanID: "s1", Name: "agent.run"}}},
		},
	}).asRun("run-42")
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/runs/:runId", s.uiRun)
	e.GET("/sessions/:id", s.uiSession)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/runs/run-42", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("run page status = %d", rec.Code)
	}
	runBody := rec.Body.String()
	const target = `href="/sessions/run-42"`
	if !strings.Contains(runBody, target) {
		t.Fatalf("run page is missing its trace link %s:\n%s", target, runBody)
	}

	// Follow that link with the same backend.
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sessions/run-42", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("trace target status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Daily briefing run",  // headed by the run's own agent
		"Summarize yesterday", // that run's transcript
		">Trace<",             // and the trace the link promised
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the View trace target does not render the run: missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Session unavailable") || strings.Contains(body, "No timeline") {
		t.Errorf("the View trace target must render the run, not an empty page:\n%s", body)
	}
}

// TestRenderRunPageWorkItemLink pins the other direction of the board's health
// link: a run dispatched for a board object names it, so a failure read from the
// board's health row can be inspected next to the work it was running.
func TestRenderRunPageWorkItemLink(t *testing.T) {
	subject := "4b03eb6f-8e70-41b6-b4da-db7cba1d8826"
	full := sampleRunFull()
	full.Run.SubjectObjectID = &subject
	html := renderHTML(t, RunPage(runPageData{Run: full}))
	if !strings.Contains(html, `href="/objects/`+subject+`"`) || !strings.Contains(html, "Work item") {
		t.Errorf("run page must link the work item it was dispatched for:\n%s", html)
	}

	// A conversation run (no subject) must not gain an empty link.
	full.Run.SubjectObjectID = nil
	html = renderHTML(t, RunPage(runPageData{Run: full}))
	if strings.Contains(html, "Work item") {
		t.Errorf("a run with no subject must not render the work-item link:\n%s", html)
	}
}

// TestRenderRunPageCrumbFollowsOrigin pins the header trail on the rendered
// page, not just in runCrumbTrail: an object-driven run reads Work → the object,
// a chat run reads Chat → Session, and neither claims a schedule.
func TestRenderRunPageCrumbFollowsOrigin(t *testing.T) {
	subject := "4b03eb6f-8e70-41b6-b4da-db7cba1d8826"
	session := "1f2e3d4c-5b6a-4978-8899-aabbccddeeff"

	full := sampleRunFull()
	full.Run.SubjectObjectID = &subject
	html := renderHTML(t, RunPage(runPageData{Run: full}))
	for _, want := range []string{`href="/work/board"`, `href="/objects/` + subject + `"`} {
		if !strings.Contains(html, want) {
			t.Errorf("object-driven run header missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, `href="/schedules`) {
		t.Errorf("object-driven run header must not link Schedules:\n%s", html)
	}

	full = sampleRunFull()
	full.Run.SessionID = &session
	html = renderHTML(t, RunPage(runPageData{Run: full}))
	for _, want := range []string{`href="/chat"`, `href="/sessions/run-42"`} {
		if !strings.Contains(html, want) {
			t.Errorf("chat run header missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, `href="/schedules`) {
		t.Errorf("chat run header must not link Schedules:\n%s", html)
	}
}
