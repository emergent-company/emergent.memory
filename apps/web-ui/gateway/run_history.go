package main

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
)

// --- run transcript as chat timeline ---
//
// Scheduled-agent runs live in agent_runs, not conversations: there is no
// /api/chat history for them. runTimeline synthesizes a run's stored
// transcript (messages + tool calls + agent questions) into the same item
// shape the chat workspace renders conversation history with, so a scheduled
// run can be opened / continued as a normal chat session.

// runMessageItem is one synthesized chat timeline message item for a run
// message. Only the extracted text is carried (function_call/response noise is
// dropped — tool calls render as their own chips below); role + created_at +
// step_number mirror memory's /api/chat history items so the shared client
// renderer and sortTimeline handle them identically.
type runMessageItem struct {
	Kind       string         `json:"kind"`
	RunID      string         `json:"run_id,omitempty"`
	StepNumber int            `json:"step_number"`
	CreatedAt  string         `json:"created_at,omitempty"`
	Role       string         `json:"role"`
	Content    map[string]any `json:"content"`
	// Citations mirror the conversation-history item shape so the shared client
	// renderer surfaces the Sources block for a scheduled run too.
	Citations json.RawMessage `json:"citations,omitempty"`
}

// runToolItem is one synthesized chat timeline tool_call item: a run tool
// invocation (rendered as a chip), or an ask_user invocation carrying the
// agent's question so the client renders the interactive question card.
type runToolItem struct {
	Kind       string         `json:"kind"`
	ID         string         `json:"id,omitempty"`
	RunID      string         `json:"run_id,omitempty"`
	StepNumber int            `json:"step_number"`
	CreatedAt  string         `json:"created_at,omitempty"`
	ToolName   string         `json:"tool_name"`
	ToolStatus string         `json:"tool_status,omitempty"`
	DurationMs *int           `json:"duration_ms,omitempty"`
	ToolInput  map[string]any `json:"tool_input,omitempty"`
	ToolOutput map[string]any `json:"tool_output,omitempty"`
}

// runEndItem is a synthetic terminal lifecycle item appended to a failed run's
// transcript so the failure reason reaches the chat transcript, the session
// detail page and the chat renderer's failed-run banner. Completed, cancelled
// and skipped runs emit no synthetic lifecycle item.
type runEndItem struct {
	Kind         string `json:"kind"`
	RunID        string `json:"run_id,omitempty"`
	StepNumber   int    `json:"step_number"`
	CreatedAt    string `json:"created_at,omitempty"`
	CompletedAt  string `json:"completed_at,omitempty"`
	RunStatus    string `json:"run_status"`
	ErrorMessage string `json:"error_message,omitempty"`
}

