package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// The work board's live refresh, exercised over a real (in-memory) response
// writer so the assertion is about what a client receives on the wire rather than
// about a helper. workStreamCoalesce and workStreamHeartbeat are package-level
// vars precisely so these tests can shrink them (see work_stream.go).

// setWorkStreamTiming shrinks the stream's two intervals for one test.
func setWorkStreamTiming(t *testing.T, window, heartbeat time.Duration) {
	t.Helper()
	prevWindow, prevHeartbeat := workStreamCoalesce, workStreamHeartbeat
	workStreamCoalesce, workStreamHeartbeat = window, heartbeat
	t.Cleanup(func() {
		workStreamCoalesce, workStreamHeartbeat = prevWindow, prevHeartbeat
	})
}

// TestWorkStreamEventRelevant is the whole point of the live refresh: the work
// path announces a move with entity.status_changed (and reassignment with
// entity.assigned), not entity.updated. A filter that misses them leaves the
// board frozen until a manual reload.
func TestWorkStreamEventRelevant(t *testing.T) {
	tests := []struct {
		name  string
		event string
		data  string
		want  bool
	}{
		{"status change on a work item", "entity.status_changed", `{"entity":"graph_object","id":"w1"}`, true},
		{"reassignment on a work item", "entity.assigned", `{"entity":"graph_object","id":"w1"}`, true},
		{"work item created", "entity.created", `{"entity":"graph_object","id":"w1"}`, true},
		{"work item updated", "entity.updated", `{"entity":"graph_object","id":"w1"}`, true},
		{"work item deleted", "entity.deleted", `{"entity":"graph_object","id":"w1"}`, true},
		{"agent run badge moved", "entity.updated", `{"entity":"agent_run","id":"r1"}`, true},
		{"batch of objects", "entity.batch", `{"entity":"graph_object","ids":["a","b"]}`, true},
		{"document event is not board state", "entity.updated", `{"entity":"document","id":"d1"}`, false},
		{"notification event is not board state", "entity.created", `{"entity":"notification","id":"n1"}`, false},
		{"heartbeat frame", "heartbeat", `{"ts":"now"}`, false},
		{"connected frame", "connected", `{"connection_id":"c1"}`, false},
		{"malformed payload", "entity.status_changed", `not json`, false},
		{"empty payload", "entity.status_changed", ``, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := workStreamEventRelevant(tt.event, tt.data); got != tt.want {
				t.Errorf("workStreamEventRelevant(%q, %q) = %v, want %v", tt.event, tt.data, got, tt.want)
			}
		})
	}
}

// TestWorkStreamHealthEventRelevant pins the second signal the stream listens
// for. The banner exists to report an agent that stopped working, and the events
// that prove it are agent.updated — not work-item state. A health change must
// not be mistaken for a board change (which would re-morph the matrices), and a
// work-item change must not be mistaken for one.
func TestWorkStreamHealthEventRelevant(t *testing.T) {
	tests := []struct {
		name  string
		event string
		data  string
		want  bool
	}{
		{"agent disabled or failed", "agent.updated", `{"entity":"agent","id":"a1","data":{"enabled":false}}`, true},
		{"agent created", "agent.created", `{"entity":"agent","id":"a1"}`, true},
		{"agent deleted", "agent.deleted", `{"entity":"agent","id":"a1"}`, true},
		{"generic entity event on an agent", "entity.updated", `{"entity":"agent","id":"a1"}`, true},
		{"work item change is board state, not health", "entity.status_changed", `{"entity":"graph_object","id":"w1"}`, false},
		{"agent run badge is board state, not health", "entity.updated", `{"entity":"agent_run","id":"r1"}`, false},
		{"notification is not health", "entity.created", `{"entity":"notification","id":"n1"}`, false},
		{"heartbeat frame", "heartbeat", `{"ts":"now"}`, false},
		{"malformed payload", "agent.updated", `not json`, false},
		{"empty payload", "agent.updated", ``, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := workStreamHealthEventRelevant(tt.event, tt.data); got != tt.want {
				t.Errorf("workStreamHealthEventRelevant(%q, %q) = %v, want %v", tt.event, tt.data, got, tt.want)
			}
		})
	}
}

