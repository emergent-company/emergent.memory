package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
)

// runScopePrefix marks a hub subscription key that watches an agent run rather
// than an /api/chat conversation (issue #1204). Conversation ids are UUIDs, so
// a real conversation id can never collide with the prefix.
const runScopePrefix = "run:"

// runScopeKey is the hub/fingerprint key for a run-scoped subscription.
func runScopeKey(runID string) string { return runScopePrefix + runID }

// isRunScope reports whether a hub subscription key watches a run.
func isRunScope(key string) bool { return strings.HasPrefix(key, runScopePrefix) }

// runIDFromScope extracts the run id from a run-scoped subscription key.
func runIDFromScope(key string) string { return strings.TrimPrefix(key, runScopePrefix) }

// pollFailureCaptureInterval is the minimum gap between Sentry captures while a
// background poll failure streak continues.
const pollFailureCaptureInterval = 5 * time.Minute

// convSub is one subscribed conversation: the subscriber channels plus the
// session context captured when the first subscriber subscribed (nil when the
// subscription came from a no-session / dev client). The poller reuses it so
// every memory call made on the conversation's behalf carries the session's
// project headers (memory v0.73 requires X-Project-ID on project-scoped calls).
type convSub struct {
	chans map[chan []byte]struct{}
	sc    *sessionContext
}

// conversationHub fans out {"type":"refresh"} events to browsers subscribed to
// a conversation when its state changes (a run ends, a tool approval is
// decided, or an ask_user question is answered elsewhere). A single global
// poller feeds every subscription — there is no per-conversation goroutine.
type conversationHub struct {
	mu   sync.Mutex
	subs map[string]*convSub // conversationID → subscriber channels + session context
	last map[string]string   // conversationID → last broadcast fingerprint
	// lastFrame is the conversationID → most recent broadcast refresh frame,
	// replayed as a new subscriber's initial refresh so a page opened mid-run
	// (while another subscriber holds the conversation) still sees the current
	// run state. Run-scoped keys never populate it (runs have no conversation
	// frame to replay).
	lastFrame     map[string][]byte
	pollerCancel  context.CancelFunc
	pollerRunning bool
	srv           *Server // for conversation-state polling
	// pollFailures tracks each session group's consecutive poll failures so a
	// sustained outage is reported once at the start and then at most once per
	// pollFailureCaptureInterval. Keyed by a non-secret session identifier.
	pollFailures map[string]*pollFailureState
}

func newConversationHub(srv *Server) *conversationHub {
	return &conversationHub{
		subs:         make(map[string]*convSub),
		last:         make(map[string]string),
		lastFrame:    make(map[string][]byte),
		srv:          srv,
		pollFailures: make(map[string]*pollFailureState),
	}
}

// pollFailureState tracks one session group's consecutive background poll
// failures.
type pollFailureState struct {
	streakActive bool
	lastCapture  time.Time
}

// pollFailureKey is a non-secret session-group identifier for the poll failure
// limiter. The bearer token is deliberately excluded so it never ends up in a
// map key, log line or Sentry event.
func pollFailureKey(sc *sessionContext) string {
	if sc == nil {
		return "no-session"
	}
	return sc.Sub + "\x00" + sc.ProjectID
}

// pollLogContext renders a non-secret triage label (conversation id + active
// project) for background poll logs. It never includes the bearer token.
func pollLogContext(conversationID string, sc *sessionContext) string {
	project := ""
	if sc != nil {
		project = sc.ProjectID
	}
	return fmt.Sprintf("conversation=%s project=%s", conversationID, project)
}

// backgroundPollKey marks a memory call made by the conversation poller.
type backgroundPollKey struct{}

// withBackgroundPoll marks ctx as a background poll. The memory client uses
// this to keep an expected 401 (an expired or revoked session credential) out
// of Sentry: the poller closes the stream and lets the browser re-authenticate
// instead of treating the dead token as a gateway defect.
func withBackgroundPoll(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundPollKey{}, true)
}

