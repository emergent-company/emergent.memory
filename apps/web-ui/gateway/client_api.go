package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
)

// --- project configuration (device surface) ---

// projectConfig reports the slice of project configuration a device needs
// before it decides what to offer. It is read-only and deliberately minimal:
// voice enablement only, never secrets, endpoints or provider settings.
//
// Voice defaults to off for a fresh project (the same default as the settings
// page), so an absent setting means disabled. A read failure is a 502 rather
// than a silent "off": the device keeps its last known value instead of hiding
// a working call affordance because the backend blipped.
func (s *Server) projectConfig(c echo.Context) error {
	if s.cfg.VoiceDisabled {
		return c.JSON(http.StatusOK, map[string]bool{"voiceEnabled": false})
	}
	ctx := c.Request().Context()
	ps, err := s.memory.GetProjectSetting(ctx, voiceCategory, voiceKeyEnabled)
	if err != nil {
		log.Printf("project config: memory service unavailable: %v", err)
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	enabled := false
	if ps != nil {
		if on, ok := ps.Value["value"].(bool); ok {
			enabled = on
		}
	}
	return c.JSON(http.StatusOK, map[string]bool{"voiceEnabled": enabled})
}

// --- session log (sourced from Memory conversations/history) ---

// Session origins — the session rail's vocabulary, and the vocabulary the
// transcript payload declares. A conversation is always sessionOriginManual; a
// run takes the origin of the listing row that accounts for it, and
// sessionOriginRun when no row does (a reaction, A2A or subagent run, which the
// rail never lists). The rail's `shared` filter is a separate surface
// (/share-sessions/<id>), not an origin here.
const (
	sessionOriginManual     = "manual"
	sessionOriginScheduled  = "scheduled"
	sessionOriginBoard      = "board"
	sessionOriginExtraction = "extraction"
	sessionOriginRun        = "run"
)

// sessionSummary mirrors the iOS SessionSummary model (snake_case field names).
// Origin records how the session started: "manual" for on-demand conversations
// (voice/text), "scheduled" for runs of scheduled agents.
type sessionSummary struct {
	Room              string  `json:"room"`
	Origin            string  `json:"origin,omitempty"`
	StartedAt         *string `json:"started_at"`
	EndedAt           *string `json:"ended_at"`
	Turns             int     `json:"turns"`
	ToolCalls         int     `json:"tool_calls"`
	Preview           *string `json:"preview"`
	AgentDefinitionID string  `json:"agent_definition_id,omitempty"`
	Title             string  `json:"title,omitempty"`
	IsArchived        bool    `json:"is_archived,omitempty"`
	// Sub-chat parentage and the rail badge inputs. Additive and optional: an
	// older app ignores them, and a caller that does not care gets the same
	// list as before.
	ParentConversationID string `json:"parent_conversation_id,omitempty"`
	Bucket               string `json:"bucket,omitempty"`
	Failure              string `json:"failure,omitempty"`
	PendingApprovals     int    `json:"pending_approvals,omitempty"`
	PendingQuestions     int    `json:"pending_questions,omitempty"`
}

// listSessions maps every memory conversation onto a SessionSummary, most
// recently active first, then merges in runs of scheduled agents (origin
// "scheduled"). A conversation whose history cannot be fetched is still
// included with zeroed counts rather than dropped. The optional ?origin=
// query param filters the merged list to one origin; ?agentId= filters it to
// sessions whose agent definition id matches.
func (s *Server) listSessions(c echo.Context) error {
	ctx := c.Request().Context()
	includeArchived := c.QueryParam("includeArchived") == "true"
	list, err := s.memory.ListConversations(ctx, includeArchived)
	if err != nil {
		log.Printf("session list: memory service unavailable: %v", err)
		captureError(err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": "memory service unavailable"})
	}
	// Project-wide decision snapshots, fetched once for the whole list exactly
	// like the rail (chatRailData) so every row's badge derives from the same
	// state. Best-effort: a failed snapshot leaves the rows at "done".
	approvals, aErr := s.memory.ListToolApprovals(ctx)
	if aErr != nil {
		captureError(aErr)
		approvals = nil
	}
	questions, qErr := s.memory.ListAgentQuestions(ctx)
	if qErr != nil {
		captureError(qErr)
		questions = nil
	}
	summaries := make([]sessionSummary, len(list.Conversations))
	runConcurrently(len(list.Conversations), func(i int) {
		conv := list.Conversations[i]
		sm := sessionSummary{
			Room:                 conv.ID,
			Origin:               sessionOriginManual,
			AgentDefinitionID:    conv.AgentDefinitionID,
			Title:                conv.Title,
			IsArchived:           conv.IsArchived,
			ParentConversationID: conv.ParentConversationID,
			Bucket:               runBucketDone,
		}
		if conv.CreatedAt != "" {
			sm.StartedAt = &conv.CreatedAt
		}
		if conv.UpdatedAt != "" {
			sm.EndedAt = &conv.UpdatedAt
		}
		if hist, err := s.conversationTimeline(ctx, conv.ID); err == nil {
			items := parseTimeline(hist.Items)
			for _, it := range items {
				switch it.Kind {
				case "message":
					sm.Turns++
				case "tool_call":
					sm.ToolCalls++
				}
			}
			if p := sessionPreview(items); p != "" {
				sm.Preview = &p
			}
			st := runStateFromTimeline(items, approvals, questions, func(a ToolApprovalItem) bool {
				return a.ConversationID == conv.ID
			})
			addPendingQuestions(st, conv.ID, questions)
			sm.Bucket = st.bucket
			sm.Failure = st.failure
			sm.PendingApprovals = len(st.pendingApprovals)
			sm.PendingQuestions = len(st.pendingQuestions)
		}
		// history fetch failure: keep zeros, nil preview and the "done" bucket
		summaries[i] = sm
	})
	// Merge the run-backed listings (scheduled agents, board work, extraction
	// jobs) through the same set of rows the transcript resolver classifies a
	// run from, so a header and its rail row cannot disagree.
	summaries = append(summaries, s.sessionOriginRows(ctx)...)
	if origin := c.QueryParam("origin"); origin != "" {
		filtered := summaries[:0]
		for _, sm := range summaries {
			if sm.Origin == origin {
				filtered = append(filtered, sm)
			}
		}
		summaries = filtered
	}
	if agentID := c.QueryParam("agentId"); agentID != "" {
		filtered := summaries[:0]
		for _, sm := range summaries {
			if sm.AgentDefinitionID == agentID {
				filtered = append(filtered, sm)
			}
		}
		summaries = filtered
	}
	sort.SliceStable(summaries, func(i, j int) bool {
		a, b := summaries[i], summaries[j]
		if at, bt := convTime(a.EndedAt), convTime(b.EndedAt); !at.Equal(bt) {
			return at.After(bt)
		}
		return convTime(a.StartedAt).After(convTime(b.StartedAt))
	})
	return c.JSON(http.StatusOK, map[string]any{"sessions": summaries})
}

// scheduledSessionSummaries maps runs of schedule-triggered agents onto
// session summaries with origin "scheduled". Only agents whose triggerType is
// "schedule" are merged (their runs are the reliable scheduled-origin signal —
// agent_runs.trigger_source is null for cron runs). Each run becomes one
// summary keyed by its run id. The second result reports whether every listing
// read succeeded, so a partial read is never cached as the rail's origin set.
func (s *Server) scheduledSessionSummaries(ctx context.Context) ([]sessionSummary, error) {
	agents, err := s.memory.ListScheduledAgents(ctx)
	if err != nil {
		return nil, err
	}
	scheduled := make([]ScheduledAgent, 0, len(agents))
	for _, agent := range agents {
		if agent.TriggerType == "schedule" {
			scheduled = append(scheduled, agent)
		}
	}
	// Fetch each scheduled agent's runs in bounded parallel (was one sequential
	// round trip per agent). Best-effort: a failed fetch contributes no runs for
	// that agent, matching the previous per-agent `continue`. The failure is
	// still reported so the caller does not cache a listing that is missing a
	// scheduled agent's runs.
	runsByAgent := make([][]ScheduledAgentRun, len(scheduled))
	runErrs := make([]error, len(scheduled))
	runConcurrently(len(scheduled), func(i int) {
		runs, err := s.memory.ListScheduledAgentRuns(ctx, scheduled[i].ID)
		if err != nil {
			runErrs[i] = err
			return
		}
		runsByAgent[i] = runs
	})
	var out []sessionSummary
	for i, agent := range scheduled {
		for _, run := range runsByAgent[i] {
			sm := sessionSummary{Room: run.ID, Origin: sessionOriginScheduled, Bucket: deriveRunBucket(run.Status, nil, nil), Failure: runFailureText(run.Status, run.ErrorMessage, run.FailureClass, run.Summary)}
			if agent.AgentDefinitionID != nil {
				sm.AgentDefinitionID = *agent.AgentDefinitionID
			}
			if run.StartedAt != "" {
				sm.StartedAt = &run.StartedAt
			}
			sm.EndedAt = run.CompletedAt
			if p := scheduledRunPreview(run, agent.Name); p != "" {
				sm.Preview = &p
			}
			out = append(out, sm)
		}
	}
	for _, err := range runErrs {
		if err != nil {
			return out, err
		}
	}
	return out, nil
}

// boardSessionSummaries maps the project's object-driven (board/work) runs onto
// session summaries with origin "board". Each run becomes one summary keyed by
// its run id. The work-item board projection is fetched once and joined in Go by
// subjectObjectID == workItem.CanonicalID so each row gets a useful title without
// an N+1 per-run fetch. Best-effort: a board-listing failure returns no rows and
// an error (so a partial read is not cached); a failed work-item projection only
// costs the rows their enriched title.
func (s *Server) boardSessionSummaries(ctx context.Context) ([]sessionSummary, error) {
	runs, err := s.memory.ListBoardRuns(ctx, 50)
	if err != nil {
		return nil, err
	}
	items, _ := s.memory.ListWorkItems(ctx, "", "", 1000, false)
	bySubject := make(map[string]WorkItem, len(items))
	for _, it := range items {
		if it.CanonicalID != "" {
			bySubject[it.CanonicalID] = it
		}
	}
	out := make([]sessionSummary, 0, len(runs))
	for _, run := range runs {
		sm := sessionSummary{Room: run.ID, Origin: sessionOriginBoard, AgentDefinitionID: run.AgentDefinitionID, Bucket: deriveRunBucket(run.Status, nil, nil), Failure: runFailureText(run.Status, run.ErrorMessage, run.FailureClass, run.Summary)}
		if run.StartedAt != "" {
			sm.StartedAt = &run.StartedAt
		}
		sm.EndedAt = run.CompletedAt
		if p := boardRunPreview(run, bySubject); p != "" {
			sm.Preview = &p
		}
		out = append(out, sm)
	}
	return out, nil
}

// extractionSessionSummaries maps extraction jobs that recorded a transcript onto
// session summaries with origin "extraction". An extraction is a job, not a
// conversation, so it only becomes a session when the worker recorded its pipeline
// as an agent run (job.RunID); a run-less job stays a document-history row and is
// omitted here rather than being presented as something resumable. The run id is
// the session room, matching every other run-backed origin. The error mirrors the
// extraction listing read: a failed job listing returns no rows and is not cached.
func (s *Server) extractionSessionSummaries(ctx context.Context) ([]sessionSummary, error) {
	rows, err := s.extractionRunRows(ctx)
	out := make([]sessionSummary, 0, len(rows))
	for _, row := range rows {
		if row.RunID == "" {
			continue
		}
		sm := sessionSummary{Room: row.RunID, Origin: sessionOriginExtraction, Bucket: deriveRunBucket(row.Status, nil, nil), Failure: row.Failure}
		if row.StartedAt != "" {
			started := row.StartedAt
			sm.StartedAt = &started
		}
		if row.CompletedAt != "" {
			completed := row.CompletedAt
			sm.EndedAt = &completed
		}
		if row.Title != "" {
			preview := truncateRunes(row.Title, 160)
			sm.Preview = &preview
		}
		out = append(out, sm)
	}
	return out, err
}

// sessionOrigin is the rail's classification for a run transcript: the origin
// of the listing row that accounts for the run, or sessionOriginRun when no row
// does — a reaction, A2A or subagent run, which the rail never lists. Never
// empty, so a caller can label a header from it unconditionally.
func sessionOrigin(rows []sessionSummary, runID string) string {
	for _, row := range rows {
		if row.Room == runID && row.Origin != "" {
			return row.Origin
		}
	}
	return sessionOriginRun
}

// boardRunPreview picks the matched work item's label — the same name/key/type
// rule the board card renders — when the run's subject object matches a board
// work item, falling back to the run summary text and then the agent name,
// truncated to 160 runes.
func boardRunPreview(run BoardRun, items map[string]WorkItem) string {
	if run.SubjectObjectID != nil {
		if it, ok := items[*run.SubjectObjectID]; ok {
			if t := strings.TrimSpace(workItemLabel(it)); t != "" {
				return truncateRunes(t, 160)
			}
		}
	}
	for _, k := range []string{"summary", "result", "output", "message", "text"} {
		if v, ok := run.Summary[k].(string); ok {
			if t := strings.TrimSpace(v); t != "" {
				return truncateRunes(t, 160)
			}
		}
	}
	for _, v := range run.Summary {
		if s, ok := v.(string); ok {
			if t := strings.TrimSpace(s); t != "" {
				return truncateRunes(t, 160)
			}
		}
	}
	if run.AgentName != "" {
		return truncateRunes("Board run — "+run.AgentName, 160)
	}
	return ""
}

// scheduledRunPreview picks the first non-empty summary text of a scheduled
// run (falling back to the agent name), truncated to 160 runes.
func scheduledRunPreview(run ScheduledAgentRun, agentName string) string {
	for _, k := range []string{"summary", "result", "output", "message", "text"} {
		if v, ok := run.Summary[k].(string); ok {
			if t := strings.TrimSpace(v); t != "" {
				return truncateRunes(t, 160)
			}
		}
	}
	for _, v := range run.Summary {
		if s, ok := v.(string); ok {
			if t := strings.TrimSpace(s); t != "" {
				return truncateRunes(t, 160)
			}
		}
	}
	if agentName != "" {
		return truncateRunes("Scheduled run — "+agentName, 160)
	}
	return ""
}

// getSession maps one conversation's timeline onto iOS SessionRecords.
// Unknown rooms yield an empty timeline (not an error); other memory failures
// are 502. Conversation metadata and pending tool approvals are best-effort:
// a lookup failure leaves those fields out rather than failing the response.
func (s *Server) getSession(c echo.Context) error {
	room := c.QueryParam("room")
	if room == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "room query param required"})
	}
	ctx := c.Request().Context()
	hist, err := s.conversationTimeline(ctx, room)
	if err != nil {
		msg := err.Error()
		if isMemoryNotFound(err) || strings.Contains(msg, "invalid conversation id") {
			return c.JSON(http.StatusOK, s.sessionResponse(ctx, room, []sessionRecord{}))
		}
		return c.JSON(http.StatusBadGateway, map[string]string{"error": msg})
	}
	records := make([]sessionRecord, 0, len(hist.Items))
	for _, it := range parseTimeline(hist.Items) {
		switch it.Kind {
		case "message":
			records = append(records, messageRecord(it))
		case "tool_call":
			records = append(records, toolRecord(it))
		}
	}
	return c.JSON(http.StatusOK, s.sessionResponse(ctx, room, records))
}

