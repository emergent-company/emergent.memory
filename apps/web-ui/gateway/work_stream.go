package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
)

// The work board's live refresh. The page holds one hx-sse connection open to
// /work/board/stream; this endpoint subscribes to the project's real-time event
// stream and, whenever something that affects the board changes, pushes
// server-rendered <hx-partial> frames that htmx morphs into #work-board,
// #work-board-count and #work-board-health.
//
// Why this exists: the work path emits entity.status_changed and entity.assigned
// (apps/server/domain/graph/work_object.go), which the client-side board.js that
// preceded it never listened for, so an agent-driven move needed a manual reload.
// Rendering on the server also keeps the "no agent-produced content via
// innerHTML" property the board page has.
//
// Package-level vars, not consts: both intervals are timing knobs the tests
// shrink to make coalescing and the heartbeat deterministic (see
// work_stream_test.go). Nothing outside a test reassigns them.
var (
	// workStreamCoalesce bounds how often a burst of events re-renders: at most
	// one frame set per interval, always from the newest state.
	workStreamCoalesce = 250 * time.Millisecond
	// workStreamHeartbeat keeps proxies/CDNs from reaping an idle stream.
	workStreamHeartbeat = 25 * time.Second
)

// workStreamEventRelevant reports whether an upstream project event can change
// what the board renders. created/deleted/batch move items in or out of lanes,
// status_changed and assigned are the work-path events a client-side listener
// misses, and agent_run changes move a card's latest-run badge.
func workStreamEventRelevant(event, data string) bool {
	switch event {
	case "entity.created", "entity.updated", "entity.deleted",
		"entity.status_changed", "entity.assigned", "entity.batch":
	default:
		return false
	}
	var payload struct {
		Entity string `json:"entity"`
	}
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		return false
	}
	return payload.Entity == "graph_object" || payload.Entity == "agent_run"
}

// workStreamHealthEventRelevant reports whether an upstream project event can
// change the board's agent-health readout. Agent health is not work-item state:
// the readout is resolved from kb.agents (enabled, consecutive_failures) and
// each unhealthy agent's newest run, and the two situations the banner exists
// to warn about — an operator/breaker disabling an agent, a reaction agent
// failing with no work item bound — publish no work-item event (#2011).
// Re-rendering the matrices for them would disturb a drag over a change they
// cannot show, so they get their own signal and their own push.
func workStreamHealthEventRelevant(event, data string) bool {
	switch event {
	case "agent.updated", "agent.created", "agent.deleted":
	case "entity.created", "entity.updated", "entity.deleted":
	default:
		return false
	}
	var payload struct {
		Entity string `json:"entity"`
	}
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		return false
	}
	return payload.Entity == "agent"
}