// backgroundPollFrom reports whether ctx belongs to the conversation poller.
func backgroundPollFrom(ctx context.Context) bool {
	v, _ := ctx.Value(backgroundPollKey{}).(bool)
	return v
}

// sessionExpired reports whether a captured web-session credential is past its
// access-token expiry. Device credentials carry no ExpiresAt (they are
// introspected per request), and a nil sc is a no-session/dev subscriber, so
// neither is pre-emptively dropped here.
func sessionExpired(sc *sessionContext, now time.Time) bool {
	return sc != nil && !sc.Device && sc.ExpiresAt > 0 && now.Unix() >= sc.ExpiresAt
}

// shouldCapturePollFailure reports whether a poll failure for key should be
// reported to Sentry now, and records the capture. The first failure of a new
// streak is always reported; while the streak continues, reports are limited to
// one per pollFailureCaptureInterval. now is a parameter so tests can advance
// time without sleeping.
func (h *conversationHub) shouldCapturePollFailure(key string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.pollFailures[key]
	if st == nil {
		st = &pollFailureState{}
		h.pollFailures[key] = st
	}
	if st.streakActive && now.Sub(st.lastCapture) < pollFailureCaptureInterval {
		return false
	}
	st.streakActive = true
	st.lastCapture = now
	return true
}

// resetPollFailure clears key's failure streak after a fully successful poll,
// so the next failure is reported immediately again.
func (h *conversationHub) resetPollFailure(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.pollFailures, key)
}

// subscribe registers a subscriber channel for a conversation. sc is the
// subscriber's session context (nil for a no-session client); the first
// subscriber's sc is stored on the conversation and later subscribers share it
// (all browsers watching one conversation belong to the same project by
// construction). When the global subscriber count transitions 0→1 the single
// poller goroutine is started.
func (h *conversationHub) subscribe(id string, sc *sessionContext) chan []byte {
	ch := make(chan []byte, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	if cs := h.subs[id]; cs != nil {
		cs.chans[ch] = struct{}{}
	} else {
		h.subs[id] = &convSub{chans: map[chan []byte]struct{}{ch: {}}, sc: sc}
	}
	if h.subscriberCountLocked() == 1 && !h.pollerRunning {
		h.pollerRunning = true
		ctx, cancel := context.WithCancel(context.Background())
		h.pollerCancel = cancel
		go h.pollLoop(ctx)
	}
	return ch
}

// unsubscribe removes a subscriber channel. When the global subscriber count
// hits 0 the poller is cancelled.
func (h *conversationHub) unsubscribe(id string, ch chan []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if cs := h.subs[id]; cs != nil {
		delete(cs.chans, ch)
		if len(cs.chans) == 0 {
			delete(h.subs, id)
			delete(h.last, id)
			delete(h.lastFrame, id)
		}
	}
	h.stopPollerIfIdleLocked()
}

// stopPollerIfIdleLocked cancels the single poller when no subscribers remain.
// Callers must hold h.mu.
func (h *conversationHub) stopPollerIfIdleLocked() {
	if h.subscriberCountLocked() != 0 || !h.pollerRunning {
		return
	}
	if h.pollerCancel != nil {
		h.pollerCancel()
	}
	h.pollerRunning = false
	h.pollerCancel = nil
}

// dropSession closes every subscriber stream for one session identity and
// forgets its conversation state. It is called when the captured session
// credential has expired or been rejected: ending the streams is what makes
// EventSource reconnect through the auth middleware, which silently refreshes
// the session cookie (or sends the user to login). Channels are removed from
// subs before being closed, so a concurrent broadcast can never send on a
// closed channel.
func (h *conversationHub) dropSession(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, cs := range h.subs {
		if sessionKey(cs.sc) != key {
			continue
		}
		delete(h.subs, id)
		delete(h.last, id)
		delete(h.lastFrame, id)
		delete(h.pollFailures, pollFailureKey(cs.sc))
		for ch := range cs.chans {
			close(ch)
		}
	}
	h.stopPollerIfIdleLocked()
}

func (h *conversationHub) subscriberCountLocked() int {
	n := 0
	for _, cs := range h.subs {
		n += len(cs.chans)
	}
	return n
}

// subscribedConvs snapshots the subscribed conversation ids together with the
// session context captured at subscribe time (nil for no-session subscribers).
func (h *conversationHub) subscribedConvs() map[string]*sessionContext {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]*sessionContext, len(h.subs))
	for id, cs := range h.subs {
		out[id] = cs.sc
	}
	return out
}

