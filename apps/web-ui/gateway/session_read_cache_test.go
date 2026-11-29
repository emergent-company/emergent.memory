package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

// testClock is a stepping clock injected as Server.sessionCacheClock, so the
// cache boundaries below can be crossed without sleeping for a TTL.
type testClock struct{ at time.Time }

func newTestClock() *testClock { return &testClock{at: time.Unix(1_700_000_000, 0)} }

func (c *testClock) now() time.Time { return c.at }

func (c *testClock) advance(d time.Duration) { c.at = c.at.Add(d) }

// cacheTestServer returns a project-scoped server whose session read caches run
// on clock.
func cacheTestServer(f *fakeMemory, clock *testClock) *Server {
	s := &Server{cfg: Config{MemoryProjectID: "p1"}, memory: f}
	s.sessionCacheClock = clock.now
	return s
}

// TestSessionOriginRowsExpireAfterTTL pins the staleness argument the origin
// cache rests on: an entry older than sessionOriginCacheTTL is not served. The
// cache is only allowed to hand back a 10s-old origin because it stops doing so
// after 10s, so a regression that drops the comparison must fail a test.
func TestSessionOriginRowsExpireAfterTTL(t *testing.T) {
	f := sessionCacheFake()
	clock := newTestClock()
	s := cacheTestServer(f, clock)
	ctx := context.Background()

	first := s.sessionOriginRows(ctx)
	if f.listScheduledAgentsCalls != 1 {
		t.Fatalf("cold read: ListScheduledAgents calls = %d, want 1", f.listScheduledAgentsCalls)
	}

	clock.advance(sessionOriginCacheTTL - time.Nanosecond)
	if got := s.sessionOriginRows(ctx); len(got) != len(first) {
		t.Errorf("just inside the TTL: rows = %d, want the cached %d", len(got), len(first))
	}
	if f.listScheduledAgentsCalls != 1 {
		t.Fatalf("just inside the TTL: ListScheduledAgents calls = %d, want 1 (served from cache)", f.listScheduledAgentsCalls)
	}

	// Exactly at the TTL the entry is expired: the comparison is `<`, matching
	// the sweep in putConversationMetaLocked.
	clock.advance(time.Nanosecond)
	rows := s.sessionOriginRows(ctx)
	if f.listScheduledAgentsCalls != 2 {
		t.Fatalf("at the TTL: ListScheduledAgents calls = %d, want 2 (an expired entry must be re-read)", f.listScheduledAgentsCalls)
	}
	if got := originByRoom(rows)["run-sched"]; got != sessionOriginScheduled {
		t.Errorf("re-read rows lost the run's origin: %q, want %q", got, sessionOriginScheduled)
	}
}

// TestConversationMetaExpiresAfterTTL pins the same boundary for the
// conversation header cache: a fresh entry saves the detail and definition
// reads, and an entry past conversationMetaCacheTTL pays them again.
func TestConversationMetaExpiresAfterTTL(t *testing.T) {
	f := sessionCacheFake()
	clock := newTestClock()
	s := cacheTestServer(f, clock)
	ctx := context.Background()

	got, ok := s.conversationMeta(ctx, "conv-1")
	if !ok || got.agentName != "diane" || !got.nameResolved {
		t.Fatalf("cold read: entry = %+v, ok = %v; want diane resolved", got, ok)
	}
	if n := f.conversationFetches(); n != 1 {
		t.Fatalf("cold read: GetConversation calls = %d, want 1", n)
	}
	if defs := f.definitionFetches(); len(defs) != 1 {
		t.Fatalf("cold read: GetAgentDefinition calls = %v, want 1", defs)
	}

	clock.advance(conversationMetaCacheTTL - time.Nanosecond)
	if e, ok := s.conversationMeta(ctx, "conv-1"); !ok || e.agentName != "diane" {
		t.Errorf("just inside the TTL: entry = %+v, ok = %v; want the cached diane", e, ok)
	}
	if n := f.conversationFetches(); n != 1 {
		t.Errorf("just inside the TTL: GetConversation calls = %d, want 1 (served from cache)", n)
	}
	if defs := f.definitionFetches(); len(defs) != 1 {
		t.Errorf("just inside the TTL: GetAgentDefinition calls = %v, want 1 (served from cache)", defs)
	}

	clock.advance(time.Nanosecond)
	if e, ok := s.conversationMeta(ctx, "conv-1"); !ok || e.agentName != "diane" {
		t.Errorf("at the TTL: entry = %+v, ok = %v; want diane from the re-read", e, ok)
	}
	if n := f.conversationFetches(); n != 2 {
		t.Errorf("at the TTL: GetConversation calls = %d, want 2 (an expired entry must be re-read)", n)
	}
	if defs := f.definitionFetches(); len(defs) != 2 {
		t.Errorf("at the TTL: GetAgentDefinition calls = %v, want 2 (the re-read re-resolves the name)", defs)
	}
}

// blockingScheduledMemory runs before on every ListScheduledAgents call, so a
// test can hold a cold origin load open while a second caller arrives.
type blockingScheduledMemory struct {
	*fakeMemory
	before func()
}

