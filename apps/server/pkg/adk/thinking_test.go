package adk

import "testing"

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
