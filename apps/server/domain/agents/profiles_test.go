package agents

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/adk/v2/tool"
)

func workspaceDef() *AgentDefinition {
	return &AgentDefinition{
		Name:         "coding",
		SystemPrompt: strPtr("You are a coding agent."),
		BannedTools:  []string{"web-search-brave"},
		SandboxConfig: map[string]any{
			"enabled":              true,
			"repo_source":          map[string]any{"type": "fixed", "url": "https://github.com/o/r", "branch": "dev"},
			"tools":                []any{"bash", "read", "write", "edit", "git"},
			"git_token_secret_ref": "SANDBOX_GIT_TOKEN",
			"env_vars":             map[string]any{"GH_TOKEN": "ghs_x", "GITHUB_TOKEN": "ghs_y", "FOO": "bar"},
		},
		Config: map[string]any{},
	}
}

func TestProfiles_BuiltinPlanOnlyWhenTheDefinitionHasAWorkspace(t *testing.T) {
	withWorkspace := workspaceDef()
	profiles := withWorkspace.Profiles()
	if len(profiles) != 1 || profiles[0].ID != ProfilePlanID {
		t.Fatalf("workspace definition profiles = %+v, want exactly the built-in plan", profiles)
	}
	if !profiles[0].NoWriteCredentials {
		t.Error("built-in plan must deny write credentials")
	}
	for _, want := range []string{
		"workspace_write", "workspace_edit", "workspace_git",
		"spawn_agents", "trigger_agent",
		"agent-create", "agent-question-respond", "agent-hook-create", "work_transition",
	} {
		if !containsString(profiles[0].BannedTools, want) {
			t.Errorf("built-in plan bans %v, want %q", profiles[0].BannedTools, want)
		}
	}

	noWorkspace := &AgentDefinition{Name: "review"}
	if got := noWorkspace.Profiles(); len(got) != 0 {
		t.Fatalf("workspace-less definition profiles = %+v, want none", got)
	}
	// A stored workspace config that is disabled provisions no workspace, so it
	// offers no plan profile either.
	disabled := workspaceDef()
	disabled.SandboxConfig["enabled"] = false
	if got := disabled.Profiles(); len(got) != 0 {
		t.Fatalf("disabled-workspace definition profiles = %+v, want none", got)
	}
	// A nil definition must not panic: the A2A card builds skills from whatever
	// the repository returned.
	var nilDef *AgentDefinition
	if got := nilDef.Profiles(); len(got) != 0 {
		t.Fatalf("nil definition profiles = %+v, want none", got)
	}
}

func TestProfiles_ConfigOverridesBuiltinsInOrder(t *testing.T) {
	def := workspaceDef()
	// A stored profile replaces the built-in of the same id; a new one appends;
	// a disabled one is removed (including a built-in). Both the typed form and
	// the JSONB-decoded form must parse, because Config round-trips through JSON.
	def.Config[ProfilesConfigKey] = []AgentProfile{
		{ID: ProfilePlanID, Label: "Plan hard", BannedTools: []string{"workspace_bash"}},
		{ID: "audit", Label: "Audit", NoWriteCredentials: true},
	}
	profiles := def.Profiles()
	if len(profiles) != 2 {
		t.Fatalf("profiles = %+v, want 2 (plan replaced, audit appended)", profiles)
	}
	if profiles[0].ID != ProfilePlanID || profiles[0].Label != "Plan hard" {
		t.Errorf("plan = %+v, want the configured label to replace the built-in", profiles[0])
	}
	if profiles[1].ID != "audit" || !profiles[1].NoWriteCredentials {
		t.Errorf("second profile = %+v, want audit with NoWriteCredentials", profiles[1])
	}

	// JSON-decoded form (what a JSONB column actually yields) plus a disable.
	var decoded []any
	if err := json.Unmarshal([]byte(`[{"id":"audit","label":"Audit"},{"id":"plan","disabled":true}]`), &decoded); err != nil {
		t.Fatalf("decode fixture: %v", err)
	}
	def.Config[ProfilesConfigKey] = decoded
	profiles = def.Profiles()
	if len(profiles) != 1 || profiles[0].ID != "audit" {
		t.Fatalf("profiles = %+v, want only audit (plan disabled)", profiles)
	}

	// A malformed entry is not an error: the definition still works with its
	// built-ins, rather than failing a read.
	def.Config[ProfilesConfigKey] = "not-a-list"
	if got := def.Profiles(); len(got) != 1 || got[0].ID != ProfilePlanID {
		t.Fatalf("malformed profiles = %+v, want just the built-in plan", got)
	}
}

