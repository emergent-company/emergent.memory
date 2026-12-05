package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
)

// workBoardStatusMapAttr extracts and decodes the
// #work-board[data-board-status-map] value from a rendered board fragment (templ
// HTML-escapes the JSON quotes).
func workBoardStatusMapAttr(t *testing.T, body string) boardStatusMap {
	t.Helper()
	const marker = `data-board-status-map="`
	i := strings.Index(body, marker)
	if i < 0 {
		t.Fatalf("missing data-board-status-map:\n%s", body)
	}
	rest := body[i+len(marker):]
	j := strings.IndexByte(rest, '"')
	if j < 0 {
		t.Fatalf("unterminated data-board-status-map: %q", rest)
	}
	raw := html.UnescapeString(rest[:j])
	var m boardStatusMap
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("data-board-status-map %q is not JSON: %v", raw, err)
	}
	return m
}

// newWorkBoardEcho wires the work board's routes on a bare echo instance: the
// board page, its live stream and partial, the work-item actions, and the shared
// object preview whose ?actions=board slot is the board's item surface.
func newWorkBoardEcho(f MemoryBackend) (*Server, *echo.Echo) {
	s := &Server{cfg: Config{}, memory: f}
	e := echo.New()
	e.GET("/work/board/partial", s.uiWorkBoardPartial)
	e.GET("/work/board/more", s.uiWorkBoardMore)
	e.GET("/work/board/stream", s.workBoardStream)
	e.GET("/work/:section", s.uiWorkSection)
	e.POST("/work/items/:canonicalId/approve", s.uiWorkApprove)
	e.POST("/work/items/:canonicalId/request-changes", s.uiWorkRequestChanges)
	e.POST("/work/items/:canonicalId/comments", s.uiWorkComment)
	e.POST("/work/items/:canonicalId/retry", s.uiWorkRetry)
	e.POST("/work/items/:canonicalId/cancel", s.uiWorkCancel)
	e.POST("/work/items/:canonicalId/clear-block", s.uiWorkClearBlock)
	e.POST("/work/items/:canonicalId/status", s.uiWorkSetStatus)
	e.GET("/objects/:id/preview", s.uiObjectPreviewPartial)
	return s, e
}

// TestWorkBoardPartialRendersTheFrame pins the swap region's identity: the live
// stream and the drawer's action forms both address #work-board, so the region
// must exist even for an empty board (an empty state inside it, not instead of
// it) or the first live item would have nowhere to land.
func TestWorkBoardPartialRendersTheFrame(t *testing.T) {
	f := &fakeMemory{
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "done"}},
		}},
		workItems: []WorkItem{
			{CanonicalID: "w1", Type: "Task", Key: "ship-1", Name: "Ship the thing", Status: "ready"},
		},
	}
	_, e := newWorkBoardEcho(f)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/work/board/partial", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`id="work-board"`, `data-work-board`, `data-testid="work-card-w1"`, "Ship the thing"} {
		if !strings.Contains(body, want) {
			t.Errorf("board frame missing %q:\n%s", want, body)
		}
	}
	// A background refresh carries the frame only: no out-of-band directives and
	// no stale drawer region (the legacy drawer no longer exists).
	for _, forbidden := range []string{"hx-swap-oob", "board-drawer"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("board partial carries %q:\n%s", forbidden, body)
		}
	}

	// An empty board still renders the region, with its empty state inside it.
	empty := &fakeMemory{compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
		{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready"}},
	}}}
	_, e2 := newWorkBoardEcho(empty)
	rec2 := httptest.NewRecorder()
	e2.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/work/board/partial", nil))
	if !strings.Contains(rec2.Body.String(), `id="work-board"`) {
		t.Errorf("an empty board rendered no swap region:\n%s", rec2.Body.String())
	}
}

// TestWorkBoardMoreReconnectsStreamAtTheNewWindow pins the load-more response: it
// is the board frame, loaded with the larger window the request asked for, plus an
// out-of-band replacement of the live-stream element whose connect URL names that
// same window. Without the replacement the still-open stream would morph the older
// cards away on its next event, because a connection's query is fixed for its
// lifetime (#2004).
func TestWorkBoardMoreReconnectsStreamAtTheNewWindow(t *testing.T) {
	const window = 400
	items := make([]WorkItem, 0, window)
	for i := 0; i < window; i++ {
		items = append(items, WorkItem{CanonicalID: fmt.Sprintf("w%d", i), Type: "Task", Status: "ready"})
	}
	f := &fakeMemory{
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready"}},
		}},
		workItems: items,
	}
	_, e := newWorkBoardEcho(f)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/work/board/more?type=Task&limit=400", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if f.lastWorkItemsLimit != window {
		t.Errorf("load-more fetched limit %d, want the requested %d", f.lastWorkItemsLimit, window)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`id="work-board"`,
		`data-board-query="limit=400&amp;type=Task"`,
		`id="work-board-live"`,
		`hx-swap-oob="true"`,
		`hx-sse:connect="/work/board/stream?limit=400&amp;type=Task"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("load-more response missing %q:\n%s", want, body)
		}
	}
}

// TestWorkSetStatusAnswersAnHTMXDropWithTheBoard pins the drop's response shape:
// an htmx request gets the board frame back so the client morphs it in place,
// while a non-htmx caller keeps the JSON ack. The JSON-only answer is what made
// the client reload the document on a drop — abandoning the live stream and
// re-drawing the whole page for a one-cell change.
func TestWorkSetStatusAnswersAnHTMXDropWithTheBoard(t *testing.T) {
	f := &fakeMemory{
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "done"}},
		}},
		workItems: []WorkItem{
			{CanonicalID: "w1", Type: "Task", Key: "ship-1", Name: "Ship the thing", Status: "done"},
		},
	}
	_, e := newWorkBoardEcho(f)

	post := func(htmx bool) *httptest.ResponseRecorder {
		form := url.Values{"status": {"done"}}
		req := httptest.NewRequest(http.MethodPost, "/work/items/w1/status", strings.NewReader(form.Encode()))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
		if htmx {
			req.Header.Set("HX-Request", "true")
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	rec := post(true)
	if rec.Code != http.StatusOK {
		t.Fatalf("htmx status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if got := f.lastStatusTo; got != "done" {
		t.Errorf("status written = %q, want done", got)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="work-board"`) {
		t.Errorf("htmx drop did not answer with the board frame:\n%s", body)
	}
	if !strings.Contains(body, `data-testid="work-card-w1"`) {
		t.Errorf("board frame does not carry the moved card:\n%s", body)
	}
	if strings.Contains(body, `"ok"`) {
		t.Errorf("htmx drop answered with the JSON ack instead of the frame:\n%s", body)
	}

	// A scripted caller keeps the JSON ack it already contracts for.
	rec2 := post(false)
	if rec2.Code != http.StatusOK {
		t.Fatalf("non-htmx status = %d, body=%s", rec2.Code, rec2.Body.String())
	}
	if ct := rec2.Header().Get(echo.HeaderContentType); !strings.HasPrefix(ct, echo.MIMEApplicationJSON) {
		t.Errorf("non-htmx content-type = %q, want JSON", ct)
	}
}

// work-path status map — that attribute is where app.js reads the drag
// transitions from, so a custom-mapped project would silently fall back to the
// built-in statuses without it (the legacy board's page-level attribute was the
// only source before).
func TestWorkBoardPartialEmitsStatusMap(t *testing.T) {
	f := &fakeMemory{
		agents: []AgentDefinitionSummary{
			{WorkConfig: &AgentWorkConfig{Status: AgentWorkStatusConfig{Ready: "todo", InProgress: "doing"}}},
		},
		workItems: []WorkItem{{CanonicalID: "w1", Type: "Task", Key: "k", Status: "todo"}},
	}
	_, e := newWorkBoardEcho(f)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/work/board/partial", nil))
	got := workBoardStatusMapAttr(t, rec.Body.String())
	want := defaultBoardStatusMap()
	want.Ready = "todo"
	want.InProgress = "doing"
	if got != want {
		t.Errorf("board status map = %+v, want %+v", got, want)
	}

	// An unconfigured project emits the canonical defaults.
	def := &fakeMemory{workItems: []WorkItem{{CanonicalID: "w1", Status: "ready"}}}
	_, e2 := newWorkBoardEcho(def)
	rec2 := httptest.NewRecorder()
	e2.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/work/board/partial", nil))
	if got := workBoardStatusMapAttr(t, rec2.Body.String()); got != defaultBoardStatusMap() {
		t.Errorf("default board status map = %+v, want %+v", got, defaultBoardStatusMap())
	}
}

// renderHealthRegion renders the health readout with the board's own return path,
// which is what the page and the live stream pass.
func renderHealthRegion(t *testing.T, rows []boardAgentHealth, queues []AgentQueueStat) string {
	t.Helper()
	return renderHTML(t, workBoardHealthRegion(rows, queues, "/work/board"))
}

