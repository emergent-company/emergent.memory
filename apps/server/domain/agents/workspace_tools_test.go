package agents

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/sandbox"
)

// --- Mock Provider ---

// testProvider implements sandbox.Provider for testing workspace tools.
type testProvider struct {
	// Configurable responses
	execResult *sandbox.ExecResult
	execErr    error
	// execResults, when non-empty, are returned in order (one per Exec call).
	// execResult is the fallback once the queue is drained.
	execResults []*sandbox.ExecResult
	readResult  *sandbox.FileReadResult
	readErr     error
	writeErr    error
	listResult  *sandbox.FileListResult
	listErr     error

	// Captured calls for verification
	lastExecReq   *sandbox.ExecRequest
	lastReadReq   *sandbox.FileReadRequest
	lastWriteReq  *sandbox.FileWriteRequest
	lastListReq   *sandbox.FileListRequest
	execCallCount int
}

func newTestProvider() *testProvider {
	return &testProvider{
		execResult: &sandbox.ExecResult{ExitCode: 0, Stdout: "", Stderr: ""},
		readResult: &sandbox.FileReadResult{Content: "hello\n", TotalLines: 1},
		listResult: &sandbox.FileListResult{Files: nil},
	}
}

func (p *testProvider) Create(_ context.Context, _ *sandbox.CreateContainerRequest) (*sandbox.CreateContainerResult, error) {
	return &sandbox.CreateContainerResult{ProviderID: "test-123"}, nil
}
func (p *testProvider) Destroy(_ context.Context, _ string) error { return nil }
func (p *testProvider) Stop(_ context.Context, _ string) error    { return nil }
func (p *testProvider) Resume(_ context.Context, _ string) error  { return nil }
func (p *testProvider) Exec(_ context.Context, _ string, req *sandbox.ExecRequest) (*sandbox.ExecResult, error) {
	p.lastExecReq = req
	p.execCallCount++
	if len(p.execResults) > 0 {
		result := p.execResults[0]
		p.execResults = p.execResults[1:]
		return result, p.execErr
	}
	return p.execResult, p.execErr
}
func (p *testProvider) ReadFile(_ context.Context, _ string, req *sandbox.FileReadRequest) (*sandbox.FileReadResult, error) {
	p.lastReadReq = req
	return p.readResult, p.readErr
}
func (p *testProvider) WriteFile(_ context.Context, _ string, req *sandbox.FileWriteRequest) error {
	p.lastWriteReq = req
	return p.writeErr
}
func (p *testProvider) ListFiles(_ context.Context, _ string, req *sandbox.FileListRequest) (*sandbox.FileListResult, error) {
	p.lastListReq = req
	return p.listResult, p.listErr
}
func (p *testProvider) Health(_ context.Context) (*sandbox.HealthStatus, error) {
	return &sandbox.HealthStatus{Healthy: true}, nil
}
func (p *testProvider) Snapshot(_ context.Context, _ string) (string, error) {
	return "", sandbox.ErrSnapshotNotSupported
}
func (p *testProvider) CreateFromSnapshot(_ context.Context, _ string, _ *sandbox.CreateContainerRequest) (*sandbox.CreateContainerResult, error) {
	return nil, sandbox.ErrSnapshotNotSupported
}
func (p *testProvider) Capabilities() *sandbox.ProviderCapabilities {
	return &sandbox.ProviderCapabilities{Name: "test", ProviderType: sandbox.ProviderGVisor}
}

// Verify interface compliance
var _ sandbox.Provider = (*testProvider)(nil)

func testAgentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

// --- parseWorkspaceGrepOutput tests ---

func TestParseWorkspaceGrepOutput_Empty(t *testing.T) {
	result := parseWorkspaceGrepOutput("")
	assert.Nil(t, result)
}

func TestParseWorkspaceGrepOutput_WhitespaceOnly(t *testing.T) {
	result := parseWorkspaceGrepOutput("   \n  \n")
	assert.Nil(t, result)
}