// The SSE wire format is line-oriented, so a multi-line HTML fragment must be
// split across `data:` lines and rejoined by the client parser. Emitting raw
// newlines would truncate the frame at its first line.
func TestWriteSSEPartialSplitsLines(t *testing.T) {
	rec := httptest.NewRecorder()
	if err := writeSSEPartial(rec, "#work-board", "outerMorph", "<div id=\"work-board\">\n<p>hi</p>\n</div>"); err != nil {
		t.Fatalf("writeSSEPartial: %v", err)
	}
	got := rec.Body.String()
	want := "data: <hx-partial hx-target=\"#work-board\" hx-swap=\"outerMorph\"><div id=\"work-board\">\n" +
		"data: <p>hi</p>\n" +
		"data: </div></hx-partial>\n\n"
	if got != want {
		t.Errorf("frame mismatch\n got: %q\nwant: %q", got, want)
	}
	if strings.Contains(strings.TrimSuffix(got, "\n\n"), "\n\n") {
		t.Errorf("frame contains a blank line before its terminator: %q", got)
	}
}

// streamRecorder is an http.ResponseWriter a streaming handler can keep writing
// to while the test reads what has arrived so far. httptest.ResponseRecorder
// offers no safe concurrent access, and the handler's writes come from its own
// goroutine.
type streamRecorder struct {
	header http.Header
	mu     sync.Mutex
	buf    bytes.Buffer
}

func newStreamRecorder() *streamRecorder {
	return &streamRecorder{header: make(http.Header)}
}

func (r *streamRecorder) Header() http.Header { return r.header }

func (r *streamRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.Write(p)
}

func (r *streamRecorder) WriteHeader(int) {}

// Flush satisfies http.Flusher so writeSSEPartial's per-frame flush reaches a
// writer it recognises.
func (r *streamRecorder) Flush() {}

func (r *streamRecorder) body() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

// workStreamMemory is a fakeMemory whose work items and agent list the test can
// change while the stream goroutine reads them (fakeMemory's fields are
// unsynchronised, which the race detector rightly flags).
type workStreamMemory struct {
	*fakeMemory
	mu          sync.Mutex
	items       []WorkItem
	agents      []ScheduledAgent
	agentsErr   error
	queues      []AgentQueueStat
	queuesErr   error
	runsByAgent map[string][]ScheduledAgentRun
	runsErr     error
	runFetches  int
}

func (m *workStreamMemory) ListWorkItems(context.Context, string, string, int, bool) ([]WorkItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.items, nil
}

func (m *workStreamMemory) ListScheduledAgents(context.Context) ([]ScheduledAgent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.agentsErr != nil {
		return nil, m.agentsErr
	}
	return m.agents, nil
}

func (m *workStreamMemory) QueueStats(context.Context) ([]AgentQueueStat, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.queuesErr != nil {
		return nil, m.queuesErr
	}
	return m.queues, nil
}

// ListScheduledAgentRuns overrides the embedded fake so the test can count how
// often the stream re-reads an agent's history (the idle tick fires every
// coalesce interval; a fetch per tick would be a permanent N+1).
func (m *workStreamMemory) ListScheduledAgentRuns(_ context.Context, id string) ([]ScheduledAgentRun, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runFetches++
	if m.runsErr != nil {
		return nil, m.runsErr
	}
	return m.runsByAgent[id], nil
}

func (m *workStreamMemory) setRuns(id string, runs ...ScheduledAgentRun) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.runsByAgent == nil {
		m.runsByAgent = map[string][]ScheduledAgentRun{}
	}
	m.runsByAgent[id] = runs
}

func (m *workStreamMemory) setRunsErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runsErr = err
}

func (m *workStreamMemory) runFetchCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.runFetches
}

func (m *workStreamMemory) setQueues(queues ...AgentQueueStat) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queues = queues
}

func (m *workStreamMemory) setQueuesErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queuesErr = err
}

func (m *workStreamMemory) setItems(items ...WorkItem) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.items = items
}

func (m *workStreamMemory) setAgents(agents ...ScheduledAgent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.agents = agents
}

func (m *workStreamMemory) setAgentsErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.agentsErr = err
}

// workStreamTestMemory is a two-type board (Task, Bug) holding one Task, so the
// catch-up frame renders one matrix of two types and both readouts are populated.
func workStreamTestMemory(pr io.ReadCloser) *workStreamMemory {
	return &workStreamMemory{
		fakeMemory: &fakeMemory{
			compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
				{Name: "Task", BoardEnabled: true, AllowedStatuses: []string{"ready", "in_progress", "done"}},
				{Name: "Bug", BoardEnabled: true, AllowedStatuses: []string{"open", "closed"}},
			}},
			eventStreamBody: pr,
		},
		items: []WorkItem{
			{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "ready"},
		},
	}
}

