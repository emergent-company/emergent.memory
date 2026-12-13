package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
)

// newSessionHistoryServer wires the canonical history route and its two legacy
// aliases onto one fake, so a test can compare them directly.
func newSessionHistoryServer(f *fakeMemory) *echo.Echo {
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	e := echo.New()
	e.GET("/api/sessions/:id/history", s.getSessionHistory)
	e.GET("/api/conversations/:id/history", s.getConversationHistory)
	e.GET("/api/runs/:runId/history", s.getRunHistory)
	return e
}

func serveHistory(t *testing.T, e *echo.Echo, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// notFoundErr is the shape memory answers for a conversation id it does not
// have under the caller's scope.
func notFoundErr() error {
	return &memoryHTTPError{Status: http.StatusNotFound, Code: "not_found", Message: "conversation not found"}
}

// asRun makes id miss both conversation probes, so the resolver falls through to
// the run lookup — what memory answers for a run that owns no conversation.
func (f *fakeMemory) asRun(id string) *fakeMemory {
	if f.histErrs == nil {
		f.histErrs = map[string]error{}
	}
	if f.detailErrs == nil {
		f.detailErrs = map[string]error{}
	}
	f.histErrs[id] = notFoundErr()
	f.detailErrs[id] = notFoundErr()
	return f
}

// conversationOnlyFake has one conversation and no runs.
func conversationOnlyFake() *fakeMemory {
	return &fakeMemory{histories: map[string]*ConversationHistory{
		"conv-1": {
			ConversationID: "conv-1",
			Items:          []json.RawMessage{json.RawMessage(`{"kind":"message","role":"user","content":{"text":"hello"}}`)},
		},
	}}
}

// TestSessionTimelineResolvesRecord pins the resolver contract: which record an
// id names, the kind/origin/can_compose it declares, and how each failure kind
// is kept distinct (a permission error must never become "not found").
func TestSessionTimelineResolvesRecord(t *testing.T) {
	runFake := func() *fakeMemory {
		return (&fakeMemory{runFull: sampleRunHistoryFull()}).asRun("run-9")
	}

	tests := []struct {
		name         string
		fake         func() *fakeMemory
		id           string
		wantKind     string
		wantOrigin   string
		wantCompose  bool
		wantItems    int
		wantNotFound bool
		wantStatus   int
		wantErr      error
	}{
		{
			name:        "conversation",
			fake:        conversationOnlyFake,
			id:          "conv-1",
			wantKind:    sessionKindConversation,
			wantOrigin:  sessionOriginManual,
			wantCompose: true,
			wantItems:   1,
		},
		{
			name:        "run",
			fake:        runFake,
			id:          "run-9",
			wantKind:    sessionKindRun,
			wantOrigin:  sessionOriginRun,
			wantCompose: false,
			wantItems:   5, // 3 messages + web_search + the ask_user chip
		},
		{
			// The id names one run, not the thread its conversation holds: a
			// conversation-backed run resolves through the run builder.
			name: "conversation-backed run resolves to the run",
			fake: func() *fakeMemory {
				f := conversationOnlyFake()
				f.runFull = sampleRunHistoryFull()
				return f.asRun("run-9")
			},
			id:          "run-9",
			wantKind:    sessionKindRun,
			wantOrigin:  sessionOriginRun,
			wantCompose: false,
			wantItems:   5,
		},
		{
			name:         "neither a conversation nor a run",
			fake:         func() *fakeMemory { return conversationOnlyFake().asRun("nope") },
			id:           "nope",
			wantNotFound: true,
		},
		{
			name: "forbidden conversation stays forbidden",
			fake: func() *fakeMemory {
				f := conversationOnlyFake()
				f.histErrs = map[string]error{"conv-1": &memoryHTTPError{Status: http.StatusForbidden, Message: "not for you"}}
				return f
			},
			id:         "conv-1",
			wantStatus: http.StatusForbidden,
		},
		{
			name: "conversation backend failure is not a miss",
			fake: func() *fakeMemory {
				f := conversationOnlyFake()
				f.histErrs = map[string]error{"conv-1": errTest}
				return f
			},
			id:      "conv-1",
			wantErr: errTest,
		},
		{
			name: "run backend failure is not a miss",
			fake: func() *fakeMemory {
				f := conversationOnlyFake().asRun("run-9")
				f.runFullErr = errTest
				return f
			},
			id:      "run-9",
			wantErr: errTest,
		},
		{
			name:         "empty id is a miss",
			fake:         conversationOnlyFake,
			id:           "",
			wantNotFound: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: tc.fake()}
			hist, err := s.sessionTimeline(context.Background(), tc.id)

			if tc.wantNotFound {
				if !errors.Is(err, errSessionNotFound) {
					t.Fatalf("err = %v, want errSessionNotFound", err)
				}
				if hist != nil {
					t.Fatalf("hist = %+v, want nil on a miss", hist)
				}
				return
			}
			if tc.wantStatus != 0 {
				if err == nil || !isMemoryStatus(err, tc.wantStatus) {
					t.Fatalf("err = %v, want memory %d", err, tc.wantStatus)
				}
				if errors.Is(err, errSessionNotFound) {
					t.Fatalf("a %d was flattened into not-found", tc.wantStatus)
				}
				return
			}
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if errors.Is(err, errSessionNotFound) {
					t.Fatalf("a backend failure was flattened into not-found")
				}
				return
			}
			if err != nil {
				t.Fatalf("sessionTimeline: %v", err)
			}
			if hist.Kind != tc.wantKind {
				t.Errorf("kind = %q, want %q", hist.Kind, tc.wantKind)
			}
			if hist.Origin != tc.wantOrigin {
				t.Errorf("origin = %q, want %q", hist.Origin, tc.wantOrigin)
			}
			if hist.CanCompose != tc.wantCompose {
				t.Errorf("can_compose = %v, want %v", hist.CanCompose, tc.wantCompose)
			}
			if len(hist.Items) != tc.wantItems {
				t.Errorf("items = %d, want %d", len(hist.Items), tc.wantItems)
			}
		})
	}
}