func (m *blockingScheduledMemory) ListScheduledAgents(ctx context.Context) ([]ScheduledAgent, error) {
	m.before()
	return m.fakeMemory.ListScheduledAgents(ctx)
}

// TestSessionOriginRowsCoalescesConcurrentMisses pins the singleflight: two
// concurrent transcript opens that both miss must run the rail listings once,
// and must not both populate the cache.
func TestSessionOriginRowsCoalescesConcurrentMisses(t *testing.T) {
	base := sessionCacheFake()
	var loads atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	mem := &blockingScheduledMemory{fakeMemory: base, before: func() {
		if loads.Add(1) == 1 {
			close(started)
			<-release
		}
	}}
	s := &Server{cfg: Config{MemoryProjectID: "p1"}, memory: mem}
	ctx := context.Background()

	results := make([][]sessionSummary, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		results[0] = s.sessionOriginRows(ctx)
	}()
	<-started
	// The first load is still in flight, so the second caller misses too and
	// must join it rather than start a second set of listing reads.
	go func() {
		defer wg.Done()
		results[1] = s.sessionOriginRows(ctx)
	}()
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := loads.Load(); got != 1 {
		t.Fatalf("ListScheduledAgents calls = %d, want 1 (concurrent misses must coalesce)", got)
	}
	if len(results[0]) == 0 || len(results[0]) != len(results[1]) {
		t.Fatalf("coalesced callers saw %d and %d rows, want the same non-empty read", len(results[0]), len(results[1]))
	}
	if got := originByRoom(results[1])["run-sched"]; got != sessionOriginScheduled {
		t.Errorf("joined caller's rows lost the run's origin: %q, want %q", got, sessionOriginScheduled)
	}

	s.sessionOriginMu.Lock()
	cached, populated := s.sessionOriginCache["p1"]
	s.sessionOriginMu.Unlock()
	if !populated || len(cached.rows) != len(results[0]) {
		t.Errorf("cache = (%d rows, populated = %v), want the single coalesced read", len(cached.rows), populated)
	}
}

// TestRememberConversationMetaDoesNotDowngradeResolvedEntry pins the seeding
// guard: a fresh, fully resolved entry is not replaced by a partial seed. A
// detail that does not carry the agent definition would otherwise blank the
// resolved agent name for the rest of the TTL.
func TestRememberConversationMetaDoesNotDowngradeResolvedEntry(t *testing.T) {
	f := sessionCacheFake()
	clock := newTestClock()
	s := cacheTestServer(f, clock)
	ctx := context.Background()

	resolved, ok := s.conversationMeta(ctx, "conv-1")
	if !ok || !resolved.nameResolved || resolved.agentName != "diane" {
		t.Fatalf("resolved entry = %+v, ok = %v; want diane resolved", resolved, ok)
	}

	// A partial detail: no AgentDefinitionID means nameResolved is true with an
	// empty name, the shape that would blank the header.
	s.rememberConversationMeta(ctx, "conv-1", &ConversationDetail{ID: "conv-1", CreatedAt: "2026-11-21T00:00:00Z"})

	key := "p1\x00conv-1"
	s.convMetaMu.Lock()
	cached, ok := s.convMetaCache[key]
	s.convMetaMu.Unlock()
	if !ok {
		t.Fatal("cache entry disappeared")
	}
	if !cached.nameResolved || cached.agentName != "diane" {
		t.Errorf("partial seed downgraded the resolved entry: name = %q, resolved = %v", cached.agentName, cached.nameResolved)
	}
	if cached.agentID != "a1" || cached.createdAt != "2026-11-20T10:00:00Z" {
		t.Errorf("partial seed replaced the resolved header: agent = %q, created_at = %q", cached.agentID, cached.createdAt)
	}

	// The following transcript resolve still reports the resolved name and pays
	// no extra definition read.
	hist, err := s.sessionTimeline(ctx, "conv-1")
	if err != nil {
		t.Fatalf("sessionTimeline: %v", err)
	}
	if hist.AgentID != "a1" || hist.AgentName != "diane" {
		t.Errorf("agent = %q/%q, want a1/diane", hist.AgentID, hist.AgentName)
	}
	if defs := f.definitionFetches(); len(defs) != 1 {
		t.Errorf("GetAgentDefinition calls = %v, want 1 (the guard kept the resolved name)", defs)
	}
	if n := f.conversationFetches(); n != 1 {
		t.Errorf("GetConversation calls = %d, want 1", n)
	}
}

// TestRememberConversationMetaSeedAppliesAfterTTL pins that the no-downgrade
// guard is TTL-bounded: an entry past conversationMetaCacheTTL no longer
// protects its value, because it is due to be re-read anyway.
func TestRememberConversationMetaSeedAppliesAfterTTL(t *testing.T) {
	f := sessionCacheFake()
	clock := newTestClock()
	s := cacheTestServer(f, clock)
	ctx := context.Background()

	if _, ok := s.conversationMeta(ctx, "conv-1"); !ok {
		t.Fatal("cold read failed")
	}
	clock.advance(conversationMetaCacheTTL)

	s.rememberConversationMeta(ctx, "conv-1", &ConversationDetail{ID: "conv-1", CreatedAt: "2026-11-21T00:00:00Z"})

	s.convMetaMu.Lock()
	cached := s.convMetaCache["p1\x00conv-1"]
	s.convMetaMu.Unlock()
	if cached.createdAt != "2026-11-21T00:00:00Z" {
		t.Errorf("created_at = %q, want the stale entry reseeded from the newer detail", cached.createdAt)
	}
}

