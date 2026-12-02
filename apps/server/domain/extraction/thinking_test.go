package extraction

import (
	"context"
	"iter"
	"log/slog"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// toggleRecordingLLM answers with a canned JSON body and records every explicit
// thinking setting, so a test can prove a caller opted out of chain-of-thought.
type toggleRecordingLLM struct {
	response string
	calls    []*bool
}

func (m *toggleRecordingLLM) Name() string { return "toggle-recorder" }

func (m *toggleRecordingLLM) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{Content: genai.NewContentFromText(m.response, "model")}, nil)
	}
}

func (m *toggleRecordingLLM) SetEnableThinking(v *bool) { m.calls = append(m.calls, v) }

// assertDisabledOnce checks a caller asked for thinking off exactly once.
func assertDisabledOnce(t *testing.T, m *toggleRecordingLLM) {
	t.Helper()
	if len(m.calls) != 1 {
		t.Fatalf("thinking set %d times, want exactly once", len(m.calls))
	}
	if m.calls[0] == nil || *m.calls[0] {
		t.Fatalf("thinking set to %v, want an explicit false", m.calls[0])
	}
}

// TestMergeJudgeDisablesThinking pins that the merge judge asks for a closed
// JSON verdict rather than a reasoning pass that would consume its output budget
// (#1833).
func TestMergeJudgeDisablesThinking(t *testing.T) {
	rec := &toggleRecordingLLM{response: `{"same_entity":true,"confidence":0.92,"preferred_version":"source"}`}
	j := NewMergeJudge(
		&reconcileTestModelFactory{llm: rec},
		&reconcileTestResolver{model: "test/decision-model"},
		slog.Default(),
	)

	if _, err := j.JudgeSameEntity(context.Background(), mergeJudgeTestRequest()); err != nil {
		t.Fatalf("JudgeSameEntity: %v", err)
	}
	assertDisabledOnce(t, rec)
}

// TestConflictReconcilerDisablesThinking is the reconciler half of the same
// contract: it asks for one JSON object of resolved values.
func TestConflictReconcilerDisablesThinking(t *testing.T) {
	rec := &toggleRecordingLLM{response: `{"job_title":"Waitress at Central Perk"}`}
	r := NewConflictReconciler(
		&reconcileTestModelFactory{llm: rec},
		&reconcileTestResolver{model: "test/test-model"},
		slog.Default(),
	)

	if _, _, err := r.Reconcile(context.Background(), reconcileTestRequest()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	assertDisabledOnce(t, rec)
}
