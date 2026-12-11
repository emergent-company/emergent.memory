package agents

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

func TestNormalizeChatUserTurn(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "raw first turn",
			content: "hello",
			want:    "hello",
		},
		{
			name: "history augmented turn",
			content: ChatHistoryPrefix +
				"user: earlier\n\n" +
				ChatCurrentMarker +
				"current",
			want: "current",
		},
		{
			name:    "marker without history prefix left untouched",
			content: ChatCurrentMarker + "not-augmented",
			want:    ChatCurrentMarker + "not-augmented",
		},
		{
			name: "the last current marker wins over one inside an earlier turn",
			content: ChatHistoryPrefix +
				"user: " + ChatCurrentMarker + "quoted\n\n" +
				ChatCurrentMarker +
				"the real answer",
			want: "the real answer",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NormalizeChatUserTurn(tt.content); got != tt.want {
				t.Errorf("NormalizeChatUserTurn() = %q, want %q", got, tt.want)
			}
		})
	}
}

// A changed text must be a copy: the caller's scanned map is shared with the
// rest of the row and must not be rewritten under it.
func TestNormalizedChatUserContentCopiesAndLeavesOthersAlone(t *testing.T) {
	augmented := map[string]any{"text": ChatHistoryPrefix + ChatCurrentMarker + "hello"}

	got := normalizedChatUserContent("user", augmented)
	require.Equal(t, "hello", got["text"])
	require.Equal(t, ChatHistoryPrefix+ChatCurrentMarker+"hello", augmented["text"],
		"the scanned content map must not be mutated")

	got["text"] = "rewritten"
	require.Equal(t, ChatHistoryPrefix+ChatCurrentMarker+"hello", augmented["text"],
		"the returned map must not alias the scanned one")

	assistant := map[string]any{"text": ChatHistoryPrefix + ChatCurrentMarker + "reply"}
	require.Equal(t, assistant, normalizedChatUserContent("assistant", assistant))

	plain := map[string]any{"text": "hello"}
	require.Equal(t, plain, normalizedChatUserContent("user", plain))
}

func TestTranscriptUserTextPrefersThePersistedTurn(t *testing.T) {
	require.Equal(t, "typed", transcriptUserText(ExecuteRequest{
		UserMessage:          "scaffolded prompt",
		PersistedUserMessage: "typed",
	}))
	require.Equal(t, "same", transcriptUserText(ExecuteRequest{UserMessage: "same"}),
		"callers that do not separate the turn persist the model input")
}

// TestGetConversationFullHistoryNormalizesChatPreamble pins the read-side
// repair: rows written before PersistedUserMessage existed carry the chat
// handler's continuity preamble, and every transcript surface (chat, session
// viewer, share, MCP) renders GetConversationFullHistory's text as the user's
// turn.
func TestGetConversationFullHistoryNormalizesChatPreamble(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_chat_transcript_preamble")
	t.Cleanup(tdb.Close)

	ctx := context.Background()
	db := tdb.DB
	repo := NewRepository(db)

	orgID := uuid.NewString()
	require.NoError(t, rawExec(ctx, db, `INSERT INTO kb.orgs (id, name) VALUES (?, ?)`, orgID, "preamble-org"))
	projectID := uuid.NewString()
	require.NoError(t, rawExec(ctx, db, `INSERT INTO kb.projects (id, organization_id, name) VALUES (?, ?, ?)`, projectID, orgID, "Project"))
	sessionID := uuid.NewString()
	require.NoError(t, rawExec(ctx, db, `INSERT INTO kb.sessions (id, project_id, created_at, updated_at) VALUES (?, ?, NOW(), NOW())`, sessionID, projectID))
	agentID := uuid.NewString()
	require.NoError(t, rawExec(ctx, db, `INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id) VALUES (?, ?, ?, ?, ?)`, agentID, "preamble-agent", "graph", "", projectID))
	runID := uuid.NewString()
	require.NoError(t, rawExec(ctx, db, `INSERT INTO kb.agent_runs (id, agent_id, status, started_at, session_id) VALUES (?, ?, 'completed', NOW(), ?)`, runID, agentID, sessionID))

	augmented := ChatHistoryPrefix +
		"user: first\n\nassistant: reply\n\n" +
		ChatCurrentMarker +
		"the typed turn"
	require.NoError(t, rawExec(ctx, db,
		`INSERT INTO kb.agent_run_messages (id, run_id, role, content, step_number, created_at) VALUES (?, ?, 'user', jsonb_build_object('text', ?::text), 1, NOW())`,
		uuid.NewString(), runID, augmented))
	require.NoError(t, rawExec(ctx, db,
		`INSERT INTO kb.agent_run_messages (id, run_id, role, content, step_number, created_at) VALUES (?, ?, 'user', '{"text":"a plain turn"}'::jsonb, 2, NOW())`,
		uuid.NewString(), runID))

	items, err := repo.GetConversationFullHistory(ctx, sessionID)
	require.NoError(t, err)

	var userTexts []string
	for _, item := range items {
		if item.Kind == "message" && item.Role == "user" {
			text, _ := item.Content["text"].(string)
			userTexts = append(userTexts, text)
		}
	}
	require.Equal(t, []string{"the typed turn", "a plain turn"}, userTexts,
		"an old record's continuity preamble must not reach a transcript")
}
