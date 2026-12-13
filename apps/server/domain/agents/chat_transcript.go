package agents

import "strings"

// The chat handler (domain/chat) enriches a multi-turn chat's model input with
// a continuity preamble: prior turns under ChatHistoryPrefix and the typed turn
// after ChatCurrentMarker (see streamAgentChat's builder). The executor records
// the model's user turn, and callers that supply PersistedUserMessage keep the
// scaffolding out of the transcript, but every record written before that did
// carry it. NormalizeChatUserTurn is how a transcript read recovers the
// person's turn from such a record.
const (
	ChatHistoryPrefix = "## Prior conversation context\n"
	ChatCurrentMarker = "## Current user message\n"
)

// NormalizeChatUserTurn returns the person's typed turn from a run-scoped user
// message, stripping the chat continuity preamble when the text carries one.
// Text without the prefix — a first turn, an A2A or trigger message — is
// returned unchanged.
//
// The current marker is searched from the end: prior turns are summarised
// above it, and only the text after the last marker is what the person sent.
func NormalizeChatUserTurn(content string) string {
	if !strings.HasPrefix(content, ChatHistoryPrefix) {
		return content
	}
	if i := strings.LastIndex(content, ChatCurrentMarker); i >= 0 {
		return content[i+len(ChatCurrentMarker):]
	}
	return content
}

// transcriptUserText is the user turn a run's transcript records. A caller
// that enriches the model's prompt with scaffolding (the chat handler's
// prior-context preamble) sets PersistedUserMessage so the record stays the
// person's turn; every other surface persists the model input itself.
func transcriptUserText(req ExecuteRequest) string {
	if req.PersistedUserMessage != "" {
		return req.PersistedUserMessage
	}
	return req.UserMessage
}

// NormalizeChatUserItem rewrites a transcript item's user turn to the person's
// text when the record still carries the chat continuity preamble. The item's
// content map is replaced rather than mutated, so a caller's own value is left
// alone.
func NormalizeChatUserItem(item *ConversationHistoryItem) {
	if item == nil {
		return
	}
	item.Content = normalizedChatUserContent(item.Role, item.Content)
}

// normalizedChatUserContent is a run message's stored content with a user
// turn's continuity preamble stripped. The caller's map is never mutated — a
// changed text returns a shallow copy — so the DB scan's own value is left
// alone.
func normalizedChatUserContent(role string, content map[string]any) map[string]any {
	if role != "user" || content == nil {
		return content
	}
	text, ok := content["text"].(string)
	if !ok {
		return content
	}
	normalized := NormalizeChatUserTurn(text)
	if normalized == text {
		return content
	}
	out := make(map[string]any, len(content))
	for key, value := range content {
		out[key] = value
	}
	out["text"] = normalized
	return out
}
