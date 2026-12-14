// Package adk provides Google ADK-Go integration for agent workflows.
package adk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// VendorCompat describes a vendor's protocol-level request/response quirks.
// The zero value preserves the legacy model-name-heuristic behavior: output cap
// via max_tokens, tool_choice allowed, and a thinking toggle derived from the
// model name (deepseek → top-level "thinking", otherwise chat_template_kwargs).
type VendorCompat struct {
	// MaxTokensField is the output-cap field name: "max_tokens" or
	// "max_completion_tokens". Empty means the legacy default ("max_tokens").
	MaxTokensField string
	// NoToolChoice, when true, never sends the tool_choice field.
	NoToolChoice bool
	// ThinkingStyle names the vendor's thinking/CoT toggle mechanism:
	// "", "thinking", "thinking_type", "chat_template_kwargs", or "none".
	// Empty resolves to the legacy heuristic (deepseek name → "thinking",
	// otherwise "chat_template_kwargs").
	ThinkingStyle string
}

// openaiCompatibleModel implements model.LLM using the OpenAI Chat Completions wire protocol.
// It supports any OpenAI-compatible endpoint (Ollama, llama.cpp, vLLM, LM Studio, etc.)
// including full function/tool calling.
type openaiCompatibleModel struct {
	baseURL   string
	apiKey    string
	modelName string
	auth      AuthStyle
	client    *http.Client
	// extra carries vendor-specific config keyed by field name (e.g. Azure
	// "api_version"), applied to the request URL.
	extra map[string]string
	// extraHeaders are additional request headers derived from vendor extra
	// fields (e.g. a secondary secret header).
	extraHeaders map[string]string
	// compat carries vendor-compat-driven request shaping (output-cap field,
	// tool_choice support, thinking toggle). The zero value reproduces the
	// legacy model-name heuristic behavior.
	compat VendorCompat
	// enableThinking overrides the per-request thinking default when non-nil.
	// nil  → keep existing per-request logic (disable when tools present)
	// true → always request thinking tokens
	// false → always suppress thinking tokens
	enableThinking *bool
	// reasoningEffort is a graded thinking level (minimal/low/medium/high/max).
	// When set it is sent as reasoning_effort and implies thinking is enabled
	// unless EnableThinking is explicitly false.
	reasoningEffort string
}

// ThinkingConfigurator is implemented by models that support an explicit
// thinking/chain-of-thought toggle (e.g. Qwen3 via OpenAI-compatible endpoint).
type ThinkingConfigurator interface {
	SetEnableThinking(v *bool)
}

// NewOpenAICompatibleModel creates a new openaiCompatibleModel using bearer auth.
// baseURL is the base URL of the OpenAI-compatible API (e.g. "http://localhost:11434/v1").
// apiKey is optional — pass empty string for keyless local servers.
// modelName is the model to request (e.g. "llama3", "kvasir", "mistral").
func NewOpenAICompatibleModel(baseURL, apiKey, modelName string) model.LLM {
	return NewOpenAICompatibleModelWithAuth(baseURL, apiKey, modelName, AuthBearer, nil, nil)
}

// NewOpenAICompatibleModelWithAuth creates a new openaiCompatibleModel with an
// explicit auth style (e.g. AuthAPIKeyHeader for Azure OpenAI). extra and
// extraHeaders carry vendor-specific request config (e.g. Azure api_version as a
// query param, LKEAP secret_key as a header); both may be nil. The vendor-compat
// shaping is left at its zero value, preserving the legacy heuristic behavior.
func NewOpenAICompatibleModelWithAuth(baseURL, apiKey, modelName string, auth AuthStyle, extra, extraHeaders map[string]string) model.LLM {
	return NewOpenAICompatibleModelWithCompat(baseURL, apiKey, modelName, auth, VendorCompat{}, extra, extraHeaders)
}

// NewOpenAICompatibleModelWithCompat creates a new openaiCompatibleModel with an
// explicit auth style, vendor-compat shaping, and vendor-specific extra request
// config (extra query/header fields). Passing a zero VendorCompat reproduces the
// legacy heuristic behavior for existing callers.
func NewOpenAICompatibleModelWithCompat(baseURL, apiKey, modelName string, auth AuthStyle, compat VendorCompat, extra, extraHeaders map[string]string) model.LLM {
	return &openaiCompatibleModel{
		baseURL:      strings.TrimSuffix(baseURL, "/"),
		apiKey:       apiKey,
		modelName:    modelName,
		auth:         auth,
		compat:       compat,
		extra:        extra,
		extraHeaders: extraHeaders,
		client:       &http.Client{Timeout: 900 * time.Second},
	}
}