func TestParseWorkspaceGrepOutput_SingleMatch(t *testing.T) {
	result := parseWorkspaceGrepOutput("/workspace/src/main.go:42:func main() {")
	require.Len(t, result, 1)
	assert.Equal(t, "/workspace/src/main.go", result[0]["file_path"])
	assert.Equal(t, 42, result[0]["line_number"])
	assert.Equal(t, "func main() {", result[0]["line"])
}

func TestParseWorkspaceGrepOutput_MultipleMatches(t *testing.T) {
	input := "/workspace/a.go:1:package main\n/workspace/a.go:3:import \"fmt\"\n/workspace/b.go:10:func helper() {}"
	result := parseWorkspaceGrepOutput(input)
	require.Len(t, result, 3)

	assert.Equal(t, "/workspace/a.go", result[0]["file_path"])
	assert.Equal(t, 1, result[0]["line_number"])
	assert.Equal(t, "package main", result[0]["line"])

	assert.Equal(t, "/workspace/a.go", result[1]["file_path"])
	assert.Equal(t, 3, result[1]["line_number"])
	assert.Equal(t, "import \"fmt\"", result[1]["line"])

	assert.Equal(t, "/workspace/b.go", result[2]["file_path"])
	assert.Equal(t, 10, result[2]["line_number"])
	assert.Equal(t, "func helper() {}", result[2]["line"])
}

func TestParseWorkspaceGrepOutput_ColonsInContent(t *testing.T) {
	// Content contains colons — should only split on first two
	result := parseWorkspaceGrepOutput("/workspace/config.yaml:5:database: host:port:5432")
	require.Len(t, result, 1)
	assert.Equal(t, "/workspace/config.yaml", result[0]["file_path"])
	assert.Equal(t, 5, result[0]["line_number"])
	assert.Equal(t, "database: host:port:5432", result[0]["line"])
}

func TestParseWorkspaceGrepOutput_MalformedLines(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{"no colon", "no-colon-here"},
		{"one colon only", "file:content"},
		{"zero line number", "/workspace/file.go:0:zero line"},
		{"non-numeric line number", "/workspace/file.go:abc:content"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := parseWorkspaceGrepOutput(tt.input)
			assert.Nil(t, result)
		})
	}
}

func TestParseWorkspaceGrepOutput_TrailingNewline(t *testing.T) {
	result := parseWorkspaceGrepOutput("/workspace/a.go:1:test\n")
	require.Len(t, result, 1)
	assert.Equal(t, "test", result[0]["line"])
}

func TestParseWorkspaceGrepOutput_MixedValidAndInvalid(t *testing.T) {
	input := "/workspace/a.go:1:valid\nmalformed line\n/workspace/b.go:2:also valid"
	result := parseWorkspaceGrepOutput(input)
	require.Len(t, result, 2)
	assert.Equal(t, "valid", result[0]["line"])
	assert.Equal(t, "also valid", result[1]["line"])
}

// --- BuildWorkspaceTools tests ---

func TestBuildWorkspaceTools_AllToolsBuilt(t *testing.T) {
	provider := newTestProvider()
	deps := WorkspaceToolDeps{
		Provider:    provider,
		ProviderID:  "test-provider-123",
		WorkspaceID: "ws-uuid-1",
		Config:      nil, // nil config = all tools allowed
		Logger:      testAgentLogger(),
	}

	tools, err := BuildWorkspaceTools(deps)
	require.NoError(t, err)
	require.Len(t, tools, 10)

	// Verify tool names in deterministic order (matches sandbox.ValidToolNames)
	expectedNames := []string{
		"workspace_bash",
		"workspace_read",
		"workspace_write",
		"workspace_edit",
		"workspace_glob",
		"workspace_grep",
		"workspace_git",
		"run_python",
		"run_go",
		"workspace_ast_grep",
	}
	for i, tool := range tools {
		assert.Equal(t, expectedNames[i], tool.Name(), "tool %d name mismatch", i)
	}
}