// sessionResponse builds the /api/session payload. Conversation metadata is
// fetched best-effort from the conversation (a scheduled-run room id is not a
// UUID and simply yields no metadata); pending approvals are filtered from the
// project audit trail to this room. Every failure degrades to an absent field
// and never fails the session response.
//
// conversation_id names the conversation the room resolved to, so a client can
// reach the conversation-keyed routes — the ACP plan at
// /api/conversations/:id/todos — from a recorded session (emergent.memory#1739).
// It is present only when the room resolves to a conversation (a run-backed room
// has no conversation, hence no plan) and is omitted otherwise.
func (s *Server) sessionResponse(ctx context.Context, room string, records []sessionRecord) map[string]any {
	out := map[string]any{"room": room, "records": records}
	if detail, err := s.memory.GetConversation(ctx, room); err == nil && detail != nil {
		if id := cmp.Or(detail.ID, room); id != "" {
			out["conversation_id"] = id
		}
		if detail.AgentDefinitionID != "" {
			out["agent_definition_id"] = detail.AgentDefinitionID
		}
		if detail.Title != "" {
			out["title"] = detail.Title
		}
	}
	if approvals, err := s.memory.ListToolApprovals(ctx); err == nil {
		var pending []PendingApprovalItem
		for _, a := range approvals {
			if a.Decision != "pending" || a.ConversationID != room {
				continue
			}
			pending = append(pending, PendingApprovalItem{
				QuestionID: a.QuestionID,
				Tool:       a.ToolName,
				Input:      a.ArgsSummary,
			})
		}
		if len(pending) > 0 {
			out["pending_approvals"] = pending
		}
	}
	return out
}

