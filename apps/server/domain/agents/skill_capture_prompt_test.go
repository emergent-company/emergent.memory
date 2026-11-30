package agents

import (
	"context"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/domain/skills"
)

// staticCaptureConfigReader serves one fixed project capture policy.
type staticCaptureConfigReader struct {
	cfg *skills.ProjectSkillCaptureConfig
}

func (r staticCaptureConfigReader) SkillCaptureConfigForProject(context.Context, string) (*skills.ProjectSkillCaptureConfig, error) {
	return r.cfg, nil
}

func TestSkillCapturePromptGatedOnToolSet(t *testing.T) {
	t.Setenv(skills.EnvSkillCaptureDisabled, "")
	newExecutor := func(mode string) *AgentExecutor {
		return &AgentExecutor{projectCapture: staticCaptureConfigReader{
			cfg: &skills.ProjectSkillCaptureConfig{Mode: mode},
		}}
	}
	req := ExecuteRequest{
		ProjectID:       "project-1",
		AgentDefinition: &AgentDefinition{Name: "Coding Agent"},
	}

	t.Run("no skill write tools emits nothing", func(t *testing.T) {
		ae := newExecutor(skills.SkillCaptureSuggest)
		got := ae.skillCapturePrompt(context.Background(), req, []string{"workspace_bash", "workspace_read"})
		if got != "" {
			t.Fatalf("skillCapturePrompt() = %q, want empty when the run has no skill write tools", got)
		}
	})

	t.Run("only the resolved tools are named", func(t *testing.T) {
		ae := newExecutor(skills.SkillCaptureSuggest)
		got := ae.skillCapturePrompt(context.Background(), req, []string{"skill-create", "skill-list"})
		if !strings.Contains(got, "`skill-create`") {
			t.Fatalf("skillCapturePrompt() = %q, want skill-create named", got)
		}
		if strings.Contains(got, "`skill-patch`") {
			t.Fatalf("skillCapturePrompt() = %q, must not name skill-patch when it is unavailable", got)
		}
		if strings.Contains(got, "human reviews every proposal") {
			t.Fatalf("skillCapturePrompt() = %q, must not claim the write tools are reviewed", got)
		}
	})

	t.Run("both tools are named when both are resolved", func(t *testing.T) {
		ae := newExecutor(skills.SkillCaptureAuto)
		got := ae.skillCapturePrompt(context.Background(), req, []string{"skill-create", "skill-patch"})
		for _, want := range []string{"## Skill capture", "`skill-create`", "`skill-patch`", "`coding-agent.`"} {
			if !strings.Contains(got, want) {
				t.Fatalf("skillCapturePrompt() = %q, want it to contain %q", got, want)
			}
		}
	})

	t.Run("capture off emits nothing even with the tools", func(t *testing.T) {
		ae := newExecutor(skills.SkillCaptureOff)
		got := ae.skillCapturePrompt(context.Background(), req, []string{"skill-create", "skill-patch"})
		if got != "" {
			t.Fatalf("skillCapturePrompt() = %q, want empty when capture is off", got)
		}
	})

	t.Run("no project policy emits nothing", func(t *testing.T) {
		ae := &AgentExecutor{}
		got := ae.skillCapturePrompt(context.Background(), req, []string{"skill-create", "skill-patch"})
		if got != "" {
			t.Fatalf("skillCapturePrompt() = %q, want empty without a project policy", got)
		}
	})
}