func TestBuildWorkspaceTools_FilteredByConfig(t *testing.T) {
	provider := newTestProvider()
	cfg := &sandbox.AgentSandboxConfig{
		Enabled: true,
		Tools:   []string{"bash", "read", "write"}, // Only allow 3 tools
	}
	deps := WorkspaceToolDeps{
		Provider:    provider,
		ProviderID:  "test-provider-123",
		WorkspaceID: "ws-uuid-2",
		Config:      cfg,
		Logger:      testAgentLogger(),
	}

	tools, err := BuildWorkspaceTools(deps)
	require.NoError(t, err)
	require.Len(t, tools, 3)

	assert.Equal(t, "workspace_bash", tools[0].Name())
	assert.Equal(t, "workspace_read", tools[1].Name())
	assert.Equal(t, "workspace_write", tools[2].Name())
}

func TestBuildWorkspaceTools_SingleTool(t *testing.T) {
	provider := newTestProvider()
	cfg := &sandbox.AgentSandboxConfig{
		Enabled: true,
		Tools:   []string{"git"},
	}
	deps := WorkspaceToolDeps{
		Provider:    provider,
		ProviderID:  "test-provider-123",
		WorkspaceID: "ws-uuid-3",
		Config:      cfg,
		Logger:      testAgentLogger(),
	}

	tools, err := BuildWorkspaceTools(deps)
	require.NoError(t, err)
	require.Len(t, tools, 1)
	assert.Equal(t, "workspace_git", tools[0].Name())
}

func TestBuildWorkspaceTools_EmptyToolsListAllowsAll(t *testing.T) {
	provider := newTestProvider()
	cfg := &sandbox.AgentSandboxConfig{
		Enabled: true,
		Tools:   []string{}, // Empty = all allowed
	}
	deps := WorkspaceToolDeps{
		Provider:    provider,
		ProviderID:  "test-provider-123",
		WorkspaceID: "ws-uuid-4",
		Config:      cfg,
		Logger:      testAgentLogger(),
	}

	tools, err := BuildWorkspaceTools(deps)
	require.NoError(t, err)
	assert.Len(t, tools, 10) // All 10 tools (bash, read, write, edit, glob, grep, git, run_python, run_go, ast_grep)
}

func TestBuildWorkspaceTools_NilProviderReturnsNil(t *testing.T) {
	deps := WorkspaceToolDeps{
		Provider:    nil,
		ProviderID:  "test-provider-123",
		WorkspaceID: "ws-uuid-5",
		Logger:      testAgentLogger(),
	}

	tools, err := BuildWorkspaceTools(deps)
	require.NoError(t, err)
	assert.Nil(t, tools)
}

func TestBuildWorkspaceTools_EmptyProviderIDReturnsNil(t *testing.T) {
	provider := newTestProvider()
	deps := WorkspaceToolDeps{
		Provider:    provider,
		ProviderID:  "",
		WorkspaceID: "ws-uuid-6",
		Logger:      testAgentLogger(),
	}

	tools, err := BuildWorkspaceTools(deps)
	require.NoError(t, err)
	assert.Nil(t, tools)
}

func TestBuildWorkspaceTools_ToolDescriptionsNotEmpty(t *testing.T) {
	provider := newTestProvider()
	deps := WorkspaceToolDeps{
		Provider:    provider,
		ProviderID:  "test-provider-123",
		WorkspaceID: "ws-uuid-7",
		Logger:      testAgentLogger(),
	}

	tools, err := BuildWorkspaceTools(deps)
	require.NoError(t, err)

	for _, tool := range tools {
		assert.NotEmpty(t, tool.Description(), "tool %s should have a description", tool.Name())
	}
}

func TestBuildWorkspaceTools_NoneIsLongRunning(t *testing.T) {
	provider := newTestProvider()
	deps := WorkspaceToolDeps{
		Provider:    provider,
		ProviderID:  "test-provider-123",
		WorkspaceID: "ws-uuid-8",
		Logger:      testAgentLogger(),
	}

	tools, err := BuildWorkspaceTools(deps)
	require.NoError(t, err)

	for _, tool := range tools {
		assert.False(t, tool.IsLongRunning(), "tool %s should not be long-running", tool.Name())
	}
}

