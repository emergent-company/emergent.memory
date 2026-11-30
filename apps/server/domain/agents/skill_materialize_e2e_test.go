package agents

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"

	"github.com/emergent-company/emergent.memory/domain/sandbox"
	"github.com/emergent-company/emergent.memory/domain/skills"
)

// =============================================================================
// Docker-backed E2E helpers
// =============================================================================

// skipWithoutDocker skips the test when no Docker daemon is reachable. It is a
// helper, not a test, so the skip decision is visible at the call site and the
// skip census does not count the body (same shape as domain/sandbox's helper).
func skipWithoutDocker(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker not in PATH, skipping the Docker-backed agent skill test (#1635)")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker daemon not running, skipping the Docker-backed agent skill test (#1635)")
	}
}

// agentSandboxRuntimeEnv selects the container runtime the Docker-backed tests
// exercise, mirroring domain/sandbox's suite (MEMORY_SANDBOX_RUNTIME). The
// default is the standard runtime, which every Docker host has; "gvisor" asks
// the provider to detect runsc and is how the production runtime reaches this
// seam.
const agentSandboxRuntimeEnv = "MEMORY_SANDBOX_RUNTIME"

// newAgentE2ESandboxProvider builds a real GVisorProvider for the Docker-backed
// agent tests. An unknown runtime name fails instead of silently running the
// wrong runtime.
func newAgentE2ESandboxProvider(t *testing.T) *sandbox.GVisorProvider {
	t.Helper()

	forceStandard := true
	switch strings.ToLower(strings.TrimSpace(os.Getenv(agentSandboxRuntimeEnv))) {
	case "", "standard", "runc":
	case "gvisor", "runsc":
		forceStandard = false
	default:
		t.Fatalf("%s=%q: want empty, %q or %q",
			agentSandboxRuntimeEnv, os.Getenv(agentSandboxRuntimeEnv), "standard", "gvisor")
	}

	p, err := sandbox.NewGVisorProvider(testAgentLogger(), &sandbox.GVisorProviderConfig{
		ForceStandardRuntime: forceStandard,
	})
	require.NoError(t, err, "failed to create the sandbox provider")
	return p
}

// agentSkillFixture is one skill whose body tells the agent to run a script and
// whose bundle carries that script plus a reference file.
func agentSkillFixture() (*fakeBundleRepo, *skills.Skill) {
	sk := &skills.Skill{
		ID:          uuid.New(),
		Name:        "deploy-audit",
		Description: "Audit a deploy before shipping.",
		Content:     "Run `scripts/audit.sh` and report its output before deploying.",
	}
	return &fakeBundleRepo{
		all: []*skills.Skill{sk},
		files: map[uuid.UUID][]skills.SkillFile{
			sk.ID: {
				{
					SkillID: sk.ID,
					Path:    "scripts/audit.sh",
					Content: []byte("#!/bin/sh\necho 'audit-ok: three checks passed'\n"),
					Mode:    skills.FileModeExec,
				},
				{
					SkillID: sk.ID,
					Path:    "references/checklist.md",
					Content: []byte("# Deploy checklist\n"),
					Mode:    skills.FileModeData,
				},
			},
		},
	}, sk
}

// newSkillE2EExecutor wires the executor exactly as the run path does: the real
// provisioner resolves the provider for the workspace, and materializeSkills
// builds the production sandboxSkillWriter from it.
func newSkillE2EExecutor(t *testing.T, provider sandbox.Provider, repo skills.SkillRepo) *AgentExecutor {
	t.Helper()
	log := testAgentLogger()
	orchestrator := sandbox.NewOrchestrator(log)
	orchestrator.RegisterProvider(sandbox.ProviderGVisor, provider)
	return &AgentExecutor{
		skillRepo:   repo,
		provisioner: sandbox.NewAutoProvisioner(nil, orchestrator, nil, nil, nil, log, nil),
		log:         log,
	}
}

// workspaceToolByName finds one built workspace tool by its model-facing name.
func workspaceToolByName(t *testing.T, tools []tool.Tool, name string) tool.Tool {
	t.Helper()
	for _, candidate := range tools {
		if candidate.Name() == name {
			return candidate
		}
	}
	t.Fatalf("workspace tool %q was not built", name)
	return nil
}

// runWorkspaceTool invokes a workspace tool the way the agent loop does, with a
// strict agent context that fails loudly if the tool reaches for anything the
// test did not provide.
func runWorkspaceTool(t *testing.T, tl tool.Tool, args map[string]any) map[string]any {
	t.Helper()
	runner, ok := tl.(interface {
		Run(agent.Context, any) (map[string]any, error)
	})
	require.True(t, ok, "workspace tool %q must be runnable", tl.Name())

	mock := agent.NewStrictContextMock(t.Context())
	out, err := runner.Run(bashToolTestContext{StrictContextMock: &mock}, args)
	require.NoError(t, err)
	require.NotNil(t, out)
	return out
}

// =============================================================================
// E2E: the agent's own tool executes a materialised skill script
// =============================================================================

