package agents

import (
	"context"
	"strings"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool/toolconfirmation"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/sandbox"
)

func TestRewriteRTKCommand(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"ls -la", "rtk ls -la"},
		{"find . -name main.go", "rtk find . -name main.go"},
		{"find . -name '*.go'", "find . -name '*.go'"},
		{"grep foo bar.go", "rtk grep foo bar.go"},
		{"rg TODO", "rtk rg TODO"},
		{"git status", "rtk git status"},
		{"git diff HEAD", "rtk git diff HEAD"},
		{"git log --oneline -5", "rtk git log --oneline -5"},
		// The `cd <dir> && ` wrapper the coding agent actually writes.
		{"cd /workspace && grep -rn foo .", "cd /workspace && rtk grep -rn foo ."},
		{"cd /workspace && ls -la", "cd /workspace && rtk ls -la"},
		{"cd /workspace && git status", "cd /workspace && rtk git status"},
		{"cd /workspace && cd /tmp && grep foo .", "cd /workspace && cd /tmp && grep foo ."},
		// Not eligible: writes, arbitrary commands, shell metacharacters, quoting.
		{"git commit -m x", "git commit -m x"},
		{"go test ./...", "go test ./..."},
		{"cat file", "cat file"},
		{"ls | head", "ls | head"},
		{"grep foo | wc -l", "grep foo | wc -l"},
		{"ls *.go", "rtk ls *.go"},
		{"", ""},
		// The wrapper never weakens the guard on its tail.
		{"cd /workspace && grep -rn foo . | head -20", "cd /workspace && grep -rn foo . | head -20"},
		{"cd /workspace && go test ./...", "cd /workspace && go test ./..."},
		{"cd /workspace && git commit -m \"x\"", "cd /workspace && git commit -m \"x\""},
		{"cd /workspace; grep foo .", "cd /workspace; grep foo ."},
		{"cd /workspace && grep foo $HOME", "cd /workspace && grep foo $HOME"},
		{"cd /workspace && grep foo . > out.txt", "cd /workspace && grep foo . > out.txt"},
		// A directory carrying metacharacters keeps the command untouched.
		{"cd /work space && grep foo .", "cd /work space && grep foo ."},
		{"cd /workspace|tmp && grep foo .", "cd /workspace|tmp && grep foo ."},
		{"cd /workspace\" && grep foo .", "cd /workspace\" && grep foo ."},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, rewriteRTKCommand(c.in), "rewrite %q", c.in)
	}
}

// bashToolTestContext is an agent.Context double for invoking workspace_bash.
// Only ToolConfirmation is used by functiontool.Run; the strict mock makes any
// other unexpected call fail loudly.
type bashToolTestContext struct {
	*agent.StrictContextMock
}

func (bashToolTestContext) ToolConfirmation() *toolconfirmation.ToolConfirmation {
	return nil
}

func TestBashTool_RTKProxyRewritesCdWrapper(t *testing.T) {
	provider := newTestProvider()
	tool, err := buildBashTool(WorkspaceToolDeps{
		Provider:   provider,
		ProviderID: "test-123",
		Config:     &sandbox.AgentSandboxConfig{Enabled: true, OutputProxy: sandbox.OutputProxyRTK},
	})
	require.NoError(t, err)

	runner, ok := tool.(interface {
		Run(agent.Context, any) (map[string]any, error)
	})
	require.True(t, ok, "bash tool should be runnable")

	mock := agent.NewStrictContextMock(t.Context())
	_, err = runner.Run(bashToolTestContext{StrictContextMock: &mock}, map[string]any{
		"command": "cd /workspace && grep -rn foo .",
	})
	require.NoError(t, err)
	require.NotNil(t, provider.lastExecReq)
	assert.Equal(t, "cd /workspace && rtk grep -rn foo .", provider.lastExecReq.Command)
}

// TestBashTool_ExitCodeIsJSONNumber pins the result type the model and the
// e2e assertions see: functiontool marshals the handler's map to JSON and back,
// so numeric fields arrive as float64, never as int. Asserting an int here is
// what made TestAgentRunExecutesMaterialisedSkillScript fail on Docker runners
// only (int(0) != float64(0)); this test keeps that contract observable in the
// Docker-free unit suite.
func TestBashTool_ExitCodeIsJSONNumber(t *testing.T) {
	for _, exitCode := range []int{0, 2} {
		provider := newTestProvider()
		provider.execResult = &sandbox.ExecResult{ExitCode: exitCode, Stdout: "ok"}

		tl, err := buildBashTool(WorkspaceToolDeps{
			Provider:   provider,
			ProviderID: "test-123",
			Config:     &sandbox.AgentSandboxConfig{Enabled: true},
		})
		require.NoError(t, err)

		runner, ok := tl.(interface {
			Run(agent.Context, any) (map[string]any, error)
		})
		require.True(t, ok, "bash tool should be runnable")

		mock := agent.NewStrictContextMock(t.Context())
		out, err := runner.Run(bashToolTestContext{StrictContextMock: &mock}, map[string]any{
			"command": "true",
		})
		require.NoError(t, err)
		assert.Equal(t, float64(exitCode), out["exit_code"],
			"exit_code must decode as the JSON number the model sees, not an int")
	}
}

func TestCompressWithSQZ_Success(t *testing.T) {
	provider := newTestProvider()
	provider.execResult = &sandbox.ExecResult{ExitCode: 0, Stdout: "compressed"}
	out := strings.Repeat("x", sqzCompressThreshold+100)

	got, ok := compressWithSQZ(context.Background(), provider, "test-provider", out)
	require.True(t, ok)
	assert.Equal(t, "compressed", got)

	// The helper writes the input into the container before running sqz.
	assert.Equal(t, 1, provider.execCallCount)
	require.NotNil(t, provider.lastExecReq)
	assert.Contains(t, provider.lastExecReq.Command, "sqz compress --no-cache --no-abbrev")
	assert.Contains(t, provider.lastExecReq.Command, "rm -f")
}

func TestCompressWithSQZ_FallsBack(t *testing.T) {
	out := strings.Repeat("x", sqzCompressThreshold+100)

	provider := newTestProvider()
	provider.execResult = &sandbox.ExecResult{ExitCode: 0, Stdout: out}
	if got, ok := compressWithSQZ(context.Background(), provider, "p", out); ok {
		t.Fatalf("expected fallback when sqz output is not smaller, got %q", got)
	}

	provider = newTestProvider()
	provider.execResult = &sandbox.ExecResult{ExitCode: 1, Stdout: "err"}
	if _, ok := compressWithSQZ(context.Background(), provider, "p", out); ok {
		t.Fatal("expected fallback on non-zero exit")
	}

	// A dedup ref is never acceptable output, even when shorter.
	provider = newTestProvider()
	provider.execResult = &sandbox.ExecResult{ExitCode: 0, Stdout: "§ref:b2c52d0a417a734f§"}
	if _, ok := compressWithSQZ(context.Background(), provider, "p", out); ok {
		t.Fatal("expected fallback on sqz dedup ref")
	}

	// A ref embedded in otherwise valid output is also rejected.
	provider = newTestProvider()
	provider.execResult = &sandbox.ExecResult{ExitCode: 0, Stdout: "prefix §ref:abc§ suffix"}
	if _, ok := compressWithSQZ(context.Background(), provider, "p", out); ok {
		t.Fatal("expected fallback on embedded sqz ref")
	}
}