// sessionRecord mirrors the iOS SessionRecord model.
type sessionRecord struct {
	Kind    string           `json:"kind"`
	Role    *string          `json:"role"`
	Text    *string          `json:"text"`
	Calls   []toolCallRecord `json:"calls"`
	Outputs []string         `json:"outputs"`
	IsError *bool            `json:"is_error"`
	// Citations are an assistant turn's grounded references ({kind, id, type,
	// label, url, key}), passed through from the timeline item so the iOS
	// chat can draw the same Sources footer the web chat does. Omitted when
	// the turn cited nothing.
	Citations json.RawMessage `json:"citations,omitempty"`
}

// toolCallRecord is one element of a tools_executed record's calls array.
type toolCallRecord struct {
	Name    string  `json:"name"`
	Args    *string `json:"args"`
	Result  *string `json:"result"`
	IsError bool    `json:"is_error"`
}

func messageRecord(it TimelineItem) sessionRecord {
	role := it.Role
	if role == "" {
		role = "assistant"
	}
	text := ""
	if it.Content != nil {
		text = it.Content.Text
		if text == "" && len(it.Content.FunctionCalls) > 0 {
			var names []string
			for _, fc := range it.Content.FunctionCalls {
				names = append(names, fc.Name)
			}
			text = "(calls: " + strings.Join(names, ", ") + ")"
		}
	}
	rec := sessionRecord{Kind: "turn", Role: &role, Text: &text}
	// The assistant side is any role but "user" (history records the agent's
	// name as the role), matching how the iOS SessionRecord reads it.
	if role != "user" && len(decodeCitations(it.Citations)) > 0 {
		rec.Citations = it.Citations
	}
	return rec
}