// TestWorkBoardHealthReadout pins the circuit-breaker banner: an unhealthy agent
// is listed, a healthy one is not, and the region renders even when every agent
// is fine (so a live frame can clear a stale alert). A row is not a dead end: it
// links the run that failed, the work item the run was bound to, and the verb
// that moves it along.
func TestWorkBoardHealthReadout(t *testing.T) {
	subject := "4b03eb6f-8e70-41b6-b4da-db7cba1d8826"
	errText := "agent stopped: step watchdog timeout — no progress within 10m0s"
	agents := []ScheduledAgent{
		{ID: "a-researcher", Name: "researcher", TriggerType: "reaction", Enabled: true, ConsecutiveFailures: 3},
		{ID: "a-coder", Name: "coder", TriggerType: "schedule", Enabled: true, ConsecutiveFailures: 0},
		// A scheduled agent that is failing belongs here too: it fires with
		// nobody asking, so it is the shape most likely to fail unseen (#1279).
		{ID: "a-monitor", Name: "hourly-monitor", TriggerType: "schedule", Enabled: true, ConsecutiveFailures: 4},
		// A breaker-disabled agent shows why it stopped, not just that it did.
		{ID: "a-triage", Name: "triage", TriggerType: "reaction", Enabled: false, ConsecutiveFailures: 5,
			DisabledReason: strPtr("disabled after 5 consecutive failures")},
		// A deliberately disabled manual agent is operator intent, not a fault.
		{ID: "a-scratch", Name: "scratch", TriggerType: "manual", Enabled: false, ConsecutiveFailures: 0},
	}
	runs := map[string][]ScheduledAgentRun{
		"a-researcher": {
			{ID: "r-old", AgentID: "a-researcher", Status: "completed", StartedAt: "2026-12-01T10:00:00Z", ErrorMessage: &errText},
			{ID: "r-failed", AgentID: "a-researcher", Status: "failed", StartedAt: "2026-12-01T11:00:00Z", SubjectObjectID: &subject, ErrorMessage: &errText},
		},
		"a-monitor": {},
		"a-triage":  {},
	}
	items := workItemsByID([]WorkItem{{CanonicalID: subject, Name: "Feedback on h4", Status: "in_progress", Blocked: true, LatestRunStatus: "failed", LatestRunFailureClass: "step_watchdog"}})

	body := renderHealthRegion(t, boardAgentHealthRows(boardUnhealthyAgents(agents), runs, items), nil)
	if !strings.Contains(body, `data-testid="work-board-health"`) {
		t.Errorf("health region missing:\n%s", body)
	}
	if !strings.Contains(body, "board-agent-health") || !strings.Contains(body, "researcher") {
		t.Errorf("unhealthy agent not listed:\n%s", body)
	}
	if !strings.Contains(body, "hourly-monitor") || !strings.Contains(body, "4 failures") {
		t.Errorf("a failing schedule agent must be listed with its failure count:\n%s", body)
	}
	// Both facts, neither inferred from the other: an operator can disable an
	// agent that happens to be carrying old failures, so "disabled after N
	// failures" claimed a cause the readout cannot know.
	if !strings.Contains(body, "triage") || !strings.Contains(body, "5 failures") || !strings.Contains(body, "disabled") {
		t.Errorf("a disabled agent must show its failure count too:\n%s", body)
	}
	if !strings.Contains(body, "disabled after 5 consecutive failures") {
		t.Errorf("the breaker's own reason must be shown:\n%s", body)
	}
	// The failure line links the run transcript.
	if !strings.Contains(body, "Last run failed:") || !strings.Contains(body, "/runs/r-failed") {
		t.Errorf("the newest failed run must be linked:\n%s", body)
	}
	// The bound work item is named and linked.
	if !strings.Contains(body, "Feedback on h4") || !strings.Contains(body, "/objects/"+subject) {
		t.Errorf("the bound work item must be named and linked:\n%s", body)
	}
	// A blocked item with a terminal failure offers its action as a plain post,
	// with the board as the return target.
	if !strings.Contains(body, "/work/items/"+subject+"/retry") || !strings.Contains(body, `name="return_to" value="/work/board"`) {
		t.Errorf("the row must offer the item action:\n%s", body)
	}
	if strings.Contains(body, "coder") {
		t.Errorf("healthy schedule agent must not be listed as unhealthy:\n%s", body)
	}
	if strings.Contains(body, "scratch") {
		t.Errorf("a deliberately disabled manual agent must not be listed:\n%s", body)
	}

	// All healthy: the region exists, the alert does not.
	healthy := renderHealthRegion(t, nil, nil)
	if !strings.Contains(healthy, `id="work-board-health"`) {
		t.Errorf("healthy readout has no swap region:\n%s", healthy)
	}
	if strings.Contains(healthy, "board-agent-health") {
		t.Errorf("healthy readout rendered the warning:\n%s", healthy)
	}
}

// TestWorkBoardTabsReadout pins the tab strip as its own swap region: the live
// stream can re-send it without touching the matrix.
func TestWorkBoardTabsReadout(t *testing.T) {
	data := workData{
		BoardTypes:   []CompiledType{{Name: "Bug"}, {Name: "Task"}, {Name: "Note"}},
		SelectedType: "Task",
		TypeCounts:   map[string]int{"Bug": 2, "Task": 3, "Note": 0},
	}
	body := renderHTML(t, workBoardTabs(data))
	if !strings.Contains(body, `id="work-board-tabs"`) {
		t.Errorf("tab strip is not a swap region:\n%s", body)
	}
	for _, want := range []string{`data-testid="work-board-type-tabs"`, `data-testid="work-type-tab-Bug"`, `data-testid="work-type-tab-Task"`, `data-testid="work-type-tab-Note"`} {
		if !strings.Contains(body, want) {
			t.Errorf("tab strip missing %q:\n%s", want, body)
		}
	}
}

// TestWorkBoardTypeIdentityOmitsTheItemCount is the regression for #2001: the
// selected type's identity line shows the tile and the label only. The type tab
// above the board already carries the type's workload count, so the identity line
// repeated the same number directly under it.
func TestWorkBoardTypeIdentityOmitsTheItemCount(t *testing.T) {
	data := workData{
		BoardTypes:   []CompiledType{{Name: "GitHubIssue", Label: "GitHub issue"}},
		SelectedType: "GitHubIssue",
	}
	data.Matrix.Total = 200
	body := renderHTML(t, workBoardTypeIdentity(data))
	if !strings.Contains(body, `data-testid="work-type-GitHubIssue"`) {
		t.Fatalf("identity line lost its anchor:\n%s", body)
	}
	if !strings.Contains(body, "GitHub issue") {
		t.Errorf("identity line missing the type label:\n%s", body)
	}
	if strings.Contains(body, ">200<") {
		t.Errorf("identity line still prints the duplicate item count:\n%s", body)
	}
}

// TestWorkBoardTabsOmitTheItemCount is the regression for #2000: the type tabs
// carry the type's icon and label, never a counter. The per-type count is capped
// by the fetch window, so it read as a workload total while it was only "at least
// this many" — the count still exists for load-more (workBoardHasMore), it just
// no longer rides in the strip.
func TestWorkBoardTabsOmitTheItemCount(t *testing.T) {
	types := []CompiledType{
		{Name: "Bug", BoardEnabled: true, AllowedStatuses: []string{"open", "closed"}},
		{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "done"}},
	}
	data := workData{
		ObjectTypes: types,
		BoardTypes:  boardTypesFromCompiled(&CompiledSchemaTypes{ObjectTypes: types}),
	}
	items := []WorkItem{
		{Type: "Bug", Status: "open", CanonicalID: "b1"},
		{Type: "Bug", Status: "open", CanonicalID: "b2"},
		{Type: "Task", Status: "ready", CanonicalID: "t1"},
	}
	applyWorkBoardItems(&data, items, url.Values{"type": {"Bug"}, "execFilter": {"1"}, "exec": {"blocked"}})
	if data.TypeCounts["Bug"] != 2 || data.TypeCounts["Task"] != 1 {
		t.Fatalf("per-type counts = %#v, want the unfiltered counts", data.TypeCounts)
	}
	body := renderHTML(t, workBoardTabs(data))
	for _, want := range []string{">Bug<", ">Task<"} {
		if !strings.Contains(body, want) {
			t.Errorf("tab strip missing type label %q:\n%s", want, body)
		}
	}
	for _, unwanted := range []string{"Bug · 2", "Task · 1", "· 2", "· 1"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("tab strip still prints an item count %q:\n%s", unwanted, body)
		}
	}
}