// workBoardStream serves GET /work/board/stream as text/event-stream. htmx's
// hx-sse extension takes over any response with that content type, so the frames
// here are plain HTML directives rather than JSON.
func (s *Server) workBoardStream(c echo.Context) error {
	ctx := c.Request().Context()
	projectID := activeProjectIDFromContext(ctx, s.cfg.MemoryProjectID)
	body, err := s.memory.NotificationEventStream(ctx, projectID)
	if err != nil {
		captureError(err)
		// Answer in SSE anyway. htmx's hx-sse only takes over a response whose
		// Content-Type is text/event-stream; a JSON error status would be handed
		// back to core, the connection would end for good, and the tab would
		// have no live board until a reload. Ending an event stream normally
		// instead leaves the extension's own reconnect loop in charge, so a
		// gateway restart or an upstream blip self-heals.
		return workStreamUnavailable(c)
	}
	defer func() { _ = body.Close() }()

	w := c.Response()
	w.Header().Set(echo.HeaderContentType, "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	w.Flush()

	if s.shutdownCh != nil {
		go func() {
			select {
			case <-s.shutdownCh:
				_ = body.Close()
			case <-ctx.Done():
			}
		}()
	}

	base := ""
	if sc, ok := scopeFromContext(ctx); ok {
		base = sc.base()
	}
	// The schema-derived frame inputs (board types, their status allowances and
	// the status map) change with a page reload, not with an event, so they are
	// resolved once per connection rather than per frame. The view state (selected
	// type and execution filter) comes from the connecting request's query for the
	// same reason.
	data := workData{Section: workBoardSection}
	s.loadWorkSchema(ctx, c, &data)
	// The view state is the reduced query, not the raw one: the board publishes it
	// as data-board-query on every frame it renders, and app.js appends that to the
	// refresh and action requests. Keeping the raw query here would republish the
	// whole request (unrelated params) and keeping nothing would drop the filters
	// after the first live frame.
	query := boardViewQuery(c.Request().URL.Query(), data.BoardTypes)
	data.Query = query

	st := &workStreamState{
		s:     s,
		ctx:   ctx,
		w:     w,
		base:  base,
		data:  data,
		query: query,
	}
	// Catch-up frame: a reconnect (backgrounded tab, network blip, server
	// restart) must not leave the board stale until the next mutation, and a
	// morph of an unchanged board is a no-op for the user.
	if err := st.push(); err != nil {
		return nil
	}

	// Two signals, not one: a work-item change re-renders the matrices and both
	// readouts, while an agent-health change re-renders the health readout only.
	// Collapsing them into one "dirty" flag would re-morph the matrices — and
	// drop a drag in progress — for a change the matrices cannot show (#2011).
	dirty := make(chan struct{}, 1)
	healthDirty := make(chan struct{}, 1)
	go workStreamDrain(body, dirty, healthDirty)

	tick := time.NewTicker(workStreamCoalesce)
	defer tick.Stop()
	lastWrite := time.Now()
	pending, healthPending := false, false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-dirty:
			pending = true
		case <-healthDirty:
			healthPending = true
		case <-tick.C:
			switch {
			case pending:
				pending, healthPending = false, false
				if err := st.push(); err != nil {
					return nil
				}
				lastWrite = time.Now()
			case healthPending:
				healthPending = false
				if err := st.pushHealth(); err != nil {
					return nil
				}
				lastWrite = time.Now()
			case time.Since(lastWrite) >= workStreamHeartbeat:
				// Agent health changes now publish agent.updated and arrive
				// through healthDirty above, so the idle tick is a backstop, not
				// the refresh path: it catches facts the events do not carry
				// (a run cancelled below the failure counter, a missed event)
				// and keeps proxies from reaping an otherwise silent stream. The
				// matrices are left alone: there is nothing new to draw, and a
				// re-morph mid-drag is the very disturbance this stream avoids.
				if err := st.pushHealth(); err != nil {
					return nil
				}
				if _, err := io.WriteString(w, ": heartbeat\n\n"); err != nil {
					return nil
				}
				w.Flush()
				lastWrite = time.Now()
			}
		}
	}
}

// workStreamUnavailable answers a failed upstream connection with an empty SSE
// stream instead of an HTTP error, so the client keeps retrying (see the call
// site). The retry hint is there for a raw EventSource consumer, which honours
// it; htmx's hx-sse only yields frames that carry data/id/event, so it ignores
// this one and reconnects on its own backoff — which is the behaviour the
// browser-level test asserts.
func workStreamUnavailable(c echo.Context) error {
	w := c.Response()
	w.Header().Set(echo.HeaderContentType, "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, "retry: 5000\n: upstream event stream unavailable\n\n"); err != nil {
		return nil
	}
	w.Flush()
	return nil
}

// workStreamDrain parses the upstream SSE stream and signals the region an
// event can change: work-item changes go to board (the matrices and both
// readouts), agent-health changes go to health (the readout only). It never
// writes to the response. Each channel holds at most one pending signal, and a
// signal that cannot be queued is redundant: the queued frame reads the newest
// state, and push() refreshes the health readout too.
func workStreamDrain(r io.Reader, board, health chan<- struct{}) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	var event, data string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case line == "":
			switch {
			case workStreamEventRelevant(event, data):
				select {
				case board <- struct{}{}:
				default: // a board refresh is already queued; it reads the newest state
				}
			case workStreamHealthEventRelevant(event, data):
				select {
				case health <- struct{}{}:
				default: // a health refresh is already queued; it reads the newest state
				}
			}
			event, data = "", ""
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			chunk := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if data == "" {
				data = chunk
			} else {
				data += "\n" + chunk
			}
		}
	}
}