func toolRecord(it TimelineItem) sessionRecord {
	args := compactJSON(it.ToolInput)
	result := compactJSON(it.ToolOutput)
	isErr := toolError(it.ToolStatus, string(it.ToolOutput)) != ""
	rec := sessionRecord{
		Kind:    "tools_executed",
		Calls:   []toolCallRecord{{Name: it.ToolName, Args: args, Result: result, IsError: isErr}},
		IsError: &isErr,
	}
	if result != nil {
		rec.Outputs = []string{*result}
	}
	return rec
}

// compactJSON renders raw JSON as a compact string, or nil when null/empty.
func compactJSON(raw json.RawMessage) *string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil
	}
	s := buf.String()
	return &s
}

// sessionPreview picks the first user message text (falling back to any first
// message text), truncated to 160 runes with a "…" suffix.
func sessionPreview(items []TimelineItem) string {
	var first string
	for _, it := range items {
		if it.Kind != "message" || it.Content == nil {
			continue
		}
		if first == "" {
			first = it.Content.Text
		}
		if it.Role == "user" {
			return truncateRunes(it.Content.Text, 160)
		}
	}
	return truncateRunes(first, 160)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

func convTime(s *string) time.Time {
	if s == nil || *s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, *s)
	if err != nil {
		return time.Time{}
	}
	return t
}