// workStreamOneOfEachType is workStreamTestMemory with a Bug beside the Task, so
// every board type carries an item: a filtered board can be compared against a
// selected type that is not the default, and a "the frame did not widen to every
// type" assertion over it can actually fail (#878).
func workStreamOneOfEachType(pr io.ReadCloser) *workStreamMemory {
	f := workStreamTestMemory(pr)
	f.items = append(f.items, WorkItem{CanonicalID: "b1", Type: "Bug", Key: "crash-1", Status: "open"})
	return f
}

// startWorkBoardStream runs GET /work/board/stream on the work-board routes and
// returns the recording writer plus a stop func. It selects the Task type
// explicitly because the default page draws the first board type (Bug, which
// sorts first) while most fixtures hold Task items; a test about the default
// selection uses startWorkBoardStreamAt with a bare stream URL. The request
// context is the stream's only exit, so cancel is what ends it.
func startWorkBoardStream(t *testing.T, f MemoryBackend) (*streamRecorder, func()) {
	t.Helper()
	return startWorkBoardStreamAt(t, f, "/work/board/stream?type=Task")
}

// startWorkBoardStreamAt is startWorkBoardStream with an explicit target, which
// is how the board's view state (the type filter) reaches the stream: hx-sse
// connects with the query the page rendered.
func startWorkBoardStreamAt(t *testing.T, f MemoryBackend, target string) (*streamRecorder, func()) {
	t.Helper()
	_, e := newWorkBoardEcho(f)
	rec := newStreamRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, target, nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.ServeHTTP(rec, req)
	}()
	stop := func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("work board stream did not stop after its context was cancelled")
		}
	}
	return rec, stop
}

// frameCount counts the <hx-partial> directives addressed at one region. The
// target is matched with its closing quote so "#work-board" does not also count
// "#work-board-count" or "#work-board-health".
func frameCount(body, target string) int {
	return strings.Count(body, `hx-target="`+target+`"`)
}

func waitForFrames(t *testing.T, rec *streamRecorder, target string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		body := rec.body()
		if frameCount(body, target) >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d %s frame(s); got:\n%s", want, target, body)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitForOccurrences(t *testing.T, rec *streamRecorder, needle string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		body := rec.body()
		if strings.Count(body, needle) >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %q ×%d; got:\n%s", needle, want, body)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// writeUpstreamEvents writes alternating event/data pairs as upstream SSE
// frames. Both lines of a pair are written together so a burst really lands in
// one coalescing window.
func writeUpstreamEvents(t *testing.T, w io.Writer, pairs ...string) {
	t.Helper()
	for i := 0; i+1 < len(pairs); i += 2 {
		frame := "event: " + pairs[i] + "\ndata: " + pairs[i+1] + "\n\n"
		if _, err := io.WriteString(w, frame); err != nil {
			t.Fatalf("write upstream event %s: %v", pairs[i], err)
		}
	}
}

// TestWorkBoardStreamPushesFrames asserts the endpoint's contract end to end over
// a real HTTP connection: it answers with text/event-stream, sends a catch-up
// frame set immediately, and pushes another frame when the upstream project
// stream reports an entity.status_changed event.
func TestWorkBoardStreamPushesFrames(t *testing.T) {
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })

	f := workStreamTestMemory(pr)
	_, e := newWorkBoardEcho(f)
	srv := httptest.NewServer(e)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/work/board/stream?type=Task")
	if err != nil {
		t.Fatalf("GET /work/board/stream: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(resp.Body)
	first := readSSEUntil(t, reader, `hx-target="#work-board" hx-swap`)
	if !strings.Contains(first, `id="work-board"`) || !strings.Contains(first, "data-board-status-map") {
		t.Fatalf("catch-up frame does not carry the board fragment:\n%s", first)
	}
	if strings.Contains(first, "board-drawer") {
		t.Errorf("the frame must not target a drawer that no longer exists:\n%s", first)
	}

	// The event must describe a change the matrices render: an event that leaves
	// the frame identical is suppressed on purpose (see
	// TestWorkBoardStreamSkipsAnUnchangedBoardAndSendsAChangedOne).
	f.setItems(WorkItem{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "done"})

	if _, err := io.WriteString(pw, "event: entity.status_changed\ndata: {\"entity\":\"graph_object\",\"id\":\"w1\"}\n\n"); err != nil {
		t.Fatalf("write upstream event: %v", err)
	}
	second := readSSEUntil(t, reader, `hx-target="#work-board" hx-swap`)
	if !strings.Contains(second, `data-board-status-map`) {
		t.Fatalf("event-driven frame does not carry the rendered board:\n%s", second)
	}
	if !strings.Contains(second, `data-board-status="done"`) {
		t.Fatalf("event-driven frame does not carry the item's new status:\n%s", second)
	}
}

// The stream renders from the connecting request's query, so a filtered board
// must not be widened by the mandatory catch-up frame: the controls sit outside
// the swap region and would still show the subset. This is the live half of the
// review finding (the page half is TestWorkBoardViewConnectsTheStreamWithItsView).
func TestWorkBoardStreamRendersTheConnectingView(t *testing.T) {
	// The default board is this test's control: with no ?type= it must draw the
	// first board type (Bug sorts before Task). Without that, the "Task selected"
	// assertion below could pass on a fixture that never drew Bug at all — the
	// defect #878 reported.
	prWide, pwWide := io.Pipe()
	t.Cleanup(func() { _ = pwWide.Close() })
	wide, stopWide := startWorkBoardStreamAt(t, workStreamOneOfEachType(prWide), "/work/board/stream")
	defer stopWide()
	waitForFrames(t, wide, "#work-board", 1, 2*time.Second)
	if !strings.Contains(wide.body(), `data-testid="work-type-Bug"`) {
		t.Fatalf("the default board did not draw the first type, so the narrowing assertion below could not fail:\n%s", wide.body())
	}
	if strings.Contains(wide.body(), `data-testid="work-type-Task"`) {
		t.Fatalf("the one-type board drew two type identities:\n%s", wide.body())
	}

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })

	rec, stop := startWorkBoardStreamAt(t, workStreamOneOfEachType(pr), "/work/board/stream?type=Task&execFilter=1&exec=idle")
	defer stop()

	waitForFrames(t, rec, "#work-board", 1, 2*time.Second)
	body := rec.body()
	if !strings.Contains(body, `data-testid="work-type-Task"`) {
		t.Errorf("catch-up frame dropped the connecting type filter:\n%s", body)
	}
	if strings.Contains(body, `data-testid="work-type-Bug"`) {
		t.Errorf("catch-up frame widened a filtered board to every type:\n%s", body)
	}
	if !strings.Contains(body, `data-board-query="exec=idle&amp;execFilter=1&amp;type=Task"`) {
		t.Errorf("catch-up frame lost the view state it has to republish:\n%s", body)
	}
}