// TestAgentRunExecutesMaterialisedSkillScript closes the seam #1635 names: the
// primitive (skills.Materialize) and the agent wiring were each tested against a
// fake writer, but the production adapter between them — sandboxSkillWriter —
// was never observed against a shell. A quoting, $HOME or writer change in that
// adapter passed every unit test because the tests assert on the command string
// it builds.
//
// The test runs materializeSkills (so the real adapter is constructed from the
// real provisioner) against a live Docker workspace, then invokes the same
// workspace_bash tool BuildWorkspaceTools gives the model, with the script path
// the prompt advertises. Only the model call is omitted; everything the model's
// tool call would touch is the production path.
func TestAgentRunExecutesMaterialisedSkillScript(t *testing.T) {
	skipWithoutDocker(t)

	p := newAgentE2ESandboxProvider(t)
	ctx := t.Context()

	created, err := p.Create(ctx, &sandbox.CreateContainerRequest{
		ContainerType: sandbox.ContainerTypeAgentSandbox,
	})
	require.NoError(t, err, "failed to create the workspace")
	require.NotEmpty(t, created.ProviderID)
	providerID := created.ProviderID
	t.Cleanup(func() {
		dctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := p.Destroy(dctx, providerID); err != nil {
			t.Logf("cleanup: failed to destroy workspace %s: %v", providerID, err)
		}
	})

	repo, sk := agentSkillFixture()
	ae := newSkillE2EExecutor(t, p, repo)

	wsResult := &sandbox.ProvisioningResult{Workspace: &sandbox.AgentSandbox{
		ID:                  uuid.NewString(),
		Provider:            sandbox.ProviderGVisor,
		ProviderWorkspaceID: providerID,
		Status:              sandbox.StatusReady,
	}}
	req := &ExecuteRequest{
		ProjectID: "project-e2e",
		AgentDefinition: &AgentDefinition{
			Name:   "diane",
			Skills: []string{sk.Name},
		},
	}
	run := &AgentRun{ID: "run-e2e"}

	ae.materializeSkills(ctx, run, req, wsResult)

	require.NotNil(t, req.SkillLayout, "the production adapter must record the workspace layout")
	dir := req.SkillLayout.PathFor(sk.Name)
	require.NotEmpty(t, dir)

	// The prompt the model reads advertises the directory that now exists.
	prompt := ae.buildSkillsSystemPrompt(*req)
	require.Contains(t, prompt, dir, "the model must be told where the skill landed")

	// The model answers the body's instruction by calling its workspace_bash tool.
	tools, err := BuildWorkspaceTools(WorkspaceToolDeps{
		Provider:    p,
		ProviderID:  providerID,
		WorkspaceID: wsResult.Workspace.ID,
		Config:      &sandbox.AgentSandboxConfig{Enabled: true, Tools: []string{"bash", "read"}},
		Logger:      testAgentLogger(),
	})
	require.NoError(t, err)

	bash := workspaceToolByName(t, tools, "workspace_bash")
	out := runWorkspaceTool(t, bash, map[string]any{
		"command":    "./scripts/audit.sh",
		"workdir":    dir,
		"timeout_ms": float64(30000),
	})
	// out is decoded from JSON, so numeric fields are float64, not int.
	assert.Equal(t, float64(0), out["exit_code"], "stdout=%v stderr=%v", out["stdout"], out["stderr"])
	assert.Contains(t, out["stdout"], "audit-ok: three checks passed",
		"the tool result must carry the script's output, not just the command string")

	// The reference file is readable through the agent's own read tool too.
	read := workspaceToolByName(t, tools, "workspace_read")
	readOut := runWorkspaceTool(t, read, map[string]any{
		"file_path": dir + "/references/checklist.md",
	})
	assert.Contains(t, readOut["content"], "Deploy checklist")
}

// TestAgentSkillMaterialisationFailureDegradesE2E observes, against a real
// provider, the degradation applySkillLayout only had a unit test for: a
// materialisation that cannot reach the workspace is logged, advertises no
// path, and leaves the run on the store-backed file read path.
func TestAgentSkillMaterialisationFailureDegradesE2E(t *testing.T) {
	skipWithoutDocker(t)

	p := newAgentE2ESandboxProvider(t)
	ctx := t.Context()

	repo, sk := agentSkillFixture()
	ae := newSkillE2EExecutor(t, p, repo)

	var logs strings.Builder
	ae.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// A workspace row whose container does not exist: every exec the adapter
	// issues fails, exactly like a workspace torn down underneath the run.
	wsResult := &sandbox.ProvisioningResult{Workspace: &sandbox.AgentSandbox{
		ID:                  uuid.NewString(),
		Provider:            sandbox.ProviderGVisor,
		ProviderWorkspaceID: "missing-" + uuid.NewString(),
		Status:              sandbox.StatusReady,
	}}
	req := &ExecuteRequest{
		ProjectID: "project-e2e",
		AgentDefinition: &AgentDefinition{
			Name:   "diane",
			Skills: []string{sk.Name},
		},
	}

	ae.materializeSkills(ctx, &AgentRun{ID: "run-e2e"}, req, wsResult)

	assert.Nil(t, req.SkillLayout, "a failed materialisation must not advertise a workspace path")
	assert.Contains(t, logs.String(), "skill materialisation failed")

	// The run continues on the store-backed path: the body is still in the
	// prompt and no on-disk directory is claimed.
	prompt := ae.buildSkillsSystemPrompt(*req)
	assert.Contains(t, prompt, sk.Name)
	assert.NotContains(t, prompt, ".memory/skills")
}