// --- augmentInstructionWithWorkspace tests ---

func TestAugmentInstructionWithWorkspace_NilResult(t *testing.T) {
	ae := &AgentExecutor{log: testAgentLogger()}
	result := ae.augmentInstructionWithWorkspace("base instruction", nil)
	assert.Equal(t, "base instruction", result)
}

func TestAugmentInstructionWithWorkspace_NilWorkspace(t *testing.T) {
	ae := &AgentExecutor{log: testAgentLogger()}
	result := ae.augmentInstructionWithWorkspace("base instruction", &sandbox.ProvisioningResult{
		Workspace: nil,
	})
	assert.Equal(t, "base instruction", result)
}

func TestAugmentInstructionWithWorkspace_BasicWorkspace(t *testing.T) {
	ae := &AgentExecutor{log: testAgentLogger()}
	wsResult := &sandbox.ProvisioningResult{
		Workspace: &sandbox.AgentSandbox{
			ID: "ws-test-123",
		},
	}

	result := ae.augmentInstructionWithWorkspace("You are a helpful assistant.", wsResult)

	assert.Contains(t, result, "You are a helpful assistant.")
	assert.Contains(t, result, "Workspace Environment")
	assert.Contains(t, result, "ws-test-123")
	assert.Contains(t, result, "workspace_")
}

func TestAugmentInstructionWithWorkspace_WithRepo(t *testing.T) {
	ae := &AgentExecutor{log: testAgentLogger()}
	wsResult := &sandbox.ProvisioningResult{
		Workspace: &sandbox.AgentSandbox{
			ID: "ws-test-456",
		},
		RepoURL: "https://github.com/org/repo",
		Branch:  "feature-branch",
	}

	result := ae.augmentInstructionWithWorkspace("base", wsResult)

	assert.Contains(t, result, "https://github.com/org/repo")
	assert.Contains(t, result, "feature-branch")
	assert.Contains(t, result, "/workspace")
}

func TestAugmentInstructionWithWorkspace_WithRepoNoBranch(t *testing.T) {
	ae := &AgentExecutor{log: testAgentLogger()}
	wsResult := &sandbox.ProvisioningResult{
		Workspace: &sandbox.AgentSandbox{
			ID: "ws-test-789",
		},
		RepoURL: "https://github.com/org/repo",
	}

	result := ae.augmentInstructionWithWorkspace("base", wsResult)

	assert.Contains(t, result, "https://github.com/org/repo")
	assert.NotContains(t, result, "Branch:")
}

// --- provisionWorkspace tests ---

func TestProvisionWorkspace_DisabledReturnsNil(t *testing.T) {
	ae := &AgentExecutor{
		wsEnabled:   false,
		provisioner: nil,
		log:         testAgentLogger(),
	}

	result, err := ae.provisionWorkspace(context.Background(), &AgentRun{ID: "run-1"}, &ExecuteRequest{})
	assert.Nil(t, result)
	assert.NoError(t, err)
}

func TestProvisionWorkspace_NilProvisionerReturnsNil(t *testing.T) {
	ae := &AgentExecutor{
		wsEnabled:   true,
		provisioner: nil,
		log:         testAgentLogger(),
	}

	result, err := ae.provisionWorkspace(context.Background(), &AgentRun{ID: "run-1"}, &ExecuteRequest{})
	assert.Nil(t, result)
	assert.NoError(t, err)
}

func TestProvisionWorkspace_NilDefinitionReturnsNil(t *testing.T) {
	ae := &AgentExecutor{
		wsEnabled:   true,
		provisioner: &sandbox.AutoProvisioner{}, // non-nil but won't be called
		log:         testAgentLogger(),
	}

	result, err := ae.provisionWorkspace(context.Background(), &AgentRun{ID: "run-1"}, &ExecuteRequest{
		AgentDefinition: nil,
	})
	assert.Nil(t, result)
	assert.NoError(t, err)
}

