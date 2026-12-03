package agents

import (
	"errors"
	"fmt"

	"github.com/emergent-company/emergent.memory/pkg/modelref"
)

// ErrInvalidAgentModelRef is the canonical error surfaced by every agent
// model-reference write path (REST create/update, MCP create/update, project
// agent overrides) when model.name is malformed.
var ErrInvalidAgentModelRef = errors.New(`model.name must be in 'provider/model' form (e.g. "deepseek/deepseek-v4-flash", "google/gemini-2.5-flash")`)

// NormalizeAgentModelConfig validates and canonicalizes the model reference on
// an agent definition or override. It is the single funnel for every write path
// that sets Model.Name / Model.Provider, so REST, MCP, and project overrides all
// accept and reject the same references.
//
// Accepted forms:
//   - canonical prefix: {"name":"openai/gpt-4o"}                → name "openai/gpt-4o"
//   - structured slug:  {"name":"gpt-4o","provider":"openai"}   → name "openai/gpt-4o"
//   - no override:      empty name and provider                 → left empty
//
// One canonical representation is stored: Model.Name holds "provider/model" and
// Model.Provider is cleared. A structured provider is folded into the name so
// the executor no longer needs to merge the two fields. A nil config or an
// empty reference is valid ("use the project default").
func NormalizeAgentModelConfig(m *ModelConfig) error {
	if m == nil {
		return nil
	}
	ref, err := modelref.ParseWithProvider(m.Name, m.Provider)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidAgentModelRef, err)
	}
	if ref.IsZero() {
		// No override. Drop a stray provider so the persisted shape is canonical.
		m.Provider = ""
		return nil
	}
	m.Name = ref.String()
	m.Provider = ""
	return nil
}

// healAgentModelRef normalizes a stored model reference in place. A reference
// that cannot be parsed (for example a legacy bare name with no provider
// prefix) is cleared so the agent falls back to the project default instead of
// failing at model construction. Valid references — including the legacy
// structured {name,provider} shape — are canonicalized.
func healAgentModelRef(m *ModelConfig) {
	if m == nil {
		return
	}
	if err := NormalizeAgentModelConfig(m); err != nil {
		m.Name = ""
		m.Provider = ""
	}
}

// canonicalModelRef returns the canonical "provider/model" form of name for a
// runtime path, or an error when name cannot be routed to a provider instance.
//
// Runtime callers use it to drop a stored reference the model factory would
// reject rather than failing the run. kb.agent_runs.model is written twice — at
// enqueue from the invocation override ("provider/model") and, after the model
// is built, from llm.Name() (the provider's own bare id, e.g.
// "deepseek-v4-flash"). A retried run therefore inherits a bare id it cannot
// route. Write paths stay strict through NormalizeAgentModelConfig.
func canonicalModelRef(name string) (string, error) {
	ref, err := modelref.Parse(name)
	if err != nil {
		return "", err
	}
	if ref.IsZero() {
		return "", fmt.Errorf("model reference %q must include both a provider and a model name", name)
	}
	return ref.String(), nil
}

// runModelOverride returns the per-run model override a run record carries, in
// canonical "provider/model" form, or "" when it carries none.
//
// It is the guard on the one inheritance path (#1852): ExecuteWithRun
// copies kb.agent_runs.model into the request when the caller set no model, but
// that column is written with llm.Name() — the provider's own bare id — after
// the model is built. A retried run therefore holds a bare id, and inheriting it
// made model creation fail with "must include a provider prefix", so the work
// the retry was meant to finish was lost. A non-routable value now yields an
// error and the caller falls back to the agent definition or project default.
func runModelOverride(run *AgentRun) (string, error) {
	if run == nil || run.Model == nil || *run.Model == "" {
		return "", nil
	}
	return canonicalModelRef(*run.Model)
}

// FoldAgentModelRef returns a normalized copy of m with any legacy structured
// provider folded into the canonical "provider/model" name and Provider cleared.
// It never mutates m and never errors: a reference that cannot be parsed is
// returned unchanged (as a copy), and nil returns nil.
//
// It is read-side defense in depth for #1465. Every write path funnels through
// NormalizeAgentModelConfig, so newly written rows store the canonical shape.
// But kb.agent_definitions.model was never backfilled, so rows written before
// the invariant shipped can still hold the legacy structured shape
// {"name":"<bare>","provider":"<slug>"} (e.g. the dev `operator` row storing
// {"name":"deepseek-v4-flash","provider":"openai"}). Folding on read makes those
// rows surface the same "provider/model" string as the normalized rows (which
// report the project default reconstructed as provider/model), instead of one
// bare name and one prefixed name in the same list.
func FoldAgentModelRef(m *ModelConfig) *ModelConfig {
	if m == nil {
		return nil
	}
	// Shallow copy: Name/Provider are strings we reassign; the remaining pointer
	// and slice fields are shared but never mutated here, so this is safe.
	out := *m
	ref, err := modelref.ParseWithProvider(m.Name, m.Provider)
	if err != nil || ref.IsZero() {
		// Unparsable (or empty) reference: leave the stored value untouched.
		return &out
	}
	out.Name = ref.String()
	out.Provider = ""
	return &out
}