// A failed upstream connection must still answer as an event stream: htmx only
// takes over text/event-stream responses, so an HTTP error here would end the
// live connection for the life of the tab.
func TestWorkBoardStreamUnavailableAnswersWithRetryableSSE(t *testing.T) {
	f := &fakeMemory{eventStreamErr: errors.New("memory 502 bad gateway")}
	_, e := newWorkBoardEcho(f)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/work/board/stream", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (so hx-sse keeps the connection)", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	if body := rec.Body.String(); !strings.Contains(body, "retry:") {
		t.Errorf("unavailable response carries no retry hint: %q", body)
	}
}

// A burst of board-relevant events must produce one re-render per coalescing
// window, always from the newest state — not one render per event.
func TestWorkBoardStreamCoalescesBursts(t *testing.T) {
	const window = 300 * time.Millisecond
	setWorkStreamTiming(t, window, time.Hour)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	f := workStreamTestMemory(pr)
	rec, stop := startWorkBoardStream(t, f)
	defer stop()

	// Catch-up frame first: the connection is live before the burst.
	waitForFrames(t, rec, "#work-board", 1, 2*time.Second)

	// The burst moves two items, so each coalesced render has something to draw.
	// An event that leaves the matrices identical sends nothing now, which would
	// make this test pass without proving it coalesced anything.
	f.setItems(
		WorkItem{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "done"},
		WorkItem{CanonicalID: "w2", Type: "Task", Key: "ship-2", Status: "ready"},
	)
	writeUpstreamEvents(t, pw,
		"entity.status_changed", `{"entity":"graph_object","id":"w1"}`,
		"entity.assigned", `{"entity":"graph_object","id":"w2"}`,
	)

	// One coalesced re-render: catch-up + burst.
	waitForFrames(t, rec, "#work-board", 2, 2*time.Second)
	// Let more than one window pass: a per-event renderer has already emitted
	// the burst's second frame by now.
	time.Sleep(3 * window)
	if got := frameCount(rec.body(), "#work-board"); got != 2 {
		t.Fatalf("a burst of two events produced %d #work-board frame(s), want 2 (catch-up + one coalesced re-render); a later frame means the renderer ran per event:\n%s", got, rec.body())
	}

	// A change after the window opens a new one and gets its own frame.
	f.setItems(
		WorkItem{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "done"},
		WorkItem{CanonicalID: "w2", Type: "Task", Key: "ship-2", Status: "ready"},
		WorkItem{CanonicalID: "w3", Type: "Task", Key: "ship-3", Status: "in_progress"},
	)
	writeUpstreamEvents(t, pw, "entity.created", `{"entity":"graph_object","id":"w3"}`)
	waitForFrames(t, rec, "#work-board", 3, 2*time.Second)
}