func TestProvisionWorkspace_EmptyWorkspaceConfigReturnsNil(t *testing.T) {
	ae := &AgentExecutor{
		wsEnabled:   true,
		provisioner: &sandbox.AutoProvisioner{}, // non-nil but won't be called
		log:         testAgentLogger(),
	}

	result, err := ae.provisionWorkspace(context.Background(), &AgentRun{ID: "run-1"}, &ExecuteRequest{
		AgentDefinition: &AgentDefinition{
			SandboxConfig: nil, // no workspace config
		},
	})
	assert.Nil(t, result)
	assert.NoError(t, err)
}

func TestProvisionWorkspace_EmptyMapWorkspaceConfigReturnsNil(t *testing.T) {
	ae := &AgentExecutor{
		wsEnabled:   true,
		provisioner: &sandbox.AutoProvisioner{}, // non-nil but won't be called
		log:         testAgentLogger(),
	}

	result, err := ae.provisionWorkspace(context.Background(), &AgentRun{ID: "run-1"}, &ExecuteRequest{
		AgentDefinition: &AgentDefinition{
			SandboxConfig: map[string]any{}, // empty map
		},
	})
	assert.Nil(t, result)
	assert.NoError(t, err)
}

// --- teardownWorkspace tests ---

func TestTeardownWorkspace_NilResult(t *testing.T) {
	ae := &AgentExecutor{
		provisioner: nil,
		log:         testAgentLogger(),
	}
	// Should not panic
	ae.teardownWorkspace(context.Background(), nil, "")
}

func TestTeardownWorkspace_NilWorkspace(t *testing.T) {
	ae := &AgentExecutor{
		provisioner: nil,
		log:         testAgentLogger(),
	}
	// Should not panic
	ae.teardownWorkspace(context.Background(), &sandbox.ProvisioningResult{Workspace: nil}, "")
}

func TestTeardownWorkspace_NilProvisioner(t *testing.T) {
	ae := &AgentExecutor{
		provisioner: nil,
		log:         testAgentLogger(),
	}
	// Should not panic
	ae.teardownWorkspace(context.Background(), &sandbox.ProvisioningResult{
		Workspace: &sandbox.AgentSandbox{ID: "ws-1"},
	}, "")
}

// --- resolveWorkspaceTools tests ---

func TestResolveWorkspaceTools_NilProvisioner(t *testing.T) {
	ae := &AgentExecutor{
		provisioner: nil,
		log:         testAgentLogger(),
	}

	tools, err := ae.resolveWorkspaceTools(nil, ExecuteRequest{})
	assert.NoError(t, err)
	assert.Nil(t, tools)
}

func TestResolveWorkspaceTools_NilResult(t *testing.T) {
	ae := &AgentExecutor{
		provisioner: &sandbox.AutoProvisioner{},
		log:         testAgentLogger(),
	}

	tools, err := ae.resolveWorkspaceTools(nil, ExecuteRequest{})
	assert.NoError(t, err)
	assert.Nil(t, tools)
}

func TestResolveWorkspaceTools_NilWorkspaceInResult(t *testing.T) {
	ae := &AgentExecutor{
		provisioner: &sandbox.AutoProvisioner{},
		log:         testAgentLogger(),
	}

	tools, err := ae.resolveWorkspaceTools(&sandbox.ProvisioningResult{Workspace: nil}, ExecuteRequest{})
	assert.NoError(t, err)
	assert.Nil(t, tools)
}

// --- sanitizeAgentName tests ---

func TestSanitizeAgentName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{"simple", "my_agent", "my_agent"},
		{"with spaces", "my agent name", "my_agent_name"},
		{"with special chars", "agent@v2.0!", "agent_v2_0_"},
		{"alphanumeric only", "agent123", "agent123"},
		{"empty", "", "agent"},
		{"all special", "!@#$%", "_____"},
		{"hyphens preserved", "my-agent-v2", "my-agent-v2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, sanitizeAgentName(tt.input))
		})
	}
}

// --- stepTracker tests ---

func TestStepTracker_Basic(t *testing.T) {
	tracker := newStepTracker(10, 0)
	assert.Equal(t, 0, tracker.current())
	assert.False(t, tracker.exceeded())

	step := tracker.increment()
	assert.Equal(t, 1, step)
	assert.Equal(t, 1, tracker.current())
	assert.False(t, tracker.exceeded())
}