func TestProfileByID(t *testing.T) {
	def := workspaceDef()
	if p, ok := def.ProfileByID(""); !ok || p.ID != "" {
		t.Errorf("empty id = (%+v, %v), want the default profile with ok=true", p, ok)
	}
	if p, ok := def.ProfileByID(ProfilePlanID); !ok || p.ID != ProfilePlanID {
		t.Errorf("plan = (%+v, %v), want the built-in", p, ok)
	}
	if _, ok := def.ProfileByID("nope"); ok {
		t.Error("unknown profile resolved; it must not, or a typo would run in build mode")
	}
	// A definition with no workspace has no plan, so asking for it fails rather
	// than silently executing the request in build mode.
	if _, ok := (&AgentDefinition{Name: "review"}).ProfileByID(ProfilePlanID); ok {
		t.Error("workspace-less definition resolved plan")
	}
}

func TestWithProfile_NarrowsWithoutMutatingTheDefinition(t *testing.T) {
	def := workspaceDef()
	profile, _ := def.ProfileByID(ProfilePlanID)
	effective := def.WithProfile(profile)

	if !containsString(effective.BannedTools, "workspace_write") {
		t.Errorf("effective banned tools = %v, want workspace_write added", effective.BannedTools)
	}
	// The definition's own bans survive, and the original slice is untouched.
	if !containsString(effective.BannedTools, "web-search-brave") {
		t.Errorf("effective banned tools = %v, want the definition's own ban preserved", effective.BannedTools)
	}
	if containsString(def.BannedTools, "workspace_write") {
		t.Fatalf("WithProfile mutated the shared definition: %v", def.BannedTools)
	}

	// The empty profile is the definition itself.
	if got := def.WithProfile(AgentProfile{}); got != def {
		t.Error("empty profile must return the definition unchanged, not a copy")
	}
}

func TestWithProfile_StripsEveryCredentialSourceAndKeepsTheCheckout(t *testing.T) {
	def := workspaceDef()
	effective := def.WithProfile(AgentProfile{ID: "plan", NoWriteCredentials: true})

	if v, ok := effective.SandboxConfig["git_token_secret_ref"]; ok && v != "" {
		t.Errorf("git_token_secret_ref survived: %v", v)
	}
	if _, ok := effective.SandboxConfig["git_token"]; ok {
		t.Error("legacy git_token survived the strip")
	}
	env, _ := effective.SandboxConfig["env_vars"].(map[string]any)
	for _, key := range []string{"GH_TOKEN", "GITHUB_TOKEN"} {
		if _, ok := env[key]; ok {
			t.Errorf("%s survived the strip", key)
		}
	}
	if env["FOO"] != "bar" {
		t.Errorf("non-credential env var dropped: %v", env)
	}
	// The clone must still happen: the run has to read the repository.
	repo, _ := effective.SandboxConfig["repo_source"].(map[string]any)
	if repo["url"] != "https://github.com/o/r" || repo["branch"] != "dev" {
		t.Errorf("repo_source lost: %v", repo)
	}

	// The original config is not the map that was stripped.
	if _, ok := def.SandboxConfig["git_token_secret_ref"]; !ok {
		t.Error("WithProfile mutated the shared sandbox config")
	}
}

func TestWithProfile_AppendsSystemPromptSuffix(t *testing.T) {
	def := workspaceDef()
	profile, _ := def.ProfileByID(ProfilePlanID)
	effective := def.WithProfile(profile)
	if effective.SystemPrompt == nil {
		t.Fatal("system prompt cleared")
	}
	if got := *effective.SystemPrompt; got == *def.SystemPrompt {
		t.Error("plan suffix not appended")
	} else if !strings.Contains(got, "You are a coding agent.") || !strings.Contains(got, "Plan mode") {
		t.Errorf("prompt = %q, want the definition's prompt followed by the plan suffix", got)
	}
	if *def.SystemPrompt != "You are a coding agent." {
		t.Errorf("original prompt mutated: %q", *def.SystemPrompt)
	}

	// A definition with no prompt still gets the suffix.
	bare := workspaceDef()
	bare.SystemPrompt = nil
	if p := bare.WithProfile(profile); p.SystemPrompt == nil || *p.SystemPrompt == "" {
		t.Error("suffix lost when the definition has no prompt")
	}
}

func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

// namedTool is a minimal tool.Tool, used to assert ban filtering by name.
type namedTool struct{ name string }