// An idle stream must still be kept alive: a comment-only heartbeat line stops
// proxies and CDNs from reaping the connection, and it has to keep coming.
func TestWorkBoardStreamHeartbeatsAnIdleStream(t *testing.T) {
	setWorkStreamTiming(t, 10*time.Millisecond, 40*time.Millisecond)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	rec, stop := startWorkBoardStream(t, workStreamTestMemory(pr))
	defer stop()

	waitForFrames(t, rec, "#work-board", 1, 2*time.Second)
	waitForOccurrences(t, rec, ": heartbeat", 1, 3*time.Second)
	// A second heartbeat proves the first tick did not end the stream.
	waitForOccurrences(t, rec, ": heartbeat", 2, 3*time.Second)

	if body := rec.body(); !strings.Contains(body, "<hx-partial") {
		t.Fatalf("heartbeat stream lost its frames:\n%s", body)
	}
}

// A board-relevant event that changes nothing the matrices render must not morph
// them. Every frame is the whole matrix region, and re-morphing identical HTML
// still costs the client a full-region diff — with agent-run events arriving
// continuously that is what made the board appear to jump on its own. The tab
// strip and health readouts already suppress themselves; this pins the matrices to
// the same rule, and pins that a real change still lands.
func TestWorkBoardStreamSkipsAnUnchangedBoardAndSendsAChangedOne(t *testing.T) {
	setWorkStreamTiming(t, 20*time.Millisecond, time.Hour)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	f := workStreamTestMemory(pr)
	rec, stop := startWorkBoardStream(t, f)
	defer stop()

	// Catch-up sends the matrices, the count and the (empty) health readout once.
	waitForFrames(t, rec, "#work-board", 1, 2*time.Second)
	waitForFrames(t, rec, "#work-board-tabs", 1, 2*time.Second)
	waitForFrames(t, rec, "#work-board-health", 1, 2*time.Second)

	// An event that leaves the rendered board identical is coalesced but sends
	// nothing: give the ticker several chances to get it wrong.
	writeUpstreamEvents(t, pw, "entity.status_changed", `{"entity":"graph_object","id":"w1"}`)
	time.Sleep(150 * time.Millisecond)
	if got := frameCount(rec.body(), "#work-board"); got != 1 {
		t.Fatalf("an unchanged board was re-morphed (%d frames, want the catch-up only)", got)
	}

	// A change the matrices render still lands, carrying the item.
	f.setItems(WorkItem{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "done"})
	writeUpstreamEvents(t, pw, "entity.status_changed", `{"entity":"graph_object","id":"w1"}`)
	waitForFrames(t, rec, "#work-board", 2, 2*time.Second)
	waitForOccurrences(t, rec, "work-card-w1", 2, 2*time.Second)
}

// The tab strip is a readout of its own: the catch-up frame sends it once so the
// connection starts from the page's strip. It carries no per-type counter since
// #2000, so a work-item change cannot alter what it renders — re-sending it would
// morph identical HTML on every event.
func TestWorkBoardStreamSendsTheStripOnceAndLeavesItAlone(t *testing.T) {
	setWorkStreamTiming(t, 20*time.Millisecond, time.Hour)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	f := workStreamTestMemory(pr)
	rec, stop := startWorkBoardStream(t, f)
	defer stop()

	waitForFrames(t, rec, "#work-board-tabs", 1, 2*time.Second)
	if body := rec.body(); !strings.Contains(body, `data-testid="work-type-tab-Task"`) {
		t.Fatalf("catch-up tabs do not carry the Task tab:\n%s", body)
	}

	// A status move lands as a board frame; the strip does not change.
	f.setItems(WorkItem{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "done"})
	writeUpstreamEvents(t, pw, "entity.status_changed", `{"entity":"graph_object","id":"w1"}`)
	waitForFrames(t, rec, "#work-board", 2, 2*time.Second)

	// A second Task used to change the Task tab's count and re-send the strip.
	f.setItems(
		WorkItem{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "done"},
		WorkItem{CanonicalID: "w2", Type: "Task", Key: "ship-2", Status: "ready"},
	)
	writeUpstreamEvents(t, pw, "entity.created", `{"entity":"graph_object","id":"w2"}`)
	waitForFrames(t, rec, "#work-board", 3, 2*time.Second)

	time.Sleep(150 * time.Millisecond)
	if got := frameCount(rec.body(), "#work-board-tabs"); got != 1 {
		t.Errorf("the countless tab strip was re-sent (%d frames, want the catch-up only)", got)
	}
}

