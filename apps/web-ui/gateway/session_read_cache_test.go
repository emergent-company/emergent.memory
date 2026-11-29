package main

import (
	"context"
	"encoding/json"
	"testing"
)

// originByRoom indexes a resolver/rail row list by room for assertions.
func originByRoom(rows []sessionSummary) map[string]string {
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		out[row.Room] = row.Origin
	}
	return out
}

// sessionCacheFake is one project with a run from each rail origin and one
// conversation that carries a header (start instant + agent definition).
func sessionCacheFake() *fakeMemory {
	defID := "def-1"
	return &fakeMemory{
		scheduledAgents: []ScheduledAgent{{ID: "sa1", Name: "Daily", TriggerType: "schedule", AgentDefinitionID: &defID}},
		scheduledRuns: map[string][]ScheduledAgentRun{
			"sa1": {{ID: "run-sched", Status: "completed", StartedAt: "2026-11-01T08:00:00Z"}},
		},
		boardRuns: []BoardRun{{ID: "run-board", Status: "completed", StartedAt: "2026-11-01T09:00:00Z"}},
		extractionJobs: []ExtractionJob{
			{ID: "job-1", Status: "completed", RunID: "run-extract", StartedAt: "2026-11-01T10:00:00Z"},
		},
		histories: map[string]*ConversationHistory{
			"conv-1": {ConversationID: "conv-1", Items: []json.RawMessage{
				json.RawMessage(`{"kind":"message","role":"user","content":{"text":"hello"}}`),
			}},
		},
		details: map[string]*ConversationDetail{
			"conv-1": {ID: "conv-1", CreatedAt: "2026-11-20T10:00:00Z", AgentDefinitionID: "a1"},
		},
		agents: []AgentDefinitionSummary{{ID: "a1", Name: "diane"}},
	}
}

// TestSessionOriginRowsCachedPerProject pins the fix for #1282's run multiplier:
// resolving a run transcript classifies its origin from the rail's three
// listings, and a second resolve within the short TTL must reuse that read
// instead of repeating all of them.
func TestSessionOriginRowsCachedPerProject(t *testing.T) {
	f := sessionCacheFake()
	s := &Server{cfg: Config{MemoryProjectID: "p1"}, memory: f}
	ctx := context.Background()

	first := s.sessionOriginRows(ctx)
	byRoom := originByRoom(first)
	want := map[string]string{
		"run-sched":   sessionOriginScheduled,
		"run-board":   sessionOriginBoard,
		"run-extract": sessionOriginExtraction,
	}
	for room, origin := range want {
		if byRoom[room] != origin {
			t.Errorf("%s origin = %q, want %q", room, byRoom[room], origin)
		}
	}
	if f.listScheduledAgentsCalls != 1 {
		t.Fatalf("first resolve: ListScheduledAgents calls = %d, want 1", f.listScheduledAgentsCalls)
	}

	second := s.sessionOriginRows(ctx)
	if got, want := len(second), len(first); got != want {
		t.Errorf("cached rows = %d, want %d", got, want)
	}
	if f.listScheduledAgentsCalls != 1 {
		t.Errorf("second resolve re-read the rail listings: %d ListScheduledAgents calls, want 1", f.listScheduledAgentsCalls)
	}
}

// TestSessionOriginRowsCacheScopedByProject pins that the cache cannot serve one
// project's rail rows to another project.
func TestSessionOriginRowsCacheScopedByProject(t *testing.T) {
	f := sessionCacheFake()
	s := &Server{cfg: Config{MemoryProjectID: "p1"}, memory: f}

	s.sessionOriginRows(context.Background())
	other := withSessionContext(context.Background(), &sessionContext{ProjectID: "p2"})
	s.sessionOriginRows(other)

	if f.listScheduledAgentsCalls != 2 {
		t.Errorf("ListScheduledAgents calls = %d, want 2 (one per project)", f.listScheduledAgentsCalls)
	}
}

// TestSessionOriginRowsPartialReadNotCached pins that a failed listing is not
// cached: the rows that did load are still returned, but a transient blip must
// not pin every run's origin to "run" for the whole TTL.
func TestSessionOriginRowsPartialReadNotCached(t *testing.T) {
	f := sessionCacheFake()
	f.schedErr = errTest
	s := &Server{cfg: Config{MemoryProjectID: "p1"}, memory: f}
	ctx := context.Background()

	s.sessionOriginRows(ctx)
	s.sessionOriginRows(ctx)

	if f.listScheduledAgentsCalls != 2 {
		t.Errorf("ListScheduledAgents calls = %d, want 2 (a partial read must not be cached)", f.listScheduledAgentsCalls)
	}
}