func TestStepTracker_ExceedsMax(t *testing.T) {
	tracker := newStepTracker(3, 0)
	tracker.increment() // 1
	tracker.increment() // 2
	tracker.increment() // 3

	assert.True(t, tracker.exceeded())
}

func TestStepTracker_InitialSteps(t *testing.T) {
	tracker := newStepTracker(10, 5)
	assert.Equal(t, 5, tracker.current())

	tracker.increment() // 6
	assert.Equal(t, 6, tracker.current())
}

func TestStepTracker_InitialStepsAtMax(t *testing.T) {
	tracker := newStepTracker(5, 5)
	assert.True(t, tracker.exceeded())
}

// --- doomLoopDetector tests ---

func TestDoomLoopDetector_NoLoop(t *testing.T) {
	d := newDoomLoopDetector(testAgentLogger())

	action := d.recordCall("tool_a", map[string]any{"key": "val1"})
	assert.Equal(t, doomActionNone, action)

	action = d.recordCall("tool_b", map[string]any{"key": "val2"})
	assert.Equal(t, doomActionNone, action)

	action = d.recordCall("tool_a", map[string]any{"key": "val3"})
	assert.Equal(t, doomActionNone, action)
}

func TestDoomLoopDetector_SameToolDifferentArgs(t *testing.T) {
	d := newDoomLoopDetector(testAgentLogger())

	for i := 0; i < 10; i++ {
		action := d.recordCall("tool_a", map[string]any{"key": fmt.Sprintf("val%d", i)})
		assert.Equal(t, doomActionNone, action, "iteration %d", i)
	}
}

func TestDoomLoopDetector_WarnThreshold(t *testing.T) {
	d := newDoomLoopDetector(testAgentLogger())
	args := map[string]any{"key": "same"}

	for i := 0; i < doomWarnThreshold-1; i++ {
		d.recordCall("tool_a", args)
	}

	action := d.recordCall("tool_a", args)
	assert.Equal(t, doomActionWarn, action)
}

func TestDoomLoopDetector_StopThreshold(t *testing.T) {
	d := newDoomLoopDetector(testAgentLogger())
	args := map[string]any{"key": "same"}

	for i := 0; i < doomStopThreshold-1; i++ {
		d.recordCall("tool_a", args)
	}

	action := d.recordCall("tool_a", args)
	assert.Equal(t, doomActionStop, action)
}

func TestDoomLoopDetector_ResetOnDifferentCall(t *testing.T) {
	d := newDoomLoopDetector(testAgentLogger())
	args := map[string]any{"key": "same"}

	// Build up to warning
	for i := 0; i < doomWarnThreshold-1; i++ {
		d.recordCall("tool_a", args)
	}

	// Different tool resets counter
	action := d.recordCall("tool_b", args)
	assert.Equal(t, doomActionNone, action)

	// Start counting again for tool_b
	action = d.recordCall("tool_b", args)
	assert.Equal(t, doomActionNone, action)
	assert.Equal(t, 2, d.consecutiveCount)
}

// --- resolveAstGrepBinary / astGrepSearch tests (#393) ---

// TestResolveAstGrepBinary_RejectsShadowUtilsSg is the regression test for the
// silent-zero-matches bug: Debian bookworm's /usr/bin/sg is shadow-utils, it
// exists on PATH, and its --version output is usage text, not a version.
func TestResolveAstGrepBinary_RejectsShadowUtilsSg(t *testing.T) {
	provider := newTestProvider()
	provider.execResults = []*sandbox.ExecResult{
		{ExitCode: 1},                          // command -v ast-grep
		{ExitCode: 0, Stdout: "/usr/bin/sg\n"}, // command -v sg
		{ExitCode: 1, Stdout: "Usage: sg group [[-c] command]\n"}, // /usr/bin/sg --version
	}

	binary, err := resolveAstGrepBinary(context.Background(), provider, "ws-1")
	require.Error(t, err)
	assert.Empty(t, binary)
	assert.Contains(t, err.Error(), "not ast-grep")
	assert.Contains(t, err.Error(), "Usage: sg group")
}