// TestSessionHistoryAliasesParity pins the success path across the three routes:
// the same resolvable id answers the same body whoever asks.
func TestSessionHistoryAliasesParity(t *testing.T) {
	tests := []struct {
		name  string
		fake  *fakeMemory
		paths []string
	}{
		{
			name:  "conversation",
			fake:  conversationOnlyFake(),
			paths: []string{"/api/sessions/conv-1/history", "/api/conversations/conv-1/history", "/api/runs/conv-1/history"},
		},
		{
			name:  "run",
			fake:  (&fakeMemory{runFull: sampleRunHistoryFull()}).asRun("run-9"),
			paths: []string{"/api/sessions/run-9/history", "/api/runs/run-9/history", "/api/conversations/run-9/history"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newSessionHistoryServer(tc.fake)
			first := serveHistory(t, e, tc.paths[0])
			if first.Code != http.StatusOK {
				t.Fatalf("%s status = %d, want 200: %s", tc.paths[0], first.Code, first.Body.String())
			}
			for _, path := range tc.paths[1:] {
				rec := serveHistory(t, e, path)
				if rec.Code != first.Code {
					t.Fatalf("%s status = %d, want %d", path, rec.Code, first.Code)
				}
				if got, want := rec.Body.String(), first.Body.String(); got != want {
					t.Errorf("%s body differs from %s:\n got %s\nwant %s", path, tc.paths[0], got, want)
				}
			}
		})
	}
}

