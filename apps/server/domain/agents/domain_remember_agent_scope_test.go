package agents

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestDomainRememberAgentPromptDeclaresDecisionScopeFields pins the #2030 fix
// for auto-created packs: when the remember agent lists types for a new pack, a
// rule-like type must carry slots for scope, decider, start date and reason.
func TestDomainRememberAgentPromptDeclaresDecisionScopeFields(t *testing.T) {
	for _, want := range []string{
		"scope (who/what it applies",
		"decided_by",
		"applies_from",
		"reason",
		"exceptions",
	} {
		assert.Contains(t, domainRememberAgentSystemPrompt, want)
	}
}
