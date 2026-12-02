package adk

import "google.golang.org/adk/v2/model"

// DisableThinking asks a model to stop emitting chain-of-thought, when it
// supports the toggle, and leaves any model that does not untouched.
//
// The provider layer's default turns thinking off only when a request carries
// tools (see applyThinkingToggle): a tool-less request is assumed to want a
// reasoning pass. That assumption is wrong for the JSON-shaping jobs — the
// reasoning is written into the response content and consumes the output
// budget, so the JSON is cut off before it closes. Measured on type discovery
// (deepseek-v4-flash, 8192-token cap): 33k of a 35k-character response was
// chain-of-thought and the array ended after four types (#1790). The discovery
// and extraction calls opt out explicitly, and this is the one helper they
// share so the contract cannot drift between them.
//
// The model may be wrapped (e.g. provider.TrackingModel), which implements the
// toggle by delegating to the model it wraps.
//
// An explicit setting already on the model wins: if an operator turned thinking
// on for this job (a ModelWrapper, a per-definition toggle), the reasoning is
// what they asked for and this helper does not silently overrule it. The opt-out
// is a default for jobs that have no opinion, not a mandate.
func DisableThinking(llm model.LLM) {
	tc, ok := llm.(ThinkingConfigurator)
	if !ok {
		return
	}
	if st, ok := llm.(ThinkingState); ok && st.ThinkingEnabled() != nil {
		return
	}
	off := false
	tc.SetEnableThinking(&off)
}

// ThinkingState is implemented alongside ThinkingConfigurator by models that
// report their current setting. A nil value means "no explicit preference" (the
// per-request default applies); a non-nil value is a deliberate choice, and
// DisableThinking leaves it alone.
type ThinkingState interface {
	ThinkingEnabled() *bool
}
