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

// Trigger metadata is model/user-writable (an HTTP trigger body, trigger_agent
// context, or queue metadata): it must never select which source or repo a
// read-only credential is minted for.
func TestApplySourceGitCredential_NoWriteRunIgnoresTriggerMetadata(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    sandboxedDefinition(),
		NoWriteCredentials: true,
		TriggerMetadata:    map[string]any{"sourceId": "src-forged", "repo": "acme/private"},
	}
	run := &AgentRun{
		ID:              "run-1",
		Profile:         strPtr(ProfilePlanID),
		TriggerMetadata: map[string]any{"sourceId": "src-forged", "repo": "acme/private"},
	}

	require.False(t, ae.applySourceGitCredential(context.Background(), "run-1", run, req))
	assert.Zero(t, minter.calls, "trigger metadata must never mint a read credential")
	assert.NotContains(t, req.EnvVars, "GH_TOKEN")
}

// A source subject with only source/repo populated is not a verified,
// dispatcher-written identity and must not mint.
func TestApplySourceGitCredential_NoWriteRunIgnoresUnverifiedSubject(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    sandboxedDefinition(),
		NoWriteCredentials: true,
		SourceSubject:      &SourceSubject{SourceID: "src-1", Repo: "acme/repo"},
	}

	require.False(t, ae.applySourceGitCredential(context.Background(), "run-1", nil, req))
	assert.Zero(t, minter.calls, "a partially populated subject is not a verified identity")
	assert.NotContains(t, req.EnvVars, "GH_TOKEN")
}

// Metadata cannot redirect a verified subject's mint to another repository.
func TestApplySourceGitCredential_NoWriteRunSubjectWinsOverMetadata(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    sandboxedDefinition(),
		NoWriteCredentials: true,
		SourceSubject:      issueSubject(),
		TriggerMetadata:    map[string]any{"sourceId": "src-forged", "repo": "acme/private"},
	}

	require.True(t, ae.applySourceGitCredential(context.Background(), "run-1", nil, req))
	require.Equal(t, 1, minter.calls)
	assert.Equal(t, "src-1", minter.sourceID)
	assert.Equal(t, "acme/repo", minter.repo, "only the verified subject names the repository")
	assert.Equal(t, map[string]string{"contents": "read"}, minter.permissions)
}

// The persisted run subject is the authority: a caller-populated request subject
// must not redirect the mint while the run row names the repository.
func TestApplySourceGitCredential_NoWriteRunPrefersRunSubject(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    sandboxedDefinition(),
		NoWriteCredentials: true,
		SourceSubject:      &SourceSubject{SourceID: "src-caller", Repo: "acme/private", Kind: "issue", IssueNumber: 4},
	}
	run := &AgentRun{ID: "run-1", SourceSubject: issueSubject()}

	require.True(t, ae.applySourceGitCredential(context.Background(), "run-1", run, req))
	require.Equal(t, 1, minter.calls)
	assert.Equal(t, "src-1", minter.sourceID)
	assert.Equal(t, "acme/repo", minter.repo)
}

// The invocation credential ref names a source but never a repository, so a run
// with no verified subject has no target: it provisions a credential-free clone
// (and fails explicitly if that clone cannot read the repo).
func TestApplySourceGitCredential_NoWriteRunInvocationWithoutSubjectDoesNotMint(t *testing.T) {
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
	}
	run := &AgentRun{
		ID:              "run-1",
		Profile:         strPtr(ProfilePlanID),
		RunInvocation:   &AgentInvocation{Credential: &AgentCredentialRef{Kind: CredentialKindGitHubApp}},
		TriggerMetadata: map[string]any{"repo": "acme/private"},
	}

	require.False(t, ae.applySourceGitCredential(context.Background(), "run-1", run, req))
	assert.Zero(t, minter.calls, "a run without a verified subject has no read credential target")
	assert.NotContains(t, req.EnvVars, "GH_TOKEN")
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

