package agents

import (
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestParseWorkClaimAction pins the claim-action vocabulary: the three verbs
// are accepted case-insensitively with surrounding whitespace, and nothing else
// is. A rule spelling an action that will never run must fail validation rather
// than silently do nothing.
func TestParseWorkClaimAction(t *testing.T) {
	cases := map[string]WorkClaimAction{
		"take":     WorkClaimActionTake,
		" HOLD ":   WorkClaimActionHold,
		"Hand_Off": WorkClaimActionHandOff,
	}
	for raw, want := range cases {
		got, ok := ParseWorkClaimAction(raw)
		require.True(t, ok, "ParseWorkClaimAction(%q)", raw)
		require.Equal(t, want, got)
	}
	for _, raw := range []string{"", "grab", "release", "take_if_free"} {
		if _, ok := ParseWorkClaimAction(raw); ok {
			t.Fatalf("ParseWorkClaimAction(%q) accepted an unknown action", raw)
		}
	}
}

// TestAllowsClaimAction pins the per-rule allowlist: an absent rule or an empty
// list grants nothing (the automatic claim is outside this surface), and each
// listed action is granted independently.
func TestAllowsClaimAction(t *testing.T) {
	var absent *AgentObjectRule
	require.False(t, absent.AllowsClaimAction(WorkClaimActionTake))
	require.False(t, absent.HasClaimActions())

	empty := &AgentObjectRule{}
	require.False(t, empty.AllowsClaimAction(WorkClaimActionTake))
	require.False(t, empty.HasClaimActions())

	rule := &AgentObjectRule{ClaimActions: []WorkClaimAction{WorkClaimActionTake, " HOLD "}}
	require.True(t, rule.HasClaimActions())
	require.True(t, rule.AllowsClaimAction(WorkClaimActionTake))
	require.True(t, rule.AllowsClaimAction(WorkClaimActionHold))
	require.False(t, rule.AllowsClaimAction(WorkClaimActionHandOff))
}

// TestValidateWorkRulesClaimActions proves validation canonicalizes the stored
// vocabulary and rejects unknown or duplicate actions.
func TestValidateWorkRulesClaimActions(t *testing.T) {
	def := func(actions ...WorkClaimAction) *AgentDefinition {
		return &AgentDefinition{WorkConfig: AgentWorkConfig{ObjectRules: []AgentObjectRule{{
			ObjectType:   "Bug",
			ClaimActions: actions,
		}}}}
	}

	valid := def(" Take ", WorkClaimActionHandOff)
	require.NoError(t, ValidateWorkRules(valid, nil))
	require.Equal(t, WorkClaimActionTake, valid.WorkConfig.ObjectRules[0].ClaimActions[0],
		"validation must store the canonical vocabulary")

	require.Error(t, ValidateWorkRules(def("grab"), nil), "unknown claim action must be rejected")
	require.Error(t, ValidateWorkRules(def(WorkClaimActionTake, "take"), nil), "duplicate claim action must be rejected")
}

func TestBuildWorkClaimTool(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tool, err := BuildWorkClaimTool(WorkToolDeps{
		Repo:              nil,
		Logger:            log,
		ProjectID:         "p-1",
		CanonicalID:       "c-1",
		SubjectObjectType: "Bug",
		Terminator:        &WorkTerminatorState{},
	})
	require.NoError(t, err)
	require.NotNil(t, tool)
	require.Equal(t, ToolNameWorkClaim, tool.Name())
}