func (n namedTool) Name() string        { return n.name }
func (n namedTool) Description() string { return "" }
func (n namedTool) IsLongRunning() bool { return false }

// TestPlanProfileRemovesAppendedTools pins the ban against the FINAL assembled
// toolset. Workspace, coordination and terminator tools are appended after the
// pool resolves, so a ban that only ran on the pool result would leave the
// profile's write tools visible to the model.
func TestPlanProfileRemovesAppendedTools(t *testing.T) {
	def := workspaceDef()
	profile, ok := def.ProfileByID(ProfilePlanID)
	if !ok {
		t.Fatal("built-in plan profile missing")
	}
	effective := def.WithProfile(profile)

	assembled := []tool.Tool{
		namedTool{"brave_search"},           // a pool tool
		namedTool{"workspace_read"},         // read stays: plan still investigates
		namedTool{"workspace_bash"},         // tests stay
		namedTool{"workspace_write"},        // appended workspace tool, must go
		namedTool{"workspace_edit"},         // appended workspace tool, must go
		namedTool{"workspace_git"},          // appended workspace tool, must go
		namedTool{"spawn_agents"},           // delegation side door, must go
		namedTool{"trigger_agent"},          // the other run launcher, must go
		namedTool{"agent-create"},           // authors a run, must go
		namedTool{"agent-question-respond"}, // resumes a paused run, must go
		namedTool{"agent-hook-create"},      // mutates agent state, must go
		namedTool{"work_transition"},        // advances a work object, must go
		namedTool{"list_available_agents"},  // read-only, stays
		namedTool{"web-search-brave"},       // the definition's own ban, must stay banned
		nil,                                 // a nil append is dropped, not a panic
	}

	got := filterBannedTools(assembled, bannedToolsOf(ExecuteRequest{AgentDefinition: effective}))
	names := make([]string, 0, len(got))
	for _, tl := range got {
		names = append(names, tl.Name())
	}

	for _, want := range []string{"workspace_read", "workspace_bash", "brave_search", "list_available_agents"} {
		if !containsString(names, want) {
			t.Errorf("plan toolset = %v, want %q kept", names, want)
		}
	}
	for _, banned := range []string{
		"workspace_write", "workspace_edit", "workspace_git",
		"spawn_agents", "trigger_agent",
		"agent-create", "agent-question-respond", "agent-hook-create", "work_transition",
		"web-search-brave",
	} {
		if containsString(names, banned) {
			t.Errorf("plan toolset = %v, want %q removed", names, banned)
		}
	}
	if len(got) != 4 {
		t.Errorf("plan toolset = %v, want exactly the 4 permitted tools", names)
	}

	// A definition without bans is untouched: the filter is a no-op for build.
	if same := filterBannedTools(assembled[:3], bannedToolsOf(ExecuteRequest{AgentDefinition: &AgentDefinition{Name: "build"}})); len(same) != 3 {
		t.Errorf("unbanned toolset length = %d, want 3", len(same))
	}
}

// The persisted run row is the authority on the profile. This is the property
// that makes plan mode safe on every execution path — a resume through a
// surface that forgot to prepare the overlay (session UI, share, MCP, the
// stream endpoint, a crash reclaim) still executes narrowed.
func TestApplyRunProfile_TakesAuthorityFromTheRunRow(t *testing.T) {
	def := workspaceDef()
	run := &AgentRun{ID: "run-plan", Profile: strPtr(ProfilePlanID)}

	req := ExecuteRequest{AgentDefinition: def}
	if err := req.ApplyRunProfile(run); err != nil {
		t.Fatalf("ApplyRunProfile: %v", err)
	}

	if req.Profile != ProfilePlanID {
		t.Errorf("req.Profile = %q, want %q", req.Profile, ProfilePlanID)
	}
	if !req.NoWriteCredentials {
		t.Error("plan run did not tighten the credential gate")
	}
	wantBanned := append([]string{"workspace_write", "workspace_edit", "workspace_git"}, delegationTools...)
	for _, banned := range wantBanned {
		if !containsString(req.AgentDefinition.BannedTools, banned) {
			t.Errorf("effective bans = %v, want %q", req.AgentDefinition.BannedTools, banned)
		}
	}
	// The definition is copied, not mutated: the repository caches it and the
	// next build run must still see its write tools.
	if containsString(def.BannedTools, "workspace_write") {
		t.Error("the shared definition was mutated by a plan run")
	}

	// A build run (NULL/empty profile) leaves the request untouched, so a
	// caller-supplied stricter gate is not loosened.
	build := ExecuteRequest{AgentDefinition: def, NoWriteCredentials: true}
	if err := build.ApplyRunProfile(&AgentRun{ID: "run-build"}); err != nil {
		t.Fatalf("ApplyRunProfile(build): %v", err)
	}
	if build.Profile != "" || !build.NoWriteCredentials {
		t.Errorf("build request = {profile:%q noWrite:%v}, want unchanged", build.Profile, build.NoWriteCredentials)
	}
}

