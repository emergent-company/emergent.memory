package agents

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/sandbox"
	"github.com/emergent-company/emergent.memory/internal/config"
)

// fakeSourceCredentialMinter records every mint so a test can assert both the
// call count and the exact permissions requested. It returns a configurable
// token/error and never talks to GitHub.
type fakeSourceCredentialMinter struct {
	calls       int
	projectID   string
	sourceID    string
	repo        string
	permissions map[string]string
	token       string
	err         error
}

func (f *fakeSourceCredentialMinter) MintSourceCredential(_ context.Context, projectID, sourceID, repo string, permissions map[string]string) (string, error) {
	f.calls++
	f.projectID = projectID
	f.sourceID = sourceID
	f.repo = repo
	f.permissions = make(map[string]string, len(permissions))
	for k, v := range permissions {
		f.permissions[k] = v
	}
	if f.err != nil {
		return "", f.err
	}
	if f.token == "" {
		return "ghs_test_token", nil
	}
	return f.token, nil
}

func issueSubject() *SourceSubject {
	return &SourceSubject{SourceID: "src-1", Repo: "acme/repo", Kind: "issue", IssueNumber: 9}
}

func credentialTestExecutor(minter SourceCredentialMinter) *AgentExecutor {
	return &AgentExecutor{sourceCredentials: minter, log: testAgentLogger()}
}

func TestApplySourceGitCredential_IssueSubjectMintsLeastPrivilegeToken(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:       "proj-1",
		AgentDefinition: sandboxedDefinition(),
		SourceSubject:   issueSubject(),
	}

	ae.applySourceGitCredential(context.Background(), "run-1", nil, req)

	require.Equal(t, 1, minter.calls, "an issue subject provisions a credential")
	assert.Equal(t, "proj-1", minter.projectID)
	assert.Equal(t, "src-1", minter.sourceID)
	assert.Equal(t, "acme/repo", minter.repo)
	assert.Equal(t, map[string]string{
		"contents":      "write",
		"pull_requests": "write",
	}, minter.permissions,
		"the implicit credential must request exactly the issue-coding permissions")
	assert.Equal(t, "ghs_test_token", req.EnvVars["GH_TOKEN"])
}

func TestApplySourceGitCredential_PresetTokenWins(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:       "proj-1",
		AgentDefinition: sandboxedDefinition(),
		SourceSubject:   issueSubject(),
		EnvVars:         map[string]string{"GH_TOKEN": "caller-token"},
	}

	ae.applySourceGitCredential(context.Background(), "run-1", nil, req)

	assert.Zero(t, minter.calls, "a caller-supplied GH_TOKEN suppresses the implicit mint")
	assert.Equal(t, "caller-token", req.EnvVars["GH_TOKEN"], "the preset token is left in place")
}

func TestApplySourceGitCredential_MetadataOnlySourceDoesNotMint(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:       "proj-1",
		AgentDefinition: sandboxedDefinition(),
		// Model-settable provenance only: no trusted run column. This must never
		// mint, which is the whole point of using run.SourceSubject.
		TriggerMetadata: map[string]any{
			"sourceId":        "src-1",
			"repo":            "acme/repo",
			"subjectObjectId": "obj-1",
			"issue_number":    float64(9),
			"source_id":       "src-1",
		},
	}

	ae.applySourceGitCredential(context.Background(), "run-1", nil, req)

	assert.Zero(t, minter.calls, "trigger metadata must never mint a write credential")
	assert.NotContains(t, req.EnvVars, "GH_TOKEN")
}

func TestApplySourceGitCredential_PullRequestSubjectDoesNotMint(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:       "proj-1",
		AgentDefinition: sandboxedDefinition(),
		SourceSubject: &SourceSubject{
			SourceID: "src-1", Repo: "acme/repo", Kind: "pull_request", PRNumber: 7, HeadSHA: "abc",
		},
	}

	ae.applySourceGitCredential(context.Background(), "run-1", nil, req)

	assert.Zero(t, minter.calls, "a review subject keeps its narrower explicit credential path")
	assert.NotContains(t, req.EnvVars, "GH_TOKEN")
}

func TestApplySourceGitCredential_MintErrorIsBestEffort(t *testing.T) {
	minter := &fakeSourceCredentialMinter{err: errors.New("installation deleted")}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:       "proj-1",
		AgentDefinition: sandboxedDefinition(),
		SourceSubject:   issueSubject(),
	}

	require.NotPanics(t, func() {
		ae.applySourceGitCredential(context.Background(), "run-1", nil, req)
	})

	assert.Equal(t, 1, minter.calls)
	assert.NotContains(t, req.EnvVars, "GH_TOKEN",
		"a failed implicit mint must leave the run provisioning without a credential")
}

