package agents

import (
	"strings"
	"testing"
)

// TestCLIAssistantPromptTeachesHandCreateContract guards the CLI reference in
// the cli-assistant-agent system prompt against regressing to the pre-#1399
// `graph objects create --key` contract (issue #1427). The prompt is what
// teaches the agent which CLI calls to emit, so a stale example makes an agent
// fail the moment it hand-creates an object.
func TestCLIAssistantPromptTeachesHandCreateContract(t *testing.T) {
	for _, line := range strings.Split(cliAssistantAgentSystemPrompt, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "memory graph objects create ") {
			continue
		}
		if strings.Contains(trimmed, "--key") {
			t.Errorf("cli-assistant prompt teaches the removed --key flag: %q", trimmed)
		}
		if !strings.Contains(trimmed, "--name") && !strings.Contains(trimmed, "--help") {
			t.Errorf("cli-assistant prompt create example must carry --name: %q", trimmed)
		}
	}
}