// runTimelineItems synthesizes the run's transcript as timeline items in
// chronological order. answered keeps a question's stored response so the
// builder can annotate ask_user items directly (per-run, precise).
//
//   - messages with extractable text become "message" items (role + content),
//   - non-ask_user tool calls become "tool_call" chips,
//   - ask_user tool calls with a question id become "tool_call" items whose
//     tool_input carries the question (the chat renderer shows the card) and
//     whose tool_output.question_id lets the client answer it,
//   - agent questions with no matching ask_user tool call are appended as
//     synthetic ask_user items so a paused run never loses its prompt,
//   - answered ask_user items are annotated with tool_output.response so the
//     card renders in its static "Answered" state,
//   - a failed run gets a synthetic terminal run_end item carrying the redacted
//     failure reason, so the transcript surfaces why the run failed.
func runTimelineItems(full *AgentRunFull, questions []AgentQuestionItem) []json.RawMessage {
	if full == nil {
		return nil
	}
	run := full.Run
	runID := ""
	fallbackCreated := ""
	if run != nil {
		runID = run.ID
		fallbackCreated = run.StartedAt
	}
	answered := make(map[string]string, len(questions))
	byID := make(map[string]AgentQuestionItem, len(questions))
	for _, q := range questions {
		byID[q.ID] = q
		if q.Response != nil && *q.Response != "" {
			answered[q.ID] = *q.Response
		}
	}

	entries := make([]timelineEntry, 0, len(full.Messages)+len(full.ToolCalls)+len(questions))
	covered := make(map[string]bool, len(questions)) // question ids with an ask_user item

	// 1. ask_user tool calls first-class, other tool calls as chips.
	for _, tc := range full.ToolCalls {
		if tc == nil {
			continue
		}
		out := tc.Output
		if tc.ToolName == "ask_user" {
			qid, _ := out["question_id"].(string)
			if qid == "" {
				if !toolFinished(tc.Status) {
					// Still pending (or the recorder dropped the id): the
					// stored agent-question row below is the source of truth
					// for the prompt — a half-started ask_user chip would just
					// spin forever.
					continue
				}
				// ask_user finished without a resumable prompt (e.g. a
				// validation error on bad options): surface it as a plain chip
				// so the failure is visible.
				entries = append(entries, timelineEntry{
					created: keyTime(tc.CreatedAt, fallbackCreated),
					step:    tc.StepNumber,
					idx:     len(entries),
					raw:     mustJSON(runToolItem{Kind: "tool_call", ID: tc.ID, RunID: runID, StepNumber: tc.StepNumber, CreatedAt: orZero(tc.CreatedAt, fallbackCreated), ToolName: tc.ToolName, ToolStatus: toolStatus(tc.Status), DurationMs: tc.DurationMs, ToolInput: tc.Input, ToolOutput: out}),
				})
				continue
			}
			covered[qid] = true
			out = cloneMap(out)
			if ans, ok := answered[qid]; ok {
				out["response"] = ans
			}
			in := tc.Input
			if questionText(in) == "" {
				// The recorded tool args lack the question (or are nil) — fall
				// back to the stored agent-question row so the card still has
				// something to ask.
				if q, ok := byID[qid]; ok {
					in = questionToolInput(q)
				}
			}
			entries = append(entries, timelineEntry{
				created: keyTime(tc.CreatedAt, fallbackCreated),
				step:    tc.StepNumber,
				idx:     len(entries),
				raw:     mustJSON(runToolItem{Kind: "tool_call", ID: tc.ID, RunID: runID, StepNumber: tc.StepNumber, CreatedAt: orZero(tc.CreatedAt, fallbackCreated), ToolName: "ask_user", ToolStatus: "completed", DurationMs: tc.DurationMs, ToolInput: in, ToolOutput: out}),
			})
			continue
		}
		entries = append(entries, timelineEntry{
			created: keyTime(tc.CreatedAt, fallbackCreated),
			step:    tc.StepNumber,
			idx:     len(entries),
			raw:     mustJSON(runToolItem{Kind: "tool_call", ID: tc.ID, RunID: runID, StepNumber: tc.StepNumber, CreatedAt: orZero(tc.CreatedAt, fallbackCreated), ToolName: tc.ToolName, ToolStatus: toolStatus(tc.Status), DurationMs: tc.DurationMs, ToolInput: tc.Input, ToolOutput: out}),
		})
	}

	// 2. messages with extractable text (assistant thinking/tool calls inside
	// content are already represented by their tool-call chips above).
	for _, m := range full.Messages {
		if m == nil {
			continue
		}
		text := runMessageText(m.Content)
		if text == "" || m.Role == "tool" {
			continue
		}
		content := map[string]any{"text": text}
		// Carry the model's chain-of-thought through so renderHistoryHTML uses
		// it instead of the legacy first-line heuristic, which would otherwise
		// split a clean multi-paragraph reply (issue #1263).
		if r, ok := m.Content["reasoning"].(string); ok && strings.TrimSpace(r) != "" {
			content["reasoning"] = r
		}
		// Carry the producer's stage provenance so the transcript can label the
		// message ("EntityExtractor · prompt") without the label living inside
		// the text as markdown — which plain-text surfaces rendered literally and
		// which the CoT heuristic mistook for reasoning.
		for _, key := range []string{"stage", "stage_kind"} {
			if v, ok := m.Content[key].(string); ok && v != "" {
				content[key] = v
			}
		}
		// Older extraction transcripts embedded the label in the text. Lift it
		// into the same structured fields so those rows render (and stop being
		// mistaken for chain-of-thought) without re-running the extraction — the
		// cut text cannot be recovered, but the label can stop being literal.
		if _, hasStage := content["stage"]; !hasStage {
			if stage, kind, rest, ok := legacyStageLabel(text); ok {
				content["text"] = rest
				content["stage"] = stage
				content["stage_kind"] = kind
			} else if legacyRunHeaderText(text) {
				// The run's opening line was recorded as a plain user message
				// before provenance existed. It is the run's header, not
				// something the operator typed, so give it the header
				// provenance the recorder writes today.
				content["stage"] = runAgentName(full.Run)
				content["stage_kind"] = "header"
			}
		}
		entries = append(entries, timelineEntry{
			created: keyTime(m.CreatedAt, fallbackCreated),
			step:    m.StepNumber,
			idx:     len(entries),
			raw:     mustJSON(runMessageItem{Kind: "message", RunID: runID, StepNumber: m.StepNumber, CreatedAt: orZero(m.CreatedAt, fallbackCreated), Role: m.Role, Content: content, Citations: messageCitations(m)}),
		})
	}

	// 3. questions with no matching ask_user tool call: append as ask_user
	// items at the end of the recorded activity (a paused run has no newer
	// events, so the tail is the right position).
	lastStep := 0
	latest := timeKey(fallbackCreated)
	for _, e := range entries {
		if e.step > lastStep {
			lastStep = e.step
		}
		if e.created > latest {
			latest = e.created
		}
	}
	for _, q := range questions {
		if covered[q.ID] {
			continue
		}
		out := map[string]any{"question_id": q.ID}
		if ans, ok := answered[q.ID]; ok {
			out["response"] = ans
		}
		lastStep++
		entries = append(entries, timelineEntry{
			created: latest,
			step:    lastStep,
			idx:     len(entries),
			raw:     mustJSON(runToolItem{Kind: "tool_call", RunID: runID, StepNumber: lastStep, CreatedAt: string(latest), ToolName: "ask_user", ToolStatus: "completed", ToolInput: questionToolInput(q), ToolOutput: out}),
		})
		covered[q.ID] = true
	}

	// 4. chronological order (created_at, then step_number, preserving append
	// order on exact ties so tool call and its result message stay adjacent).
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].created != entries[j].created {
			return entries[i].created < entries[j].created
		}
		if entries[i].step != entries[j].step {
			return entries[i].step < entries[j].step
		}
		return entries[i].idx < entries[j].idx
	})
	items := make([]json.RawMessage, 0, len(entries))
	for _, e := range entries {
		items = append(items, e.raw)
	}

	// 5. a failed run gets a synthetic terminal run_end appended last so the
	// failure renders in the transcript (the synthesized run timeline otherwise
	// carries no lifecycle items). Completed, cancelled and skipped runs stay
	// byte-identical — no run_end is synthesized for them.
	if run != nil && runStatusFailed(run.Status) {
		completedAt := ""
		endCreated := latest
		if run.CompletedAt != nil && strings.TrimSpace(*run.CompletedAt) != "" {
			completedAt = strings.TrimSpace(*run.CompletedAt)
			endCreated = timeKey(completedAt)
		}
		if endCreated == "" {
			endCreated = timeKey(fallbackCreated)
		}
		lastStep++
		items = append(items, mustJSON(runEndItem{
			Kind:         "run_end",
			RunID:        runID,
			StepNumber:   lastStep,
			CreatedAt:    string(endCreated),
			CompletedAt:  completedAt,
			RunStatus:    "failed",
			ErrorMessage: runFailureText(run.Status, run.ErrorMessage, run.FailureClass, run.Summary),
		}))
	}
	return items
}