// TestExecuteWithRun_MintsImplicitCredentialFromRunSourceSubject is the
// regression test for the dead queued-run path: the worker builds an
// ExecuteRequest with no trigger metadata, so the only trusted source identity
// is the run row's SourceSubject column. ExecuteWithRun must copy it and reach
// the provisioning branch with a minted credential. Image readiness fails on
// purpose so the run stops before any real container work.
func TestExecuteWithRun_MintsImplicitCredentialFromRunSourceSubject(t *testing.T) {
	repo := newRootCaptureRepository(t)
	minter := &fakeSourceCredentialMinter{}
	ae := &AgentExecutor{
		repo:              repo,
		safeguards:        config.AgentSafeguardsConfig{ExecutionEnabled: true},
		wsEnabled:         true,
		provisioner:       sandbox.NewAutoProvisioner(nil, nil, nil, nil, nil, testAgentLogger(), failingImageResolver{}),
		sourceCredentials: minter,
		log:               testAgentLogger(),
	}

	run := &AgentRun{ID: "run-1", Status: RunStatusRunning, SourceSubject: issueSubject()}
	def := &AgentDefinition{
		ID:            "def-1",
		SandboxConfig: map[string]any{"enabled": true, "base_image": "missing-image"},
	}

	result, err := ae.ExecuteWithRun(context.Background(), run, ExecuteRequest{
		AgentDefinition: def,
		ProjectID:       "proj-1",
		OrgID:           "org-1",
		UserMessage:     "fix the issue",
	})

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, RunStatusError, result.Status, "the failing image stops the run after the mint")
	require.Equal(t, 1, minter.calls,
		"ExecuteWithRun must mint from run.SourceSubject even when the request carries no metadata")
	assert.Equal(t, "src-1", minter.sourceID)
	assert.Equal(t, "acme/repo", minter.repo)
	assert.Equal(t, map[string]string{"contents": "write", "pull_requests": "write"}, minter.permissions)
}

// A credential-denying profile gets a read-only token instead of none: plan mode
// must be able to clone a private repository, and a contents:read installation
// token cannot push. This is the capability boundary, not a convenience.
func TestApplySourceGitCredential_NoWriteRunMintsReadOnlyCredential(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    sandboxedDefinition(),
		SourceSubject:      issueSubject(),
		NoWriteCredentials: true,
		Profile:            ProfilePlanID,
	}

	got := ae.applySourceGitCredential(context.Background(), "run-1", nil, req)

	require.True(t, got, "a read-only credential was applied")
	require.Equal(t, 1, minter.calls)
	assert.Equal(t, "proj-1", minter.projectID)
	assert.Equal(t, "src-1", minter.sourceID)
	assert.Equal(t, "acme/repo", minter.repo)
	assert.Equal(t, map[string]string{"contents": "read"}, minter.permissions,
		"a plan run must never ask for a write permission")
	assert.Equal(t, "ghs_test_token", req.EnvVars["GH_TOKEN"])
}

// A pull-request subject has no implicit write path, but it is still a verified
// source identity: a read-only plan run can use it to see the repository.
func TestApplySourceGitCredential_NoWriteRunMintsReadOnlyForPullRequestSubject(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    sandboxedDefinition(),
		NoWriteCredentials: true,
		SourceSubject: &SourceSubject{
			SourceID: "src-1", Repo: "acme/repo", Kind: "pull_request", PRNumber: 7, HeadSHA: "abc",
		},
	}

	require.True(t, ae.applySourceGitCredential(context.Background(), "run-1", nil, req))
	require.Equal(t, 1, minter.calls)
	assert.Equal(t, map[string]string{"contents": "read"}, minter.permissions)
	assert.Equal(t, "ghs_test_token", req.EnvVars["GH_TOKEN"])
}

// The ACP/trigger path has no run source subject: the invocation credential ref
// names the source and the run's source binding or trigger metadata names the
// repo. A plan run still gets a read-only token from it.
func TestApplySourceGitCredential_NoWriteRunMintsFromInvocationCredential(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    sandboxedDefinition(),
		NoWriteCredentials: true,
		Invocation: &AgentInvocation{Credential: &AgentCredentialRef{
			Kind:        CredentialKindGitHubApp,
			SourceID:    "11111111-1111-1111-1111-111111111111",
			Permissions: map[string]string{"contents": "write", "pull_requests": "write"},
		}},
		TriggerMetadata: map[string]any{"repo": "acme/private"},
	}

	require.True(t, ae.applySourceGitCredential(context.Background(), "run-1", nil, req))
	require.Equal(t, 1, minter.calls)
	assert.Equal(t, "11111111-1111-1111-1111-111111111111", minter.sourceID)
	assert.Equal(t, "acme/private", minter.repo)
	assert.Equal(t, map[string]string{"contents": "read"}, minter.permissions,
		"the invocation's write request is downscoped, never honoured")
	assert.Equal(t, "ghs_test_token", req.EnvVars["GH_TOKEN"])
}