func TestApplyRunProfile_FailsClosedOnAnUnresolvableProfile(t *testing.T) {
	def := workspaceDef()

	// A profile the definition no longer offers must fail, never widen to build.
	req := ExecuteRequest{AgentDefinition: def}
	err := req.ApplyRunProfile(&AgentRun{ID: "run-1", Profile: strPtr("audit")})
	if err == nil {
		t.Fatal("unresolvable profile resolved; it must fail closed")
	}
	if !strings.Contains(err.Error(), "audit") {
		t.Errorf("error = %v, want it to name the profile", err)
	}

	// Same for a run whose definition could not be resolved at all.
	if err := (&ExecuteRequest{}).ApplyRunProfile(&AgentRun{ID: "run-2", Profile: strPtr(ProfilePlanID)}); err == nil {
		t.Fatal("profile run with no definition resolved; it must fail closed")
	}

	// The disabled built-in is gone, so a row that recorded it fails closed too.
	disabled := workspaceDef()
	disabled.Config = map[string]any{ProfilesConfigKey: []any{map[string]any{"id": ProfilePlanID, "disabled": true}}}
	req = ExecuteRequest{AgentDefinition: disabled}
	if err := req.ApplyRunProfile(&AgentRun{ID: "run-3", Profile: strPtr(ProfilePlanID)}); err == nil {
		t.Fatal("run in a disabled profile executed; it must fail closed")
	}
}

// The enforcement point is provisionWorkspace, which every execution path
// passes through before a credential or a tool is resolved. A workspace-less
// executor still runs the derivation (it returns nil, nil afterwards), so this
// exercises the wiring without a sandbox.
func TestProvisionWorkspaceAppliesRunProfileFromTheRow(t *testing.T) {
	ae := &AgentExecutor{}
	req := ExecuteRequest{AgentDefinition: workspaceDef()}
	run := &AgentRun{ID: "run-plan", Profile: strPtr(ProfilePlanID)}

	ws, err := ae.provisionWorkspace(context.Background(), run, &req)
	if err != nil {
		t.Fatalf("provisionWorkspace: %v", err)
	}
	if ws != nil {
		t.Fatalf("workspace-less executor provisioned %+v", ws)
	}
	if !req.NoWriteCredentials {
		t.Error("provisionWorkspace did not apply the run's credential gate")
	}
	if !containsString(req.AgentDefinition.BannedTools, "workspace_write") {
		t.Error("provisionWorkspace did not apply the run's tool bans")
	}
}

// A stored profile that denies write credentials must not leave either run
// launcher available. A launched agent is provisioned and credentialed on its
// own, so delegation is a write path that bypasses the credential strip; the
// invariant cannot depend on a profile remembering to name each launcher.
func TestWithProfile_NoWriteCredentialsBansDelegation(t *testing.T) {
	def := workspaceDef()
	def.Config = map[string]any{ProfilesConfigKey: []any{
		map[string]any{"id": "audit", "label": "Audit", "noWriteCredentials": true, "bannedTools": []any{"workspace_git"}},
	}}
	profile, ok := def.ProfileByID("audit")
	if !ok {
		t.Fatal("configured audit profile missing")
	}
	effective := def.WithProfile(profile)

	// Literal, not derived from credentialDeniedTools: a member dropped from the
	// implementation must fail this test, not disappear from both sides.
	for _, banned := range []string{
		"spawn_agents", "trigger_agent",
		"agent-create", "agent-question-respond", "agent-hook-create", "work_transition",
	} {
		if !containsString(effective.BannedTools, banned) {
			t.Errorf("audit bans = %v, want %q added with the credential gate", effective.BannedTools, banned)
		}
	}
	// Only the named bans are added: the profile did not ask for the other
	// workspace write tools, and WithProfile does not invent them.
	if containsString(effective.BannedTools, "workspace_write") {
		t.Errorf("audit bans = %v, must not gain workspace_write", effective.BannedTools)
	}

	// The executor enforces the same invariant from the flag alone, so a request
	// that set NoWriteCredentials without an applied profile is closed too.
	assembled := []tool.Tool{
		namedTool{ToolNameSpawnAgents}, namedTool{ToolNameACPTriggerRun},
		namedTool{"agent-create"}, namedTool{"agent-question-respond"},
		namedTool{"agent-hook-create"}, namedTool{ToolNameWorkTransition},
		namedTool{ToolNameListAvailableAgents},
	}
	got := filterBannedTools(assembled, bannedToolsOf(ExecuteRequest{AgentDefinition: &AgentDefinition{Name: "coding"}, NoWriteCredentials: true}))
	names := make([]string, 0, len(got))
	for _, tl := range got {
		names = append(names, tl.Name())
	}
	for _, banned := range []string{
		"spawn_agents", "trigger_agent",
		"agent-create", "agent-question-respond", "agent-hook-create", "work_transition",
	} {
		if containsString(names, banned) {
			t.Errorf("assembled tools = %v, want %q removed by the credential gate", names, banned)
		}
	}
	if !containsString(names, ToolNameListAvailableAgents) {
		t.Errorf("assembled tools = %v, want list_available_agents kept (it only reads)", names)
	}
}

