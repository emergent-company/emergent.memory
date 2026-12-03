package agents

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/pkg/adk"
)

// These tests pin the ExecuteWithRun call site that applies the per-run model
// override (#1852/#1857). TestRunModelOverride pins runModelOverride itself, so
// deleting the call site left every test green while restoring the original
// failure: a retried run whose row holds llm.Name() (a bare provider id) was
// inherited verbatim and model creation failed with "must include a provider
// prefix", losing the work the retry was meant to finish.
//
// The harness drives the real ExecuteWithRun entry point with the package's
// statement-capturing repository. The empty model factory fails the pipeline at
// model construction, which is exactly the failure mode under test; the model
// the executor persisted on the run row before that failure is what we assert.
func TestExecuteWithRun_DoesNotInheritNonRoutableRunModel(t *testing.T) {
	rootDriver.reset()
	repo := newRootCaptureRepository(t)
	ae := &AgentExecutor{
		repo:         repo,
		modelFactory: adk.NewModelFactory(&config.LLMConfig{}, testAgentLogger(), nil, nil, nil),
		safeguards:   config.AgentSafeguardsConfig{ExecutionEnabled: true},
		log:          testAgentLogger(),
	}

	run := &AgentRun{ID: "run-1", Status: RunStatusRunning, Model: ptrString("deepseek-v4-flash")}
	def := &AgentDefinition{
		ID:    "def-1",
		Name:  "test-agent",
		Model: &ModelConfig{Name: "openai/gpt-4o"},
	}

	result, err := ae.ExecuteWithRun(context.Background(), run, ExecuteRequest{
		AgentDefinition: def,
		ProjectID:       "proj-1",
		OrgID:           "org-1",
		UserMessage:     "hello",
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	got, ok := firstUpdateRunModelValue(t, rootDriver)
	require.True(t, ok, "ExecuteWithRun must persist the resolved model on the run row: %v", rootDriver.queriesCopy())
	assert.Equal(t, "openai/gpt-4o", got,
		"a bare run-row model must not override the agent definition; inheriting it restores #1852")
}

// TestExecuteWithRun_InheritsRoutableRunModel is the positive half of the same
// call site: a routable run-row override still wins over the definition, so the
// guard does not silently drop a legitimate per-run model.
func TestExecuteWithRun_InheritsRoutableRunModel(t *testing.T) {
	rootDriver.reset()
	repo := newRootCaptureRepository(t)
	ae := &AgentExecutor{
		repo:         repo,
		modelFactory: adk.NewModelFactory(&config.LLMConfig{}, testAgentLogger(), nil, nil, nil),
		safeguards:   config.AgentSafeguardsConfig{ExecutionEnabled: true},
		log:          testAgentLogger(),
	}

	run := &AgentRun{ID: "run-1", Status: RunStatusRunning, Model: ptrString("openai/gpt-4o-mini")}
	def := &AgentDefinition{
		ID:    "def-1",
		Name:  "test-agent",
		Model: &ModelConfig{Name: "google/gemini-2.5-flash"},
	}

	result, err := ae.ExecuteWithRun(context.Background(), run, ExecuteRequest{
		AgentDefinition: def,
		ProjectID:       "proj-1",
		OrgID:           "org-1",
		UserMessage:     "hello",
	})
	require.NoError(t, err)
	require.NotNil(t, result)

	got, ok := firstUpdateRunModelValue(t, rootDriver)
	require.True(t, ok, "ExecuteWithRun must persist the resolved model on the run row: %v", rootDriver.queriesCopy())
	assert.Equal(t, "openai/gpt-4o-mini", got,
		"a routable run-row override must still take precedence over the definition")
}

// firstUpdateRunModelValue returns the first value bound by an
// UPDATE kb.agent_runs ... SET model = ? statement, in execution order. The
// executor writes the resolved request model there before the pipeline starts,
// so it is the observable outcome of the inheritance rules even when the run
// later fails at model construction.
func firstUpdateRunModelValue(t *testing.T, d *rootCaptureDriver) (string, bool) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, q := range d.queries {
		if !strings.Contains(q, `UPDATE "kb"."agent_runs"`) {
			continue
		}
		// Bun inlines string literals for this dialect; read the value from
		// the statement text rather than the (empty) bound-argument list.
		const marker = "SET model = '"
		at := strings.Index(q, marker)
		if at < 0 {
			continue
		}
		rest := q[at+len(marker):]
		end := strings.Index(rest, "'")
		if end < 0 {
			continue
		}
		return rest[:end], true
	}
	// Fallback for a dialect that binds the value as a placeholder.
	for i, q := range d.queries {
		if !strings.Contains(q, `UPDATE "kb"."agent_runs"`) {
			continue
		}
		if !strings.Contains(q, "model = ") && !strings.Contains(q, `"model" = `) {
			continue
		}
		for _, nv := range d.args[i] {
			if s, ok := nv.Value.(string); ok {
				return s, true
			}
		}
	}
	return "", false
}

func ptrString(s string) *string { return &s }