// updateFingerprint records the last-seen fingerprint for a conversation and
// reports whether it changed (and therefore deserves a broadcast).
func (h *conversationHub) updateFingerprint(id, fp string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.last[id] == fp {
		return false
	}
	h.last[id] = fp
	return true
}

// broadcast sends msg to every subscriber of a conversation. Send is
// non-blocking: a slow subscriber's channel buffer overflows and the frame is
// dropped — the next changed fingerprint re-broadcasts. It also caches the
// frame (conversation scope only) so a later subscriber replays the current
// run state instead of a bare refresh on connect.
func (h *conversationHub) broadcast(id string, msg []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !isRunScope(id) {
		h.lastFrame[id] = msg
	}
	if cs := h.subs[id]; cs != nil {
		for ch := range cs.chans {
			select {
			case ch <- msg:
			default:
			}
		}
	}
}

// cachedFrame returns the last broadcast refresh frame for a conversation, or
// nil if none has been broadcast yet (brand-new conversation). The returned
// slice is shared; callers must not mutate it. Run-scoped keys never have a
// cached frame.
func (h *conversationHub) cachedFrame(id string) []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastFrame[id]
}

// pollLoop is the hub's single poller: every 1500ms it gathers project-wide
// question/approval state once per subscribed session, fingerprints each
// subscribed conversation, and broadcasts on change. Exits when cancelled or
// when no subscribers remain.
func (h *conversationHub) pollLoop(ctx context.Context) {
	ticker := time.NewTicker(1500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		convs := h.subscribedConvs()
		if len(convs) == 0 {
			// No subscribers this tick. Do NOT self-park: unsubscribe cancels
			// ctx and flips pollerRunning under the mutex. Self-parking here
			// races a concurrent subscribe (which can observe pollerRunning
			// still true and skip starting a poller) and strands a fresh
			// subscriber with no live updates. Just skip this tick.
			continue
		}
		h.srv.broadcastConversationChanges(ctx, convs)
	}
}

// sessionKey identifies one session identity (bearer token + active project)
// so the poller can group the project-wide question/approval snapshots. A nil
// sc (no-session / dev subscriber) maps to the empty key and keeps using the
// bare poller context.
func sessionKey(sc *sessionContext) string {
	if sc == nil {
		return ""
	}
	return sc.Token + "\x00" + sc.ProjectID
}

// Run buckets derived by the gateway from a conversation's newest run
// lifecycle item plus its pending approvals/questions. They reference the
// acp-run-lifecycle status vocabulary rather than redefining it: the ordering
// (needs_input > failed > running > done) mirrors that capability's
// aggregation rule.
const (
	runBucketNeedsInput = "needs_input"
	runBucketFailed     = "failed"
	runBucketRunning    = "running"
	runBucketDone       = "done"
)

// conversationRunState is the derived run-control state for one conversation,
// produced from the single history fetch the poller already performs plus the
// already-fetched project-wide approval/question snapshots. It feeds both the
// SSE change-detection fingerprint and the refresh payload the rail/dock
// consume.
type conversationRunState struct {
	runEndCount      int
	pendingApprovals []string
	pendingQuestions []string
	activeRunID      string
	activeRunStatus  string
	failure          string
	bucket           string
	// progressCount and progressMark are the monotonic step/message/tool
	// progress signal: the number of step-bearing items (messages + tool calls)
	// in the transcript and a marker (newest item id, falling back to its
	// timestamp) that changes as items are persisted. A run that stays
	// `running` (same bucket/runId/status) would otherwise fingerprint
	// identically between polls, so a page reloaded mid-run stayed frozen until
	// the run ended (issue #1203). Both are cheap to derive from the history
	// fetch the poller already performs.
	progressCount int
	progressMark  string
}