// TestRememberConversationMetaSeedsUnresolvedEntry pins the other side of the
// guard: a partial seed still lands when there is no fresh resolved entry, so
// the detail read the page already paid for is reused.
func TestRememberConversationMetaSeedsUnresolvedEntry(t *testing.T) {
	f := sessionCacheFake()
	clock := newTestClock()
	s := cacheTestServer(f, clock)
	ctx := context.Background()

	s.rememberConversationMeta(ctx, "conv-2", &ConversationDetail{ID: "conv-2", CreatedAt: "2026-11-22T00:00:00Z", AgentDefinitionID: "a1"})

	key := "p1\x00conv-2"
	s.convMetaMu.Lock()
	cached, ok := s.convMetaCache[key]
	s.convMetaMu.Unlock()
	if !ok || cached.createdAt != "2026-11-22T00:00:00Z" || cached.nameResolved {
		t.Fatalf("seed = %+v, ok = %v; want the page's detail cached with the name still unresolved", cached, ok)
	}

	e, ok := s.conversationMeta(ctx, "conv-2")
	if !ok || e.agentName != "diane" || e.createdAt != "2026-11-22T00:00:00Z" {
		t.Errorf("resolve after seed = %+v, ok = %v; want diane with the seeded start instant", e, ok)
	}
	if n := f.conversationFetches(); n != 0 {
		t.Errorf("GetConversation calls = %d, want 0 (the seed avoided the detail read)", n)
	}
}

// TestConversationMetaCacheResetsAtEntryCap pins the cap branch: a long-lived
// gateway must not retain an entry for every conversation ever opened. When the
// map reaches convMetaCacheMaxEntries and nothing in it has expired, it is
// reset rather than grown.
func TestConversationMetaCacheResetsAtEntryCap(t *testing.T) {
	f := sessionCacheFake()
	clock := newTestClock()
	s := cacheTestServer(f, clock)

	s.convMetaMu.Lock()
	s.convMetaCache = make(map[string]conversationMetaEntry, convMetaCacheMaxEntries)
	for i := 0; i < convMetaCacheMaxEntries-1; i++ {
		s.convMetaCache[fmt.Sprintf("conv-%d", i)] = conversationMetaEntry{agentName: "diane", nameResolved: true, at: clock.now()}
	}
	s.convMetaMu.Unlock()

	// This insert fills the map to the cap with no expired entry to sweep.
	s.storeConversationMeta("fresh", conversationMetaEntry{agentName: "diane", nameResolved: true, at: clock.now()})

	s.convMetaMu.Lock()
	size := len(s.convMetaCache)
	_, kept := s.convMetaCache["fresh"]
	s.convMetaMu.Unlock()
	if size >= convMetaCacheMaxEntries {
		t.Fatalf("cache size = %d, want it bounded below the %d cap", size, convMetaCacheMaxEntries)
	}
	if size != 0 || kept {
		t.Errorf("cache = %d entries (fresh kept = %v), want the reset the cap branch performs", size, kept)
	}
}

// TestConversationMetaCacheSweepsExpiredEntriesAtCap pins the other half of the
// cap branch: expired entries are dropped first and the fresh one survives, so
// hitting the cap under normal churn does not discard live entries.
func TestConversationMetaCacheSweepsExpiredEntriesAtCap(t *testing.T) {
	f := sessionCacheFake()
	clock := newTestClock()
	s := cacheTestServer(f, clock)

	s.convMetaMu.Lock()
	s.convMetaCache = make(map[string]conversationMetaEntry, convMetaCacheMaxEntries)
	for i := 0; i < convMetaCacheMaxEntries-1; i++ {
		s.convMetaCache[fmt.Sprintf("stale-%d", i)] = conversationMetaEntry{
			agentName:    "old",
			nameResolved: true,
			at:           clock.now().Add(-conversationMetaCacheTTL),
		}
	}
	s.convMetaMu.Unlock()

	// The insert fills the map to the cap; the sweep drops every expired entry.
	s.storeConversationMeta("fresh", conversationMetaEntry{agentName: "diane", nameResolved: true, at: clock.now()})

	s.convMetaMu.Lock()
	size := len(s.convMetaCache)
	fresh, kept := s.convMetaCache["fresh"]
	s.convMetaMu.Unlock()
	if size != 1 || !kept {
		t.Fatalf("cache = %d entries (fresh kept = %v), want only the fresh entry", size, kept)
	}
	if fresh.agentName != "diane" {
		t.Errorf("fresh agent name = %q, want diane", fresh.agentName)
	}
}