// The health readout exists to warn about an agent that stopped doing its job,
// and the situations it warns about — an operator/breaker disabling an agent, a
// reaction agent failing with no work item bound — publish no work-item event at
// all. Refreshing the banner on the next unrelated work-item change is
// backwards: it must catch up by itself, from the agent.updated event the
// health write publishes (#2011). The heartbeat is deliberately off here: a
// heartbeat-driven refresh must not be able to make this pass.
func TestWorkBoardStreamRefreshesAHealthChangeOnItsEvent(t *testing.T) {
	setWorkStreamTiming(t, 10*time.Millisecond, time.Hour)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	f := workStreamTestMemory(pr)
	rec, stop := startWorkBoardStream(t, f)
	defer stop()

	// Catch-up frame: every agent is healthy, so the readout is empty.
	waitForFrames(t, rec, "#work-board-health", 1, 2*time.Second)

	// A reaction agent gets auto-disabled (its failure count tripped the
	// circuit breaker). The server publishes agent.updated for it.
	f.setAgents(ScheduledAgent{
		ID:                  "a1",
		Name:                "worker",
		TriggerType:         "reaction",
		Enabled:             false,
		ConsecutiveFailures: 3,
	})
	writeUpstreamEvents(t, pw,
		"agent.updated", `{"entity":"agent","id":"a1","data":{"enabled":false,"consecutiveFailures":3}}`)

	waitForFrames(t, rec, "#work-board-health", 2, 3*time.Second)
	body := rec.body()
	if !containsAll(body, "worker", "3 failures", "disabled") {
		t.Fatalf("the event-driven health frame does not name the disabled agent:\n%s", body)
	}
	// Only the readout moves: a health change must not re-morph the matrices,
	// which would disturb a drag in progress for no reason.
	if got := frameCount(body, "#work-board"); got != 1 {
		t.Errorf("a health-only refresh re-sent the matrices (%d frames, want 1)", got)
	}

	// And it must not become a frame storm: the same event repeating with an
	// unchanged readout sends nothing, because the signature is compared.
	writeUpstreamEvents(t, pw,
		"agent.updated", `{"entity":"agent","id":"a1","data":{"enabled":false,"consecutiveFailures":3}}`)
	time.Sleep(150 * time.Millisecond)
	if got := frameCount(rec.body(), "#work-board-health"); got != 2 {
		t.Errorf("an unchanged readout was re-sent on a repeated event (%d frames, want 2)", got)
	}
}

// A work-item event still re-renders both regions, and an agent.updated event
// never re-renders a matrix the matrices cannot show. This pins the split of the
// stream's two signals: collapsing them would make every health change a
// mid-drag disturbance.
func TestWorkBoardStreamKeepsBoardAndHealthSignalsApart(t *testing.T) {
	setWorkStreamTiming(t, 10*time.Millisecond, time.Hour)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	f := workStreamTestMemory(pr)
	rec, stop := startWorkBoardStream(t, f)
	defer stop()

	waitForFrames(t, rec, "#work-board", 1, 2*time.Second)
	waitForFrames(t, rec, "#work-board-health", 1, 2*time.Second)

	// An agent-health change draws the readout only.
	f.setAgents(ScheduledAgent{
		ID: "a1", Name: "worker", TriggerType: "reaction", Enabled: false, ConsecutiveFailures: 2,
	})
	writeUpstreamEvents(t, pw, "agent.updated", `{"entity":"agent","id":"a1"}`)
	waitForFrames(t, rec, "#work-board-health", 2, 3*time.Second)
	if got := frameCount(rec.body(), "#work-board"); got != 1 {
		t.Fatalf("an agent.updated event re-sent the matrices (%d frames, want 1)", got)
	}

	// A work-item change still draws the matrices and the readout.
	f.setItems(WorkItem{CanonicalID: "w1", Type: "Task", Key: "ship-1", Status: "done"})
	writeUpstreamEvents(t, pw, "entity.status_changed", `{"entity":"graph_object","id":"w1"}`)
	waitForFrames(t, rec, "#work-board", 2, 3*time.Second)
}

