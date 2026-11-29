package agents

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// newInterruptedSession creates an in-memory ADK session seeded with evs.
func newInterruptedSession(t *testing.T, svc session.Service, sessionID string, evs ...*session.Event) session.Session {
	t.Helper()
	ctx := context.Background()
	createResp, err := svc.Create(ctx, &session.CreateRequest{
		AppName:   "agents",
		UserID:    "system",
		SessionID: sessionID,
	})
	require.NoError(t, err)
	for _, ev := range evs {
		require.NoError(t, svc.AppendEvent(ctx, createResp.Session, ev))
	}
	getResp, err := svc.Get(ctx, &session.GetRequest{
		AppName:   "agents",
		UserID:    "system",
		SessionID: sessionID,
	})
	require.NoError(t, err)
	require.NotNil(t, getResp.Session)
	return getResp.Session
}

func reloadInterruptedSession(t *testing.T, svc session.Service, sessionID string) session.Session {
	t.Helper()
	getResp, err := svc.Get(context.Background(), &session.GetRequest{
		AppName:   "agents",
		UserID:    "system",
		SessionID: sessionID,
	})
	require.NoError(t, err)
	require.NotNil(t, getResp.Session)
	return getResp.Session
}

func modelFunctionCallEvent(ctx context.Context, id, name string) *session.Event {
	ev := session.NewEvent(ctx, "")
	ev.Author = "tester"
	ev.LLMResponse = model.LLMResponse{Content: &genai.Content{
		Role: "model",
		Parts: []*genai.Part{{
			FunctionCall: &genai.FunctionCall{ID: id, Name: name, Args: map[string]any{"path": "notes.md"}},
		}},
	}}
	return ev
}

func toolResponseEvent(ctx context.Context, author, id, name string) *session.Event {
	ev := session.NewEvent(ctx, "")
	ev.Author = author
	ev.LLMResponse = model.LLMResponse{Content: &genai.Content{
		Role: "user",
		Parts: []*genai.Part{{
			FunctionResponse: &genai.FunctionResponse{ID: id, Name: name, Response: map[string]any{"ok": true}},
		}},
	}}
	return ev
}

// A transcript cut off after a tool call has no response for it, which every
// provider rejects. The resume path must append exactly one synthetic response
// saying the outcome is unknown — and must not re-run the call.
func TestCloseInterruptedToolCalls_ClosesOpenCall(t *testing.T) {
	ctx := context.Background()
	svc := session.InMemoryService()
	ae := &AgentExecutor{sessionService: svc, log: testAgentLogger()}

	const sessionID = "interrupted-session"
	newInterruptedSession(t, svc, sessionID,
		modelFunctionCallEvent(ctx, "fc-open", "read_file"),
	)
	sess := reloadInterruptedSession(t, svc, sessionID)
	before := sess.Events().Len()

	require.NoError(t, ae.closeInterruptedToolCalls(ctx, sess, "tester", "run-1"))

	after := reloadInterruptedSession(t, svc, sessionID)
	require.Equal(t, before+1, after.Events().Len(), "one synthetic tool-response event is appended")

	last := after.Events().At(after.Events().Len() - 1)
	require.NotNil(t, last.Content)
	require.Len(t, last.Content.Parts, 1)
	resp := last.Content.Parts[0].FunctionResponse
	require.NotNil(t, resp)
	require.Equal(t, "fc-open", resp.ID)
	require.Equal(t, "read_file", resp.Name)
	require.Equal(t, "interrupted", resp.Response["error"])
	require.Contains(t, resp.Response["detail"], "NOT re-run")
}

// Only the calls left open get a response; answered calls are not touched and
// no event is appended when nothing is open.
func TestCloseInterruptedToolCalls_LeavesAnsweredCallsAlone(t *testing.T) {
	ctx := context.Background()
	svc := session.InMemoryService()
	ae := &AgentExecutor{sessionService: svc, log: testAgentLogger()}

	const sessionID = "answered-session"
	newInterruptedSession(t, svc, sessionID,
		modelFunctionCallEvent(ctx, "fc-done", "read_file"),
		toolResponseEvent(ctx, "tester", "fc-done", "read_file"),
	)
	sess := reloadInterruptedSession(t, svc, sessionID)
	before := sess.Events().Len()

	require.NoError(t, ae.closeInterruptedToolCalls(ctx, sess, "tester", "run-2"))

	after := reloadInterruptedSession(t, svc, sessionID)
	require.Equal(t, before, after.Events().Len(), "a fully answered transcript is untouched")
}

// A session with several calls in flight (parallel tool calls) gets one
// response per call, in a deterministic order.
func TestCloseInterruptedToolCalls_ClosesEveryParallelCall(t *testing.T) {
	ctx := context.Background()
	svc := session.InMemoryService()
	ae := &AgentExecutor{sessionService: svc, log: testAgentLogger()}

	const sessionID = "parallel-session"
	ev := session.NewEvent(ctx, "")
	ev.Author = "tester"
	ev.LLMResponse = model.LLMResponse{Content: &genai.Content{
		Role: "model",
		Parts: []*genai.Part{
			{FunctionCall: &genai.FunctionCall{ID: "fc-b", Name: "write_file"}},
			{FunctionCall: &genai.FunctionCall{ID: "fc-a", Name: "read_file"}},
		},
	}}
	newInterruptedSession(t, svc, sessionID, ev)
	sess := reloadInterruptedSession(t, svc, sessionID)

	require.NoError(t, ae.closeInterruptedToolCalls(ctx, sess, "tester", "run-3"))

	after := reloadInterruptedSession(t, svc, sessionID)
	last := after.Events().At(after.Events().Len() - 1)
	require.Len(t, last.Content.Parts, 2)
	require.Equal(t, "fc-a", last.Content.Parts[0].FunctionResponse.ID)
	require.Equal(t, "fc-b", last.Content.Parts[1].FunctionResponse.ID)
}

// The continuation turn tells the model what happened and keeps the original
// task available, so a run whose session never persisted still has its
// instructions.
func TestInterruptedRunContinuationMessage(t *testing.T) {
	msg := interruptedRunContinuationMessage("Triage the failing build")
	require.Contains(t, msg, "server restarted")
	require.Contains(t, msg, "NOT re-run")
	require.Contains(t, msg, "Do not start the task over")
	require.Contains(t, msg, "Triage the failing build")
}
