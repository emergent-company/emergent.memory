package agents

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNotifyAgentDisabledSkip fans the skip out to every registered listener and
// is nil-safe, matching the budget-park listener it sits beside.
func TestNotifyAgentDisabledSkip(t *testing.T) {
	repo := &Repository{}
	var got []AgentDisabledSkipEvent
	repo.AddAgentDisabledSkipListener(func(_ context.Context, ev AgentDisabledSkipEvent) {
		got = append(got, ev)
	})
	repo.AddAgentDisabledSkipListener(nil) // ignored

	repo.NotifyAgentDisabledSkip(context.Background(), AgentDisabledSkipEvent{ProjectID: "p", RunID: "r"})
	require.Len(t, got, 1)
	require.Equal(t, "r", got[0].RunID)

	var nilRepo *Repository
	nilRepo.NotifyAgentDisabledSkip(context.Background(), AgentDisabledSkipEvent{ProjectID: "p"})
	nilRepo.AddAgentDisabledSkipListener(func(context.Context, AgentDisabledSkipEvent) {})
}
