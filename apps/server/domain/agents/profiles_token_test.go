package agents

import (
	"context"
	"testing"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// A credential-denying run must not keep the caller's write-capable token: the
// transport supplies one, and injecting it into the sandbox would hand back via
// bash exactly the write the profile denied (issue #1402).
func TestRunAuthToken_CredentialDenyingRunReplacesCallerToken(t *testing.T) {
	svc := &fakeEphemeralTokenSvc{}
	ae := &AgentExecutor{apiTokenSvc: svc, log: testAgentLogger()}

	req := &ExecuteRequest{
		AgentDefinition: workspaceDef(),
		ProjectID:       "proj-1",
		OrgID:           "org-1",
		AuthToken:       "emt_caller_write_capable",
	}
	run := &AgentRun{ID: "run-plan", Profile: strPtr(ProfilePlanID)}

	token, replace := ae.runAuthToken(context.Background(), req, run)
	if token != "emt_fake_read_only" {
		t.Fatalf("run token = %q, want the read-only mint", token)
	}
	if !replace {
		t.Fatal("replace context token = false, want the caller token overwritten")
	}
	if req.AuthToken != "emt_fake_read_only" {
		t.Errorf("sandbox token = %q, want the caller token replaced by the read-only mint", req.AuthToken)
	}
	if req.EphemeralTokenID != "eph-ro-1" {
		t.Errorf("ephemeral token id = %q, want the read-only mint recorded for revocation", req.EphemeralTokenID)
	}
	if len(svc.readOnlyMintedTokenIDs) != 1 {
		t.Errorf("read-only mints = %v, want exactly one", svc.readOnlyMintedTokenIDs)
	}
	if len(svc.mintedTokenIDs) != 0 {
		t.Errorf("full ephemeral mints = %v, want none for a credential-denying run", svc.mintedTokenIDs)
	}
}

// The run's API token also authenticates in-process loopback calls. When a
// background plan run had no sandbox token, the read-only mint must replace the
// caller token in the context but must NOT introduce a sandbox token: read-only
// is still a grant the run did not have before.
func TestRunAuthToken_DoesNotGrantSandboxTokenToBackgroundDenyingRun(t *testing.T) {
	svc := &fakeEphemeralTokenSvc{}
	ae := &AgentExecutor{apiTokenSvc: svc, log: testAgentLogger()}

	ctx := auth.ContextWithRawToken(context.Background(), "emt_caller_write_capable")
	req := &ExecuteRequest{
		AgentDefinition: workspaceDef(),
		ProjectID:       "proj-1",
		OrgID:           "org-1",
	}
	run := &AgentRun{ID: "run-plan", Profile: strPtr(ProfilePlanID)}

	token, replace := ae.runAuthToken(ctx, req, run)
	if token != "emt_fake_read_only" {
		t.Fatalf("run token = %q, want the read-only mint", token)
	}
	if !replace {
		t.Fatal("replace context token = false, want the caller token overwritten")
	}
	if req.AuthToken != "" {
		t.Errorf("sandbox token = %q, want none (the run never had one)", req.AuthToken)
	}
	if len(svc.readOnlyMintedTokenIDs) != 1 {
		t.Errorf("read-only mints = %v, want exactly one", svc.readOnlyMintedTokenIDs)
	}
}

// A build run keeps the existing behaviour and never gets a narrowed mint.
func TestRunAuthToken_BuildRunKeepsCallerToken(t *testing.T) {
	svc := &fakeEphemeralTokenSvc{}
	ae := &AgentExecutor{apiTokenSvc: svc, log: testAgentLogger()}

	req := &ExecuteRequest{
		AgentDefinition: workspaceDef(),
		ProjectID:       "proj-1",
		OrgID:           "org-1",
		AuthToken:       "emt_build",
	}
	token, replace := ae.runAuthToken(context.Background(), req, &AgentRun{ID: "run-build"})
	if token != "emt_build" || !replace {
		t.Fatalf("build token = (%q, %v), want the caller token unchanged", token, replace)
	}
	if len(svc.mintedTokenIDs) != 0 || len(svc.readOnlyMintedTokenIDs) != 0 {
		t.Errorf("mints = (%v, %v), want none when the caller supplied a token", svc.mintedTokenIDs, svc.readOnlyMintedTokenIDs)
	}
}

// With no mint path (anonymous/share runs set DisableAuthMint) a credential-
// denying run gets no token at all rather than falling back to a wider one.
func TestRunAuthToken_DenyingRunWithoutMintHasNoToken(t *testing.T) {
	svc := &fakeEphemeralTokenSvc{}
	ae := &AgentExecutor{apiTokenSvc: svc, log: testAgentLogger()}

	ctx := auth.ContextWithRawToken(context.Background(), "emt_caller_write_capable")
	req := &ExecuteRequest{
		AgentDefinition:    workspaceDef(),
		ProjectID:          "proj-1",
		OrgID:              "org-1",
		AuthToken:          "emt_caller_write_capable",
		DisableAuthMint:    true,
		NoWriteCredentials: true,
	}

	token, replace := ae.runAuthToken(ctx, req, &AgentRun{ID: "run-plan", Profile: strPtr(ProfilePlanID)})
	if token != "" {
		t.Errorf("run token = %q, want empty (no fallback to the caller token)", token)
	}
	if !replace {
		t.Fatal("replace context token = false, want the caller token cleared")
	}
	if req.AuthToken != "" {
		t.Errorf("sandbox token = %q, want none", req.AuthToken)
	}
	if len(svc.readOnlyMintedTokenIDs) != 0 || len(svc.mintedTokenIDs) != 0 {
		t.Errorf("mints = (%v, %v), want none when minting is disabled", svc.readOnlyMintedTokenIDs, svc.mintedTokenIDs)
	}
}