// runStateFingerprint is the change-detection key the poller compares tick to
// tick to decide whether a subscriber deserves a refresh frame. It must cover
// every run-state transition — bucket, active run id, and active run status
// included — so a completed run followed by a new run_start (runEndCount
// unchanged) still re-broadcasts instead of leaving the rail stuck at "done".
// The step/message/tool progress fields are part of the fingerprint so a run
// that stays `running` as the executor persists steps re-broadcasts (issue
// #1203). The poller ticks every 1.5s and each transcript item is persisted
// once, so this yields at most one refresh per tick per conversation — never a
// refresh storm — and stays stable while the transcript is unchanged.
func runStateFingerprint(st *conversationRunState) string {
	if st == nil {
		return ""
	}
	return fmt.Sprintf("%d|%s|%s|%s|%s|%v|%v|%d|%s", st.runEndCount, st.bucket, st.activeRunID, st.activeRunStatus, st.failure, st.pendingApprovals, st.pendingQuestions, st.progressCount, st.progressMark)
}

// isProgressItem reports whether a timeline item is step/message/tool progress
// (as opposed to a run lifecycle boundary, which the fingerprint already covers
// via the bucket + active run fields).
func isProgressItem(it TimelineItem) bool {
	return it.Kind == "message" || it.Kind == "tool_call"
}

// progressMarker is the ordering key for the newest progress item: its
// timestamp when present, falling back to its id. The count already detects an
// appended step; the marker additionally catches a transcript whose newest item
// changed identity (e.g. a re-fetched/annotated item) without changing count.
func progressMarker(it TimelineItem) string {
	return cmp.Or(it.CreatedAt, it.ID)
}

// refreshPayload is the shape broadcast to conversation subscribers. Existing
// consumers that only read {"type":"refresh"} keep working: the extra fields
// are additive and ignored by anything that does not decode them.
type refreshPayload struct {
	Type             string `json:"type"`
	Bucket           string `json:"bucket"`
	RunID            string `json:"runId"`
	RunStatus        string `json:"runStatus"`
	Failure          string `json:"failure,omitempty"`
	PendingApprovals int    `json:"pendingApprovals"`
	PendingQuestions int    `json:"pendingQuestions"`
}

// refreshFrame marshals the per-conversation refresh payload. A marshal
// failure (impossible with this struct) degrades to the bare refresh frame so
// the change-detection fan-out never breaks.
func refreshFrame(st *conversationRunState) []byte {
	if st == nil {
		return []byte(`{"type":"refresh"}`)
	}
	b, err := json.Marshal(refreshPayload{
		Type:             "refresh",
		Bucket:           st.bucket,
		RunID:            st.activeRunID,
		RunStatus:        st.activeRunStatus,
		Failure:          st.failure,
		PendingApprovals: len(st.pendingApprovals),
		PendingQuestions: len(st.pendingQuestions),
	})
	if err != nil {
		return []byte(`{"type":"refresh"}`)
	}
	return b
}

// deriveRunBucket maps a conversation's newest run status (and its pending
// decisions) onto a single bucket. A pending approval or ask_user question
// forces needs_input regardless of status — a pending human decision outranks
// a failure because the failure is already resolved by the time the user acts,
// whereas a pending decision blocks the run. An input-required status is itself
// "waiting on the user". No run lifecycle item yields done.
func deriveRunBucket(status string, pendingApprovals, pendingQuestions []string) string {
	if len(pendingApprovals) > 0 || len(pendingQuestions) > 0 {
		return runBucketNeedsInput
	}
	switch status {
	case "failed", "error":
		return runBucketFailed
	case "submitted", "working", "cancelling":
		return runBucketRunning
	case "input-required":
		return runBucketNeedsInput
	default:
		return runBucketDone
	}
}