// TestPlanProfileBansWildcardDelegation pins the concrete escape from #1397 at
// the tool-pool boundary, not just at the ban filter. A definition with an
// enabled workspace and tools: ["*"] resolves trigger_agent through
// applyACPRestrictions (the wildcard is an explicit opt-in), and only the
// credential-denying profile's ban removes it from the toolset the model sees.
// Without that ban the run could trigger a build child that provisions its own
// sandbox and git token, delivering the write the parent was denied.
func TestPlanProfileBansWildcardDelegation(t *testing.T) {
	tp := buildTestPool(t, allTestTools)
	def := workspaceDef()
	def.Tools = []string{"*"}

	// Precondition: the wildcard opts the definition into the ACP launchers.
	resolved := tp.filterToolDefs(tp.cache["test-project"], def, 0, DefaultMaxDepth)
	resolvedNames := toolNames(resolved)
	for _, launcher := range delegationTools {
		if !containsString(resolvedNames, launcher) {
			t.Fatalf("wildcard tool pool = %v, want %q resolved: the escape precondition", resolvedNames, launcher)
		}
	}

	plan, ok := def.ProfileByID(ProfilePlanID)
	if !ok {
		t.Fatal("built-in plan profile missing")
	}
	effective := def.WithProfile(plan)
	req := ExecuteRequest{AgentDefinition: effective, NoWriteCredentials: true}

	assembled := make([]tool.Tool, 0, len(resolved))
	for _, d := range resolved {
		assembled = append(assembled, namedTool{d.Name})
	}
	got := filterBannedTools(assembled, bannedToolsOf(req))
	names := make([]string, 0, len(got))
	for _, tl := range got {
		names = append(names, tl.Name())
	}

	for _, launcher := range delegationTools {
		if containsString(names, launcher) {
			t.Errorf("plan toolset = %v, want %q removed on the wildcard path", names, launcher)
		}
	}
	// Reading the agent catalog stays: it cannot start a run.
	if !containsString(names, ToolNameACPListAgents) {
		t.Errorf("plan toolset = %v, want %q kept (it only reads)", names, ToolNameACPListAgents)
	}
	if !containsString(names, "graph-query") {
		t.Errorf("plan toolset = %v, want non-delegation tools kept", names)
	}
}

// A plan run still needs to read a private fixed repository, and the
// admin-configured project source is the reference a contents:read token is
// minted from. It is not a credential value, so the strip keeps it.
func TestWithProfile_KeepsConfiguredCredentialSourceReference(t *testing.T) {
	def := workspaceDef()
	def.SandboxConfig["git_credential_source_id"] = "11111111-1111-1111-1111-111111111111"

	effective := def.WithProfile(AgentProfile{ID: "plan", NoWriteCredentials: true})

	if got := effective.SandboxConfig["git_credential_source_id"]; got != "11111111-1111-1111-1111-111111111111" {
		t.Errorf("git_credential_source_id = %v, want the admin-written source reference preserved", got)
	}
	// Everything that carries a credential value is still gone.
	if _, ok := effective.SandboxConfig["git_token_secret_ref"]; ok {
		t.Error("git_token_secret_ref survived the strip")
	}
	if _, ok := effective.SandboxConfig["git_token"]; ok {
		t.Error("legacy git_token survived the strip")
	}
}