// A queued run carries its invocation on the run row, not on the request.
func TestApplySourceGitCredential_NoWriteRunUsesRunInvocation(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    sandboxedDefinition(),
		NoWriteCredentials: true,
	}
	run := &AgentRun{
		ID:            "run-1",
		Profile:       strPtr(ProfilePlanID),
		SourceSubject: &SourceSubject{SourceID: "src-1", Repo: "acme/repo", Kind: "pull_request", PRNumber: 3, HeadSHA: "abc"},
		RunInvocation: &AgentInvocation{Credential: &AgentCredentialRef{Kind: CredentialKindGitHubApp}},
	}

	require.True(t, ae.applySourceGitCredential(context.Background(), "run-1", run, req))
	require.Equal(t, 1, minter.calls)
	assert.Equal(t, "acme/repo", minter.repo)
	assert.Equal(t, map[string]string{"contents": "read"}, minter.permissions)
}

// No source-backed credential means no token: the run provisions a
// credential-free clone, which a public repository accepts and a private one
// fails explicitly (see requiresCredentialedCheckout).
func TestApplySourceGitCredential_NoWriteRunWithoutSourceDoesNotMint(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    sandboxedDefinition(),
		NoWriteCredentials: true,
	}

	require.False(t, ae.applySourceGitCredential(context.Background(), "run-1", nil, req))
	assert.Zero(t, minter.calls)
	assert.NotContains(t, req.EnvVars, "GH_TOKEN")
}

func TestApplySourceGitCredential_NoWriteRunMintErrorIsBestEffort(t *testing.T) {
	minter := &fakeSourceCredentialMinter{err: errors.New("installation deleted")}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    sandboxedDefinition(),
		NoWriteCredentials: true,
		SourceSubject:      issueSubject(),
	}

	require.False(t, ae.applySourceGitCredential(context.Background(), "run-1", nil, req))
	assert.Equal(t, 1, minter.calls)
	assert.NotContains(t, req.EnvVars, "GH_TOKEN")
}

// The invocation path resolves credentials before ApplyRunProfile runs. A run
// whose recorded profile denies write credentials must not be minted a write
// token there: provisioning mints the read-only token afterwards instead.
func TestApplyInvocation_NoWriteProfileNeverMintsWriteCredential(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	def := sandboxedDefinition()
	run := &AgentRun{ID: "run-1", Profile: strPtr(ProfilePlanID)}
	req := &ExecuteRequest{
		ProjectID:       "proj-1",
		AgentDefinition: def,
		Invocation: &AgentInvocation{Credential: &AgentCredentialRef{
			Kind:        CredentialKindGitHubApp,
			SourceID:    "11111111-1111-1111-1111-111111111111",
			Permissions: map[string]string{"contents": "write"},
		}},
	}

	require.NoError(t, ae.applyInvocation(context.Background(), run, req))

	assert.Zero(t, minter.calls, "a plan run must not be minted a write credential on the way in")
	assert.NotContains(t, req.EnvVars, "GH_TOKEN")
	require.NotNil(t, req.Invocation, "the resolved invocation must stay reachable for the read-only mint")
}

// A build run still gets its invocation credential, unchanged.
func TestApplyInvocation_BuildRunMintsCredential(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:       "proj-1",
		AgentDefinition: sandboxedDefinition(),
		Invocation: &AgentInvocation{Credential: &AgentCredentialRef{
			Kind:        CredentialKindGitHubApp,
			SourceID:    "11111111-1111-1111-1111-111111111111",
			Permissions: map[string]string{"contents": "write"},
		}},
	}
	run := &AgentRun{ID: "run-1", TriggerMetadata: map[string]any{"repo": "acme/repo"}}

	require.NoError(t, ae.applyInvocation(context.Background(), run, req))

	require.Equal(t, 1, minter.calls)
	assert.Equal(t, map[string]string{"contents": "write"}, minter.permissions)
	assert.Equal(t, "ghs_test_token", req.EnvVars["GH_TOKEN"])
}

func TestRequiresCredentialedCheckout(t *testing.T) {
	plan := &ExecuteRequest{NoWriteCredentials: true}
	build := &ExecuteRequest{}
	assert.True(t, requiresCredentialedCheckout(plan, false),
		"a plan run with no read credential must fail an unreadable clone explicitly")
	assert.False(t, requiresCredentialedCheckout(plan, true),
		"a clone failure with a read credential in hand stays best-effort")
	assert.False(t, requiresCredentialedCheckout(build, false),
		"build runs keep the historical best-effort clone")
	assert.False(t, requiresCredentialedCheckout(nil, false))
}