// TestWorkBoardLoadMoreIgnoresExecutionFilter pins the load-more trigger end to
// end: the per-type fetch window is a property of the read, so a type that filled
// it still offers the next window when the execution filter draws none of its
// items. The frame carries the next window's URL on the swap region and no cap
// notice — the notice was removed in #2004 in favour of loading on scroll.
func TestWorkBoardLoadMoreIgnoresExecutionFilter(t *testing.T) {
	types := []CompiledType{{Name: "Issue", BoardEnabled: true, AllowedStatuses: []string{"open"}}}
	items := make([]WorkItem, 0, boardItemLimit)
	for i := 0; i < boardItemLimit; i++ {
		items = append(items, WorkItem{Type: "Issue", Status: "open", CanonicalID: fmt.Sprintf("i%d", i)})
	}
	data := workData{
		ObjectTypes: types,
		BoardTypes:  boardTypesFromCompiled(&CompiledSchemaTypes{ObjectTypes: types}),
		Query:       url.Values{"type": {"Issue"}},
	}
	applyWorkBoardItems(&data, items, url.Values{"type": {"Issue"}, "execFilter": {"1"}, "exec": {"blocked"}})
	if data.Matrix.Total != 0 {
		t.Fatalf("filtered matrix total = %d, want 0", data.Matrix.Total)
	}
	if !workBoardHasMore(data) {
		t.Fatal("a narrowing execution filter must not hide that the fetch window is full")
	}
	body := renderHTML(t, WorkBoardFrame(data, ""))
	if !strings.Contains(body, `data-board-more-url="/work/board/more?limit=400&amp;type=Issue"`) {
		t.Errorf("frame missing the next-window URL:\n%s", body)
	}
	for _, forbidden := range []string{"work-board-cap-notice", "Showing the newest"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("frame still carries the removed cap notice %q:\n%s", forbidden, body)
		}
	}
}