// A failed ListScheduledAgents means the readout is unknown, not healthy.
// boardUnhealthyAgents(nil) is empty, so rendering the error as an empty list
// would clear the warning banner while the scheduling service was unreachable —
// the exact state the banner exists to disclose. The last good readout must
// survive, and a sustained outage must not emit a frame per heartbeat either.
func TestWorkBoardStreamKeepsLastHealthWhenListAgentsFails(t *testing.T) {
	setWorkStreamTiming(t, 10*time.Millisecond, 40*time.Millisecond)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	f := workStreamTestMemory(pr)
	f.setAgents(ScheduledAgent{
		ID:                  "a1",
		Name:                "worker",
		TriggerType:         "reaction",
		Enabled:             false,
		ConsecutiveFailures: 3,
	})
	rec, stop := startWorkBoardStream(t, f)
	defer stop()

	// Catch-up renders the warning from a successful fetch.
	waitForFrames(t, rec, "#work-board-health", 1, 2*time.Second)
	if body := rec.body(); !containsAll(body, "worker", "3 failures", "disabled") {
		t.Fatalf("catch-up readout does not name the disabled agent:\n%s", body)
	}

	// The scheduling service goes away. Count from the current heartbeat so the
	// assertion below covers ticks that are certainly post-failure.
	before := strings.Count(rec.body(), ": heartbeat")
	f.setAgentsErr(errors.New("memory 502 bad gateway"))
	waitForOccurrences(t, rec, ": heartbeat", before+2, 3*time.Second)
	// Several more failed fetches: a per-heartbeat frame would be obvious.
	time.Sleep(6 * 40 * time.Millisecond)

	body := rec.body()
	if got := frameCount(body, "#work-board-health"); got != 1 {
		t.Fatalf("a failed ListScheduledAgents emitted a health frame (%d frames, want the catch-up only); an empty frame clears the warning banner:\n%s", got, body)
	}
	// The last good warning is still what the client holds.
	if !containsAll(body, "worker", "3 failures", "disabled") {
		t.Errorf("the warning banner was cleared from the readout while the fetch was failing:\n%s", body)
	}
}

// containsAll reports whether body holds every fact. The health row renders the
// agent name, its badges and its evidence as separate elements, so a contiguous
// "name · N failures · disabled" string is no longer the contract.
func containsAll(body string, facts ...string) bool {
	for _, f := range facts {
		if !strings.Contains(body, f) {
			return false
		}
	}
	return true
}

// The readout resolves each unhealthy agent's run history, which is one backend
// read per agent. The idle tick fires every coalesce interval, so those reads
// must be gated on an agent fact moving — not repeated per tick. A fact that
// cannot move without a new run (LastRunAt/LastRunStatus) is part of the key, so
// a cancelled run, which does not increment the failure counter, still refreshes
// the readout.
func TestWorkBoardStreamCachesAgentRunHistoryUntilAnAgentFactMoves(t *testing.T) {
	setWorkStreamTiming(t, 10*time.Millisecond, 30*time.Millisecond)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	f := workStreamTestMemory(pr)
	firstRunAt := "2026-12-01T11:00:00Z"
	firstErr := "agent stopped: step watchdog timeout — no progress within 10m0s"
	f.setAgents(ScheduledAgent{
		ID: "a1", Name: "worker", TriggerType: "reaction", Enabled: true,
		ConsecutiveFailures: 1, LastRunAt: &firstRunAt, LastRunStatus: strPtr("failed"),
	})
	f.setRuns("a1", ScheduledAgentRun{
		ID: "r1", AgentID: "a1", Status: "failed", StartedAt: firstRunAt, ErrorMessage: &firstErr,
	})
	rec, stop := startWorkBoardStream(t, f)
	defer stop()

	waitForFrames(t, rec, "#work-board-health", 1, 2*time.Second)
	body := rec.body()
	if !containsAll(body, "worker", "1 failure", "Last run failed:", "/runs/r1", "step watchdog") {
		t.Fatalf("catch-up readout does not resolve the failing run:\n%s", body)
	}
	fetches := f.runFetchCount()
	if fetches != 1 {
		t.Fatalf("catch-up read the run history %d times, want 1", fetches)
	}

	// Several idle ticks with nothing changed: no new read, no new frame.
	time.Sleep(8 * 30 * time.Millisecond)
	if got := f.runFetchCount(); got != fetches {
		t.Errorf("the idle tick re-read the run history (%d reads, want %d)", got, fetches)
	}
	if got := frameCount(rec.body(), "#work-board-health"); got != 1 {
		t.Errorf("an unchanged readout was re-sent over idle ticks (%d frames, want 1)", got)
	}

	// The agent's own projection moves — a second failure — so exactly one new
	// read resolves the newer run.
	secondRunAt := "2026-12-01T11:10:00Z"
	secondErr := "agent stopped: doom loop detected"
	f.setAgents(ScheduledAgent{
		ID: "a1", Name: "worker", TriggerType: "reaction", Enabled: true,
		ConsecutiveFailures: 2, LastRunAt: &secondRunAt, LastRunStatus: strPtr("failed"),
	})
	f.setRuns("a1",
		ScheduledAgentRun{ID: "r1", AgentID: "a1", Status: "failed", StartedAt: firstRunAt, ErrorMessage: &firstErr},
		ScheduledAgentRun{ID: "r2", AgentID: "a1", Status: "failed", StartedAt: secondRunAt, ErrorMessage: &secondErr},
	)
	waitForFrames(t, rec, "#work-board-health", 2, 3*time.Second)
	body = rec.body()
	if !containsAll(body, "2 failures", "/runs/r2", "doom loop") {
		t.Fatalf("the refreshed readout does not show the newest failed run:\n%s", body)
	}
	if got := f.runFetchCount(); got != fetches+1 {
		t.Errorf("one agent-fact change read the run history %d extra times, want 1", got-fetches)
	}
}

