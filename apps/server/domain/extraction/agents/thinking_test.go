package agents

import (
	"context"
	"errors"
	"iter"
	"testing"

	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

// thinkingRecordingLLM records every explicit thinking setting, which is what
// the extraction agents must apply before they ask for JSON.
type thinkingRecordingLLM struct {
	calls []*bool
}

func (m *thinkingRecordingLLM) Name() string { return "thinking-recorder" }

func (m *thinkingRecordingLLM) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		yield(&model.LLMResponse{Content: genai.NewContentFromText("{}", "model")}, nil)
	}
}

func (m *thinkingRecordingLLM) SetEnableThinking(v *bool) { m.calls = append(m.calls, v) }

type fakeModelCreator struct {
	llm model.LLM
	err error
}

func (f fakeModelCreator) CreateModel(context.Context) (model.LLM, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.llm, nil
}

// TestCreateExtractionModel_DisablesThinking pins the shared creation path the
// four agent factories use: the model comes back with an explicit "off", not
// with the provider's tool-less default (thinking on), because these agents ask
// for JSON rather than analysis (#1833).
func TestCreateExtractionModel_DisablesThinking(t *testing.T) {
	rec := &thinkingRecordingLLM{}

	llm, err := createExtractionModel(context.Background(), fakeModelCreator{llm: rec})
	if err != nil {
		t.Fatalf("createExtractionModel: %v", err)
	}
	if llm != model.LLM(rec) {
		t.Fatalf("model = %v, want the factory's model", llm)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("thinking set %d times, want exactly once", len(rec.calls))
	}
	if rec.calls[0] == nil || *rec.calls[0] {
		t.Fatalf("thinking set to %v, want an explicit false", rec.calls[0])
	}
}

// TestCreateExtractionModel_ReturnsFactoryError pins that a factory failure is
// reported rather than swallowed so a caller cannot run an agent with no model.
func TestCreateExtractionModel_ReturnsFactoryError(t *testing.T) {
	want := errors.New("no provider")

	_, err := createExtractionModel(context.Background(), fakeModelCreator{err: want})
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}
