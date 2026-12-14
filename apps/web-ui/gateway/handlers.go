package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
	"golang.org/x/sync/singleflight"
)

// Build-time metadata injected via -X ldflags (see repo-root Dockerfile and
// gateway/Taskfile.yml). Defaults keep local `go build`/`go test` builds
// informative without any tooling.
var (
	version = "dev"
	commit  = "unknown"
)

type Server struct {
	cfg         Config
	memory      MemoryBackend
	supervisor  *Supervisor
	hub         *conversationHub   // live conversation-state push (SSE), nil in bare test servers
	live        *liveStateHub      // in-flight tail (open thinking / running tools), nil in bare test servers
	registry    *accountRegistry   // in-memory multi-account registry (nil in bare test servers)
	bindings    *voiceBindingStore // per-room voice bindings (nil in bare test servers)
	workerCreds *workerRegistry    // per-worker credentials → agent (nil in bare test servers)
	// shutdownCh is closed on process shutdown so long-lived SSE streams end
	// promptly instead of holding http.Server.Shutdown until its deadline.
	// nil in bare test servers (selecting on it then blocks forever).
	shutdownCh chan struct{}
	// refreshGroup coalesces concurrent session-token refreshes per refresh
	// token so a rotating token is redeemed exactly once.
	refreshGroup singleflight.Group
	// Provider-presence cache backing projectHasNoProviders: each project's
	// "has no LLM providers" result lives ~10s so page loads skip an extra
	// ListProjectProviders round trip. Nil map = cold cache; reset on provider
	// save/remove. Guarded by missingProvidersMu.
	missingProvidersMu    sync.Mutex
	missingProvidersCache map[string]providerMissingEntry
	// Processing-problems cache backing the Documents sidebar badge: the
	// project's report lives ~30s so a page render does not run the eleven-queue
	// aggregate every time. A retry handler deletes the entry. Guarded by
	// problemsMu.
	problemsMu    sync.Mutex
	problemsCache map[string]processingProblemsEntry
	// Pending human-input cache backing the Approvals sidebar badge: each
	// project's pending approval + question count lives ~pendingInputTTL so a
	// page render does not pay two list round trips on the critical path. A
	// decision handled by this gateway deletes the entry so the badge drops at
	// once. Guarded by pendingInputMu.
	pendingInputMu    sync.Mutex
	pendingInputCache map[string]pendingInputEntry
	// Budget-state cache backing the Usage sidebar badge: each project's
	// week/month budget position lives ~budgetStateTTL so a page render does not
	// pay an extra round trip on the critical path (and the badge never needs a
	// fresher answer than a minute — the alert email is the durable signal).
	// A budget reset deletes the entry so the badge reflects it immediately.
	// Guarded by budgetMu.
	budgetMu    sync.Mutex
	budgetCache map[string]budgetStateEntry
	// Label-autocomplete cache: each project's distinct object labels live
	// ~labelSuggestionsTTL so object page renders skip the object-list query.
	// Nil map = cold cache. Guarded by labelCacheMu. labelSuggestionsGroup
	// coalesces concurrent cold/expired misses per project so a stampede of
	// object-page renders triggers one ListGraphObjects, not one per request.
	labelCacheMu          sync.Mutex
	labelCache            map[string]labelSuggestionsEntry
	labelSuggestionsGroup singleflight.Group
	// Compiled object/relationship type map cache backing objectTypeUIMap: each
	// project's name → {label,color} map lives ~compiledTypesTTL so a full page
	// render doesn't pay a serial GetCompiledTypes HTTP GET on the critical
	// path. Nil map = cold cache. Guarded by compiledTypesMu.
	// compiledTypesGroup coalesces concurrent cold/expired misses per project so
	// a stampede of page renders triggers one GetCompiledTypes, not one per
	// request.
	compiledTypesMu    sync.Mutex
	compiledTypesCache map[string]compiledTypesEntry
	compiledTypesGroup singleflight.Group
	// Session transcript caches. The unified history resolver needs a run's rail
	// origin and a conversation's header (start instant, agent), but both change
	// far less often than a transcript. They live ~sessionOriginCacheTTL /
	// conversationMetaCacheTTL per project so repeated transcript opens and push
	// refreshes do not repeat the rail listings or the conversation detail read
	// (see session_read_cache.go). Nil maps = cold cache. Guarded by their mu;
	// sessionOriginGroup coalesces concurrent cold/expired origin misses per
	// project.
	sessionOriginMu    sync.Mutex
	sessionOriginCache map[string]sessionOriginEntry
	sessionOriginGroup singleflight.Group
	convMetaMu         sync.Mutex
	convMetaCache      map[string]conversationMetaEntry
	// sessionCacheClock supplies the time those two caches stamp and compare
	// against. Nil means time.Now; a test sets it to step past a TTL without
	// sleeping ten seconds (the TTL comparison is the staleness argument, so a
	// dropped expiry check must have a test that fails).
	sessionCacheClock func() time.Time
	// Trigger-metadata cache backing the schedules form's pending-work picker:
	// each project's registered check/work-source snapshot lives
	// ~triggerMetadataTTL so a form render costs one GetAgentTriggerMetadata per
	// TTL, not one per request. Nil map = cold cache. Guarded by
	// triggerMetadataMu; triggerMetadataGroup coalesces concurrent misses per
	// project (see schedules_metadata.go).
	triggerMetadataMu    sync.Mutex
	triggerMetadataCache map[string]triggerMetadataEntry
	triggerMetadataGroup singleflight.Group
	// triggerMetadataClock supplies the time that cache stamps and compares
	// against. Nil means time.Now; a test steps past the TTL with it.
	triggerMetadataClock func() time.Time
	// schemaWritePolicy optionally gates schema mutation routes. Nil means every
	// gateway-authenticated caller is allowed (memory enforces token scopes on
	// the mutation endpoints); a deployment or test can inject a stricter policy.
	schemaWritePolicy func(echo.Context) bool
	// shareIPLimiter / shareLinkLimiter bound the public share surface
	// (per-instance, in-memory; see share_middleware.go). Nil until main()
	// constructs them — the share middleware no-ops when unset.
	shareIPLimiter   *keyedRateLimiter
	shareLinkLimiter *keyedRateLimiter
	// setupTokens holds the in-process one-time setup-token store (see
	// setup.go). Initialized in main(); lazily initialized by setupStore() in
	// bare test servers.
	setupTokens *setupTokenStore
}