// broadcastConversationChanges computes a fingerprint per subscribed
// conversation from one project-wide snapshot per session group and pushes
// refresh frames to those whose state moved on. convs maps each subscribed
// conversation id to the session context captured at subscribe time (nil for
// no-session subscribers). Errors are non-fatal: a failed snapshot is skipped
// and retried on the next tick.
func (s *Server) broadcastConversationChanges(ctx context.Context, convs map[string]*sessionContext) {
	// Group conversations by session identity so each session's
	// question/approval snapshot is fetched once per tick, not once per
	// conversation.
	groups := map[string][]string{}
	for id, sc := range convs {
		k := sessionKey(sc)
		groups[k] = append(groups[k], id)
	}
	for _, ids := range groups {
		sc := convs[ids[0]]
		// A background poll must not outlive the session credential it captured
		// when the SSE stream opened. The stream is long-lived, so the access
		// token can expire while it stays connected; polling on would hammer
		// memory with a dead token (and Sentry with 401s) until the browser
		// happens to reconnect. Close this session's streams instead: the
		// browser's EventSource reconnects, the auth middleware refreshes the
		// session cookie, and the poller resumes with a fresh token.
		if sessionExpired(sc, time.Now()) {
			log.Printf("conversation poll: session credential expired (%s); closing stream for re-auth", pollLogContext(ids[0], sc))
			s.hub.dropSession(sessionKey(sc))
			continue
		}
		cctx := ctx
		if sc != nil {
			cctx = withSessionContext(ctx, sc)
		}
		cctx = withBackgroundPoll(cctx)
		// The poll loop is a 1.5s self-healing tick, so a failed snapshot is
		// logged and retried on the next tick. A sustained failure is still
		// reported (rate-limited) so a multi-hour outage is observable.
		questions, qErr := s.memory.ListAgentQuestions(cctx)
		if qErr != nil {
			log.Printf("conversation poll: list agent questions (%s): %v", pollLogContext(ids[0], sc), qErr)
		}
		approvals, aErr := s.memory.ListToolApprovals(cctx)
		if aErr != nil {
			log.Printf("conversation poll: list tool approvals (%s): %v", pollLogContext(ids[0], sc), aErr)
		}
		// A 401 on a live session means the credential was revoked (ordinary
		// expiry is covered above). Stop polling this session and close its
		// streams so the browser re-authenticates, instead of retrying the dead
		// token every 1.5s forever.
		if sc != nil && !sc.Device && (isMemoryStatus(qErr, http.StatusUnauthorized) || isMemoryStatus(aErr, http.StatusUnauthorized)) {
			log.Printf("conversation poll: session credential rejected (%s); closing stream for re-auth", pollLogContext(ids[0], sc))
			s.hub.dropSession(sessionKey(sc))
			continue
		}
		key := pollFailureKey(sc)
		if pollErr := errors.Join(qErr, aErr); pollErr != nil {
			if s.hub.shouldCapturePollFailure(key, time.Now()) {
				capturePollFailure(pollErr)
			}
		} else {
			s.hub.resetPollFailure(key)
		}
		for _, id := range ids {
			cc := ctx
			groupSC := convs[id]
			if groupSC != nil {
				cc = withSessionContext(ctx, groupSC)
			}
			cc = withBackgroundPoll(cc)
			var st *conversationRunState
			var err error
			if isRunScope(id) {
				st, err = s.runState(cc, runIDFromScope(id), approvals, questions)
			} else {
				st, err = s.conversationState(cc, id, approvals, questions)
			}
			if err != nil {
				// Per-conversation failures are expected (deleted/not-yet-visible
				// conversation) and are skipped; log for triage, never capture.
				log.Printf("conversation poll: conversation state (%s): %v", pollLogContext(id, groupSC), err)
				continue
			}
			// Clear the in-flight tail once the run is no longer running, so a
			// later connect does not replay a finished run's stale frames.
			if s.live != nil && !isRunScope(id) {
				s.live.clearIfNotRunning(id, st.bucket)
			}
			fp := runStateFingerprint(st)
			if !s.hub.updateFingerprint(id, fp) {
				continue
			}
			s.hub.broadcast(id, refreshFrame(st))
		}
	}
}