// SetEnableThinking implements ThinkingConfigurator. Pass nil to restore
// the default per-request logic (disable thinking when tools are present).
func (m *openaiCompatibleModel) SetEnableThinking(v *bool) {
	m.enableThinking = v
}

// ThinkingEnabled implements ThinkingState: nil means no explicit preference,
// so a caller that wants a JSON answer may still opt out of reasoning. It
// mirrors applyThinkingToggle's precedence exactly, since that is what the
// request will do: an explicit toggle wins, and a graded reasoning effort means
// thinking is wanted (sending `thinking: disabled` beside it would contradict
// it), so it is reported as an explicit choice too.
func (m *openaiCompatibleModel) ThinkingEnabled() *bool {
	if m.enableThinking != nil {
		return m.enableThinking
	}
	if m.reasoningEffort != "" {
		on := true
		return &on
	}
	return nil
}

// SetReasoningEffort implements ReasoningEffortConfigurator. Pass "" to omit
// the field and fall back to the thinking default.
func (m *openaiCompatibleModel) SetReasoningEffort(effort string) {
	m.reasoningEffort = effort
}

// Name returns the model name.
func (m *openaiCompatibleModel) Name() string {
	return m.modelName
}

// --- OpenAI wire types ---

type openaiMessage struct {
	Role             string           `json:"role"`
	Content          string           `json:"content,omitempty"`
	ReasoningContent *string          `json:"reasoning_content,omitempty"`
	ToolCallID       string           `json:"tool_call_id,omitempty"`
	ToolCalls        []openaiToolCall `json:"tool_calls,omitempty"`
	Name             string           `json:"name,omitempty"`
}

type openaiToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"` // "function"
	Function openaiToolCallFunc `json:"function"`
}

type openaiToolCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // JSON string
}

type openaiTool struct {
	Type     string             `json:"type"` // "function"
	Function openaiToolFunction `json:"function"`
}

type openaiToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
}

type openaiRequest struct {
	Model      string          `json:"model"`
	Messages   []openaiMessage `json:"messages"`
	Tools      []openaiTool    `json:"tools,omitempty"`
	ToolChoice string          `json:"tool_choice,omitempty"`
	MaxTokens  int32           `json:"max_tokens,omitempty"`
	// MaxCompletionTokens is the output-cap field used by OpenAI reasoning
	// models and other vendors (e.g. Volcengine Ark) that reject max_tokens.
	MaxCompletionTokens int32           `json:"max_completion_tokens,omitempty"`
	ResponseFormat      *responseFormat `json:"response_format,omitempty"`
	// ChatTemplateKwargs passes model-specific template arguments.
	// For Qwen3/vLLM, {"enable_thinking": false} suppresses chain-of-thought
	// reasoning tokens. This is the correct way to disable thinking on vLLM —
	// the top-level enable_thinking field does not work correctly (it empties
	// the response content field).
	ChatTemplateKwargs map[string]any `json:"chat_template_kwargs,omitempty"`
	// Thinking is DeepSeek's thinking-mode toggle ({"type":"enabled"|"disabled"}).
	// DeepSeek ignores chat_template_kwargs (a vLLM/Qwen3 mechanism), so DeepSeek
	// models must use this top-level field instead to disable thinking.
	Thinking any `json:"thinking,omitempty"`
	// ReasoningEffort is the graded thinking level (minimal/low/medium/high/max)
	// understood by OpenAI-compatible reasoning models and LiteLLM relays.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	// Stream requests a streamed Chat Completions response (SSE), where text,
	// reasoning and tool-call deltas arrive incrementally and the final chunk
	// carries finish_reason + usage. Only set when the caller asks to stream.
	Stream bool `json:"stream"`
	// StreamOptions configures the stream; IncludeUsage asks the provider to
	// report token usage on the final chunk, so a streamed turn is not free.
	StreamOptions *openaiStreamOptions `json:"stream_options,omitempty"`
}

// openaiStreamOptions configures a streamed Chat Completions request.
type openaiStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type responseFormat struct {
	Type string `json:"type"`
}

