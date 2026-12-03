package agents

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/adk/v2/session"

	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// TestExecuteStreamsReplyText is the server-side e2e guard for the basic
// "send a message → a reply arrives" contract. It drives the real agent run
// pipeline against the deterministic canned model (no live LLM, no network) and
// asserts that a user message produces a non-empty assistant reply on the
// StreamCallback — the exact stream the gateway turns into SSE token events.
//
// This is the regression test for the iOS "The reply did not arrive" state:
// that state is shown when a chat turn's stream ends with zero reply tokens.
// If the executor ever stops delivering the model's answer as text deltas
// (e.g. a classification bug that routes the final response to thinking-only,
// or a run that ends without a final response), this test goes RED without
// needing a real provider.
func TestExecuteStreamsReplyText(t *testing.T) {
	if testing.Short() {
		testdb.SkipOrFatal(t, "skipping database integration test in short mode")
	}
	tdb := testdb.SetupTestDBOrFail(t, context.Background(), "agents_reply_stream")
	t.Cleanup(tdb.Close)
	ctx := context.Background()

	_, projectID := insertOrgAndProject(t, tdb.DB, ctx)
	agentID := insertRuntimeAgent(t, tdb.DB, ctx, projectID, "reply-agent")

	repo := NewRepository(tdb.DB)
	// A tool pool that resolves no tools keeps the run to a single model turn,
	// which is exactly the "send one message, get one reply" shape under test.
	ae := transportEnforcedExecutor(repo, &capturingToolPool{}, session.InMemoryService())

	var reply strings.Builder
	res, err := ae.Execute(ctx, ExecuteRequest{
		Agent:       &Agent{ID: agentID, ProjectID: projectID, Name: "reply-agent"},
		ProjectID:   projectID,
		UserMessage: "hello",
		StreamCallback: func(ev StreamEvent) {
			if ev.Type == StreamEventTextDelta {
				reply.WriteString(ev.Text)
			}
		},
	})
	require.NoError(t, err, "run should complete without error")
	require.NotNil(t, res)
	require.Equal(t, RunStatusSuccess, res.Status, "a single-turn run against the canned model should succeed")

	// The core contract: the reply stream must carry non-empty answer text, and
	// it must be the canned model's fixed response (proving the stream carried
	// the model's answer, not a synthetic fallback).
	require.NotEmpty(t, reply.String(), "a user message must stream a non-empty assistant reply")
	require.Contains(t, reply.String(), "test-llm deterministic response",
		"the canned model's fixed reply must reach the StreamCallback as answer text")
}
