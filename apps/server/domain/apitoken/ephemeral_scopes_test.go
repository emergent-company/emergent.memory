package apitoken

import (
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// ephemeralReadOnlyScopes is the capability boundary for a credential-denying
// agent run: the sandbox can read through the API but must not be able to start
// a run or mutate the graph with its MEMORY_ACCOUNT_API_KEY (issue #1402).
//
// The expected set is a literal, not derived from the implementation, so a
// scope added to the read-only mint must be reviewed here.
func TestEphemeralReadOnlyScopes(t *testing.T) {
	want := map[string]bool{
		"data:read":      true,
		"schema:read":    true,
		"agents:read":    true,
		"projects:read":  true,
		"graph:read":     true,
		"branches:read":  true,
		"search":         true,
		"journal:read":   true,
		"skills:read":    true,
		"documents:read": true,
	}

	if len(ephemeralReadOnlyScopes) != len(want) {
		t.Fatalf("read-only scopes = %v, want exactly the %d read scopes", ephemeralReadOnlyScopes, len(want))
	}
	full := make(map[string]bool, len(ephemeralScopes))
	for _, scope := range ephemeralScopes {
		full[scope] = true
	}
	for _, scope := range ephemeralReadOnlyScopes {
		if !want[scope] {
			t.Errorf("read-only scope %q is not in the reviewed read-only set", scope)
		}
		if !full[scope] {
			t.Errorf("read-only scope %q is outside the ephemeral ceiling", scope)
		}
	}
	for scope := range want {
		found := false
		for _, got := range ephemeralReadOnlyScopes {
			if got == scope {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("read-only scopes = %v, want %q", ephemeralReadOnlyScopes, scope)
		}
	}

	// Every expanded scope must be read-only too: auth expansion must not turn
	// data:read into a write, and no platform or reserved marker may appear.
	for _, scope := range ephemeralReadOnlyScopes {
		for expanded := range auth.ExpandScopes([]string{scope}) {
			if strings.HasSuffix(expanded, ":write") || expanded == "schema:migrate" {
				t.Errorf("scope %q expands to write capability %q", scope, expanded)
			}
			if expanded == "admin" || expanded == "admin:all" || expanded == "mcp:admin" {
				t.Errorf("scope %q expands to platform capability %q", scope, expanded)
			}
			if expanded == agentCallScope || expanded == shareAgentChatScope || expanded == deviceAPIScope || expanded == webhookTriggerScope {
				t.Errorf("scope %q expands to reserved marker %q", scope, expanded)
			}
		}
	}
}