// definitionGitSource is an agent definition that names the project data source
// whose App mints its sandbox credential, and pins the repository to mint for.
func definitionGitSource() *AgentDefinition {
	return &AgentDefinition{
		ID: "def-1",
		SandboxConfig: map[string]any{
			"enabled":                  true,
			"git_credential_source_id": "11111111-1111-1111-1111-111111111111",
			"repo_source": map[string]any{
				"type":   "fixed",
				"url":    "https://github.com/acme/repo.git",
				"branch": "dev",
			},
		},
	}
}

// A manual, scheduled or chat run has no verified source subject, so it used to
// fall back to the deployment-global token. A definition that names a project
// data source now gets a per-project, per-repository installation token instead.
func TestApplySourceGitCredential_DefinitionSourceMintsForManualRun(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{ProjectID: "proj-1", AgentDefinition: definitionGitSource()}

	got := ae.applySourceGitCredential(context.Background(), "run-1", nil, req)

	require.True(t, got)
	require.Equal(t, 1, minter.calls)
	assert.Equal(t, "proj-1", minter.projectID)
	assert.Equal(t, "11111111-1111-1111-1111-111111111111", minter.sourceID)
	assert.Equal(t, "acme/repo", minter.repo, "the repository comes from the definition, never from metadata")
	assert.Equal(t, map[string]string{"contents": "write", "pull_requests": "write"}, minter.permissions)
	assert.Equal(t, "ghs_test_token", req.EnvVars["GH_TOKEN"])
}

// A task_context repo source takes its repository from run metadata, which the
// model and any trigger body can write. A credential whose repository the model
// can choose is exactly what the verified-subject rule exists to prevent.
func TestApplySourceGitCredential_DefinitionSourceRequiresFixedRepo(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	def := definitionGitSource()
	def.SandboxConfig["repo_source"] = map[string]any{"type": "task_context"}
	req := &ExecuteRequest{
		ProjectID:       "proj-1",
		AgentDefinition: def,
		TriggerMetadata: map[string]any{"repo": "acme/private"},
	}

	require.False(t, ae.applySourceGitCredential(context.Background(), "run-1", nil, req))
	assert.Zero(t, minter.calls, "a model-chosen repository must never select a credential")
	assert.NotContains(t, req.EnvVars, "GH_TOKEN")
}

// A verified issue subject keeps its own source identity: the definition's
// configured source is a fallback for runs that have none, not an override.
func TestApplySourceGitCredential_IssueSubjectWinsOverDefinitionSource(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:       "proj-1",
		AgentDefinition: definitionGitSource(),
		SourceSubject:   issueSubject(),
	}

	ae.applySourceGitCredential(context.Background(), "run-1", nil, req)

	require.Equal(t, 1, minter.calls)
	assert.Equal(t, "src-1", minter.sourceID)
	assert.Equal(t, "acme/repo", minter.repo)
}

// A credential-denying run with no subject still gets the downscoped token when
// its definition names a source: plan mode must be able to read the private
// repository it is planning against.
func TestApplySourceGitCredential_NoWriteRunDefinitionSourceMintsReadOnly(t *testing.T) {
	minter := &fakeSourceCredentialMinter{}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{
		ProjectID:          "proj-1",
		AgentDefinition:    definitionGitSource(),
		NoWriteCredentials: true,
		Profile:            ProfilePlanID,
	}

	require.True(t, ae.applySourceGitCredential(context.Background(), "run-1", nil, req))
	require.Equal(t, 1, minter.calls)
	assert.Equal(t, "acme/repo", minter.repo)
	assert.Equal(t, map[string]string{"contents": "read"}, minter.permissions,
		"a plan run must never ask for a write permission")
}

// A failed definition-path mint is best-effort like the subject path: the run
// provisions without a source credential and falls back to whatever the
// deployment configured.
func TestApplySourceGitCredential_DefinitionSourceMintErrorIsBestEffort(t *testing.T) {
	minter := &fakeSourceCredentialMinter{err: errors.New("installation deleted")}
	ae := credentialTestExecutor(minter)
	req := &ExecuteRequest{ProjectID: "proj-1", AgentDefinition: definitionGitSource()}

	require.False(t, ae.applySourceGitCredential(context.Background(), "run-1", nil, req))
	assert.Equal(t, 1, minter.calls)
	assert.NotContains(t, req.EnvVars, "GH_TOKEN")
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