// TestSessionTimelineOriginClassification pins the rail's vocabulary per listing
// source, and that the listing and the resolver agree for the same run.
func TestSessionTimelineOriginClassification(t *testing.T) {
	defID := "def-1"
	f := &fakeMemory{
		scheduledAgents: []ScheduledAgent{{ID: "agent-1", Name: "Daily briefing", TriggerType: "schedule", AgentDefinitionID: &defID}},
		scheduledRuns: map[string][]ScheduledAgentRun{
			"agent-1": {{ID: "run-sched", Status: "completed", StartedAt: "2026-11-01T08:00:00Z"}},
		},
		boardRuns: []BoardRun{{ID: "run-board", Status: "completed", StartedAt: "2026-11-01T09:00:00Z"}},
		extractionJobs: []ExtractionJob{
			{ID: "job-1", Status: "completed", RunID: "run-extract", StartedAt: "2026-11-01T10:00:00Z"},
		},
		runFull: sampleRunHistoryFull(),
	}
	for _, id := range []string{"run-sched", "run-board", "run-extract", "run-9"} {
		f.asRun(id)
	}

	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: f}
	ctx := context.Background()

	tests := []struct{ id, want string }{
		{"run-sched", sessionOriginScheduled},
		{"run-board", sessionOriginBoard},
		{"run-extract", sessionOriginExtraction},
		{"run-9", sessionOriginRun}, // no listing accounts for it
	}
	for _, tc := range tests {
		hist, err := s.sessionTimeline(ctx, tc.id)
		if err != nil {
			t.Fatalf("%s: sessionTimeline: %v", tc.id, err)
		}
		if hist.Origin != tc.want {
			t.Errorf("%s: origin = %q, want %q", tc.id, hist.Origin, tc.want)
		}
	}

	// The conversation origin is the rail's manual, not an empty string.
	cf := conversationOnlyFake()
	cs := &Server{cfg: Config{DefaultAgent: "memory"}, memory: cf}
	hist, err := cs.sessionTimeline(ctx, "conv-1")
	if err != nil {
		t.Fatalf("conversation: sessionTimeline: %v", err)
	}
	if hist.Origin != sessionOriginManual {
		t.Errorf("conversation origin = %q, want %q", hist.Origin, sessionOriginManual)
	}

	// The listing and the resolver must classify one run the same way.
	e := echo.New()
	e.GET("/api/sessions", s.listSessions)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/sessions", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("listSessions status = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Sessions []sessionSummary `json:"sessions"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	byRoom := map[string]string{}
	for _, row := range body.Sessions {
		byRoom[row.Room] = row.Origin
	}
	for _, id := range []string{"run-sched", "run-board", "run-extract"} {
		resolved, err := s.sessionTimeline(ctx, id)
		if err != nil {
			t.Fatalf("%s: sessionTimeline: %v", id, err)
		}
		listed, ok := byRoom[id]
		if !ok {
			t.Fatalf("%s: the rail has no row for a run its transcript resolved", id)
		}
		if listed != resolved.Origin {
			t.Errorf("%s: rail row origin %q != transcript origin %q", id, listed, resolved.Origin)
		}
	}
}

// TestSessionTimelineCanCompose pins that only a conversation the caller can
// see accepts a new turn: a run never does, and a conversation the caller
// cannot see is an error rather than a read-only transcript.
func TestSessionTimelineCanCompose(t *testing.T) {
	s := &Server{cfg: Config{DefaultAgent: "memory"}, memory: conversationOnlyFake()}
	hist, err := s.sessionTimeline(context.Background(), "conv-1")
	if err != nil {
		t.Fatalf("sessionTimeline: %v", err)
	}
	if !hist.CanCompose {
		t.Errorf("a visible conversation must accept a new turn")
	}

	// A composable session names its own agent (spec: the payload is renderable
	// alone), not whichever agent the picker happens to hold.
	af := conversationOnlyFake()
	af.details = map[string]*ConversationDetail{"conv-1": {ID: "conv-1", AgentDefinitionID: "a1"}}
	af.agents = []AgentDefinitionSummary{{ID: "a1", Name: "diane"}}
	as := &Server{cfg: Config{DefaultAgent: "memory"}, memory: af}
	ahist, err := as.sessionTimeline(context.Background(), "conv-1")
	if err != nil {
		t.Fatalf("sessionTimeline(agent): %v", err)
	}
	if ahist.AgentID != "a1" || ahist.AgentName != "diane" {
		t.Errorf("conversation agent = %q/%q, want a1/diane", ahist.AgentID, ahist.AgentName)
	}

	rf := (&fakeMemory{runFull: sampleRunHistoryFull()}).asRun("run-9")
	rs := &Server{cfg: Config{DefaultAgent: "memory"}, memory: rf}
	runHist, err := rs.sessionTimeline(context.Background(), "run-9")
	if err != nil {
		t.Fatalf("sessionTimeline(run): %v", err)
	}
	if runHist.CanCompose {
		t.Errorf("a recorded run must not accept a new turn")
	}
}

// TestSessionHistoryInjectsQuestionStatus is the #2097 regression: a recorded
// ask_user question carries its lifecycle state, so the client can tell a
// cancelled/expired question (no response, but unanswerable) from a pending one
// and render it as a static record instead of a live card that 409s.
func TestSessionHistoryInjectsQuestionStatus(t *testing.T) {
	f := &fakeMemory{
		histories: map[string]*ConversationHistory{
			"conv-q": {
				ConversationID: "conv-q",
				Items: []json.RawMessage{
					json.RawMessage(`{"kind":"tool_call","id":"t-1","run_id":"r1","tool_name":"ask_user","tool_input":{"question":"Ship it?"},"tool_output":{"question_id":"q-pending","status":"pausing"}}`),
					json.RawMessage(`{"kind":"tool_call","id":"t-2","run_id":"r1","tool_name":"ask_user","tool_input":{"question":"Ship it?"},"tool_output":{"question_id":"q-cancelled","status":"pausing"}}`),
					json.RawMessage(`{"kind":"tool_call","id":"t-3","run_id":"r1","tool_name":"ask_user","tool_input":{"question":"Ship it?"},"tool_output":{"question_id":"q-answered","status":"pausing"}}`),
				},
			},
		},
		questions: []AgentQuestionItem{
			{ID: "q-pending", Status: "pending"},
			{ID: "q-cancelled", Status: "cancelled"},
			{ID: "q-answered", Status: "answered", Response: strPtr("yes")},
		},
	}
	e := newSessionHistoryServer(f)
	rec := serveHistory(t, e, "/api/sessions/conv-q/history")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out struct {
		Items []struct {
			ToolOutput map[string]any `json:"tool_output"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v (body %s)", err, rec.Body.String())
	}
	byQuestion := map[string]map[string]any{}
	for _, it := range out.Items {
		if qid, _ := it.ToolOutput["question_id"].(string); qid != "" {
			byQuestion[qid] = it.ToolOutput
		}
	}
	if len(byQuestion) != 3 {
		t.Fatalf("want three ask_user items with question ids, got %v", byQuestion)
	}
	for qid, want := range map[string]string{
		"q-pending":   "pending",
		"q-cancelled": "cancelled",
		"q-answered":  "answered",
	} {
		got, _ := byQuestion[qid]["question_status"].(string)
		if got != want {
			t.Errorf("%s question_status = %q, want %q", qid, got, want)
		}
		// The ask_user tool's own output status must survive: it describes the
		// tool call ("pausing"), not the question's lifecycle.
		if status, _ := byQuestion[qid]["status"].(string); status != "pausing" {
			t.Errorf("%s tool status = %q, want the untouched tool-call status", qid, status)
		}
	}
	if _, ok := byQuestion["q-cancelled"]["response"]; ok {
		t.Errorf("cancelled question must not carry a response: %v", byQuestion["q-cancelled"])
	}
	if got, _ := byQuestion["q-answered"]["response"].(string); got != "yes" {
		t.Errorf("answered question response = %q, want yes", got)
	}
}