// runTimeline builds the chat-shaped history for one run id: its stored full
// transcript plus its agent questions. A questions fetch failure is
// best-effort (the transcript still renders; only the Continue affordance for
// an ask_user without a recorded tool call would be missing).
func (s *Server) runTimeline(ctx context.Context, runID string) (*ConversationHistory, error) {
	hist, _, err := s.runTimelineWithRun(ctx, runID)
	return hist, err
}

// runTimelineWithRun builds the run timeline AND returns the run's own DTO.
// runTimelineItems emits message/tool_call items plus a synthetic run_end on
// failure, never run_start; the timeline alone therefore carries no live run
// status, so the run-scoped events poller needs the DTO to fingerprint the
// run's live status (a status-only transition must still broadcast). One
// GetRunFull + GetRunQuestions is shared by both callers.
func (s *Server) runTimelineWithRun(ctx context.Context, runID string) (*ConversationHistory, *ScheduledAgentRun, error) {
	full, err := s.memory.GetRunFull(ctx, runID)
	if err != nil {
		return nil, nil, err
	}
	questions, err := s.memory.GetRunQuestions(ctx, runID)
	if err != nil {
		questions = nil
	}
	hist := &ConversationHistory{ConversationID: runID, Items: runTimelineItems(full, questions)}
	var run *ScheduledAgentRun
	if full != nil {
		run = full.Run
	}
	if run != nil {
		// The run's own agent — not the chat page's selected agent — is who the
		// transcript belongs to. The chat workspace has no other source for it:
		// without this, an opened extraction run is headed and attributed to
		// whichever chat agent happens to be selected.
		hist.AgentID = run.AgentID
		hist.AgentName = run.AgentName
		hist.CreatedAt = run.StartedAt
	}
	return hist, run, nil
}