type openaiResponse struct {
	Choices []struct {
		Message struct {
			Content          string           `json:"content"`
			ReasoningContent string           `json:"reasoning_content,omitempty"`
			ToolCalls        []openaiToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openaiUsage `json:"usage,omitempty"`
}

// openaiUsage is the token-usage block both blocking and streamed responses
// report.
type openaiUsage struct {
	PromptTokens        int32 `json:"prompt_tokens"`
	CompletionTokens    int32 `json:"completion_tokens"`
	TotalTokens         int32 `json:"total_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int32 `json:"cached_tokens"`
	} `json:"prompt_tokens_details,omitempty"`
}

// openaiStreamChunk is one SSE `data:` payload of a streamed Chat Completions
// response. Text, reasoning and tool-call deltas arrive incrementally across
// chunks; the final chunk carries finish_reason and (with
// stream_options.include_usage) the usage block.
type openaiStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content          string                      `json:"content"`
			ReasoningContent string                      `json:"reasoning_content,omitempty"`
			ToolCalls        []openaiStreamToolCallDelta `json:"tool_calls,omitempty"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openaiUsage `json:"usage,omitempty"`
}

// openaiStreamToolCallDelta is one tool-call fragment of a streamed chunk. The
// id and name arrive on the first fragment for a given index; the JSON
// arguments string is then appended across subsequent fragments.
type openaiStreamToolCallDelta struct {
	Index    int64  `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	} `json:"function,omitempty"`
}

// openaiStreamToolCallAccum aggregates the fragments of one streamed tool call.
type openaiStreamToolCallAccum struct {
	id        string
	name      string
	arguments strings.Builder
}

// --- Role mapping ---

// openAIFinishReason maps an OpenAI finish_reason to the genai vocabulary so
// callers can distinguish a completed response from one cut off at the output
// limit.
func openAIFinishReason(reason string) genai.FinishReason {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "length", "max_tokens":
		return genai.FinishReasonMaxTokens
	case "stop":
		return genai.FinishReasonStop
	case "content_filter", "safety":
		return genai.FinishReasonSafety
	case "":
		return genai.FinishReasonUnspecified
	default:
		return genai.FinishReasonOther
	}
}

// usageMetadata converts an OpenAI usage block to the genai metadata shape the
// ADK response carries. A nil usage block (a provider that omits it) yields nil.
func usageMetadata(u *openaiUsage) *genai.GenerateContentResponseUsageMetadata {
	if u == nil {
		return nil
	}
	meta := &genai.GenerateContentResponseUsageMetadata{
		PromptTokenCount:     u.PromptTokens,
		CandidatesTokenCount: u.CompletionTokens,
		TotalTokenCount:      u.TotalTokens,
	}
	if d := u.PromptTokensDetails; d != nil {
		meta.CachedContentTokenCount = d.CachedTokens
	}
	return meta
}

func mapRole(role string) string {
	switch role {
	case "model":
		return "assistant"
	case "system":
		return "system"
	default:
		return "user"
	}
}

// --- Tool schema conversion ---

// coordinationTools are internal housekeeping tools that should not count as
// "substantive" tool calls when deciding whether to force tool_choice=required.
var coordinationTools = map[string]bool{
	"list_available_agents": true,
}

// isReasonerModel returns true for models that do not support the tool_choice
// field — typically chain-of-thought / reasoning models. These models still
// support function calling but reject an explicit tool_choice constraint.
func isReasonerModel(name string) bool {
	lower := strings.ToLower(name)
	reasonerKeywords := []string{"reasoner", "deepseek-v4-", "deepseek-r1", "kvasir"}
	for _, kw := range reasonerKeywords {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// isDeepSeekModel returns true for DeepSeek models. DeepSeek toggles thinking via
// a top-level `thinking` field (and silently ignores chat_template_kwargs), and
// requires reasoning_content to be echoed back on every assistant turn while
// thinking mode is on — so these models need dedicated disable and echo paths.
func isDeepSeekModel(name string) bool {
	return strings.Contains(strings.ToLower(name), "deepseek")
}

// hasSubstantiveToolCall returns true when the conversation history contains a
// FunctionCall to a non-coordination tool (e.g. spawn_agents, entity-create).
// Used to decide tool_choice: "required" until the model calls a real tool,
// then "auto" so it can produce a final text response.
func hasSubstantiveToolCall(contents []*genai.Content) bool {
	for _, c := range contents {
		for _, p := range c.Parts {
			if p != nil && p.FunctionCall != nil && !coordinationTools[p.FunctionCall.Name] {
				return true
			}
		}
	}
	return false
}

// buildOpenAITools converts genai.Tool declarations to OpenAI tool format.
func buildOpenAITools(tools []*genai.Tool) []openaiTool {
	var result []openaiTool
	for _, t := range tools {
		for _, fd := range t.FunctionDeclarations {
			ot := openaiTool{
				Type: "function",
				Function: openaiToolFunction{
					Name:        fd.Name,
					Description: fd.Description,
				},
			}
			// Prefer ParametersJsonSchema (raw JSON schema) over Parameters (*Schema).
			if fd.ParametersJsonSchema != nil {
				ot.Function.Parameters = fd.ParametersJsonSchema
			} else if fd.Parameters != nil {
				ot.Function.Parameters = fd.Parameters
			} else {
				// OpenAI requires parameters to be an object schema even if empty.
				ot.Function.Parameters = map[string]any{
					"type":       "object",
					"properties": map[string]any{},
				}
			}
			result = append(result, ot)
		}
	}
	return result
}

// --- Message history conversion ---

// buildMessages converts ADK content history to OpenAI messages, including
// tool call / tool response turns.
//
// After building the message list, it validates the conversation structure:
// every tool_call_id in an assistant message's tool_calls must have a
// matching tool response. Orphaned calls get synthetic responses patched
// in to prevent DeepSeek's strict API from rejecting the request.
func buildMessages(contents []*genai.Content, deepseek bool) []openaiMessage {
	var messages []openaiMessage
	for _, content := range contents {
		role := mapRole(content.Role)

		// Collect text parts and function calls/responses separately.
		var textParts []string
		var reasoningParts []string
		var funcCalls []openaiToolCall
		var funcResponses []struct {
			id   string
			name string
			data map[string]any
		}

		for _, part := range content.Parts {
			if part == nil {
				continue
			}
			// Route thought/reasoning parts to reasoning_content for roundtrip.
			// DeepSeek's API requires reasoning_content to be echoed back
			// on subsequent turns when the model uses thinking mode.
			if part.Thought && part.Text != "" {
				reasoningParts = append(reasoningParts, part.Text)
			} else if part.Text != "" {
				textParts = append(textParts, part.Text)
			}
			if part.FunctionCall != nil {
				fc := part.FunctionCall
				argsJSON, _ := json.Marshal(fc.Args)
				id := fc.ID
				if id == "" {
					id = "call_" + fc.Name
				}
				funcCalls = append(funcCalls, openaiToolCall{
					ID:   id,
					Type: "function",
					Function: openaiToolCallFunc{
						Name:      fc.Name,
						Arguments: string(argsJSON),
					},
				})
			}
			if part.FunctionResponse != nil {
				fr := part.FunctionResponse
				id := fr.ID
				if id == "" {
					id = "call_" + fr.Name
				}
				funcResponses = append(funcResponses, struct {
					id   string
					name string
					data map[string]any
				}{id, fr.Name, fr.Response})
			}
		}

		// Emit assistant message with tool_calls when present.
		// Note: we intentionally omit any pre-tool text content (reasoning narrative)
		// from the history message. Including it inflates context on every
		// subsequent turn and can cause context-size errors on long sessions.
		// The tool results themselves convey what was done; the narrative adds
		// no value for continuation.
		// However, reasoning_content MUST be echoed back for DeepSeek on every
		// assistant turn — including tool-call sub-turns — or the API returns a
		// 400 "reasoning_content must be passed back" error on the next turn.
		// DeepSeek treats a missing field as missing reasoning, so we always set
		// it (even empty) on assistant messages, matching opencode's approach.
		if role == "assistant" && len(funcCalls) > 0 {
			msg := openaiMessage{
				Role:      "assistant",
				ToolCalls: funcCalls,
			}
			if deepseek {
				rc := strings.Join(reasoningParts, "\n")
				msg.ReasoningContent = &rc
			}
			messages = append(messages, msg)
			continue
		}

		// Emit tool result messages (one per function response).
		if len(funcResponses) > 0 {
			for _, fr := range funcResponses {
				resultJSON, _ := json.Marshal(fr.data)
				messages = append(messages, openaiMessage{
					Role:       "tool",
					ToolCallID: fr.id,
					Name:       fr.name,
					Content:    string(resultJSON),
				})
			}
			continue
		}

		// Plain text message.
		// Per Qwen3 best practices, thinking/reasoning content must NOT be
		// included in multi-turn history — only the final output text is sent
		// back. This prevents reasoning blobs from ballooning context on every
		// subsequent turn.
		if len(textParts) > 0 || len(reasoningParts) > 0 {
			msg := openaiMessage{
				Role: role,
			}
			if len(textParts) > 0 {
				msg.Content = strings.Join(textParts, "\n")
			}
			// Echo reasoning_content back in assistant history turns.
			// DeepSeek requires the reasoning_content it produced to be passed back
			// verbatim on subsequent turns, and treats a missing field as missing
			// reasoning — so we always set it (even empty) on DeepSeek assistant
			// messages. Qwen3/vLLM does not want this field at all.
			if deepseek && role == "assistant" {
				rc := strings.Join(reasoningParts, "\n")
				msg.ReasoningContent = &rc
			}
			messages = append(messages, msg)
		}
	}
	// Validate conversation structure: every tool_call ID must have a matching
	// tool response. Some providers (DeepSeek) enforce this strictly and reject
	// conversations with orphaned tool_calls. Inject synthetic tool responses
	// for any missing call IDs to keep the conversation valid.
	messages = ensureToolCallResponsePairs(messages)
	return messages
}

// ensureToolCallResponsePairs validates that every assistant tool_call has a
// corresponding tool response. This is required by providers like DeepSeek that
// enforce strict conversation ordering. Orphaned tool_calls can occur when ADK
// session history is reconstructed from persisted events and a tool's response
// was not properly serialized. For each orphaned tool_call ID, a synthetic tool
// response is injected with a neutral "tool response not available" message.
func ensureToolCallResponsePairs(messages []openaiMessage) []openaiMessage {
	// Pass 1: collect tool_call IDs (with their call data and assistant message
	// index) in encounter order, and collect all tool response IDs.
	type toolCallEntry struct {
		call         openaiToolCall
		assistantIdx int
	}
	// Use a slice to preserve discovery order and a map for O(1) lookup.
	var toolCallOrder []string // ordered IDs as discovered
	toolCallIndex := make(map[string]toolCallEntry)
	toolResponseIDs := make(map[string]bool)

	for i, msg := range messages {
		if msg.Role == "assistant" {
			for _, tc := range msg.ToolCalls {
				if _, seen := toolCallIndex[tc.ID]; !seen {
					toolCallOrder = append(toolCallOrder, tc.ID)
				}
				toolCallIndex[tc.ID] = toolCallEntry{call: tc, assistantIdx: i}
			}
		}
		if msg.Role == "tool" && msg.ToolCallID != "" {
			toolResponseIDs[msg.ToolCallID] = true
		}
	}

	if len(toolCallIndex) == 0 {
		return messages
	}

	// Pass 2: identify orphaned IDs in discovery order (deterministic).
	// Group synthetic responses by assistant message index.
	type orphanGroup struct {
		responses []openaiMessage
	}
	orphanGroups := make(map[int]*orphanGroup)
	hasOrphans := false
	for _, id := range toolCallOrder {
		if toolResponseIDs[id] {
			continue
		}
		hasOrphans = true
		entry := toolCallIndex[id]
		if orphanGroups[entry.assistantIdx] == nil {
			orphanGroups[entry.assistantIdx] = &orphanGroup{}
		}
		orphanGroups[entry.assistantIdx].responses = append(
			orphanGroups[entry.assistantIdx].responses,
			openaiMessage{
				Role:       "tool",
				ToolCallID: id,
				Name:       entry.call.Function.Name,
				Content:    `{"error":"tool response not available","note":"synthetic response inserted to maintain valid conversation structure"}`,
			},
		)
	}
	if !hasOrphans {
		return messages
	}

	// Inject synthetic responses immediately after their assistant message,
	// iterating left to right over a new result slice (no index shifting).
	result := make([]openaiMessage, 0, len(messages))
	for i, msg := range messages {
		result = append(result, msg)
		if group, ok := orphanGroups[i]; ok {
			result = append(result, group.responses...)
		}
	}
	return result
}

// applyThinkingToggle sets the vendor's thinking/CoT toggle on a request body.
//
// Precedence: an explicit SetEnableThinking wins in both directions; otherwise a
// graded ReasoningEffort implies thinking is wanted (sending `thinking: disabled`
// beside it would contradict it); otherwise thinking is disabled when the
// request carries tools and left alone when it does not.
func (m *openaiCompatibleModel) applyThinkingToggle(body *openaiRequest, hasTools bool) {
	wantThinking := true
	switch {
	case m.enableThinking != nil:
		wantThinking = *m.enableThinking
	case m.reasoningEffort != "":
		wantThinking = true
	default:
		wantThinking = !hasTools
	}
	if wantThinking {
		return
	}

	// A tool-less request only gets a toggle when something says the model
	// actually reasons: an explicit vendor compat, or a model name the default
	// heuristic recognises. Before the toggle was hoisted out of the tools
	// branch a tool-less request never carried one, and guessing
	// chat_template_kwargs for an unrelated provider's model would send a field
	// that provider may reject.
	if !hasTools && m.compat.ThinkingStyle == "" && !isDeepSeekModel(m.modelName) {
		return
	}

	// Resolve the vendor's thinking-toggle mechanism. The zero value reproduces
	// the legacy model-name heuristic (deepseek → top-level "thinking", otherwise
	// chat_template_kwargs). A generic compat such as the litellm provider's
	// chat_template_kwargs must not override a DeepSeek model name: DeepSeek
	// ignores chat_template_kwargs and stays in thinking mode, which makes its
	// strict reasoning_content echo requirement fail on follow-up turns.
	style := m.compat.ThinkingStyle
	if style == "" {
		if isDeepSeekModel(m.modelName) {
			style = "thinking"
		} else {
			style = "chat_template_kwargs"
		}
	} else if style == "chat_template_kwargs" && isDeepSeekModel(m.modelName) {
		style = "thinking"
	}
	switch style {
	case "thinking", "thinking_type":
		// DeepSeek (and other vendors using a top-level `thinking` object) toggle
		// thinking via `{"type":"disabled"}`; they ignore chat_template_kwargs.
		// Without this they stay in thinking mode, emit reasoning_content, and —
		// when tools are present — require it echoed back on every turn, else 400.
		body.Thinking = map[string]any{"type": "disabled"}
	case "chat_template_kwargs":
		// vLLM/Qwen3 toggles thinking via chat_template_kwargs. NOTE: must use
		// chat_template_kwargs (vLLM-level) not top-level enable_thinking — the
		// top-level field empties the content field.
		body.ChatTemplateKwargs = map[string]any{"enable_thinking": false}
	case "none":
		// No toggle mechanism — leave the request unchanged.
	}
}

// GenerateContent implements model.LLM by calling the OpenAI Chat Completions API,
// including full function/tool calling support.
func (m *openaiCompatibleModel) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		messages := buildMessages(req.Contents, isDeepSeekModel(m.modelName))

		// Prepend system instruction if provided (OpenAI uses a system-role message).
		if req.Config != nil && req.Config.SystemInstruction != nil {
			var siParts []string
			for _, p := range req.Config.SystemInstruction.Parts {
				if p != nil && p.Text != "" {
					siParts = append(siParts, p.Text)
				}
			}
			if len(siParts) > 0 {
				sysMsg := openaiMessage{
					Role:    "system",
					Content: strings.Join(siParts, "\n"),
				}
				messages = append([]openaiMessage{sysMsg}, messages...)
			}
		}

		body := openaiRequest{
			Model:    m.modelName,
			Messages: messages,
		}
		if m.reasoningEffort != "" {
			body.ReasoningEffort = m.reasoningEffort
		}

		// Attach tool declarations when present.
		if req.Config != nil && len(req.Config.Tools) > 0 {
			body.Tools = buildOpenAITools(req.Config.Tools)
			// Use "required" when the model has never called a substantive tool yet
			// (i.e. only coordination tools like set_session_title have fired, or
			// nothing has fired). Switch to "auto" once spawn_agents or any
			// user-defined tool has been called, so the model can produce a final
			// text response after completing its work.
			// Skip tool_choice entirely for reasoning models (e.g. deepseek-v4-flash,
			// deepseek-reasoner) — they reject the field outright — and for vendors
			// whose compat declares NoToolChoice.
			if !m.compat.NoToolChoice && !isReasonerModel(m.modelName) {
				if hasSubstantiveToolCall(req.Contents) {
					body.ToolChoice = "auto"
				} else {
					body.ToolChoice = "required"
				}
			}
		}

		// Thinking toggle. The default disables chain-of-thought when tools are
		// present — thinking mode makes the model reason independently and ignore
		// system-prompt instructions about which tools to use. An explicit
		// SetEnableThinking override must apply to a tool-less request as well:
		// schema discovery sends no tools, and a reasoning model otherwise writes
		// its chain-of-thought into the content stream and consumes the whole
		// output budget, truncating the JSON it was asked for.
		m.applyThinkingToggle(&body, req.Config != nil && len(req.Config.Tools) > 0)

		// Apply generation config.
		if req.Config != nil {
			if m.compat.MaxTokensField == "max_completion_tokens" {
				body.MaxCompletionTokens = req.Config.MaxOutputTokens
			} else {
				body.MaxTokens = req.Config.MaxOutputTokens
			}
			if req.Config.ResponseMIMEType == "application/json" {
				body.ResponseFormat = &responseFormat{Type: "json_object"}
				// DeepSeek requires the word "json" to appear in a user message
				// (not just the system message). Ensure the last user message
				// contains "json"; if no user message exists, add one.
				lastUserIdx := -1
				for i, msg := range body.Messages {
					if msg.Role == "user" {
						lastUserIdx = i
					}
				}
				if lastUserIdx >= 0 {
					if !strings.Contains(strings.ToLower(body.Messages[lastUserIdx].Content), "json") {
						body.Messages[lastUserIdx].Content += " Respond in json."
						slog.Debug("openai-model: injected json into user message", "model", m.modelName, "msg_idx", lastUserIdx)
					} else {
						slog.Debug("openai-model: user message already contains json", "model", m.modelName, "msg_idx", lastUserIdx)
					}
				} else {
					body.Messages = append(body.Messages, openaiMessage{
						Role:    "user",
						Content: "Respond in json.",
					})
					slog.Debug("openai-model: added json user message (none existed)", "model", m.modelName)
				}
			}
		}

		// A streamed call must ask the provider for SSE, and for usage on the
		// final chunk (a streamed turn otherwise reports no token counts).
		body.Stream = stream
		if stream {
			body.StreamOptions = &openaiStreamOptions{IncludeUsage: true}
		}

		bodyBytes, err := json.Marshal(body)
		if err != nil {
			yield(nil, fmt.Errorf("openai-compatible: failed to marshal request: %w", err))
			return
		}

		// Azure OpenAI's legacy dated endpoint requires ?api-version=<v> on the
		// request URL; other vendors leave the extra unset and the URL unchanged.
		requestURL := AppendQueryParam(m.baseURL+"/chat/completions", "api-version", extraValue(m.extra, "api_version"))
		// Answer a rate limit here rather than letting it reach the job that
		// owns this call: the extraction job's retry is immediate, so a 429
		// would otherwise consume its whole budget in seconds (#237).
		var resp *http.Response
		for attempt := 0; ; attempt++ {
			httpReq, reqErr := http.NewRequestWithContext(ctx, http.MethodPost,
				requestURL,
				bytes.NewReader(bodyBytes))
			if reqErr != nil {
				yield(nil, fmt.Errorf("openai-compatible: failed to create request: %w", reqErr))
				return
			}
			httpReq.Header.Set("Content-Type", "application/json")
			if authErr := ApplyAuth(httpReq, m.auth, m.apiKey); authErr != nil {
				yield(nil, fmt.Errorf("openai-compatible: %w", authErr))
				return
			}
			ApplyExtraHeaders(httpReq, m.extraHeaders)

			resp, err = m.client.Do(httpReq)
			if err != nil {
				yield(nil, fmt.Errorf("openai-compatible: request failed: %w", err))
				return
			}

			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				break // success — the body is consumed below (streamed or read whole)
			}

			// Non-2xx: read the body to surface the provider error and decide
			// whether the status earns another attempt before it is closed.
			respBody, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				yield(nil, fmt.Errorf("openai-compatible: failed to read response: %w", readErr))
				return
			}

			wait, retry := providerRetryWait(attempt, resp.StatusCode, resp.Header.Get("Retry-After"))
			if !retry {
				yield(nil, fmt.Errorf("openai-compatible: endpoint returned %d (url=%s model=%s req_bytes=%d): %s", resp.StatusCode, m.baseURL, m.modelName, len(bodyBytes), string(respBody)))
				return
			}
			if !sleepWithContext(ctx, wait) {
				yield(nil, retryContextError("openai-compatible", ctx))
				return
			}
		}

		if stream {
			m.streamResponse(resp, yield)
			return
		}

		respBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			yield(nil, fmt.Errorf("openai-compatible: failed to read response: %w", err))
			return
		}

		var result openaiResponse
		if err := json.Unmarshal(respBody, &result); err != nil {
			yield(nil, fmt.Errorf("openai-compatible: failed to decode response: %w", err))
			return
		}
		if len(result.Choices) == 0 {
			preview := string(respBody)
			if len(preview) > 500 {
				preview = preview[:500] + "…"
			}
			yield(nil, fmt.Errorf("openai-compatible: response had no choices (body=%s)", preview))
			return
		}

		choice := result.Choices[0]
		var parts []*genai.Part

		// Emit reasoning content (DeepSeek thinking tokens) as a Thought part
		// so it's stored in the ADK content and echoed back in subsequent requests.
		if choice.Message.ReasoningContent != "" {
			parts = append(parts, &genai.Part{
				Text:    choice.Message.ReasoningContent,
				Thought: true,
			})
		}

		// Emit text content when present.
		if choice.Message.Content != "" {
			parts = append(parts, &genai.Part{Text: choice.Message.Content})
		}

		// Emit function calls when the model requested tool use.
		for _, tc := range choice.Message.ToolCalls {
			var args map[string]any
			if tc.Function.Arguments != "" {
				if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
					// Fallback: wrap raw string as {"_raw": "..."}
					args = map[string]any{"_raw": tc.Function.Arguments}
				}
			}
			parts = append(parts, &genai.Part{
				FunctionCall: &genai.FunctionCall{
					ID:   tc.ID,
					Name: tc.Function.Name,
					Args: args,
				},
			})
		}

		if len(parts) == 0 {
			yield(nil, fmt.Errorf("openai-compatible: response had no content or tool calls"))
			return
		}

		llmResp := &model.LLMResponse{
			Content: &genai.Content{
				Role:  "model",
				Parts: parts,
			},
			Partial:      false,
			FinishReason: openAIFinishReason(choice.FinishReason),
		}
		llmResp.UsageMetadata = usageMetadata(result.Usage)
		yield(llmResp, nil)
	}
}

// streamResponse reads a streamed Chat Completions response (SSE) and yields a
// partial LLMResponse per text/reasoning delta, then one final response that
// carries the accumulated content, finish reason and usage. This mirrors the
// ADK streaming contract: partial events stream downstream for display while
// only the final non-partial event is fully processed.
func (m *openaiCompatibleModel) streamResponse(resp *http.Response, yield func(*model.LLMResponse, error) bool) {
	defer resp.Body.Close()

	var (
		textBuf      strings.Builder
		reasoningBuf strings.Builder
		finishReason string
		usage        *openaiUsage
	)
	// Tool-call fragments arrive by index; the id and name come first, then the
	// JSON arguments string is appended across later fragments.
	toolCallOrder := make([]int64, 0, 2)
	toolCalls := make(map[int64]*openaiStreamToolCallAccum)

	reader := bufio.NewReader(resp.Body)
streamLoop:
	for {
		line, err := reader.ReadString('\n')
		if trimmed, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "data:"); ok {
			data := strings.TrimSpace(trimmed)
			if data == "[DONE]" {
				break streamLoop
			}
			if data != "" {
				var chunk openaiStreamChunk
				if uerr := json.Unmarshal([]byte(data), &chunk); uerr != nil {
					yield(nil, fmt.Errorf("openai-compatible: failed to decode stream chunk: %w", uerr))
					return
				}
				for _, choice := range chunk.Choices {
					if choice.FinishReason != "" {
						finishReason = choice.FinishReason
					}
					if choice.Delta.Content != "" {
						textBuf.WriteString(choice.Delta.Content)
						if !yield(&model.LLMResponse{
							Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: choice.Delta.Content}}},
							Partial: true,
						}, nil) {
							return
						}
					}
					if choice.Delta.ReasoningContent != "" {
						reasoningBuf.WriteString(choice.Delta.ReasoningContent)
						if !yield(&model.LLMResponse{
							Content: &genai.Content{Role: "model", Parts: []*genai.Part{{Text: choice.Delta.ReasoningContent, Thought: true}}},
							Partial: true,
						}, nil) {
							return
						}
					}
					for _, tc := range choice.Delta.ToolCalls {
						acc, ok := toolCalls[tc.Index]
						if !ok {
							acc = &openaiStreamToolCallAccum{}
							toolCalls[tc.Index] = acc
							toolCallOrder = append(toolCallOrder, tc.Index)
						}
						if tc.ID != "" {
							acc.id = tc.ID
						}
						if tc.Function.Name != "" {
							acc.name = tc.Function.Name
						}
						if tc.Function.Arguments != "" {
							acc.arguments.WriteString(tc.Function.Arguments)
						}
					}
				}
				if chunk.Usage != nil {
					usage = chunk.Usage
				}
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			yield(nil, fmt.Errorf("openai-compatible: failed to read stream: %w", err))
			return
		}
	}

	// Assemble the final response from the accumulated turn.
	var parts []*genai.Part
	if reasoningBuf.Len() > 0 {
		parts = append(parts, &genai.Part{Text: reasoningBuf.String(), Thought: true})
	}
	if textBuf.Len() > 0 {
		parts = append(parts, &genai.Part{Text: textBuf.String()})
	}
	for _, idx := range toolCallOrder {
		acc := toolCalls[idx]
		var args map[string]any
		if acc.arguments.Len() > 0 {
			if aerr := json.Unmarshal([]byte(acc.arguments.String()), &args); aerr != nil {
				// Fallback: wrap the raw string as {"_raw": "..."}.
				args = map[string]any{"_raw": acc.arguments.String()}
			}
		}
		parts = append(parts, &genai.Part{
			FunctionCall: &genai.FunctionCall{
				ID:   acc.id,
				Name: acc.name,
				Args: args,
			},
		})
	}

	if len(parts) == 0 {
		yield(nil, fmt.Errorf("openai-compatible: streamed response had no content or tool calls"))
		return
	}

	yield(&model.LLMResponse{
		Content:       &genai.Content{Role: "model", Parts: parts},
		FinishReason:  openAIFinishReason(finishReason),
		UsageMetadata: usageMetadata(usage),
	}, nil)
}
