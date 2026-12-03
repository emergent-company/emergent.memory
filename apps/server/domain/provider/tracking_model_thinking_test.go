package provider

import (
	"context"
	"iter"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/adk/v2/model"

	"github.com/emergent-company/emergent.memory/pkg/adk"
)

// statefulThinkingModel is a minimal model.LLM that both accepts the toggle and
// reports it — the shape openaiCompatibleModel has, and the shape the merge
// helper needs to tell an operator's explicit choice from the default.
type statefulThinkingModel struct {
	enable *bool
}

func (m *statefulThinkingModel) Name() string { return "stateful-thinking" }

func (m *statefulThinkingModel) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	return func(func(*model.LLMResponse, error) bool) {}
}

func (m *statefulThinkingModel) SetEnableThinking(v *bool) { m.enable = v }

func (m *statefulThinkingModel) ThinkingEnabled() *bool { return m.enable }

// toggleOnlyThinkingModel accepts the toggle but cannot report it, like a
// vendor model that predates ThinkingState.
type toggleOnlyThinkingModel struct {
	enable *bool
}

func (m *toggleOnlyThinkingModel) Name() string { return "toggle-only-thinking" }

func (m *toggleOnlyThinkingModel) GenerateContent(context.Context, *model.LLMRequest, bool) iter.Seq2[*model.LLMResponse, error] {
	return func(func(*model.LLMResponse, error) bool) {}
}

func (m *toggleOnlyThinkingModel) SetEnableThinking(v *bool) { m.enable = v }

// Compile-time guard: production hands out *TrackingModel, and adk.DisableThinking
// must be able to read an explicit setting through it. Without this delegation
// the helper silently overrules an operator who asked for thinking — the exact
// failure adk.ThinkingState exists to prevent (#1833).
var _ adk.ThinkingState = (*TrackingModel)(nil)

// TestTrackingModel_DelegatesThinkingState is the seam assertion: a wrapped
// model must stay readable, and the composed helper must then leave the
// operator's explicit "on" alone.
func TestTrackingModel_DelegatesThinkingState(t *testing.T) {
	on := true
	inner := &statefulThinkingModel{enable: &on}
	tm := NewTrackingModel(inner, nopUsageRecorder{}, "deepseek", "openai", slog.New(slog.DiscardHandler))

	require.NotNil(t, tm.ThinkingEnabled(), "TrackingModel must report the inner setting")
	require.True(t, *tm.ThinkingEnabled())

	adk.DisableThinking(tm)

	require.NotNil(t, inner.enable)
	require.True(t, *inner.enable, "an explicit true must survive through the wrapper")
}

// TestTrackingModel_ReportsNoPreferenceWithoutAStateReporter pins the fallback:
// an inner model that cannot report yields nil (no preference), so the helper
// still disables it through the setter rather than skipping the opt-out.
func TestTrackingModel_ReportsNoPreferenceWithoutAStateReporter(t *testing.T) {
	inner := &toggleOnlyThinkingModel{}
	tm := NewTrackingModel(inner, nopUsageRecorder{}, "generic", "openai", slog.New(slog.DiscardHandler))

	require.Nil(t, tm.ThinkingEnabled())

	adk.DisableThinking(tm)

	require.NotNil(t, inner.enable, "the toggle must still reach the inner model")
	require.False(t, *inner.enable)
}