// --- helpers ---

// timelineEntry is one candidate run timeline item with its sort keys.
type timelineEntry struct {
	created timeKey
	step    int
	idx     int
	raw     json.RawMessage
}

// timeKey is a sortable timestamp: RFC3339 or a comparable fallback.
type timeKey string

// keyTime resolves a sortable timestamp, falling back to the run's start time
// when an item carries none.
func keyTime(t, fallback string) timeKey {
	if t == "" {
		t = fallback
	}
	return timeKey(t)
}

func orZero(t, fallback string) string {
	if t == "" {
		return fallback
	}
	return t
}

// toolStatus normalizes a recorded tool status to the chat chip vocabulary
// ("completed"/"running"/"error"); an empty status means the call finished.
func toolStatus(status string) string {
	if status == "" {
		return "completed"
	}
	return status
}

// toolFinished reports whether an ask_user invocation has stopped running
// (empty / in-flight statuses are treated as unfinished: a paused question's
// prompt lives in the agent-question row, not in a spinning chip).
func toolFinished(status string) bool {
	return toolTerminal(status)
}

// questionText returns the ask text of a tool-input map, or "".
func questionText(in map[string]any) string {
	if in == nil {
		return ""
	}
	q, _ := in["question"].(string)
	return q
}

// questionToolInput maps a stored agent question onto the ask_user tool args
// shape the chat question card renders (snake_case keys). The interaction
// type comes from the question row (buttons / select / multi_select / text)
// when set; otherwise it defaults to buttons when options exist and free text
// when not.
func questionToolInput(q AgentQuestionItem) map[string]any {
	in := map[string]any{"question": q.Question}
	interactionType := "text"
	if len(q.Options) > 0 {
		opts := make([]any, 0, len(q.Options))
		for _, o := range q.Options {
			opt := map[string]any{"label": o.Label, "value": o.Value}
			if o.Description != "" {
				opt["description"] = o.Description
			}
			opts = append(opts, opt)
		}
		in["options"] = opts
		interactionType = "buttons"
	} else if q.Placeholder != "" {
		in["placeholder"] = q.Placeholder
	}
	if q.InteractionType != "" {
		interactionType = q.InteractionType
	}
	in["interaction_type"] = interactionType
	if len(q.Proposal) > 0 {
		in["proposal"] = q.Proposal
	}
	return in
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// messageCitations returns a run message's citations as raw JSON, whether the
// server attaches them on the message DTO or nests them in its content; nil
// when neither is present (so the item omits the field entirely).
func messageCitations(m *AgentRunMessage) json.RawMessage {
	if m == nil {
		return nil
	}
	if len(m.Citations) > 0 {
		return m.Citations
	}
	if v, ok := m.Content["citations"]; ok && v != nil {
		if b, err := json.Marshal(v); err == nil {
			return b
		}
	}
	return nil
}