// beginShutdown signals long-lived streams to end. Safe to call once.
func (s *Server) beginShutdown() {
	if s.shutdownCh != nil {
		close(s.shutdownCh)
	}
}

func (s *Server) health(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]string{
		"status":  "ok",
		"version": version,
		"commit":  commit,
	})
}

func (s *Server) workers(c echo.Context) error {
	return c.JSON(http.StatusOK, s.supervisor.Status())
}

func (s *Server) listAgents(c echo.Context) error {
	agents, err := s.memory.ListAgentDefinitions(c.Request().Context())
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusOK, agents)
}

func (s *Server) getAgent(c echo.Context) error {
	a, err := s.memory.GetAgentDefinition(c.Request().Context(), c.Param("id"))
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	deriveDelegation(a)
	return c.JSON(http.StatusOK, a)
}

func (s *Server) createAgent(c echo.Context) error {
	var in AgentDefinition
	if err := c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid body: " + err.Error()})
	}
	if in.Delegation != nil && in.Delegation.Enabled && len(in.Delegation.Targets) == 0 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "delegation.targets must not be empty when delegation is enabled"})
	}
	if err := applyDelegation(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	a, err := s.memory.CreateAgentDefinition(c.Request().Context(), &in)
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusCreated, a)
}

func (s *Server) updateAgent(c echo.Context) error {
	var in AgentDefinition
	if err := c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid body"})
	}
	if in.Delegation != nil && in.Delegation.Enabled && len(in.Delegation.Targets) == 0 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "delegation.targets must not be empty when delegation is enabled"})
	}
	if err := applyDelegation(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	a, err := s.memory.UpdateAgentDefinition(c.Request().Context(), c.Param("id"), &in)
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusOK, a)
}

func (s *Server) deleteAgent(c echo.Context) error {
	if err := s.memory.DeleteAgentDefinition(c.Request().Context(), c.Param("id")); err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.NoContent(http.StatusNoContent)
}

// setAgentEnabled flips an agent's Enabled flag and persists it to memory.
// Shared by activateAgent/deactivateAgent.
func (s *Server) setAgentEnabled(c echo.Context, enabled bool) error {
	ctx := c.Request().Context()
	id := c.Param("id")
	def, err := s.memory.GetAgentDefinition(ctx, id)
	if err != nil {
		return agentMemoryError(c, err)
	}
	def.Enabled = enabled
	a, err := s.memory.UpdateAgentDefinition(ctx, id, def)
	if err != nil {
		return agentMemoryError(c, err)
	}
	return c.JSON(http.StatusOK, a)
}