// conversationState fingerprints the parts of a conversation's state the chat
// page cares about: completed runs, pending tool approvals, and unanswered
// ask_user questions — plus the derived run bucket and the active run's id and
// status from the newest run_start/run_end lifecycle item. approvals/questions
// are the already-fetched project-wide snapshots so the poller only hits
// memory once per session group per tick (plus the single history fetch per
// conversation).
func (s *Server) conversationState(ctx context.Context, id string, approvals []ToolApprovalItem, questions []AgentQuestionItem) (*conversationRunState, error) {
	hist, err := s.conversationTimeline(ctx, id)
	if err != nil {
		return nil, err
	}
	st := runStateFromTimeline(parseTimeline(hist.Items), approvals, questions, func(a ToolApprovalItem) bool {
		return a.ConversationID == id
	})
	addPendingQuestions(st, id, questions)
	return st, nil
}

// addPendingQuestions folds unanswered project-wide questions into the state.
// runStateFromTimeline can only infer pending questions from an ask_user tool
// call; older/other producers leave a question row without that call, and the
// rail still needs its badge.
func addPendingQuestions(st *conversationRunState, conversationID string, questions []AgentQuestionItem) {
	if st == nil {
		return
	}
	seen := make(map[string]bool, len(st.pendingQuestions))
	for _, id := range st.pendingQuestions {
		seen[id] = true
	}
	for _, q := range questions {
		if q.ConversationID != conversationID || seen[q.ID] {
			continue
		}
		if q.Response == nil || *q.Response == "" {
			st.pendingQuestions = append(st.pendingQuestions, q.ID)
			seen[q.ID] = true
		}
	}
	// The snapshot may have added a question after runStateFromTimeline derived
	// the bucket; recompute so a question-only child still badges needs_input.
	st.bucket = deriveRunBucket(st.activeRunStatus, st.pendingApprovals, st.pendingQuestions)
}

// runState derives the same change-detection state as conversationState, but
// for a scheduled agent run: it reads the run's synthesized timeline (runs have
// no /api/chat conversation) and matches pending approvals by the approval's
// run id. Used by the run-scoped events stream so a scheduled run shows live
// step progress (issue #1204).
//
// The run timeline carries no run_start item (and only a failed run appends a
// synthetic run_end), so an active run's timeline alone yields an empty run
// id/status and a permanent `done` bucket: the run's own DTO supplies the live
// id + status. Without it a run's terminal status-only
// transition would never move the fingerprint (no refresh) and the refresh
// payload would misreport the run's status.
func (s *Server) runState(ctx context.Context, runID string, approvals []ToolApprovalItem, questions []AgentQuestionItem) (*conversationRunState, error) {
	hist, run, err := s.runTimelineWithRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	st := runStateFromTimeline(parseTimeline(hist.Items), approvals, questions, func(a ToolApprovalItem) bool {
		return a.RunID == runID
	})
	if run == nil {
		st.activeRunID = runID
		return st, nil
	}
	st.activeRunID = cmp.Or(run.ID, runID)
	st.activeRunStatus = run.Status
	st.failure = runFailureText(run.Status, run.ErrorMessage, run.FailureClass, run.Summary)
	// Recompute with the real status so run:<id> reports running/failed/…
	// rather than a permanent done bucket.
	st.bucket = deriveRunBucket(st.activeRunStatus, st.pendingApprovals, st.pendingQuestions)
	return st, nil
}

