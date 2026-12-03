package chat_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"

	"github.com/emergent-company/emergent.memory/domain/agents"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// ChatReplySuite covers the basic "send a message → a reply arrives" contract
// through the gateway's chat SSE endpoint. It is the end-to-end guard for the
// iOS "The reply did not arrive" state, which the client shows when a turn's
// stream ends with zero reply tokens: the assertion here is that a POSTed
// message produces at least one non-empty token event and a terminating done
// event.
//
// The suite runs against the in-process BaseSuite server, whose agent executor
// is nil, so the agent-backed stream takes its deterministic stub path (a fixed
// "I found it." reply). The executor-level reply production — the model's answer
// actually becoming text deltas — is covered separately by
// domain/agents TestExecuteStreamsReplyText; together the two tests pin the
// whole send→reply path without a live LLM.
type ChatReplySuite struct {
	testutil.BaseSuite
}

func TestChatReplySuite(t *testing.T) {
	suite.Run(t, new(ChatReplySuite))
}

func (s *ChatReplySuite) SetupSuite() {
	s.SetDBSuffix("chat_reply")
	s.BaseSuite.SetupSuite()
}

func (s *ChatReplySuite) TestSendMessageReceivesReply() {
	// Bind a conversation to the fixture agent so the stream takes the
	// agent-backed branch — the path the iOS client uses.
	agentRepo := agents.NewRepository(s.DB())
	def, err := agentRepo.FindDefinitionByName(s.Ctx, s.ProjectID, "graph-query-agent")
	s.Require().NoError(err)
	s.Require().NotNil(def)

	convID := uuid.NewString()
	_, err = s.DB().NewRaw(`
		INSERT INTO kb.chat_conversations (id, title, project_id, is_private, owner_user_id, agent_definition_id, created_at, updated_at)
		VALUES (?, ?, ?::uuid, true, ?::uuid, ?::uuid, NOW(), NOW())
	`, convID, "reply-test", s.ProjectID, testutil.AdminUser.ID, def.ID).Exec(s.Ctx)
	s.Require().NoError(err)

	resp := s.Client.PostSSE("/api/chat/stream",
		testutil.WithJSONBody(map[string]any{"conversationId": convID, "message": "hello"}),
		testutil.WithAuth("e2e-test-user"),
		testutil.WithProjectID(s.ProjectID),
	)
	s.Require().Equal(http.StatusOK, resp.StatusCode, "body=%s", resp.RawBody)

	// The core contract: a posted message must stream a non-empty reply.
	var reply strings.Builder
	for _, ev := range resp.Events {
		var data map[string]any
		if err := ev.ParseSSEJSON(&data); err != nil {
			continue
		}
		if data["type"] != "token" {
			continue
		}
		if tok, ok := data["token"].(string); ok {
			reply.WriteString(tok)
		}
	}
	s.Require().NotEmpty(reply.String(), "a posted message must stream a non-empty assistant reply")

	// The turn must also terminate cleanly, so the client knows the reply is
	// complete rather than a stream that hung or dropped mid-answer.
	s.Require().True(resp.HasEvent("done"), "the stream must end with a done event")
}