// agentMemoryError maps memory API errors onto gateway status codes: unknown
// agent ids (404/not_found) are 404, a client-class rejection keeps memory's own
// status (a 400 "cron interval 5m is below minimum 15m" is the caller's mistake,
// not an outage), and everything else — 5xx, transport failure, a locally
// authored error — is 502.
func agentMemoryError(c echo.Context, err error) error {
	msg := err.Error()
	if isMemoryNotFound(err) || strings.Contains(msg, "invalid conversation id") {
		return c.JSON(http.StatusNotFound, map[string]string{"error": msg})
	}
	if status := memoryStatus(err); status >= http.StatusBadRequest && status < http.StatusInternalServerError {
		// Prefer memory's own copy without the internal "memory <status> <code>:"
		// prefix, which is what an API client can act on.
		if m := memoryHTTPErrorMessage(err); m != "" {
			msg = m
		}
		return c.JSON(status, map[string]string{"error": msg})
	}
	return c.JSON(http.StatusBadGateway, map[string]string{"error": msg})
}

func (s *Server) activateAgent(c echo.Context) error {
	return s.setAgentEnabled(c, true)
}

func (s *Server) deactivateAgent(c echo.Context) error {
	return s.setAgentEnabled(c, false)
}

func (s *Server) chat(c echo.Context) error {
	var in ChatRequest
	if err := c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid body"})
	}
	if in.Message == "" && in.SurfaceAction == nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "message required"})
	}
	body, err := s.memory.ChatStream(c.Request().Context(), in)
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": err.Error()})
	}
	defer func() { _ = body.Close() }()
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-s.shutdownCh:
			_ = body.Close()
		case <-stop:
		}
	}()
	pr, pw := io.Pipe()
	// Tee the rewritten frames into the live-state hub so a mid-run reload can
	// reconstruct the in-flight tail. The conversation id comes from the request
	// body (empty for a brand-new conversation) and is resolved from the
	// stream's `meta` frame when absent. Bare test servers have a nil hub, in
	// which case the tee is skipped and the stream is written straight through.
	var streamW io.Writer = pw
	if s.live != nil {
		streamW = newLiveTee(pw, s.live, in.ConversationID)
	}
	go func() {
		defer func() { _ = pw.Close() }()
		if err := rewriteChatStream(streamW, body); err != nil {
			// A closed pipe just means the client went away; don't report it.
			if !errors.Is(err, io.ErrClosedPipe) && !errors.Is(err, io.EOF) {
				captureError(err)
			}
		}
	}()
	defer func() { _ = pr.Close() }()

	// Stream with an explicit flush after every write. net/http buffers
	// responses up to 2 KiB (bufferBeforeChunkingSize), so without flushing
	// small SSE frames (heartbeat comments, short deltas) would sit in the
	// buffer until it fills or the handler returns — long idle gaps would
	// still be dropped by an intermediate proxy.
	w := c.Response()
	w.Header().Set(echo.HeaderContentType, "text/event-stream")
	w.WriteHeader(http.StatusOK)
	buf := make([]byte, 4096)
	for {
		n, err := pr.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return nil
			}
			w.Flush()
		}
		if err != nil {
			return nil
		}
	}
}

func (s *Server) respondQuestion(c echo.Context) error {
	var in struct {
		Response string `json:"response"`
		Message  string `json:"message"`
	}
	if err := c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid body"})
	}
	if in.Response == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "response required"})
	}
	result, err := s.memory.RespondQuestion(c.Request().Context(), c.Param("questionId"), in.Response, in.Message)
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	s.invalidatePendingInputCount(c.Request().Context())
	return c.JSON(http.StatusOK, map[string]any{
		"ok":          true,
		"questionId":  result.QuestionID,
		"resumeRunId": result.ResumeRunID,
	})
}

func (s *Server) cancelQuestion(c echo.Context) error {
	result, err := s.memory.CancelQuestion(c.Request().Context(), c.Param("questionId"))
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	s.invalidatePendingInputCount(c.Request().Context())
	return c.JSON(http.StatusOK, map[string]any{
		"ok":          true,
		"questionId":  result.QuestionID,
		"resumeRunId": result.ResumeRunID,
	})
}

