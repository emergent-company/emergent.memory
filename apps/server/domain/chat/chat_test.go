package chat

import (
	"net/http"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/search"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

func TestValidateCreateConversationRequest(t *testing.T) {
	tests := []struct {
		name    string
		req     *CreateConversationRequest
		wantErr bool
		errMsg  string
	}{
		{
			name: "valid request",
			req: &CreateConversationRequest{
				Title:   "Test Conversation",
				Message: "Hello, world!",
			},
			wantErr: false,
		},
		{
			name: "empty title",
			req: &CreateConversationRequest{
				Title:   "",
				Message: "Hello",
			},
			wantErr: true,
			errMsg:  "title is required",
		},
		{
			name: "title too long",
			req: &CreateConversationRequest{
				Title:   strings.Repeat("a", 513),
				Message: "Hello",
			},
			wantErr: true,
			errMsg:  "title must be at most 512 characters",
		},
		{
			name: "empty message",
			req: &CreateConversationRequest{
				Title:   "Test",
				Message: "",
			},
			wantErr: true,
			errMsg:  "message is required",
		},
		{
			name: "empty message with canonicalId (object chat opens empty)",
			req: &CreateConversationRequest{
				Title:       "Boiler service — confirm parts availability",
				CanonicalID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
			},
			wantErr: false,
		},
		{
			name: "message too long",
			req: &CreateConversationRequest{
				Title:   "Test",
				Message: strings.Repeat("a", 100001),
			},
			wantErr: true,
			errMsg:  "message must be at most 100000 characters",
		},
		{
			name: "valid canonicalId",
			req: &CreateConversationRequest{
				Title:       "Test",
				Message:     "Hello",
				CanonicalID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
			},
			wantErr: false,
		},
		{
			name: "invalid canonicalId",
			req: &CreateConversationRequest{
				Title:       "Test",
				Message:     "Hello",
				CanonicalID: strPtr("not-a-uuid"),
			},
			wantErr: true,
			errMsg:  "invalid canonicalId format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateCreateConversationRequest(tt.req)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				} else if !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want to contain %q", err.Error(), tt.errMsg)
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateUpdateConversationRequest(t *testing.T) {
	tests := []struct {
		name    string
		req     *UpdateConversationRequest
		wantErr bool
		errMsg  string
	}{
		{
			name:    "empty request (valid)",
			req:     &UpdateConversationRequest{},
			wantErr: false,
		},
		{
			name: "valid title",
			req: &UpdateConversationRequest{
				Title: strPtr("New Title"),
			},
			wantErr: false,
		},
		{
			name: "title too long",
			req: &UpdateConversationRequest{
				Title: strPtr(strings.Repeat("a", 513)),
			},
			wantErr: true,
			errMsg:  "title must be at most 512 characters",
		},
		{
			name: "valid draftText",
			req: &UpdateConversationRequest{
				DraftText: strPtr("Some draft"),
			},
			wantErr: false,
		},
		{
			name: "draftText too long",
			req: &UpdateConversationRequest{
				DraftText: strPtr(strings.Repeat("a", 100001)),
			},
			wantErr: true,
			errMsg:  "draftText must be at most 100000 characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateUpdateConversationRequest(tt.req)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				} else if !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want to contain %q", err.Error(), tt.errMsg)
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateAddMessageRequest(t *testing.T) {
	tests := []struct {
		name    string
		req     *AddMessageRequest
		wantErr bool
		errMsg  string
	}{
		{
			name: "valid user message",
			req: &AddMessageRequest{
				Role:    RoleUser,
				Content: "Hello",
			},
			wantErr: false,
		},
		{
			name: "valid assistant message",
			req: &AddMessageRequest{
				Role:    RoleAssistant,
				Content: "Hello",
			},
			wantErr: false,
		},
		{
			name: "valid system message",
			req: &AddMessageRequest{
				Role:    RoleSystem,
				Content: "Hello",
			},
			wantErr: false,
		},
		{
			name: "invalid role",
			req: &AddMessageRequest{
				Role:    "invalid",
				Content: "Hello",
			},
			wantErr: true,
			errMsg:  "role must be one of",
		},
		{
			name: "empty role",
			req: &AddMessageRequest{
				Role:    "",
				Content: "Hello",
			},
			wantErr: true,
			errMsg:  "role must be one of",
		},
		{
			name: "empty content",
			req: &AddMessageRequest{
				Role:    RoleUser,
				Content: "",
			},
			wantErr: true,
			errMsg:  "content is required",
		},
		{
			name: "content too long",
			req: &AddMessageRequest{
				Role:    RoleUser,
				Content: strings.Repeat("a", 100001),
			},
			wantErr: true,
			errMsg:  "content must be at most 100000 characters",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateAddMessageRequest(tt.req)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				} else if !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want to contain %q", err.Error(), tt.errMsg)
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateStreamRequest(t *testing.T) {
	tests := []struct {
		name    string
		req     *StreamRequest
		wantErr bool
		errMsg  string
	}{
		{
			name: "valid request",
			req: &StreamRequest{
				Message: "Hello",
			},
			wantErr: false,
		},
		{
			name: "empty message",
			req: &StreamRequest{
				Message: "",
			},
			wantErr: true,
			errMsg:  "message is required",
		},
		{
			name: "whitespace only message",
			req: &StreamRequest{
				Message: "   ",
			},
			wantErr: true,
			errMsg:  "message is required",
		},
		{
			name: "message too long",
			req: &StreamRequest{
				Message: strings.Repeat("a", 100001),
			},
			wantErr: true,
			errMsg:  "message must be at most 100000 characters",
		},
		{
			name: "surface action without a message",
			req: &StreamRequest{
				ConversationID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
				SurfaceAction: &SurfaceAction{
					SurfaceID: "s1",
					Action:    map[string]any{"componentId": "c1", "response": "approve"},
				},
			},
			wantErr: false,
		},
		{
			name: "surface action with typed text",
			req: &StreamRequest{
				ConversationID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
				Message:        "why?",
				SurfaceAction: &SurfaceAction{
					SurfaceID: "s1",
					Action:    map[string]any{"componentId": "c1", "response": "approve"},
				},
			},
			wantErr: false,
		},
		{
			name: "surface action without a surfaceId",
			req: &StreamRequest{
				ConversationID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
				SurfaceAction:  &SurfaceAction{Action: map[string]any{"response": "approve"}},
			},
			wantErr: true,
			errMsg:  "surfaceAction.surfaceId is required",
		},
		{
			name: "surface action without a conversation",
			req: &StreamRequest{
				SurfaceAction: &SurfaceAction{
					SurfaceID: "s1",
					Action:    map[string]any{"componentId": "c1", "response": "approve"},
				},
			},
			wantErr: true,
			errMsg:  "surfaceAction requires conversationId",
		},
		{
			name: "surface action with no action payload",
			req: &StreamRequest{
				ConversationID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
				SurfaceAction:  &SurfaceAction{SurfaceID: "s1"},
			},
			wantErr: true,
			errMsg:  "surfaceAction.action must be a non-empty object",
		},
		{
			name: "surface action with an empty action object",
			req: &StreamRequest{
				ConversationID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
				SurfaceAction:  &SurfaceAction{SurfaceID: "s1", Action: map[string]any{}},
			},
			wantErr: true,
			errMsg:  "surfaceAction.action must be a non-empty object",
		},
		{
			name: "surface action with a non-object action",
			req: &StreamRequest{
				ConversationID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
				SurfaceAction:  &SurfaceAction{SurfaceID: "s1", Action: "approve"},
			},
			wantErr: true,
			errMsg:  "surfaceAction.action must be a non-empty object",
		},
		{
			name: "surface action whose framed turn is too long",
			req: &StreamRequest{
				ConversationID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
				Message:        strings.Repeat("a", 99999),
				SurfaceAction: &SurfaceAction{
					SurfaceID: strings.Repeat("s", 200),
					Action:    map[string]any{"response": "approve"},
				},
			},
			wantErr: true,
			errMsg:  "surface action is too large to send as a message",
		},
		{
			name: "valid conversationId",
			req: &StreamRequest{
				Message:        "Hello",
				ConversationID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
			},
			wantErr: false,
		},
		{
			name: "invalid conversationId",
			req: &StreamRequest{
				Message:        "Hello",
				ConversationID: strPtr("not-a-uuid"),
			},
			wantErr: true,
			errMsg:  "invalid conversationId format",
		},
		{
			name: "valid canonicalId",
			req: &StreamRequest{
				Message:     "Hello",
				CanonicalID: strPtr("550e8400-e29b-41d4-a716-446655440000"),
			},
			wantErr: false,
		},
		{
			name: "invalid canonicalId",
			req: &StreamRequest{
				Message:     "Hello",
				CanonicalID: strPtr("not-a-uuid"),
			},
			wantErr: true,
			errMsg:  "invalid canonicalId format",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateStreamRequest(tt.req)
			if tt.wantErr {
				if err == nil {
					t.Error("expected error, got nil")
				} else if !strings.Contains(err.Error(), tt.errMsg) {
					t.Errorf("error = %q, want to contain %q", err.Error(), tt.errMsg)
				}
			} else if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

// A surface action becomes the user turn: the framing lives here, once, so a
// client never invents the prose the agent reads.
func TestStreamMessageFramesSurfaceAction(t *testing.T) {
	t.Run("plain text is unchanged", func(t *testing.T) {
		got := streamMessage(&StreamRequest{Message: "  hello  "})
		if got != "hello" {
			t.Errorf("streamMessage() = %q, want %q", got, "hello")
		}
	})

	t.Run("surface action is framed", func(t *testing.T) {
		got := streamMessage(&StreamRequest{
			Message: "why?",
			SurfaceAction: &SurfaceAction{
				SurfaceID: " s1 ",
				Action:    map[string]any{"componentId": "c1", "response": "approve"},
			},
		})
		want := "The user took an action on UI surface \"s1\":\n" +
			"{\"componentId\":\"c1\",\"response\":\"approve\"}\n\nwhy?"
		if got != want {
			t.Errorf("streamMessage() = %q, want %q", got, want)
		}
	})

	t.Run("surface action without typed text ends after the action", func(t *testing.T) {
		got := streamMessage(&StreamRequest{
			SurfaceAction: &SurfaceAction{SurfaceID: "s1", Action: map[string]any{"response": "reject"}},
		})
		want := "The user took an action on UI surface \"s1\":\n{\"response\":\"reject\"}"
		if got != want {
			t.Errorf("streamMessage() = %q, want %q", got, want)
		}
	})
}

func TestFormatSearchContext(t *testing.T) {
	h := &Handler{} // formatSearchContext doesn't use any handler fields

	t.Run("empty results returns empty string", func(t *testing.T) {
		result := h.formatSearchContext(nil)
		if result != "" {
			t.Errorf("expected empty string, got %q", result)
		}
		result = h.formatSearchContext([]search.UnifiedSearchResultItem{})
		if result != "" {
			t.Errorf("expected empty string for empty slice, got %q", result)
		}
	})

	t.Run("relationship items excluded from context", func(t *testing.T) {
		items := []search.UnifiedSearchResultItem{
			{
				Type:        search.ItemTypeRelationship,
				TripletText: "Elon Musk founded Tesla",
				Score:       0.95,
			},
		}
		result := h.formatSearchContext(items)
		if result != "" {
			t.Errorf("expected empty string for relationship-only results, got %q", result)
		}
	})

	t.Run("graph items excluded from context", func(t *testing.T) {
		items := []search.UnifiedSearchResultItem{
			{
				Type:       search.ItemTypeGraph,
				ObjectType: "Person",
				Key:        "Elon Musk",
				Fields:     map[string]any{"role": "CEO"},
			},
		}
		result := h.formatSearchContext(items)
		if result != "" {
			t.Errorf("expected empty string for graph-only results, got %q", result)
		}
	})

	t.Run("text-only results formatted as context", func(t *testing.T) {
		items := []search.UnifiedSearchResultItem{
			{
				Type:    search.ItemTypeText,
				Snippet: "SpaceX was founded in 2002.",
			},
			{
				Type:    search.ItemTypeText,
				Snippet: "Tesla makes electric vehicles.",
			},
		}
		result := h.formatSearchContext(items)
		if !strings.Contains(result, "SpaceX was founded in 2002.") {
			t.Error("missing first text snippet")
		}
		if !strings.Contains(result, "Tesla makes electric vehicles.") {
			t.Error("missing second text snippet")
		}
		lines := strings.Split(result, "\n")
		if len(lines) != 2 {
			t.Errorf("expected 2 lines, got %d: %q", len(lines), result)
		}
	})

	t.Run("mixed results: graph and relationship filtered, text only", func(t *testing.T) {
		items := []search.UnifiedSearchResultItem{
			{
				Type:       search.ItemTypeGraph,
				ObjectType: "Person",
				Key:        "Elon Musk",
				Fields:     map[string]any{"role": "CEO"},
			},
			{
				Type:        search.ItemTypeRelationship,
				TripletText: "Elon Musk founded SpaceX",
			},
			{
				Type:    search.ItemTypeText,
				Snippet: "SpaceX was founded in 2002.",
			},
		}
		result := h.formatSearchContext(items)
		lines := strings.Split(result, "\n")
		if len(lines) != 1 {
			t.Errorf("expected 1 line (text-only), got %d: %q", len(lines), result)
		}

		if !strings.Contains(result, "SpaceX was founded in 2002.") {
			t.Errorf("text line missing snippet: %q", result)
		}

		if strings.Contains(result, "Person") {
			t.Error("graph object should be excluded from context")
		}
		if strings.Contains(result, "Elon Musk founded SpaceX") {
			t.Error("relationship should be excluded from context")
		}
	})

	t.Run("text snippet truncated at 300 chars", func(t *testing.T) {
		longSnippet := strings.Repeat("x", 400)
		items := []search.UnifiedSearchResultItem{
			{
				Type:    search.ItemTypeText,
				Snippet: longSnippet,
			},
		}
		result := h.formatSearchContext(items)
		// Should be "- " + 300 chars + "…"
		if len(result) > 310 {
			t.Errorf("text snippet not truncated, len=%d", len(result))
		}
		if !strings.HasSuffix(result, "…") {
			t.Error("truncated snippet should end with ellipsis")
		}
	})

	t.Run("relationship items produce empty context", func(t *testing.T) {
		items := []search.UnifiedSearchResultItem{
			{
				Type:        search.ItemTypeRelationship,
				TripletText: "",
			},
		}
		result := h.formatSearchContext(items)
		if result != "" {
			t.Errorf("expected empty string, got %q", result)
		}
	})
}

// TestAgentRunMessageTextRecoversReasoningOnlyAnswer locks the contract the
// chat turn's reasoning-only safety net relies on: a final event that carried
// only Thought text is persisted with its answer under content["text"] (see
// persistedEventText), so agentRunMessageText — which reads only that key —
// still recovers the answer for the client. A message persisted by the old
// defective code carried only content["reasoning"] and yielded "".
func TestAgentRunMessageTextRecoversReasoningOnlyAnswer(t *testing.T) {
	promoted := map[string]any{"text": "covert reasoning"}
	if got := agentRunMessageText(promoted); got != "covert reasoning" {
		t.Errorf("agentRunMessageText(promoted) = %q, want %q", got, "covert reasoning")
	}

	oldDefective := map[string]any{"reasoning": "covert reasoning"}
	if got := agentRunMessageText(oldDefective); got != "" {
		t.Errorf("agentRunMessageText(reasoning-only) = %q, want empty", got)
	}
}

// Helper function
func strPtr(s string) *string {
	return &s
}

func TestNormalizeReasoningEffort(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"", "", false},
		{"auto", "", false},
		{"AUTO", "", false},
		{" low ", "low", false},
		{"minimal", "minimal", false},
		{"medium", "medium", false},
		{"high", "high", false},
		{"max", "max", false},
		{"turbo", "", true},
	}
	for _, c := range cases {
		got, err := normalizeReasoningEffort(c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("normalizeReasoningEffort(%q) expected error", c.in)
			}
			continue
		}
		if err != nil {
			t.Errorf("normalizeReasoningEffort(%q) unexpected error: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("normalizeReasoningEffort(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestValidateStreamRequest_ModelAndEffort(t *testing.T) {
	base := func() *StreamRequest { return &StreamRequest{Message: "hi"} }

	modelCases := []struct {
		name    string
		model   string
		wantErr bool
	}{
		// The accept rule is the canonical Parse rule, not "contains a slash".
		{"prefixed", "openai/deepseek-v4-flash", false},
		{"vertex resource path", "google-vertex/publishers/google/models/gemini-2.5-flash", false},
		{"bare name", "no-provider-prefix", true},
		{"empty model segment", "openai/", true},
		{"doubled separator", "openai//gpt-4o", true},
	}
	for _, tc := range modelCases {
		r := base()
		r.Model = tc.model
		err := validateStreamRequest(r)
		if tc.wantErr {
			if err == nil {
				t.Errorf("model %q: expected rejection", tc.model)
				continue
			}
			appErr, ok := err.(*apperror.Error)
			if !ok || appErr.HTTPStatus != http.StatusBadRequest {
				t.Errorf("model %q: err = %v, want a 400", tc.model, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("model %q rejected: %v", tc.model, err)
		}
	}

	r := base()
	r.ReasoningEffort = "high"
	if err := validateStreamRequest(r); err != nil {
		t.Errorf("valid effort rejected: %v", err)
	}

	r = base()
	r.ReasoningEffort = "turbo"
	if err := validateStreamRequest(r); err == nil || !strings.Contains(err.Error(), "reasoningEffort") {
		t.Errorf("invalid effort: err = %v", err)
	}
}