// TestResolveAstGrepBinary_RejectsNonZeroVersionCheck covers a candidate whose
// --version exits non-zero (e.g. a broken shim) even if its output is empty.
func TestResolveAstGrepBinary_RejectsNonZeroVersionCheck(t *testing.T) {
	provider := newTestProvider()
	provider.execResults = []*sandbox.ExecResult{
		{ExitCode: 0, Stdout: "/usr/local/bin/ast-grep\n"},
		{ExitCode: 127, Stderr: "sh: ast-grep: not found\n"},
	}

	binary, err := resolveAstGrepBinary(context.Background(), provider, "ws-1")
	require.Error(t, err)
	assert.Empty(t, binary)
}

func TestResolveAstGrepBinary_PrefersAstGrepName(t *testing.T) {
	provider := newTestProvider()
	provider.execResults = []*sandbox.ExecResult{
		{ExitCode: 0, Stdout: "/usr/local/bin/ast-grep\n"},
		{ExitCode: 0, Stdout: "ast-grep 0.51.1\n"},
	}

	binary, err := resolveAstGrepBinary(context.Background(), provider, "ws-1")
	require.NoError(t, err)
	assert.Equal(t, "/usr/local/bin/ast-grep", binary)
}

// TestResolveAstGrepBinary_AcceptsSgAliasWhenItIsAstGrep keeps the documented
// "sg" fallback working for installs where sg is ast-grep's short alias.
func TestResolveAstGrepBinary_AcceptsSgAliasWhenItIsAstGrep(t *testing.T) {
	provider := newTestProvider()
	provider.execResults = []*sandbox.ExecResult{
		{ExitCode: 1},                              // command -v ast-grep
		{ExitCode: 0, Stdout: "/opt/bin/sg\n"},     // command -v sg
		{ExitCode: 0, Stdout: "ast-grep 0.51.1\n"}, // /opt/bin/sg --version
	}

	binary, err := resolveAstGrepBinary(context.Background(), provider, "ws-1")
	require.NoError(t, err)
	assert.Equal(t, "/opt/bin/sg", binary)
}

func TestResolveAstGrepBinary_NotFound(t *testing.T) {
	provider := newTestProvider()
	provider.execResults = []*sandbox.ExecResult{
		{ExitCode: 1}, // command -v ast-grep
		{ExitCode: 1}, // command -v sg
	}

	binary, err := resolveAstGrepBinary(context.Background(), provider, "ws-1")
	require.Error(t, err)
	assert.Empty(t, binary)
	assert.Contains(t, err.Error(), "not found")
}

// TestAstGrepSearch_NonZeroExitSurfacesStderr is the second half of #393: a
// failed ast-grep run must be a tool error carrying stderr, never count=0.
func TestAstGrepSearch_NonZeroExitSurfacesStderr(t *testing.T) {
	provider := newTestProvider()
	provider.execResults = []*sandbox.ExecResult{
		{ExitCode: 0, Stdout: "/usr/local/bin/ast-grep\n"},
		{ExitCode: 0, Stdout: "ast-grep 0.51.1\n"},
		{ExitCode: 2, Stderr: "error: invalid pattern syntax\n"},
	}

	matches, err := astGrepSearch(context.Background(), provider, "ws-1", astGrepQuery{
		Pattern:    "func main() { $$$ }",
		Lang:       "go",
		SearchPath: "/workspace",
	})
	require.Error(t, err)
	assert.Nil(t, matches)
	assert.Contains(t, err.Error(), "exited with code 2")
	assert.Contains(t, err.Error(), "invalid pattern syntax")
}