// TestBoardViewQuery pins the board's view-state reduction. The selected type
// and the execution checklist are the state that has to survive a re-render, and
// they must survive intact: dropping them widens a filtered board behind controls
// that still show the subset, and carrying unrelated params would leak the rest of
// the request into every action URL.
//
// Values are resolved against the board's own types and bucket set (#878), so the
// published query and the rendered board come from one set: a repeat, an unknown
// type and a type the board does not enable are all dropped here rather than
// published and then ignored by the renderer.
func TestBoardViewQuery(t *testing.T) {
	boardTypes := []CompiledType{{Name: "Task", BoardEnabled: true}, {Name: "Bug", BoardEnabled: true}}
	tests := []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"legacy filter flag dropped", "filter=1", ""},
		{"type only", "type=Task", "type=Task"},
		{"repeated type collapses to one", "type=Task&type=Bug", "type=Task"},
		{"blank type first falls back to the default", "type=&type=Task", ""},
		{"repeated type dropped", "type=Task&type=Task", "type=Task"},
		{"unknown type dropped", "type=Nope", ""},
		{"non-board type dropped", "type=Note", ""},
		{"unrelated params dropped", "type=Task&section=board&agent=a1&q=x", "type=Task"},
		{"exec filter only", "execFilter=1&exec=working&exec=idle", "exec=working&exec=idle&execFilter=1"},
		{"unknown exec bucket dropped", "execFilter=1&exec=working&exec=nope", "exec=working&execFilter=1"},
		{"repeated exec bucket dropped", "execFilter=1&exec=working&exec=working", "exec=working&execFilter=1"},
		{"exec values without the flag are ignored", "exec=working", ""},
		{"explicit empty exec filter", "execFilter=1", "execFilter=1"},
		{"type and exec", "type=Task&execFilter=1&exec=blocked", "exec=blocked&execFilter=1&type=Task"},
		{"default window dropped", "type=Task&limit=200", "type=Task"},
		{"malformed window dropped", "type=Task&limit=abc", "type=Task"},
		{"grown window kept", "type=Task&limit=400", "limit=400&type=Task"},
		{"window rounded to a page", "type=Task&limit=250", "limit=400&type=Task"},
		{"window clamped to the API cap", "type=Task&limit=99999", "limit=1000&type=Task"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, err := url.ParseQuery(tt.in)
			if err != nil {
				t.Fatalf("ParseQuery(%q): %v", tt.in, err)
			}
			if got := boardViewQuery(in, boardTypes).Encode(); got != tt.want {
				t.Errorf("boardViewQuery(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

// TestBoardViewQueryWithoutSchema pins the preview's fail-open half: when the
// compiled schema is unavailable, boardViewQuery cannot tell a real type from a
// stale one, so it must still forward the selection it cannot validate (a
// filtered board must not widen on a schema hiccup) while still dropping the
// values that cannot mean anything.
func TestBoardViewQueryWithoutSchema(t *testing.T) {
	in, err := url.ParseQuery("type=Task&type=Task&type=&execFilter=1&exec=working&exec=working")
	if err != nil {
		t.Fatal(err)
	}
	if got := boardViewQuery(in, nil).Encode(); got != "exec=working&execFilter=1&type=Task" {
		t.Errorf("boardViewQuery without schema = %q, want exec=working&execFilter=1&type=Task", got)
	}
}

// TestWorkBoardStreamURLCarriesTheView pins the stream's address. hx-sse opens a
// bare EventSource, so the query cannot be attached by the client afterwards: if
// it is not in the rendered URL the catch-up frame renders the all-types board.
func TestWorkBoardStreamURLCarriesTheView(t *testing.T) {
	if got := workBoardStreamURL(workData{}); got != "/work/board/stream" {
		t.Errorf("unfiltered stream URL = %q, want /work/board/stream", got)
	}
	data := workData{Query: url.Values{"type": {"Task"}, "execFilter": {"1"}, "exec": {"blocked"}}}
	if got := workBoardStreamURL(data); got != "/work/board/stream?exec=blocked&execFilter=1&type=Task" {
		t.Errorf("filtered stream URL = %q, want /work/board/stream?exec=blocked&execFilter=1&type=Task", got)
	}
}

// TestWorkActionPathCarriesTheView pins the action routes. An action's response
// re-renders the board from the request's own query, so the filter has to ride on
// the action URL — the POST body carries the form's fields, not the board's view.
func TestWorkActionPathCarriesTheView(t *testing.T) {
	if got := workActionPath("w1", "approve", nil); got != "/work/items/w1/approve" {
		t.Errorf("unfiltered action path = %q, want /work/items/w1/approve", got)
	}
	view := url.Values{"type": {"Task"}, "execFilter": {"1"}, "exec": {"blocked"}}
	if got := workActionPath("w1", "approve", view); got != "/work/items/w1/approve?exec=blocked&execFilter=1&type=Task" {
		t.Errorf("filtered action path = %q, want /work/items/w1/approve?exec=blocked&execFilter=1&type=Task", got)
	}
}

// TestWorkBoardViewConnectsTheStreamWithItsView pins both ends of the wiring: the
// rendered board publishes its view state as data-board-query (which app.js
// appends to the refresh and action requests) and opens the live stream with the
// same query.
func TestWorkBoardViewConnectsTheStreamWithItsView(t *testing.T) {
	data := workData{
		BoardTypes:   []CompiledType{{Name: "Task", BoardEnabled: true}},
		SelectedType: "Task",
		Query:        url.Values{"type": {"Task"}, "execFilter": {"1"}, "exec": {"blocked"}},
		TypeCounts:   map[string]int{"Task": 1},
		StatusMap:    defaultBoardStatusMap(),
	}
	body := renderHTML(t, workBoardView(data))
	for _, want := range []string{
		`data-board-query="exec=blocked&amp;execFilter=1&amp;type=Task"`,
		`hx-sse:connect="/work/board/stream?exec=blocked&amp;execFilter=1&amp;type=Task"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("filtered board missing %q:\n%s", want, body)
		}
	}

	unfiltered := renderHTML(t, workBoardView(workData{
		BoardTypes:   []CompiledType{{Name: "Task", BoardEnabled: true}},
		SelectedType: "Task",
		TypeCounts:   map[string]int{"Task": 1},
		StatusMap:    defaultBoardStatusMap(),
	}))
	if !strings.Contains(unfiltered, `hx-sse:connect="/work/board/stream"`) {
		t.Errorf("unfiltered board must connect without a query:\n%s", unfiltered)
	}
	if !strings.Contains(unfiltered, `data-board-query=""`) {
		t.Errorf("unfiltered board must publish an empty view:\n%s", unfiltered)
	}
}

// TestWorkActionRefreshKeepsTheTypeFilter is the regression for the review
// finding: the action POST answers by re-rendering the board from its own query,
// so an approve on a filtered board must come back still showing only the
// selected type. Before, the response rendered every type while the filter
// control — outside the swap region — still showed the subset.
func TestWorkActionRefreshKeepsTheTypeFilter(t *testing.T) {
	f := &fakeMemory{
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "review", "done"}},
			{Name: "Bug", BoardEnabled: true, AllowedStatuses: []string{"open", "closed"}},
		}},
		workItems: []WorkItem{
			{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "review", NeedsReview: true},
			{CanonicalID: "b1", Type: "Bug", Key: "crash-1", Status: "open"},
		},
		workAction: &WorkItemAction{Item: &WorkItemActionItem{CanonicalID: "w1", Status: "done"}},
	}
	_, e := newWorkBoardEcho(f)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/work/items/w1/approve?type=Task&execFilter=1&exec=review", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-testid="work-type-Task"`) {
		t.Errorf("filtered action refresh dropped the selected type:\n%s", body)
	}
	if strings.Contains(body, `data-testid="work-type-Bug"`) {
		t.Errorf("filtered action refresh widened the board to every type:\n%s", body)
	}
	if !strings.Contains(body, `data-board-query="exec=review&amp;execFilter=1&amp;type=Task"`) {
		t.Errorf("filtered action refresh lost the view state:\n%s", body)
	}
}

// TestWorkBoardPageUsesFullBleedContainer pins the page shell the legacy board's
// layout test also pinned: a Kanban board is a horizontal surface, so it takes the
// full-bleed container (go-daisy ContainerFull = max-w-none) rather than the capped
// reading width. The width is applied from a runtime value (string(size)), so the
// compiled-stylesheet side is covered by the @source inline("max-w-none")
// safelist in webui/css/app.css.
func TestWorkBoardPageUsesFullBleedContainer(t *testing.T) {
	body := renderWorkBoardPage(t, workBoardPageMemory())

	if !strings.Contains(body, "max-w-none") {
		t.Errorf("work board page does not render the full-bleed container width (max-w-none):\n%s", body)
	}
	if strings.Contains(body, "max-w-6xl") {
		t.Error("work board page still renders the capped container width (max-w-6xl)")
	}
}

// TestWorkBoardPageWiresLiveStream pins the live-refresh wiring the retired
// board's layout test covered: the htmx hx-sse extension is loaded and the page
// carries a connection anchor pointed at the work stream. The client-side poller
// (/js/board.js) must stay retired — it listened for entity.created/updated and
// therefore never saw the entity.status_changed/entity.assigned events the work
// path emits.
func TestWorkBoardPageWiresLiveStream(t *testing.T) {
	body := renderWorkBoardPage(t, workBoardPageMemory())

	for _, want := range []string{
		"/js/hx-sse.js",
		`hx-sse:connect="/work/board/stream"`,
		`id="work-board-live"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("work board page is missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "/js/board.js") {
		t.Error("work board page still loads the retired client-side poller (/js/board.js)")
	}
}

// TestWorkBoardLanesShareTheRow pins the narrow-screen lane row: a column-flow
// grid whose lanes take an equal share of the row, instead of a wrapping
// auto-fill grid (which leaves a trailing empty column or strands a lone lane on
// a second row). The desktop status × execution matrix divides width by
// grid-template-columns, so this covers the fallback.
func TestWorkBoardLanesShareTheRow(t *testing.T) {
	body := renderWorkBoardPage(t, workBoardPageMemory())

	for _, want := range []string{"grid-flow-col", "auto-cols-[minmax(", "memory-board__lane"} {
		if !strings.Contains(body, want) {
			t.Errorf("work board lanes missing width-sharing member %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "auto-fill") {
		t.Error("work board lanes still use a wrapping auto-fill grid")
	}
}

// TestWorkBoardDropRingIsDrawnInsideTheLane pins the drop highlight. Lanes live in
// an overflow-x-auto row with no top padding, so an external outline (a positive
// offset) has its top edge clipped by the scroll container.
func TestWorkBoardDropRingIsDrawnInsideTheLane(t *testing.T) {
	css, err := os.ReadFile("webui/css/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	s := string(css)
	for _, selector := range []string{".memory-board__lane[data-drop-eligible]", ".memory-board__lane--drop"} {
		block := cssRuleBlock(t, s, selector)
		if !strings.Contains(block, "outline-offset: -2px") {
			t.Errorf("%s must draw its ring inside the lane (outline-offset: -2px); got:\n%s", selector, block)
		}
	}
	// The active target has to outrank the eligibility ring, which is a
	// class+attribute selector (0,2,0): with a single class (0,1,0) the hovered
	// lane kept the dashed ring and only the background tint distinguished it.
	if !strings.Contains(s, ".memory-board__lane.memory-board__lane--drop") {
		t.Error("the active drop-target rule must be two-class specific (.memory-board__lane.memory-board__lane--drop) to override the eligibility ring")
	}
	// ...and it has to come after the eligibility rule: both are (0,2,0), so only
	// source order decides which ring the hovered lane gets (#2464).
	eligibilityAt := strings.Index(s, ".memory-board__lane[data-drop-eligible] {")
	activeAt := strings.Index(s, ".memory-board__lane.memory-board__lane--drop {")
	if eligibilityAt < 0 || activeAt < 0 {
		t.Fatalf("both drop-ring rules must be present in app.css: eligibility at %d, active at %d", eligibilityAt, activeAt)
	}
	if activeAt < eligibilityAt {
		t.Error("the active drop-target rule must come after the eligibility rule: both are (0,2,0), so only source order decides")
	}
}

// TestWorkBoardLaneCarriesTheDropAffordanceHook pins both halves of the
// eligibility ring: the selector needs the class, and the lane element needs to
// carry it. A rename on either side leaves the drag affordance invisible with no
// error anywhere.
func TestWorkBoardLaneCarriesTheDropAffordanceHook(t *testing.T) {
	body := renderWorkBoardPage(t, workBoardPageMemory())

	lane := openingTagBefore(t, body, `data-board-column="ready"`)
	if !strings.Contains(lane, "memory-board__lane") {
		t.Errorf("board lane element does not carry the memory-board__lane hook, so .memory-board__lane[data-drop-eligible] never matches:\n%s", lane)
	}

	css, err := os.ReadFile("webui/css/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	if !strings.Contains(string(css), ".memory-board__lane[data-drop-eligible]") {
		t.Error("app.css no longer styles the eligibility ring through .memory-board__lane[data-drop-eligible]")
	}
}

// TestWorkBoardColumnsAreResizable pins the resize contract between the
// template, the client and the stylesheet (#1484): the matrix publishes its
// status order, every row grid is addressable, and each column header carries a
// focusable separator whose floor is 280px — the minimum width the feedback
// asked for. The stylesheet hook matters too: an unstyled separator has no hit
// area, so the feature would be invisible with the markup present.
func TestWorkBoardColumnsAreResizable(t *testing.T) {
	body := renderWorkBoardPage(t, workBoardPageMemory())

	// The no-JS default must already floor a column at the same 280px the
	// client clamps to (17.5rem at the root font size).
	if want := "minmax(17.5rem, 1fr)"; !strings.Contains(body, want) {
		t.Errorf("matrix grid no longer floors columns at 280px (%s):\n%s", want, body)
	}

	matrix := openingTagBefore(t, body, "data-work-matrix")
	if want := `data-work-columns="ready,in_progress,done"`; !strings.Contains(matrix, want) {
		t.Errorf("matrix wrapper does not publish its status order (%s): %s", want, matrix)
	}

	// The header grid and every rendered row grid are rewritten together, so
	// both must carry the hook app.js selects on.
	if got := strings.Count(body, "data-work-board-grid"); got < 2 {
		t.Errorf("expected a header grid plus at least one row grid carrying data-work-board-grid, got %d:\n%s", got, body)
	}

	// One grip per matrix column: the matrix has exactly the 3 statuses above.
	if got, want := strings.Count(body, "data-work-col-resize="), 3; got != want {
		t.Errorf("rendered %d column resize grips, want %d (one per matrix column):\n%s", got, want, body)
	}

	grip := openingTagBefore(t, body, "data-work-col-resize=")
	for _, want := range []string{
		"memory-board__col-resize",
		`role="separator"`,
		`aria-orientation="vertical"`,
		`aria-valuemin="280"`,
		`tabindex="0"`,
	} {
		if !strings.Contains(grip, want) {
			t.Errorf("column resize grip is missing %q: %s", want, grip)
		}
	}

	css, err := os.ReadFile("webui/css/app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	for _, selector := range []string{".memory-board__col-resize", "html.memory-board--resizing"} {
		if block := cssRuleBlock(t, string(css), selector); !strings.Contains(block, "col-resize") {
			t.Errorf("%s must present a col-resize cursor (the grip's hit area is invisible otherwise); got:\n%s", selector, block)
		}
	}
}

// TestWorkBoardNoStatusColumnKeepsTheGridOnOneRow pins #1987: an item with no
// status renders a "No status" lane, so that lane is a real grid column and must
// be part of the published status order. When it was filtered out, the client
// wrote a grid-template-columns one track short of the rendered cells and CSS
// Grid wrapped the surplus lane onto a second row — the done column appearing
// under "No status". The grid must also refuse to wrap structurally
// (grid-flow-col), so any future count drift extends the row sideways under the
// matrix's horizontal scroll instead of stacking a column.
func TestWorkBoardNoStatusColumnKeepsTheGridOnOneRow(t *testing.T) {
	f := workBoardPageMemory()
	f.workItems = append(f.workItems, WorkItem{CanonicalID: "w2", Type: "Task", Key: "ship-2"})
	body := renderWorkBoardPage(t, f)

	// The unstatused lane cannot be published as an empty list entry; it gets the
	// sentinel key, in the same slot the header renders it.
	matrix := openingTagBefore(t, body, "data-work-matrix")
	if want := `data-work-columns="-,ready,in_progress,done"`; !strings.Contains(matrix, want) {
		t.Errorf("matrix wrapper does not publish the No status column (%s): %s", want, matrix)
	}

	// Every published column has a grip: a short template wraps the remaining
	// lane onto a second grid row.
	if got, want := strings.Count(body, "data-work-col-resize="), 4; got != want {
		t.Errorf("rendered %d column resize grips, want %d (one per rendered column):\n%s", got, want, body)
	}
	if strings.Contains(body, `data-work-col-resize=""`) {
		t.Error("a resize grip still publishes an empty status key, so the client cannot address its track")
	}
	if want := "repeat(4, minmax(17.5rem, 1fr))"; !strings.Contains(body, want) {
		t.Errorf("matrix template is not one track per rendered column (%s)", want)
	}

	// Both grids must auto-flow in column direction: extra cells become further
	// columns (scrolled by the matrix) instead of a second row.
	rest := body
	for i := 0; i < 2; i++ {
		grid := openingTagBefore(t, rest, "data-work-board-grid")
		if !strings.Contains(grid, "grid-flow-col") {
			t.Errorf("board grid %d does not carry grid-flow-col, so a surplus column wraps under the first (#1987): %s", i, grid)
		}
		at := strings.Index(rest, "data-work-board-grid")
		rest = rest[at+len("data-work-board-grid"):]
	}
}

// workBoardPageMemory is a one-type board holding one item, so the page renders a
// real matrix rather than the no-board-types empty state.
func workBoardPageMemory() *fakeMemory {
	return &fakeMemory{
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "in_progress", "done"}},
		}},
		workItems: []WorkItem{
			{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "ready"},
		},
	}
}

// renderWorkBoardPage renders the Work → Board page through its route.
func renderWorkBoardPage(t *testing.T, f MemoryBackend) string {
	t.Helper()
	_, e := newWorkBoardEcho(f)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/work/board", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /work/board status = %d, body=%s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// openingTagBefore isolates the opening tag that carries attribute: it starts at
// the last `<` before the attribute, so an assertion cannot pass on a class that
// belongs to a different element earlier in the page.
func openingTagBefore(t *testing.T, s, attribute string) string {
	t.Helper()
	end := strings.Index(s, attribute)
	if end < 0 {
		t.Fatalf("attribute %q not found in rendered board", attribute)
	}
	start := strings.LastIndex(s[:end], "<")
	if start < 0 {
		t.Fatalf("no tag start before %q", attribute)
	}
	tagEnd := strings.Index(s[end:], ">")
	if tagEnd < 0 {
		t.Fatalf("unterminated tag at %q", attribute)
	}
	return s[start : end+tagEnd+1]
}

// TestWorkPreviewActionButtonsGateByStatus pins the status-gated work-item
// actions in the preview's action slot: review exposes approve + request changes
// (feedback is required, so it is a form) and hides retry; blocked exposes retry;
// done hides cancel.
func TestWorkPreviewActionButtonsGateByStatus(t *testing.T) {
	review := renderHTML(t, workPreviewActionButtons(&WorkItem{CanonicalID: "w1", Status: "review"}, defaultBoardStatusMap(), nil))
	for _, want := range []string{`/work/items/w1/approve`, `/work/items/w1/request-changes`, `name="feedback"`, `hx-target="#work-board"`, `hx-swap="outerMorph"`} {
		if !strings.Contains(review, want) {
			t.Errorf("review actions missing %q:\n%s", want, review)
		}
	}
	if strings.Contains(review, "/work/items/w1/retry") {
		t.Error("retry must be hidden for a review item")
	}

	blocked := renderHTML(t, workPreviewActionButtons(&WorkItem{CanonicalID: "w1", Status: "blocked"}, defaultBoardStatusMap(), nil))
	if !strings.Contains(blocked, "/work/items/w1/retry") {
		t.Errorf("blocked item must expose retry:\n%s", blocked)
	}

	done := renderHTML(t, workPreviewActionButtons(&WorkItem{CanonicalID: "w1", Status: "done"}, defaultBoardStatusMap(), nil))
	if strings.Contains(done, "/work/items/w1/cancel") || strings.Contains(done, "/work/items/w1/approve") {
		t.Errorf("done item must expose neither cancel nor approve:\n%s", done)
	}

	cancelled := renderHTML(t, workPreviewActionButtons(&WorkItem{CanonicalID: "w1", Status: "cancelled"}, defaultBoardStatusMap(), nil))
	if strings.Contains(cancelled, "/work/items/w1/cancel") {
		t.Errorf("cancelled item must not offer cancel again:\n%s", cancelled)
	}
}

// TestWorkPreviewActionButtonsUseCustomStatusMap pins that the actions are
// selected through the project's configured work-path mapping, not the literal
// status names.
func TestWorkPreviewActionButtonsUseCustomStatusMap(t *testing.T) {
	sm := boardStatusMap{Ready: "todo", InProgress: "doing", Review: "checking", Revision: "rework", Blocked: "rejected", Cancelled: "discarded", Done: "shipped"}

	review := renderHTML(t, workPreviewActionButtons(&WorkItem{CanonicalID: "w1", Status: "checking"}, sm, nil))
	for _, want := range []string{`/work/items/w1/approve`, `name="feedback"`} {
		if !strings.Contains(review, want) {
			t.Errorf("custom review status missing %q:\n%s", want, review)
		}
	}
	if strings.Contains(review, "/work/items/w1/retry") {
		t.Error("retry must be hidden for a custom-review item")
	}

	blocked := renderHTML(t, workPreviewActionButtons(&WorkItem{CanonicalID: "w1", Status: "rejected"}, sm, nil))
	if !strings.Contains(blocked, "/work/items/w1/retry") || strings.Contains(blocked, "/work/items/w1/approve") {
		t.Errorf("custom blocked status must expose retry only:\n%s", blocked)
	}

	done := renderHTML(t, workPreviewActionButtons(&WorkItem{CanonicalID: "w1", Status: "shipped"}, sm, nil))
	if strings.Contains(done, "/work/items/w1/cancel") {
		t.Errorf("cancel must be hidden for a custom-done item:\n%s", done)
	}
}

// TestWorkPreviewBoardSlotRendersActivity pins the merged thread in the preview
// slot: comments and rework rounds ascend, each kind carries its badge, and the
// inline form posts to the work-item comment route.
func TestWorkPreviewBoardSlotRendersActivity(t *testing.T) {
	body := renderHTML(t, workPreviewBoardSlot(
		&WorkItem{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "done"},
		defaultBoardStatusMap(),
		[]WorkItemComment{
			{ID: "c1", Author: "alice", Body: "human note", ActorType: "user", CreatedAt: "2026-10-14T10:00:00Z"},
			{ID: "c2", Author: "researcher", Body: "agent note", ActorType: "agent", CreatedAt: "2026-10-14T12:00:00Z"},
		},
		[]WorkItemFeedback{
			{Round: 1, Author: "bob", Text: "round one", CreatedAt: "2026-10-14T11:00:00Z"},
		},
		nil,
		nil,
		nil,
	))
	for _, want := range []string{
		`data-testid="board-preview-comment-row"`,
		">Activity<",
		"human note",
		"agent note",
		"round one",
		"rework round 1",
		"agent",
		`/work/items/w1/comments`,
		`name="body"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("preview activity missing %q:\n%s", want, body)
		}
	}
	// Ascending order: human note before round one before agent note.
	hi := strings.Index(body, "human note")
	ri := strings.Index(body, "round one")
	ai := strings.Index(body, "agent note")
	if hi >= ri || ri >= ai {
		t.Errorf("comments not in ascending order: human=%d round=%d agent=%d", hi, ri, ai)
	}
	// An item with no deliverables still states the section (object-driven-agent-work):
	// the preview is the human's only view of what a run produced, so "nothing
	// declared" must read as an explicit empty state rather than a missing feature.
	if !strings.Contains(body, "Deliverables") {
		t.Errorf("empty deliverables omitted the section:\n%s", body)
	}
	if !strings.Contains(body, `data-testid="board-deliverable-empty"`) || !strings.Contains(body, "No deliverables declared") {
		t.Errorf("empty deliverables missing the explicit empty state:\n%s", body)
	}
}

// TestWorkPreviewBoardSlotRendersDeliverables pins the spec's deliverable
// rendering on the surviving surface: a resolved deliverable links to its object,
// an unresolved one renders muted with a "not found" hint and no link.
func TestWorkPreviewBoardSlotRendersDeliverables(t *testing.T) {
	item := &WorkItem{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "done"}
	resolved := renderHTML(t, workPreviewBoardSlot(item, defaultBoardStatusMap(), nil, nil, nil,
		[]boardDeliverable{{Type: "Note", Key: "release-notes", ObjectID: "canon-9", Resolved: true}}, nil))
	for _, want := range []string{"Deliverables", `data-testid="board-deliverable"`, `href="/objects/canon-9/wiki"`, "release-notes"} {
		if !strings.Contains(resolved, want) {
			t.Errorf("resolved deliverable missing %q:\n%s", want, resolved)
		}
	}
	if strings.Contains(resolved, "board-deliverable-missing") {
		t.Error("resolved deliverable must not render the missing marker")
	}

	missing := renderHTML(t, workPreviewBoardSlot(item, defaultBoardStatusMap(), nil, nil, nil,
		[]boardDeliverable{{Type: "Note", Key: "ghost"}}, nil))
	if !strings.Contains(missing, `data-testid="board-deliverable-missing"`) || !strings.Contains(missing, "not found") {
		t.Errorf("unresolved deliverable not marked:\n%s", missing)
	}
	if strings.Contains(missing, `/objects/`) {
		t.Errorf("unresolved deliverable must not render a link:\n%s", missing)
	}
}

// TestObjectPreviewBoardActionsSlot pins the ?actions=board extension: the shared
// object preview carries the work item's status-gated action routes and the
// merged comments thread in #object-preview-actions-slot.
func TestObjectPreviewBoardActionsSlot(t *testing.T) {
	f := &fakeMemory{
		objects: []GraphObject{{ID: "w1", Type: "BoardTask", Key: "k", Status: "review"}},
		workItemDetail: &WorkItemDetail{
			Item: &WorkItem{CanonicalID: "w1", Type: "BoardTask", Key: "k", Status: "review"},
			// The run history rides on the same detail payload; the board slot must
			// render it, not just consume its deliverables.
			Runs: []WorkItemRun{{
				ID:          "run-1",
				AgentName:   "coding",
				Status:      "completed",
				StartedAt:   "2026-11-18T10:00:00Z",
				CompletedAt: strPtr("2026-11-18T10:01:00Z"),
				Summary:     map[string]any{"summary": "implemented the change"},
			}},
		},
	}
	_, e := newWorkBoardEcho(f)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/objects/w1/preview?actions=board", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`id="object-preview-actions-slot"`,
		`/work/items/w1/approve`,
		`/work/items/w1/request-changes`,
		// The run history reaches the preview through the detail payload.
		"Work runs",
		`data-testid="board-run-row"`,
		"coding",
		`href="/runs/run-1"`,
		"implemented the change",
		// The merged thread + inline form are reachable from the card-click
		// preview path (no comments seeded, so the muted empty state renders).
		`data-testid="board-preview-comment-empty"`,
		`data-testid="board-preview-comment-form"`,
		`data-testid="board-preview-comment-input"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("board preview missing %q:\n%s", want, body)
		}
	}
}

// TestObjectPreviewBoardActionsSlotCarriesTheView pins the drawer's half of the
// board's view state (#878): renderObjectPreview hands boardViewQuery to the
// action slot, which is what makes an action taken from a filtered board return
// to that board still filtered. The unfiltered case above cannot catch a dropped
// argument — it expects a bare path — so the filtered case is the one that fails
// if the query stops being passed.
func TestObjectPreviewBoardActionsSlotCarriesTheView(t *testing.T) {
	f := &fakeMemory{
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "BoardTask", BoardEnabled: true, AllowedStatuses: []string{"review", "done", "cancelled"}},
		}},
		objects: []GraphObject{{ID: "w1", Type: "BoardTask", Key: "k", Status: "review"}},
		workItemDetail: &WorkItemDetail{
			Item: &WorkItem{CanonicalID: "w1", Type: "BoardTask", Key: "k", Status: "review"},
		},
	}
	_, e := newWorkBoardEcho(f)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/objects/w1/preview?actions=board&type=BoardTask&execFilter=1&exec=review", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`/work/items/w1/approve?exec=review&amp;execFilter=1&amp;type=BoardTask`,
		`/work/items/w1/request-changes?exec=review&amp;execFilter=1&amp;type=BoardTask`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("board preview action slot lost the board's view state, missing %q:\n%s", want, body)
		}
	}
}

// TestObjectPreviewWithoutActionsStaysReadOnly pins that chat previews (no
// actions param) render the empty action slot and never fetch or render a work
// item's board actions.
func TestObjectPreviewWithoutActionsStaysReadOnly(t *testing.T) {
	f := &fakeMemory{
		objects:        []GraphObject{{ID: "w1", Type: "BoardTask", Key: "k", Status: "review"}},
		workItemDetail: &WorkItemDetail{Item: &WorkItem{CanonicalID: "w1", Status: "review"}},
	}
	_, e := newWorkBoardEcho(f)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/objects/w1/preview", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="object-preview-actions-slot"`) {
		t.Errorf("preview missing action slot:\n%s", body)
	}
	if strings.Contains(body, "/work/items/") {
		t.Errorf("read-only preview must not render board actions:\n%s", body)
	}
}

// TestWorkApprovePostsAndRefreshes pins the action route's contract: the POST
// reaches the memory action and answers with the refreshed board frame.
func TestWorkApprovePostsAndRefreshes(t *testing.T) {
	f := &fakeMemory{
		workAction: &WorkItemAction{Item: &WorkItemActionItem{CanonicalID: "w1", Status: "done"}},
		workItems:  []WorkItem{},
	}
	_, e := newWorkBoardEcho(f)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/work/items/w1/approve", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if f.lastWorkItemID != "w1" {
		t.Errorf("approve called with %q, want w1", f.lastWorkItemID)
	}
	if !strings.Contains(rec.Body.String(), `id="work-board"`) {
		t.Errorf("action must re-render the board frame:\n%s", rec.Body.String())
	}
}