// workStreamState carries per-connection render inputs: data holds the
// schema-derived half of the board (board types, allowances, status map) plus the
// connecting request's view state, so a frame re-renders exactly what the page
// would.
type workStreamState struct {
	s     *Server
	ctx   context.Context
	w     http.ResponseWriter
	base  string
	data  workData
	query url.Values

	healthSent bool
	lastHealth string

	// healthFetchKey and healthRuns cache the per-agent run histories the health
	// rows are resolved from. The readout is re-checked on every agent.updated
	// event and on the idle heartbeat; re-reading every unhealthy agent's
	// history each time would be a permanent N+1 against the scheduling API. The
	// histories are re-read only when an agent fact moves (see
	// boardHealthFetchKey).
	healthFetchKey string
	healthRuns     map[string][]ScheduledAgentRun

	// lastQueues is the last queue readout that succeeded. A failed re-read
	// reuses it rather than rendering an empty strip, which would assert that no
	// queue holds work — and clear a true stall warning.
	lastQueues []AgentQueueStat

	tabsSent bool
	lastTabs string

	// boardSent/lastBoard suppress a repeated morph of matrices that did not
	// change. A hash, not the rendered HTML: a frame is hundreds of KB and this
	// state lives for the whole connection.
	boardSent bool
	lastBoard [sha256.Size]byte
}

// push renders one frame set from the newest state: the matrices, then the count
// and the health readout when their signature changed.
func (st *workStreamState) push() error {
	// The connection carries the board's fetch window in its query: a frame
	// re-rendered with the initial window would drop the older cards a reader
	// loaded by scrolling a lane to its end (#2004).
	items, itemsErr := st.s.memory.ListWorkItems(st.ctx, "", "", workBoardLimit(st.query.Get("limit")), true)
	errMsg := ""
	if itemsErr != nil {
		captureError(itemsErr)
		errMsg = itemsErr.Error()
	}
	applyWorkBoardItems(&st.data, items, st.query)
	boardHTML, err := st.render(WorkBoardFrame(st.data, errMsg))
	if err != nil {
		return err
	}
	// Morph the matrices only when they actually changed. Every board-relevant
	// event re-renders, including agent-run changes that move no card, and a
	// frame is the whole board: morphing identical HTML still costs the client a
	// full-region diff, which is what made the board appear to jump on its own.
	// The count and health readouts keep their own signatures below.
	sum := sha256.Sum256([]byte(boardHTML))
	if !st.boardSent || sum != st.lastBoard {
		if err := writeSSEPartial(st.w, "#work-board", "outerMorph", boardHTML); err != nil {
			return err
		}
		st.boardSent = true
		st.lastBoard = sum
	}
	if err := st.pushTabs(); err != nil {
		return err
	}
	return st.pushHealth()
}

// pushTabs sends the tab strip when the rendered strip changed since the last
// frame — the selected type or the set of board types, since it carries no
// counts (#2000). It is separate from push() because the matrix is re-rendered on
// every change while the strip is stable — and a frame for an unchanged readout is
// a morph of identical content on every event.
func (st *workStreamState) pushTabs() error {
	sig := boardTabsSignature(st.data)
	if st.tabsSent && sig == st.lastTabs {
		return nil
	}
	st.tabsSent = true
	st.lastTabs = sig
	tabsHTML, err := st.render(workBoardTabs(st.data))
	if err != nil {
		return err
	}
	return writeSSEPartial(st.w, "#work-board-tabs", "outerMorph", tabsHTML)
}