// cancelAgentRun handles POST /api/chat/runs/:runId/cancel. It proxies memory's
// chat-scoped cancel verbatim with the caller's bearer; the server owns the
// chat:use gate and the run-ownership check. Authorization failures are
// propagated as their real status (401/403/404) so a client can tell "not
// allowed" from "no such run" — never rewritten to a 200 {"ok":false}. A
// non-2xx 5xx/transport failure maps to 502. When the run already reached a
// terminal state, memory reports cancelled:false and this handler returns
// {"ok":false,"reason":"run already finished"} so the response is consistent
// with the run row rather than falsely claiming a cancel.
func (s *Server) cancelAgentRun(c echo.Context) error {
	runID := c.Param("runId")
	cancelled, err := s.memory.CancelAgentRun(c.Request().Context(), runID)
	if err != nil {
		captureError(err)
		status := memoryStatus(err)
		// Propagate client-class upstream statuses (not allowed, unknown run,
		// malformed id). Anything else is an upstream outage.
		if status >= http.StatusBadRequest && status < http.StatusInternalServerError {
			reason := memoryHTTPErrorMessage(err)
			if reason == "" {
				reason = err.Error()
			}
			return c.JSON(status, map[string]any{"ok": false, "reason": reason})
		}
		return c.JSON(http.StatusBadGateway, map[string]any{"ok": false, "reason": "memory service unavailable"})
	}
	if !cancelled {
		return c.JSON(http.StatusOK, map[string]any{"ok": false, "reason": "run already finished"})
	}
	return c.JSON(http.StatusOK, map[string]any{"ok": true, "runId": runID})
}

func (s *Server) listConversations(c echo.Context) error {
	out, err := s.memory.ListConversations(c.Request().Context(), false)
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusOK, out)
}

// archiveConversation handles POST /api/conversations/:id/archive — the rail's
// per-row Archive action. Idempotent; a foreign/unknown id is 404.
func (s *Server) archiveConversation(c echo.Context) error {
	if err := s.memory.ArchiveConversation(c.Request().Context(), c.Param("id")); err != nil {
		return agentMemoryError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

// unarchiveConversation handles POST /api/conversations/:id/unarchive — the
// rail's per-row Unarchive action. Symmetric with archiveConversation.
func (s *Server) unarchiveConversation(c echo.Context) error {
	if err := s.memory.UnarchiveConversation(c.Request().Context(), c.Param("id")); err != nil {
		return agentMemoryError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

// renameConversationRequest is the PATCH /api/conversations/:id body: the new
// conversation title. Memory's update also carries draftText; the rename action
// only ever sets the title.
type renameConversationRequest struct {
	Title string `json:"title"`
}

// maxConversationTitleLength mirrors memory's validateUpdateConversationRequest
// ceiling (512 characters), so an oversized title is rejected here rather than
// after a proxy hop.
const maxConversationTitleLength = 512

// renameConversation handles PATCH /api/conversations/:id — the per-row Rename
// action. Memory's PATCH /api/chat/{id} is member-scoped (chat:use) and applies
// the owner-or-shared predicate, so the iOS chats list (a device credential,
// whose agents:read expands to chat:use) can rename a conversation it created,
// while a foreign private id stays a 404 (issue #1723).
func (s *Server) renameConversation(c echo.Context) error {
	var in renameConversationRequest
	if err := c.Bind(&in); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid request body"})
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "title is required"})
	}
	if len(title) > maxConversationTitleLength {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "title must be at most 512 characters"})
	}
	if err := s.memory.RenameConversation(c.Request().Context(), c.Param("id"), title); err != nil {
		return agentMemoryError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]bool{"ok": true})
}