// runStateFromTimeline folds a parsed transcript plus the already-fetched
// project-wide approval/question snapshots into one conversationRunState.
// matchApproval selects the approvals belonging to this scope (conversation id
// or run id). It is the single source of truth for both the SSE
// change-detection fingerprint and the refresh payload the rail/dock consume.
func runStateFromTimeline(items []TimelineItem, approvals []ToolApprovalItem, questions []AgentQuestionItem, matchApproval func(ToolApprovalItem) bool) *conversationRunState {
	st := &conversationRunState{bucket: runBucketDone}
	for _, it := range items {
		switch it.Kind {
		case "run_end":
			st.runEndCount++
			st.activeRunID = it.RunID
			st.activeRunStatus = it.RunStatus
			msg := it.ErrorMessage
			st.failure = runFailureText(it.RunStatus, &msg, nil, nil)
		case "run_start":
			st.activeRunID = it.RunID
			st.activeRunStatus = it.RunStatus
			st.failure = ""
		}
		if isProgressItem(it) {
			st.progressCount++
			st.progressMark = max(st.progressMark, progressMarker(it))
		}
	}
	answered := make(map[string]bool, len(questions))
	// A question that has left `pending` is settled: it can no longer be
	// answered, so it must not keep the conversation in the input-required
	// bucket. The status map is only populated for questions this project's
	// ListAgentQuestions returned; an id it does not know keeps the old
	// no-response-means-pending behaviour.
	settled := make(map[string]bool, len(questions))
	for _, q := range questions {
		if q.Response != nil && *q.Response != "" {
			answered[q.ID] = true
		}
		if q.Status != "" && q.Status != "pending" {
			settled[q.ID] = true
		}
	}
	for _, a := range approvals {
		if matchApproval(a) && a.Decision == "pending" {
			st.pendingApprovals = append(st.pendingApprovals, a.QuestionID)
		}
	}
	// Mirror injectQuestionState's question_id correlation: an ask_user tool
	// call whose question has no response yet and is still pending is what the
	// conversation waits on.
	for _, it := range items {
		if it.Kind != "tool_call" || it.ToolName != "ask_user" {
			continue
		}
		var out map[string]any
		if err := json.Unmarshal(it.ToolOutput, &out); err != nil {
			continue
		}
		qid, _ := out["question_id"].(string)
		if qid == "" || answered[qid] || settled[qid] {
			continue
		}
		st.pendingQuestions = append(st.pendingQuestions, qid)
	}
	st.bucket = deriveRunBucket(st.activeRunStatus, st.pendingApprovals, st.pendingQuestions)
	return st
}

// conversationEvents is the SSE endpoint a chat page subscribes to. It sends an
// immediate refresh so a fresh/reconnecting client gets current state, then
// forwards hub broadcasts plus a 25s heartbeat until the client disconnects.
func (s *Server) conversationEvents(c echo.Context) error {
	id := c.Param("id")
	// A conversation id is a UUID; a `run:`-prefixed hub key never is. Reject
	// the run namespace here so a conversation-route id cannot hop onto a run
	// subscription — that key skips the per-conversation device ownership check
	// (and run events are off-surface for a device anyway).
	if isRunScope(id) {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "conversation not found"})
	}
	return s.streamEvents(c, id)
}

// runEvents is the run-scoped counterpart of conversationEvents: a scheduled
// agent run has no /api/chat conversation, so it subscribes under a run-prefixed
// hub key and the poller fingerprints the run's synthesized timeline instead.
// This gives the run transcript page live step progress (issue #1204).
func (s *Server) runEvents(c echo.Context) error {
	return s.streamEvents(c, runScopeKey(c.Param("runId")))
}