// TestWorkCommentPosts verifies the comment form POST calls AddWorkComment with
// the submitted body and re-renders the board frame.
func TestWorkCommentPosts(t *testing.T) {
	f := &fakeMemory{
		workAction: &WorkItemAction{Item: &WorkItemActionItem{CanonicalID: "w1", Status: "done"}},
		workItems:  []WorkItem{},
	}
	_, e := newWorkBoardEcho(f)
	req := httptest.NewRequest(http.MethodPost, "/work/items/w1/comments", strings.NewReader("body=a%20note"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if f.lastWorkItemID != "w1" {
		t.Errorf("comment called with %q, want w1", f.lastWorkItemID)
	}
	if f.lastCommentBody != "a note" {
		t.Errorf("comment body = %q, want %q", f.lastCommentBody, "a note")
	}
	if !strings.Contains(rec.Body.String(), `id="work-board"`) {
		t.Errorf("comment must re-render the board frame:\n%s", rec.Body.String())
	}
}

// TestBoardStatusMapFromDefinitions pins the work-path mapping derivation:
// unanimous explicit phases win, unset/ambiguous phases fall back to the
// built-in defaults, and a zero config contributes nothing.
func TestBoardStatusMapFromDefinitions(t *testing.T) {
	def := func(status AgentWorkStatusConfig) AgentDefinitionSummary {
		return AgentDefinitionSummary{WorkConfig: &AgentWorkConfig{Status: status}}
	}

	// No definitions -> canonical defaults.
	if got := boardStatusMapFromDefinitions(nil); got != defaultBoardStatusMap() {
		t.Errorf("no definitions = %+v, want defaults", got)
	}

	// A zero work config (WorkConfig present, all phases empty) contributes
	// nothing — the default board must be unaffected.
	zero := []AgentDefinitionSummary{{WorkConfig: &AgentWorkConfig{}}}
	if got := boardStatusMapFromDefinitions(zero); got != defaultBoardStatusMap() {
		t.Errorf("zero config = %+v, want defaults", got)
	}

	// Two agreeing agents resolve the custom statuses; unset phases stay default.
	agreeing := []AgentDefinitionSummary{
		def(AgentWorkStatusConfig{Ready: "todo", InProgress: "doing", Review: "checking"}),
		def(AgentWorkStatusConfig{Ready: "todo", InProgress: "doing", Review: "checking"}),
	}
	want := defaultBoardStatusMap()
	want.Ready = "todo"
	want.InProgress = "doing"
	want.Review = "checking"
	if got := boardStatusMapFromDefinitions(agreeing); got != want {
		t.Errorf("agreeing defs = %+v, want %+v", got, want)
	}

	// Conflicting declarations for one phase keep the default for that phase
	// only (a stray agent cannot hijack the board).
	conflicting := []AgentDefinitionSummary{
		def(AgentWorkStatusConfig{Ready: "todo", Done: "shipped"}),
		def(AgentWorkStatusConfig{Ready: "backlog", Done: "shipped"}),
	}
	want = defaultBoardStatusMap()
	want.Done = "shipped"
	if got := boardStatusMapFromDefinitions(conflicting); got != want {
		t.Errorf("conflicting defs = %+v, want %+v (ambiguous ready keeps default)", got, want)
	}

	// A merge across agents is per-phase: each phase is independent.
	merged := []AgentDefinitionSummary{
		def(AgentWorkStatusConfig{Ready: "todo"}),
		def(AgentWorkStatusConfig{Blocked: "rejected"}),
	}
	want = defaultBoardStatusMap()
	want.Ready = "todo"
	want.Blocked = "rejected"
	if got := boardStatusMapFromDefinitions(merged); got != want {
		t.Errorf("merged defs = %+v, want %+v", got, want)
	}
}

// TestListAgentDefinitionsWorkConfigFlowsToStatusMap is the cross-boundary
// regression for #1428. It feeds the success envelope the memory server emits
// for GET /agent-definitions (an AgentDefinitionSummaryDTO carrying a custom
// workConfig.status) through the real MemoryClient HTTP unmarshal, then derives
// the board's status map. Unlike TestBoardStatusMapFromDefinitions, which
// hand-builds AgentDefinitionSummary values, this exercises the wire field
// names and the gateway unmarshal path, so it fails if any layer drops
// workConfig instead of silently defaulting.
func TestListAgentDefinitionsWorkConfigFlowsToStatusMap(t *testing.T) {
	const body = `{"success":true,"data":[{"id":"ad-1","projectId":"p1","name":"diane",` +
		`"visibility":"project","isDefault":false,"enabled":true,` +
		`"toolCount":0,"skills":[],"createdAt":"2026-01-01T00:00:00Z",` +
		`"updatedAt":"2026-01-01T00:00:00Z",` +
		`"workConfig":{"status":{"ready":"todo","inProgress":"doing","review":"checking",` +
		`"revision":"rework","blocked":"rejected","done":"shipped"}}}]}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/projects/p1/agent-definitions" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	defs, err := NewMemoryClient(srv.URL, "p1").ListAgentDefinitions(t.Context())
	if err != nil {
		t.Fatalf("ListAgentDefinitions: %v", err)
	}
	if len(defs) != 1 || defs[0].WorkConfig == nil {
		t.Fatalf("workConfig dropped between server payload and summary DTO: %+v", defs)
	}

	want := boardStatusMap{
		Ready: "todo", InProgress: "doing", Review: "checking",
		Revision: "rework", Blocked: "rejected", Cancelled: "cancelled", Done: "shipped",
	}
	if got := boardStatusMapFromDefinitions(defs); got != want {
		t.Errorf("status map = %+v, want %+v", got, want)
	}
	// The derived map must be serialisable into the data attribute app.js reads.
	if j := want.statusMapJSON(); !strings.Contains(j, `"ready":"todo"`) || !strings.Contains(j, `"done":"shipped"`) {
		t.Errorf("statusMapJSON = %s", j)
	}
}

// TestBoardCommentsMerge verifies the merged-thread helper combines durable
// comments and feedback rounds into one ascending createdAt order, carrying each
// entry's kind/round/actorType fields.
func TestBoardCommentsMerge(t *testing.T) {
	comments := []WorkItemComment{
		{ID: "c1", Author: "alice", Body: "note a", ActorType: "user", CreatedAt: "2026-10-14T10:00:00Z"},
		{ID: "c2", Author: "researcher", Body: "agent note", ActorType: "agent", CreatedAt: "2026-10-14T12:00:00Z"},
	}
	feedback := []WorkItemFeedback{
		{Round: 1, Author: "bob", Text: "round one", CreatedAt: "2026-10-14T11:00:00Z"},
	}

	got := boardComments(comments, feedback)
	require := func(cond bool, msg string) {
		if !cond {
			t.Errorf("%s: got %+v", msg, got)
		}
	}
	require(len(got) == 3, "want 3 merged entries")
	// Ascending by createdAt: note a (10:00), round one (11:00), agent note (12:00).
	require(got[0].Kind == "comment" && got[0].Body == "note a", "first entry wrong")
	require(got[1].Kind == "feedback" && got[1].Round == 1 && got[1].Body == "round one", "second entry wrong")
	require(got[2].Kind == "comment" && got[2].ActorType == "agent" && got[2].Body == "agent note", "third entry wrong")
}

// TestBoardCommentsMergeTieBreak pins the deterministic same-second order: with
// createdAt equal, entries resolve by (kind, round, author, body) — not by the
// order they were appended to the merge (comments first, then feedback). A
// same-second comment sorts before a same-second feedback round
// ("comment" < "feedback"), and feedback rounds order by round number.
func TestBoardCommentsMergeTieBreak(t *testing.T) {
	const at = "2026-10-14T10:00:00Z"
	comments := []WorkItemComment{
		{ID: "c1", Author: "zoe", Body: "zzz comment", ActorType: "user", CreatedAt: at},
		{ID: "c2", Author: "amy", Body: "aaa comment", ActorType: "user", CreatedAt: at},
	}
	feedback := []WorkItemFeedback{
		{Round: 2, Author: "bob", Text: "round two", CreatedAt: at},
		{Round: 1, Author: "bob", Text: "round one", CreatedAt: at},
	}

	got := boardComments(comments, feedback)
	if len(got) != 4 {
		t.Fatalf("want 4 merged entries, got %+v", got)
	}
	// Comments (kind "comment") precede feedback rounds regardless of the merge
	// append order; within a kind, author then body (comments) / round (feedback).
	want := []string{"aaa comment", "zzz comment", "round one", "round two"}
	for i, w := range want {
		if got[i].Body != w {
			t.Errorf("entry %d = %q, want %q (got %+v)", i, got[i].Body, w, got)
		}
	}

	// The order is independent of the input slices' own ordering.
	comments[0], comments[1] = comments[1], comments[0]
	feedback[0], feedback[1] = feedback[1], feedback[0]
	again := boardComments(comments, feedback)
	for i, w := range want {
		if again[i].Body != w {
			t.Errorf("reordered input: entry %d = %q, want %q", i, again[i].Body, w)
		}
	}
}

// TestBoardDeliverables pins the defensive decode of a run summary's declared
// deliverables (the preview's Deliverables section is the surviving surface).
func TestBoardDeliverables(t *testing.T) {
	run := func(deliverables any) WorkItemRun {
		return WorkItemRun{Summary: map[string]any{"deliverables": deliverables}}
	}

	t.Run("newest-wins dedupe", func(t *testing.T) {
		runs := []WorkItemRun{
			run([]any{
				map[string]any{"type": "Note", "key": "n1"},
				map[string]any{"type": "Report", "key": "r1"},
			}),
			run([]any{
				map[string]any{"type": "Note", "key": "n1"},
				map[string]any{"type": "Note", "key": "n2"},
			}),
		}
		got := boardDeliverables(runs)
		want := []boardDeliverable{
			{Type: "Note", Key: "n1"},
			{Type: "Report", Key: "r1"},
			{Type: "Note", Key: "n2"},
		}
		if len(got) != len(want) {
			t.Fatalf("got %d deliverables, want %d: %+v", len(got), len(want), got)
		}
		for i := range want {
			if got[i].Type != want[i].Type || got[i].Key != want[i].Key {
				t.Errorf("got[%d] = %+v, want %+v", i, got[i], want[i])
			}
		}
	})

	t.Run("malformed entries dropped", func(t *testing.T) {
		runs := []WorkItemRun{run([]any{
			"not-a-map",
			map[string]any{"type": "Note"},            // missing key
			map[string]any{"type": 123, "key": "x"},   // non-string type
			map[string]any{"type": "Note", "key": ""}, // empty key
			map[string]any{"type": "Note", "key": "n1"},
			nil,
		})}
		got := boardDeliverables(runs)
		if len(got) != 1 || got[0].Type != "Note" || got[0].Key != "n1" {
			t.Errorf("boardDeliverables = %+v, want one valid entry", got)
		}
	})

	t.Run("missing key tolerated", func(t *testing.T) {
		cases := []WorkItemRun{
			{Summary: nil},
			{Summary: map[string]any{}},
			{Summary: map[string]any{"deliverables": "not-an-array"}},
		}
		if got := boardDeliverables(cases); len(got) != 0 {
			t.Errorf("boardDeliverables = %+v, want empty", got)
		}
	})

	t.Run("empty input", func(t *testing.T) {
		if got := boardDeliverables(nil); len(got) != 0 {
			t.Errorf("boardDeliverables(nil) = %+v, want empty", got)
		}
		if got := boardDeliverables([]WorkItemRun{}); len(got) != 0 {
			t.Errorf("boardDeliverables([]) = %+v, want empty", got)
		}
	})
}

// TestResolveBoardDeliverables pins the resolution pass: a deliverable whose
// (type, key) resolves links to the object, an unresolved one is kept (rendered
// muted) rather than dropped, and a lookup failure degrades that one row.
func TestResolveBoardDeliverables(t *testing.T) {
	// fakeMemory's lookup always answers with its first object, which is what a
	// permissively-wired backend must not be trusted to model here: the point of
	// the pass is that a declared key that does NOT exist stays unresolved. This
	// fake answers per (type, key).
	f := &keyLookupMemory{fakeMemory: &fakeMemory{}, objects: map[string]GraphObject{
		"Note\x00release-notes": {ID: "obj-9", CanonicalID: "canon-9", Type: "Note", Key: "release-notes"},
	}}
	s := &Server{cfg: Config{}, memory: f}
	runs := []WorkItemRun{
		{Summary: map[string]any{"deliverables": []any{map[string]any{"type": "Note", "key": "release-notes"}}}},
		{Summary: map[string]any{"deliverables": []any{map[string]any{"type": "Note", "key": "ghost"}}}},
	}
	got := s.resolveBoardDeliverables(t.Context(), runs)
	if len(got) != 2 {
		t.Fatalf("resolved %d deliverables, want 2 (an unresolved one is kept): %+v", len(got), got)
	}
	if !got[0].Resolved || got[0].ObjectID != "canon-9" {
		t.Errorf("deliverable 0 = %+v, want resolved to canon-9", got[0])
	}
	if got[1].Resolved {
		t.Errorf("deliverable 1 = %+v, want unresolved", got[1])
	}
}

// keyLookupMemory is a fakeMemory whose key lookup answers per (type, key): the
// embedded fake always returns its first object whatever key is asked for, so it
// cannot model a declared deliverable that does not exist.
type keyLookupMemory struct {
	*fakeMemory
	objects map[string]GraphObject
}

func (m *keyLookupMemory) LookupGraphObjectByKey(_ context.Context, typeFilter, key string) (*GraphObject, error) {
	if obj, ok := m.objects[typeFilter+"\x00"+key]; ok {
		return &obj, nil
	}
	return nil, nil
}

// TestWorkBoardQueueReadout pins the queue-depth strip: depth plus the age of the
// oldest waiter, the "N processing" chip while a worker is busy, no strip at all
// when the read failed (nil is unknown, not an empty queue), and a warning only
// for the starvation shape — waiting work with nothing processing it.
func TestWorkBoardQueueReadout(t *testing.T) {
	queues := []AgentQueueStat{
		{Queue: "coding", Pending: 3, Processing: 1, OldestPendingSeconds: 49 * 60},
		{Queue: "review", Pending: 0, Processing: 0},
	}
	body := renderHealthRegion(t, nil, queues)
	if !strings.Contains(body, `data-testid="board-agent-queues"`) {
		t.Fatalf("queue strip missing:\n%s", body)
	}
	if !strings.Contains(body, "coding · 3 waiting 49m") {
		t.Errorf("queue depth/age not rendered:\n%s", body)
	}
	if !strings.Contains(body, "1 processing") {
		t.Errorf("processing count not rendered:\n%s", body)
	}
	if strings.Contains(body, "nothing is processing it") {
		t.Errorf("a queue with a job in flight must not warn:\n%s", body)
	}

	// Nothing processing and work waiting, as the server reports it: stalled.
	// The board renders the server's verdict rather than re-deriving it, because
	// the counters cannot express a retry in backoff or a disabled queue.
	stalled := renderHealthRegion(t, nil, []AgentQueueStat{
		{Queue: "coding", Pending: 3, OldestPendingSeconds: 49 * 60, Stalled: true},
	})
	if !strings.Contains(stalled, "nothing is processing it") {
		t.Errorf("stalled queue not warned about:\n%s", stalled)
	}

	// The same counters without the verdict do not warn: pending work with
	// nothing processing is also what a retry in backoff and a disabled queue's
	// backlog look like, and neither is a dead consumer.
	quiet := renderHealthRegion(t, nil, []AgentQueueStat{
		{Queue: "coding", Pending: 3, OldestPendingSeconds: 49 * 60},
	})
	if strings.Contains(quiet, "nothing is processing it") {
		t.Errorf("the board must not invent a stall the server did not report:\n%s", quiet)
	}

	// A queue with no work at all is idle, not "0 waiting" — and a queue with a
	// job in flight but nothing queued must not be labelled idle.
	idle := renderHealthRegion(t, nil, []AgentQueueStat{
		{Queue: "review", Processing: 0},
		{Queue: "coding", Processing: 1},
	})
	if !strings.Contains(idle, "review · idle") {
		t.Errorf("an empty queue must render idle:\n%s", idle)
	}
	if strings.Contains(idle, "coding · idle") {
		t.Errorf("a queue with a job in flight is not idle:\n%s", idle)
	}

	// A failed read renders no strip: nil is "unknown", and an empty strip would
	// assert that no queue has work.
	unknown := renderHealthRegion(t, nil, nil)
	if strings.Contains(unknown, `data-testid="board-agent-queues"`) {
		t.Errorf("an unknown queue read must not render a strip:\n%s", unknown)
	}
}

// TestWorkPreviewActionButtonsForOutcomeClass pins the retry/continue verbs the
// attention state offers (issue #1416): a terminal run class retries, and a
// recoverable park continues, without a block being present.
func TestWorkPreviewActionButtonsForOutcomeClass(t *testing.T) {
	sm := defaultBoardStatusMap()

	failed := renderHTML(t, workPreviewActionButtons(&WorkItem{
		CanonicalID: "w1", Status: "in_progress",
		LatestRunStatus: "failed", LatestRunFailureClass: "step_watchdog",
	}, sm, nil))
	if !strings.Contains(failed, "/work/items/w1/retry") {
		t.Errorf("a terminal failure must expose retry:\n%s", failed)
	}

	parked := renderHTML(t, workPreviewActionButtons(&WorkItem{
		CanonicalID: "w1", Status: "in_progress",
		LatestRunStatus: "cancelled", LatestRunFailureClass: "step_limit",
	}, sm, nil))
	if !strings.Contains(parked, "/work/items/w1/continue") || strings.Contains(parked, "/work/items/w1/retry") {
		t.Errorf("a step-limit park must expose continue, not retry:\n%s", parked)
	}

	live := renderHTML(t, workPreviewActionButtons(&WorkItem{
		CanonicalID: "w1", Status: "in_progress", IsWorking: true,
		LatestRunStatus: "working", LatestRunFailureClass: "no_artifact",
	}, sm, nil))
	if strings.Contains(live, "/work/items/w1/retry") || strings.Contains(live, "/work/items/w1/continue") {
		t.Errorf("a live run must not expose retry or continue:\n%s", live)
	}
}

// TestWorkBlockActionFromDrawerReloadsPreview pins the drawer half of #1486 at
// the handler: a work-block action posted from the preview surface re-renders
// the preview body (so the drawer stays open and shows the new state) instead of
// redirecting to the object page.
func TestWorkBlockActionFromDrawerReloadsPreview(t *testing.T) {
	blocked := &WorkItemDetail{Item: &WorkItem{
		CanonicalID: "o1", Type: "Task", Key: "t1", Status: "blocked",
		Blocked: true, BlockReason: "stuck",
	}}
	f := &fakeMemory{
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Task", Label: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "blocked", "done"}},
		}},
		objects:        []GraphObject{{ID: "o1", CanonicalID: "o1", Type: "Task", Key: "t1", Status: "blocked"}},
		workItemDetail: blocked,
	}
	_, e := newWorkBoardEcho(f)

	for _, tc := range []struct{ name, path, body string }{
		{"clear block", "/work/items/o1/clear-block", "surface=preview&object_id=o1&rel=r1&actions=board"},
		{"retry", "/work/items/o1/retry", "surface=preview&object_id=o1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := postForm(t, e, tc.path, tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (drawer body); body=%s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			for _, want := range []string{
				`id="object-preview-heading"`,
				`data-testid="object-work-block"`,
				`hx-target="#object-preview-body"`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("drawer response missing %q:\n%s", want, body)
				}
			}
			if f.lastWorkItemID != "o1" {
				t.Errorf("action posted for %q, want o1", f.lastWorkItemID)
			}
		})
	}
}

// TestWorkBlockActionFromPageKeepsRedirect pins the page half: without the
// drawer surface the actions still redirect back to the object (or the flash
// error route), so the detail page's no-JS fallback is unchanged.
func TestWorkBlockActionFromPageKeepsRedirect(t *testing.T) {
	f := &fakeMemory{}
	_, e := newWorkBoardEcho(f)

	rec := postForm(t, e, "/work/items/o1/clear-block", "return_to=/objects/o1")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/objects/o1" {
		t.Fatalf("page clear-block = %d %q, want 303 /objects/o1", rec.Code, rec.Header().Get("Location"))
	}

	f.workActionErr = fmt.Errorf("boom")
	rec = postForm(t, e, "/work/items/o1/retry", "return_to=/objects/o1")
	if rec.Code != http.StatusSeeOther || !strings.Contains(rec.Header().Get("Location"), "err=") {
		t.Fatalf("page retry failure = %d %q, want a 303 with an err flash", rec.Code, rec.Header().Get("Location"))
	}
}