// pushHealth sends the agent-health readout when its signature changed since the
// last frame. It is separate from push() so the stream can re-render the readout
// without touching the matrices: an agent.updated event (#2011) and the idle
// heartbeat backstop both land here, and a health change must not re-morph a
// board the reader may be dragging in.
func (st *workStreamState) pushHealth() error {
	agents, err := st.s.memory.ListScheduledAgents(st.ctx)
	if err != nil {
		// A failed fetch is "unknown", not "healthy". boardUnhealthyAgents(nil)
		// is empty, so rendering the error as an empty list would assert an
		// all-clear and clear the warning banner while the scheduling service is
		// unreachable. Keep the last good readout instead and send nothing: the
		// banner goes stale rather than falsely disappearing, and a sustained
		// outage emits no frame per heartbeat (the signature never changes
		// because it is not recomputed from a failed call).
		captureError(err)
		return nil
	}
	// A failed queue read is "unknown" too, but it is not a reason to drop a
	// readout that is still true: queues render the starvation warning, and
	// re-rendering nil would clear it on a transient read failure while the
	// worker is still gone. Keep the last good readout (stale, not falsely
	// absent) and let the agent health in the same frame go out.
	queues, qerr := st.s.memory.QueueStats(st.ctx)
	if qerr != nil {
		captureError(qerr)
		queues = st.lastQueues
	} else {
		st.lastQueues = queues
	}
	unhealthy := boardUnhealthyAgents(agents)
	if fetchKey := boardHealthFetchKey(agents); st.healthRuns == nil || fetchKey != st.healthFetchKey {
		st.healthRuns = st.s.loadAgentHealthRuns(st.ctx, unhealthy)
		st.healthFetchKey = fetchKey
	}
	// The item join is resolved from the newest board projection the stream has
	// rendered, so an item moving to blocked updates its row's action without a
	// new run read.
	rows := boardAgentHealthRows(unhealthy, st.healthRuns, workItemsByID(st.data.Items))
	sig := boardAgentHealthSignature(rows) + "\x00" + boardQueueSignature(queues)
	if st.healthSent && sig == st.lastHealth {
		return nil
	}
	st.healthSent = true
	st.lastHealth = sig
	healthHTML, herr := st.render(workBoardHealthRegion(rows, queues, workBoardSelfPath(st.query)))
	if herr != nil {
		return herr
	}
	return writeSSEPartial(st.w, "#work-board-health", "outerMorph", healthHTML)
}

// render renders one component to HTML with the request's scope base applied,
// so links and htmx actions inside swapped fragments stay in project context.
func (st *workStreamState) render(comp templ.Component) (string, error) {
	var buf bytes.Buffer
	if err := comp.Render(st.ctx, &buf); err != nil {
		captureError(err)
		return "", err
	}
	return rewriteScopedHTML(buf.String(), st.base), nil
}

// writeSSEPartial writes one <hx-partial> directive as an SSE frame. The SSE
// wire format cannot carry raw newlines, so each line of the fragment becomes
// its own `data:` line; htmx's parser rejoins them with "\n" before swapping.
func writeSSEPartial(w http.ResponseWriter, target, swap, html string) error {
	var frame strings.Builder
	frame.WriteString(`<hx-partial hx-target="`)
	frame.WriteString(target)
	frame.WriteString(`" hx-swap="`)
	frame.WriteString(swap)
	frame.WriteString(`">`)
	frame.WriteString(html)
	frame.WriteString(`</hx-partial>`)

	var out strings.Builder
	for i, line := range strings.Split(frame.String(), "\n") {
		if i > 0 {
			out.WriteByte('\n')
		}
		out.WriteString("data: ")
		out.WriteString(line)
	}
	out.WriteString("\n\n")
	if _, err := io.WriteString(w, out.String()); err != nil {
		return err
	}
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	return nil
}

// renderWorkBoard re-renders the board's swap region after an item action — a
// drawer action, or a card dropped on another lane — with the failure rendered
// inside it. The action's own response is the refreshed board because the drawer
// closes on success (object-preview.js) and a drop's confirmation is the frame
// the card lands in; either way the board behind it is what the user is looking
// at.
func (s *Server) renderWorkBoard(c echo.Context, actionErr error) error {
	ctx := c.Request().Context()
	data := workData{Section: workBoardSection}
	err := s.loadWorkBoard(ctx, c, &data)
	if err != nil && actionErr == nil {
		actionErr = err
	}
	errMsg := ""
	if actionErr != nil {
		errMsg = userFacingError(actionErr).Error()
	}
	renderPartial(c.Response().Writer, c.Request(), WorkBoardFrame(data, errMsg))
	return nil
}