// TestConversationMetaCachedAcrossResolves pins the fix for #1282's
// conversation multiplier: the header detail and its agent definition are read
// once and reused by later transcript resolves for the same project.
func TestConversationMetaCachedAcrossResolves(t *testing.T) {
	f := sessionCacheFake()
	s := &Server{cfg: Config{MemoryProjectID: "p1"}, memory: f}
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		hist, err := s.sessionTimeline(ctx, "conv-1")
		if err != nil {
			t.Fatalf("resolve %d: sessionTimeline: %v", i, err)
		}
		if hist.AgentID != "a1" || hist.AgentName != "diane" {
			t.Errorf("resolve %d: agent = %q/%q, want a1/diane", i, hist.AgentID, hist.AgentName)
		}
		if hist.CreatedAt != "2026-11-20T10:00:00Z" {
			t.Errorf("resolve %d: created_at = %q, want the conversation's start instant", i, hist.CreatedAt)
		}
	}

	if n := f.conversationFetches(); n != 1 {
		t.Errorf("GetConversation calls = %d, want 1 for two resolves", n)
	}
	if defs := f.definitionFetches(); len(defs) != 1 {
		t.Errorf("GetAgentDefinition calls = %v, want exactly one", defs)
	}
}

// TestSessionTimelineFallbackSharesConversationDetailRead pins that the stored
// message fallback and the header resolve share one conversation detail read
// inside a single transcript resolve.
func TestSessionTimelineFallbackSharesConversationDetailRead(t *testing.T) {
	f := sessionCacheFake()
	f.histories["conv-1"] = &ConversationHistory{ConversationID: "conv-1", Items: []json.RawMessage{}}
	s := &Server{cfg: Config{MemoryProjectID: "p1"}, memory: f}

	hist, err := s.sessionTimeline(context.Background(), "conv-1")
	if err != nil {
		t.Fatalf("sessionTimeline: %v", err)
	}
	if hist.AgentName != "diane" {
		t.Errorf("agent name = %q, want diane", hist.AgentName)
	}
	if n := f.conversationFetches(); n != 1 {
		t.Errorf("GetConversation calls = %d, want 1 (fallback + header share it)", n)
	}
}

// TestChatSessionTargetSeedsConversationMeta pins the hot path the issue names:
// the workspace page already fetched the conversation detail, so the transcript
// resolve that follows must not read it again.
func TestChatSessionTargetSeedsConversationMeta(t *testing.T) {
	f := sessionCacheFake()
	s := &Server{cfg: Config{MemoryProjectID: "p1"}, memory: f}
	ctx := context.Background()

	convID, _ := s.chatSessionTarget(ctx, "conv-1")
	if convID != "conv-1" {
		t.Fatalf("chatSessionTarget = %q, want conv-1", convID)
	}

	hist, err := s.sessionTimeline(ctx, "conv-1")
	if err != nil {
		t.Fatalf("sessionTimeline: %v", err)
	}
	if hist.AgentID != "a1" || hist.AgentName != "diane" {
		t.Errorf("agent = %q/%q, want a1/diane", hist.AgentID, hist.AgentName)
	}
	if n := f.conversationFetches(); n != 1 {
		t.Errorf("GetConversation calls = %d, want 1 (page read seeds the transcript)", n)
	}
}

// TestConversationMetaNotCachedWithoutProjectScope pins the guard: a request
// with no project scope has nothing safe to key the cache by, so it keeps
// reading the backend (and cannot poison a project's entry).
func TestConversationMetaNotCachedWithoutProjectScope(t *testing.T) {
	f := sessionCacheFake()
	s := &Server{memory: f}
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if _, err := s.sessionTimeline(ctx, "conv-1"); err != nil {
			t.Fatalf("resolve %d: sessionTimeline: %v", i, err)
		}
	}
	if n := f.conversationFetches(); n != 2 {
		t.Errorf("GetConversation calls = %d, want 2 (no project scope, no cache)", n)
	}
}