func TestAstGrepSearch_ParsesMatchesOnZeroExit(t *testing.T) {
	provider := newTestProvider()
	provider.execResults = []*sandbox.ExecResult{
		{ExitCode: 0, Stdout: "/usr/local/bin/ast-grep\n"},
		{ExitCode: 0, Stdout: "ast-grep 0.51.1\n"},
		{ExitCode: 0, Stdout: `{"file":"/workspace/a.go","text":"func main() {}","range":{"start":{"line":0,"column":0}}}` + "\n"},
	}

	matches, err := astGrepSearch(context.Background(), provider, "ws-1", astGrepQuery{
		Pattern:    "func main() { $$$ }",
		Lang:       "go",
		SearchPath: "/workspace",
		Include:    "*.go",
	})
	require.NoError(t, err)
	require.Len(t, matches, 1)
	assert.Equal(t, "/workspace/a.go", matches[0]["file"])

	// The resolved path is used verbatim and the search args are intact.
	require.NotNil(t, provider.lastExecReq)
	assert.Contains(t, provider.lastExecReq.Command, `"/usr/local/bin/ast-grep" run --pattern`)
	assert.Contains(t, provider.lastExecReq.Command, "--json=stream")
	assert.Contains(t, provider.lastExecReq.Command, `--glob "*.go"`)
	assert.Contains(t, provider.lastExecReq.Command, `"/workspace"`)
}

// TestAstGrepSearch_ExitOneNoMatchesIsZeroMatches: ast-grep 0.51.1 exits 1
// when a valid search finds nothing (empty stdout and stderr). That is a
// legitimate zero-match answer, not a tool failure.
func TestAstGrepSearch_ExitOneNoMatchesIsZeroMatches(t *testing.T) {
	provider := newTestProvider()
	provider.execResults = []*sandbox.ExecResult{
		{ExitCode: 0, Stdout: "/usr/local/bin/ast-grep\n"},
		{ExitCode: 0, Stdout: "ast-grep 0.51.1\n"},
		{ExitCode: 1},
	}

	matches, err := astGrepSearch(context.Background(), provider, "ws-1", astGrepQuery{
		Pattern:    "func nope() {}",
		Lang:       "go",
		SearchPath: "/workspace",
	})
	require.NoError(t, err)
	assert.Empty(t, matches)
}

// Exit 1 with diagnostics is still a failure and must surface stderr.
func TestAstGrepSearch_ExitOneWithStderrIsError(t *testing.T) {
	provider := newTestProvider()
	provider.execResults = []*sandbox.ExecResult{
		{ExitCode: 0, Stdout: "/usr/local/bin/ast-grep\n"},
		{ExitCode: 0, Stdout: "ast-grep 0.51.1\n"},
		{ExitCode: 1, Stderr: "error: cannot read config\n"},
	}

	matches, err := astGrepSearch(context.Background(), provider, "ws-1", astGrepQuery{
		Pattern:    "func nope() {}",
		Lang:       "go",
		SearchPath: "/workspace",
	})
	require.Error(t, err)
	assert.Nil(t, matches)
	assert.Contains(t, err.Error(), "cannot read config")
}

func TestWorkspaceToolNamesForMode(t *testing.T) {
	assert.Equal(t, []string{"bash"}, workspaceToolNamesForMode(&sandbox.AgentSandboxConfig{RunMode: sandbox.RunModeMini}))
	assert.Equal(t, sandbox.ValidToolNames, workspaceToolNamesForMode(&sandbox.AgentSandboxConfig{}))
	assert.Equal(t, sandbox.ValidToolNames, workspaceToolNamesForMode(nil))
}

func TestBuildWorkspaceTools_MiniModeBuildsOnlyBash(t *testing.T) {
	provider := newTestProvider()
	cfg := &sandbox.AgentSandboxConfig{Enabled: true, RunMode: sandbox.RunModeMini}
	deps := WorkspaceToolDeps{
		Provider:    provider,
		ProviderID:  "test-provider-mini",
		WorkspaceID: "ws-uuid-mini",
		Config:      cfg,
		Logger:      testAgentLogger(),
	}

	tools, err := BuildWorkspaceTools(deps)
	require.NoError(t, err)
	require.Len(t, tools, 1)
	assert.Equal(t, "workspace_bash", tools[0].Name())
}