// deleteConversation handles DELETE /api/conversations/:id — the rail's
// per-row Delete action, reached only after the client shows its confirmation
// dialog. Permanent; a foreign/unknown id is 404.
func (s *Server) deleteConversation(c echo.Context) error {
	if err := s.memory.DeleteConversation(c.Request().Context(), c.Param("id")); err != nil {
		return agentMemoryError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

// --- scheduled agents (runtime agents proxied to memory) ---

// scheduledAgentRequest is the create/update body for a scheduled agent.
// strategyType is implied ("definition"); memory has no server default.
//
// Config is passed through verbatim; memory validates its scheduling-relevant
// keys (agents.ValidateAgentConfig) and rejects a malformed triggerCondition or
// concurrency block with a 400 whose message the caller sees. It has no
// omitempty for the same reason ScheduledAgent.Config does not: nil means
// "leave the stored config alone", {} means "replace it with an empty one".
type scheduledAgentRequest struct {
	Name              string         `json:"name"`
	Prompt            *string        `json:"prompt"`
	CronSchedule      string         `json:"cronSchedule"`
	Enabled           *bool          `json:"enabled"`
	AgentDefinitionID *string        `json:"agentDefinitionId"`
	Description       *string        `json:"description"`
	Config            map[string]any `json:"config"`
}

func (s *Server) listScheduledAgents(c echo.Context) error {
	agents, err := s.memory.ListScheduledAgents(c.Request().Context())
	if err != nil {
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	return c.JSON(http.StatusOK, agents)
}

func (s *Server) getScheduledAgent(c echo.Context) error {
	a, err := s.memory.GetScheduledAgent(c.Request().Context(), c.Param("id"))
	if err != nil {
		return agentMemoryError(c, err)
	}
	return c.JSON(http.StatusOK, a)
}

// bindScheduledAgent validates the create/update body and maps it onto a
// ScheduledAgent with the "definition" strategy. agentDefinitionId is required
// (memory resolves model/system-prompt/tools through the FK).
func (s *Server) bindScheduledAgent(c echo.Context) (*ScheduledAgent, error) {
	var in scheduledAgentRequest
	if err := c.Bind(&in); err != nil {
		return nil, fmt.Errorf("invalid body: %w", err)
	}
	if strings.TrimSpace(in.Name) == "" {
		return nil, fmt.Errorf("name is required")
	}
	if strings.TrimSpace(in.CronSchedule) == "" {
		return nil, fmt.Errorf("cronSchedule is required")
	}
	if in.AgentDefinitionID == nil || strings.TrimSpace(*in.AgentDefinitionID) == "" {
		return nil, fmt.Errorf("agentDefinitionId is required — pick an agent definition to run")
	}
	a := &ScheduledAgent{
		StrategyType:      "definition",
		Name:              strings.TrimSpace(in.Name),
		Prompt:            in.Prompt,
		CronSchedule:      strings.TrimSpace(in.CronSchedule),
		TriggerType:       "schedule",
		AgentDefinitionID: in.AgentDefinitionID,
		Description:       in.Description,
		Config:            in.Config,
	}
	if in.Enabled != nil {
		a.Enabled = *in.Enabled
	} else {
		a.Enabled = true // new agents default to enabled
	}
	return a, nil
}

func (s *Server) createScheduledAgent(c echo.Context) error {
	in, err := s.bindScheduledAgent(c)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	a, err := s.memory.CreateScheduledAgent(c.Request().Context(), in)
	if err != nil {
		// Same mapping as updateScheduledAgent: memory's validation copy (e.g.
		// "cron interval 5m is below minimum 15m") reaches the caller instead of
		// being flattened into a generic 502.
		return agentMemoryError(c, err)
	}
	return c.JSON(http.StatusCreated, a)
}

func (s *Server) updateScheduledAgent(c echo.Context) error {
	in, err := s.bindScheduledAgent(c)
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	a, err := s.memory.UpdateScheduledAgent(c.Request().Context(), c.Param("id"), in)
	if err != nil {
		return agentMemoryError(c, err)
	}
	return c.JSON(http.StatusOK, a)
}

func (s *Server) enableScheduledAgent(c echo.Context) error {
	a, err := s.memory.EnableScheduledAgent(c.Request().Context(), c.Param("id"))
	if err != nil {
		return agentMemoryError(c, err)
	}
	return c.JSON(http.StatusOK, a)
}

func (s *Server) deleteScheduledAgent(c echo.Context) error {
	if err := s.memory.DeleteScheduledAgent(c.Request().Context(), c.Param("id")); err != nil {
		return agentMemoryError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

func (s *Server) triggerScheduledAgent(c echo.Context) error {
	res, err := s.memory.TriggerScheduledAgent(c.Request().Context(), c.Param("id"))
	if err != nil {
		return agentMemoryError(c, err)
	}
	return c.JSON(http.StatusOK, res)
}

func (s *Server) listScheduledAgentRuns(c echo.Context) error {
	runs, err := s.memory.ListScheduledAgentRuns(c.Request().Context(), c.Param("id"))
	if err != nil {
		return agentMemoryError(c, err)
	}
	return c.JSON(http.StatusOK, runs)
}
