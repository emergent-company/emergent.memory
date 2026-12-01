package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// --- conversations ---

type Conversation struct {
	ID                string `json:"id"`
	Title             string `json:"title"`
	AgentDefinitionID string `json:"agentDefinitionId,omitempty"`
	ProjectID         string `json:"projectId"`
	CanonicalID       string `json:"canonicalId"`
	CreatedAt         string `json:"createdAt"`
	UpdatedAt         string `json:"updatedAt"`

	// IsArchived is the conversation's archive state; archived conversations
	// are hidden from the default list. ArchivedAt is when it was archived
	// (empty for an active conversation). Both are absent from a memory
	// response that predates the archive feature, so a conversation is treated
	// as active by default.
	IsArchived bool   `json:"isArchived"`
	ArchivedAt string `json:"archivedAt,omitempty"`

	// ParentConversationID is the conversation whose agent run spawned this
	// sub-chat (empty for a user-started chat). SpawnSource names the mechanism
	// (e.g. "search-knowledge"). The rail groups rows by the parent id.
	ParentConversationID string `json:"parentConversationId,omitempty"`
	SpawnSource          string `json:"spawnSource,omitempty"`

	// Run-control state the gateway derives for the session rail badge (not
	// present on memory's list response — populated by chatRailData). json:"-"
	// keeps them out of the /api/conversations response.
	Bucket           string `json:"-"`
	Failure          string `json:"-"`
	PendingApprovals int    `json:"-"`
	PendingQuestions int    `json:"-"`
}

type ConversationList struct {
	Conversations []Conversation `json:"conversations"`
	Total         int            `json:"total"`
}

// ListConversations returns the caller's conversations, most recently updated
// first. Archived conversations are excluded unless includeArchived is set —
// the list surfaces (rail, Sessions page, agent "recent chats") use the default
// so archive hides a session, while statistics opt in so archiving never
// rewrites historical counts (design D6).
func (m *MemoryClient) ListConversations(ctx context.Context, includeArchived bool) (*ConversationList, error) {
	q := url.Values{}
	if includeArchived {
		q.Set("includeArchived", "true")
	}
	return m.listConversations(ctx, q)
}

// ListConversationsWithAncestors is the session rail's list: it also asks
// memory for the visible ancestors of any sub-chat on the page, because a
// spawned child can be newer than its parent and push the parent off the limit.
func (m *MemoryClient) ListConversationsWithAncestors(ctx context.Context, includeArchived bool) (*ConversationList, error) {
	q := url.Values{}
	if includeArchived {
		q.Set("includeArchived", "true")
	}
	q.Set("includeAncestors", "true")
	return m.listConversations(ctx, q)
}

// ListObjectConversations lists the conversations linked to one object (its
// standing chat), asked for by canonical id so the filter runs in memory. The
// object page cannot page through the project's conversation list and filter
// here: the list is capped, and a busy project would hide an older object chat.
// includeArchived keeps an archived object chat visible on the object's
// Sessions page, where its Archived marker explains why it is not in the rail.
func (m *MemoryClient) ListObjectConversations(ctx context.Context, canonicalID string, includeArchived bool) (*ConversationList, error) {
	q := url.Values{}
	q.Set("canonicalId", canonicalID)
	if includeArchived {
		q.Set("includeArchived", "true")
	}
	return m.listConversations(ctx, q)
}

func (m *MemoryClient) listConversations(ctx context.Context, q url.Values) (*ConversationList, error) {
	path := "/api/chat/conversations"
	if encoded := q.Encode(); encoded != "" {
		path += "?" + encoded
	}
	var out ConversationList
	if err := m.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ArchiveConversation archives one conversation (a reversible hide). It is
// idempotent on memory's side and succeeds for any conversation the caller can
// access; a foreign or unknown id surfaces as not-found.
func (m *MemoryClient) ArchiveConversation(ctx context.Context, id string) error {
	return m.do(ctx, http.MethodPost, "/api/chat/"+url.PathEscape(id)+"/archive", nil, nil)
}

// UnarchiveConversation clears a conversation's archive state, making it
// visible in the default list again. Symmetric with ArchiveConversation.
func (m *MemoryClient) UnarchiveConversation(ctx context.Context, id string) error {
	return m.do(ctx, http.MethodPost, "/api/chat/"+url.PathEscape(id)+"/unarchive", nil, nil)
}

// RenameConversation sets one conversation's title via memory's
// PATCH /api/chat/{id} (body {"title": ...}). Memory's update is member-scoped
// (chat:use) and applies the owner-or-shared predicate, so a caller may rename
// only a conversation they own or one that is project-shared; a foreign private
// id surfaces as not-found. That is what lets the iOS chats list (a device
// credential, whose agents:read expands to chat:use) rename a conversation —
// issue #1723.
func (m *MemoryClient) RenameConversation(ctx context.Context, id, title string) error {
	body := map[string]string{"title": title}
	return m.do(ctx, http.MethodPatch, "/api/chat/"+url.PathEscape(id), body, nil)
}

// DeleteConversation permanently deletes one conversation (its messages and
// accessible sub-chats cascade on memory's side). Irreversible; a foreign or
// unknown id surfaces as not-found.
func (m *MemoryClient) DeleteConversation(ctx context.Context, id string) error {
	return m.do(ctx, http.MethodDelete, "/api/chat/"+url.PathEscape(id), nil, nil)
}

// CreateObjectConversation creates (or returns the existing) conversation linked
// to an object via canonicalId. Memory get-or-creates by canonicalId (dedup), so
// an object has one chat rather than one per click. Returns the id.
//
// An empty message is the normal case: the conversation carries no seeded turn,
// because the object reaches the agent from the conversation's canonical id on
// every turn (memory's object-context appendix). A message is only passed by the
// legacy path, for a server that predates that model.
func (m *MemoryClient) CreateObjectConversation(ctx context.Context, canonicalID, title, message string) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	body := map[string]any{"title": title}
	if canonicalID != "" {
		body["canonicalId"] = canonicalID
	}
	if message != "" {
		body["message"] = message
	}
	if err := m.do(ctx, http.MethodPost, "/api/chat/conversations", body, &out); err != nil {
		return "", err
	}
	return out.ID, nil
}

// isMessageRequiredError reports whether a conversation-create failure is an
// older server refusing an empty message ("message is required"). That is the
// only difference between the object-context model and the seeded-instruction
// one, so it is the only failure worth falling back for: a mixed deploy (new
// gateway, server rolled back) must keep the chat button working.
func isMessageRequiredError(err error) bool {
	if memoryStatus(err) != http.StatusBadRequest {
		return false
	}
	return strings.Contains(strings.ToLower(memoryHTTPErrorMessage(err)), "message is required")
}

// minSearchScore is the relevance floor for unified-search results. The memory
// service returns every entity ranked by score (0..1); with a small dataset
// totally unrelated notes score ~0.036–0.056 while a real match scores
// ~0.168, so 0.08 cleanly separates signal from noise. Tunable: raise it to
// require stronger matches, lower it to return more results.
const minSearchScore = 0.08

// strAny renders a map value as a string; nil and missing degrade to "".
func strAny(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