// A failed run-history read is "unknown", never "no failures": the row must say
// so instead of rendering the counter without a cause, and the banner must still
// name the agent.
func TestWorkBoardStreamHealthHistoryFailureIsUnknown(t *testing.T) {
	setWorkStreamTiming(t, 10*time.Millisecond, time.Hour)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	f := workStreamTestMemory(pr)
	f.setAgents(ScheduledAgent{ID: "a1", Name: "worker", TriggerType: "reaction", Enabled: true, ConsecutiveFailures: 2})
	f.setRunsErr(errors.New("memory 502 bad gateway"))
	rec, stop := startWorkBoardStream(t, f)
	defer stop()

	waitForFrames(t, rec, "#work-board-health", 1, 2*time.Second)
	body := rec.body()
	if !containsAll(body, "worker", "2 failures", "Run history unavailable") {
		t.Fatalf("a failed history read must be reported as unknown:\n%s", body)
	}
	if strings.Contains(body, "No failed run in the recent history") {
		t.Errorf("a failed read must not assert there is no failed run:\n%s", body)
	}
}

// readSSEUntil reads until needle appears in the accumulated body, failing the
// test rather than hanging when the stream stalls.
func readSSEUntil(t *testing.T, r *bufio.Reader, needle string) string {
	t.Helper()
	type result struct {
		body string
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		var b strings.Builder
		for {
			line, err := r.ReadString('\n')
			b.WriteString(line)
			if strings.Contains(b.String(), needle) {
				ch <- result{body: b.String()}
				return
			}
			if err != nil {
				ch <- result{body: b.String(), err: err}
				return
			}
		}
	}()
	select {
	case got := <-ch:
		if got.err != nil && !strings.Contains(got.body, needle) {
			t.Fatalf("stream ended before %q (err=%v):\n%s", needle, got.err, got.body)
		}
		return got.body
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %q", needle)
		return ""
	}
}

// TestWorkBoardStreamKeepsLastQueueReadoutWhenQueueStatsFails pins the failure
// rule for the queue strip, which differs from "render nothing": the strip is
// where a stalled queue is announced, so a failed re-read must not clear a
// warning that is still true. The last good readout stays on screen (stale, not
// falsely absent) while the agent health in the same frame still goes out.
func TestWorkBoardStreamKeepsLastQueueReadoutWhenQueueStatsFails(t *testing.T) {
	setWorkStreamTiming(t, 10*time.Millisecond, 40*time.Millisecond)

	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	f := workStreamTestMemory(pr)
	f.setQueues(AgentQueueStat{Queue: "coding", Pending: 3, OldestPendingSeconds: 49 * 60, Stalled: true})
	rec, stop := startWorkBoardStream(t, f)
	defer stop()

	waitForFrames(t, rec, "#work-board-health", 1, 2*time.Second)
	if body := rec.body(); !strings.Contains(body, "nothing is processing it") {
		t.Fatalf("catch-up did not render the stalled queue:\n%s", body)
	}

	before := strings.Count(rec.body(), ": heartbeat")
	f.setQueuesErr(errors.New("memory 502 bad gateway"))
	waitForOccurrences(t, rec, ": heartbeat", before+2, 3*time.Second)
	time.Sleep(6 * 40 * time.Millisecond)

	body := rec.body()
	// No extra health frame: the readout is unchanged, so re-sending it would be
	// a per-heartbeat re-render.
	if got := frameCount(body, "#work-board-health"); got != 1 {
		t.Fatalf("a failed QueueStats emitted a health frame (%d, want the catch-up only):\n%s", got, body)
	}
	// And the warning the client holds is the last good one, not an empty strip.
	if !strings.Contains(body, "nothing is processing it") {
		t.Errorf("the stalled-queue warning was cleared while the queue read was failing:\n%s", body)
	}
}