// streamEvents serves one hub subscription as SSE: an immediate refresh frame,
// then hub broadcasts plus a 25s heartbeat until the client disconnects. key is
// the hub/fingerprint key — a conversation id, or runScopeKey(runID).
func (s *Server) streamEvents(c echo.Context, key string) error {
	id := key

	// A device credential may subscribe only to a conversation its bound user
	// can see. The hub is keyed by conversation id and replays the cached
	// refresh frame plus the live in-flight replay to every subscriber, so
	// without an ownership check a device token could watch another user's
	// conversation by id. Memory's owner-or-shared scope — the same authority
	// /api/session and the history route use — decides: a foreign private
	// conversation or another project's conversation is a 404. Session (web)
	// subscribers keep their existing behaviour; this is the device principal's
	// boundary.
	if !isRunScope(key) {
		if sc, ok := sessionContextFrom(c.Request().Context()); ok && sc.Device {
			if _, err := s.memory.GetConversation(c.Request().Context(), key); err != nil {
				if isSessionNotFound(err) {
					return c.JSON(http.StatusNotFound, map[string]string{"error": "conversation not found"})
				}
				if isMemoryStatus(err, http.StatusForbidden) {
					return c.JSON(http.StatusForbidden, map[string]string{"error": "conversation forbidden"})
				}
				captureError(err)
				return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
			}
		}
	}

	w := c.Response().Writer
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	flusher, ok := w.(http.Flusher)
	if !ok {
		return c.NoContent(http.StatusInternalServerError)
	}

	if s.hub == nil {
		// Degrade gracefully (bare Server in tests): still stream a single
		// refresh frame so the client has a valid conversation state snapshot.
		sendSSE(w, flusher, `{"type":"refresh"}`)
		select {
		case <-c.Request().Context().Done():
		case <-s.shutdownCh:
		}
		return nil
	}

	// Capture the subscriber's session context so the background poller can
	// scope its memory calls (X-Project-ID etc.) to this conversation's
	// session. Requests reach this handler through authDispatch/attachSession,
	// so the context carries the session in session mode; dev-mode callers
	// pass nil and the poller keeps using its bare context.
	sc, _ := sessionContextFrom(c.Request().Context())
	ch := s.hub.subscribe(id, sc)
	defer s.hub.unsubscribe(id, ch)

	// Replay the conversation's last broadcast refresh frame (carrying
	// bucket/runId/runStatus/pending counts) so a page opened mid-run — while
	// an existing subscriber already holds the conversation — still sees the
	// "agent is working" state immediately. Brand-new conversations (and
	// run-scoped streams, which never cache a frame) fall back to a bare
	// refresh; the poller still broadcasts on its next tick.
	first := s.hub.cachedFrame(id)
	if first == nil {
		first = []byte(`{"type":"refresh"}`)
	}
	sendSSE(w, flusher, string(first))

	// Additive in-flight replay: after the initial refresh and before any live
	// tail, emit the active run's open thinking segments and running tool calls
	// so a reloaded page reconstructs what is happening now. Clients that do not
	// handle `live_replay` ignore it (they only read `type:"refresh"`). Only
	// conversation-scoped subscriptions have live state (runs have no /api/chat
	// stream), so the run scope is skipped.
	if s.live != nil && !isRunScope(id) {
		sendSSE(w, flusher, string(s.live.replayFrame(id)))
	}

	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-c.Request().Context().Done():
			return nil
		case <-s.shutdownCh:
			return nil
		case <-heartbeat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return nil
			}
			flusher.Flush()
		case msg, ok := <-ch:
			if !ok {
				// The hub closed this subscription to force a re-auth (expired
				// or revoked session). Ending the response makes EventSource
				// reconnect through the auth middleware.
				return nil
			}
			if _, err := io.WriteString(w, "data: "+string(msg)+"\n\n"); err != nil {
				return nil
			}
			flusher.Flush()
		}
	}
}

// sendSSE writes one `data: <payload>\n\n` frame and flushes.
func sendSSE(w io.Writer, f http.Flusher, payload string) {
	_, _ = io.WriteString(w, "data: "+payload+"\n\n")
	f.Flush()
}
