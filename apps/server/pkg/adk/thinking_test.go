package adk

import (
	"testing"

	"google.golang.org/adk/v2/model"
)

// TestDisableThinking_SetsTheOptOut pins the helper the discovery and
// extraction jobs share: an explicit "off" reaches the model that owns the
// toggle, so its request carries the vendor's disable field rather than a
// reasoning pass that consumes the output budget (#1790, #1833).
func TestDisableThinking_SetsTheOptOut(t *testing.T) {
	m := &openaiCompatibleModel{modelName: "deepseek-v4-flash"}

	DisableThinking(m)

	if m.enableThinking == nil {
		t.Fatal("enableThinking = nil, want an explicit false")
	}
	if *m.enableThinking {
		t.Fatal("enableThinking = true, want false")
	}
}

// TestDisableThinking_LeavesNonReasoningModelsAlone pins the other half of the
// contract: a model without the toggle (e.g. Gemini) is passed through rather
// than treated as an error, because the caller cannot know which provider it
// is talking to.
func TestDisableThinking_LeavesNonReasoningModelsAlone(t *testing.T) {
	m := newTestModel("test-model", TestLLMResponse{Final: "ok"})

	DisableThinking(m) // must not panic or change anything
}

// TestDisableThinking_KeepsAnExplicitChoice pins that the opt-out is a default,
// not a mandate: an operator (or a ModelWrapper, as the classifier's live test
// uses) that turned thinking ON keeps it on. Otherwise this helper would
// silently neuter a deliberate setting at every JSON site.
func TestDisableThinking_KeepsAnExplicitChoice(t *testing.T) {
	on := true
	m := &openaiCompatibleModel{modelName: "deepseek-v4-flash", enableThinking: &on}

	DisableThinking(m)

	if m.enableThinking == nil || !*m.enableThinking {
		t.Fatal("enableThinking was overridden; an explicit true must win")
	}
}

// TestDisableThinking_LeavesAGradedReasoningEffortAlone pins the other explicit
// signal: a graded reasoning effort means the caller wants thinking, and
// applyThinkingToggle would send the disable field *and* the effort if this
// helper set false. Reporting the effort as an explicit choice keeps them
// consistent.
func TestDisableThinking_LeavesAGradedReasoningEffortAlone(t *testing.T) {
	m := &openaiCompatibleModel{modelName: "gpt-5", reasoningEffort: "max"}

	DisableThinking(m)

	if m.enableThinking != nil {
		t.Fatalf("enableThinking = %v, want nil beside a graded effort", *m.enableThinking)
	}
}

// TestDisableThinking_AppliesWithoutAStateReporter pins the fallback: a model
// that can be toggled but cannot report its setting is still disabled, because
// nothing on it says the caller asked otherwise.
type toggleOnlyModel struct {
	model.LLM
	got *bool
}

func (m *toggleOnlyModel) SetEnableThinking(v *bool) { m.got = v }

func TestDisableThinking_AppliesWithoutAStateReporter(t *testing.T) {
	m := &toggleOnlyModel{}

	DisableThinking(m)

	if m.got == nil || *m.got {
		t.Fatalf("SetEnableThinking(%v), want an explicit false", m.got)
	}
}
