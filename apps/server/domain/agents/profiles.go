package agents

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/emergent-company/emergent.memory/domain/sandbox"
)

// ProfilesConfigKey is the Config key on an agent definition that holds the
// definition's agent profiles ([]AgentProfile, or the same shape JSON-decoded
// from the API). Absent means "the built-in profiles only".
const ProfilesConfigKey = "profiles"

// ProfilePlanID is the id of the built-in read-only profile every
// workspace-enabled definition gets. It is the profile the ACP bridge exposes as
// "<agent>-plan" and the one a client selects to investigate without changing
// anything.
const ProfilePlanID = "plan"

// AgentProfile is a named, sparse overlay on an agent definition. A profile
// never redefines the agent: it narrows what the run may do. The zero value of
// every field means "inherit the definition", so a profile is a preset of the
// fields it names, not a second definition.
//
// Stored in AgentDefinition.Config[ProfilesConfigKey]; the built-in profiles are
// computed (see AgentDefinition.Profiles), never stored.
type AgentProfile struct {
	ID          string `json:"id"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`

	// BannedTools are added to the definition's BannedTools for a run in this
	// profile. Banning is what removes a tool from the model's schema; a
	// toolPolicies deny only fails the call after the model has chosen it.
	BannedTools []string `json:"bannedTools,omitempty"`

	// NoWriteCredentials strips every write-capable git credential the
	// definition could provision with, so the run can read the repository but
	// cannot push, and downscopes the run's Memory API token to the read-only
	// scope set (see apitoken.CreateEphemeralReadOnly). The sandbox is per run,
	// so a local write is discarded; without a push credential there is nothing
	// to deliver with, and without a write scope bash cannot use the API to
	// start another run or mutate the graph either (issue #1402).
	//
	// A source-backed run may still be minted a contents:read installation token
	// (downscoped at mint time — see AgentExecutor.applyReadOnlyGitCredential),
	// so plan mode can clone and read a private repository. The token is scoped
	// to the one repository the run's verified source subject names. A run with
	// no verified subject provisions a credential-free clone: a public
	// repository works, and a private one fails provisioning explicitly rather
	// than silently producing an empty workspace.
	//
	// It is a capability narrowing, not a network sandbox: bash still runs
	// repository code and can reach the network. A hostile repository is not
	// made safe by plan mode; it simply has no write to reach.
	NoWriteCredentials bool `json:"noWriteCredentials,omitempty"`

	// SystemPromptSuffix is appended to the definition's system prompt for a run
	// in this profile, so the agent is told what it may not do instead of
	// discovering it by a refused tool call.
	SystemPromptSuffix string `json:"systemPromptSuffix,omitempty"`

	// Disabled removes a profile (including a built-in one) from the definition.
	Disabled bool `json:"disabled,omitempty"`
}

// planSystemPromptSuffix is appended to the definition's prompt in plan mode.
// It states the boundary as a property of the run, not a request: the tools are
// absent and the run holds at most a read-only git credential, so an attempt is
// a wasted step.
const planSystemPromptSuffix = `## Plan mode

You are in **plan mode**. Investigate and propose; do not change anything.

- You have no write, edit or git tool, and this workspace holds at most a
  read-only git credential, so you cannot commit, push or otherwise deliver a
  change. Do not try to work around it with shell redirection, a commit, the
  GitHub CLI, or a network request: the attempt fails and costs a step.
- You cannot delegate the change to a sub-agent either, and the API token this
  run holds is read-only: calling the API from bash cannot create agents, start
  runs, answer or advance them, or write to the graph. Implementation is the
  user's next step, in build mode.
- Read the code, run builds and tests, and then answer with the plan: the files
  to change, the edits, and how each one would be verified.
- If the user asks you to implement the change, say plainly that it needs build
  mode.`

// delegationTools are the tools that start another agent run. A
// credential-denying profile bans every one of them: a launched agent is
// provisioned and credentialed on its own, so a delegated run would bypass the
// parent's credential strip and could deliver the write the parent was denied.
//
// This is the run-launch subset of credentialDeniedTools, not the whole ban set.
// stateChangeTools names the other side: tools that mutate durable state or
// advance a run without launching one, which plan mode's "change nothing" also
// forbids. The underlying boundary for both is the read-only token the run is
// minted (apitoken.CreateEphemeralReadOnly), so a launcher or writer this list
// does not yet name still cannot reach the API with a write scope. Tools that
// only list or read (list_available_agents, agent-list, graph-query) stay
// available.
var delegationTools = []string{ToolNameSpawnAgents, ToolNameACPTriggerRun}

// stateChangeTools mutate durable state or advance a run without launching a
// new one: authoring a runtime agent, resuming a paused run with a
// model-authored message, creating a webhook hook, and moving a work object
// along its transition graph. None pushes code, so they are not a second git
// path; they are still state changes a read-only investigation must not make.
var stateChangeTools = []string{
	ToolNameAgentCreate,
	ToolNameAgentQuestionRespond,
	ToolNameAgentHookCreate,
	ToolNameWorkTransition,
	ToolNameWorkClaim,
}

// credentialDeniedTools is the union a credential-denying profile bans. It is
// applied from the profile *and* from the NoWriteCredentials flag, so an
// execution path that set the flag without the overlay is narrowed the same
// way. It is not an exhaustive list of every write tool; the read-only run
// token is the boundary, and this set keeps the model from wasting steps on
// tools it cannot use.
var credentialDeniedTools = append(append([]string{}, delegationTools...), stateChangeTools...)

// BuiltinPlanProfile returns the built-in read-only profile. It is offered by
// every definition with a workspace; definitions without one have no
// repository to protect and no plan/build distinction to make.
func BuiltinPlanProfile() AgentProfile {
	return AgentProfile{
		ID:          ProfilePlanID,
		Label:       "Plan",
		Description: "Investigation with no write tools and at most a read-only git credential: propose the change, do not modify or push.",
		BannedTools: append([]string{
			"workspace_write",
			"workspace_edit",
			"workspace_git",
		}, credentialDeniedTools...),
		NoWriteCredentials: true,
		SystemPromptSuffix: planSystemPromptSuffix,
	}
}

// Profiles returns the selectable profiles for the definition: the built-in
// plan profile (workspace definitions only) overlaid by any stored in
// Config[ProfilesConfigKey]. A stored entry replaces a built-in with the same id,
// and Disabled removes it. The order is stable (built-ins first, then stored
// entries in their configured order) so a client's mode list does not shuffle
// between reads.
//
// Replacement is wholesale and deliberate: `{"id":"plan","label":"Plan"}` drops
// every safety field the built-in carried. Config is the definition editor's
// privilege boundary — an editor who could rewrite Config could grant the write
// tools directly — so the reserved id is not merged. Client surfaces still
// advertise the entry as "Plan", so weakening it is a reviewed edit, not a
// silent capability change.
func (d *AgentDefinition) Profiles() []AgentProfile {
	if d == nil {
		return nil
	}

	out := make([]AgentProfile, 0, 4)
	if d.hasWorkspace() {
		out = append(out, BuiltinPlanProfile())
	}

	for _, p := range d.configuredProfiles() {
		id := strings.TrimSpace(p.ID)
		if id == "" {
			continue
		}
		p.ID = id
		idx := -1
		for i := range out {
			if out[i].ID == id {
				idx = i
				break
			}
		}
		switch {
		case p.Disabled:
			if idx >= 0 {
				out = append(out[:idx], out[idx+1:]...)
			}
		case idx >= 0:
			out[idx] = p
		default:
			out = append(out, p)
		}
	}
	return out
}

// hasWorkspace reports whether the definition actually provisions a workspace.
// A stored SandboxConfig with enabled=false is not one: the provisioner returns
// no workspace for it, so there is no repository for a plan run to protect and
// no plan/build distinction to offer.
func (d *AgentDefinition) hasWorkspace() bool {
	if d == nil || len(d.SandboxConfig) == 0 {
		return false
	}
	cfg, err := sandbox.ParseAgentSandboxConfig(d.SandboxConfig)
	if err != nil || cfg == nil {
		return false
	}
	return cfg.Enabled
}

// configuredProfiles decodes Config[ProfilesConfigKey]. The value arrives either
// as the typed slice (a blueprint or an in-process write) or as the []any of
// map[string]any that JSONB decodes to, so a round trip is the one parser that
// handles both. A malformed value yields no configured profiles rather than
// failing a read: profiles narrow a run, and a definition that cannot express one
// still works with its built-ins.
func (d *AgentDefinition) configuredProfiles() []AgentProfile {
	if d == nil || len(d.Config) == 0 {
		return nil
	}
	raw, ok := d.Config[ProfilesConfigKey]
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []AgentProfile
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return out
}

// ApplyRunProfile makes the persisted run row the authority on the profile.
//
// Every execution entry point — a fresh run, a HITL resume, a share/anonymous
// resume, a crash or lease reclaim, an in-process session UI, a coordination
// child — carries an ExecuteRequest whose AgentDefinition and
// NoWriteCredentials the caller may or may not have prepared. The run row is the
// one thing they all have in common, and it is written at creation, so
// re-deriving the overlay here is what makes the read-only guarantee a property
// of the executor rather than of every caller remembering two new fields.
//
// An empty profile is the default (build) run: the request is left as given. A
// profile the definition no longer offers is an error, never a fallback to
// build — widening is exactly the escalation the profile exists to prevent, and
// a caller that cannot fail closed must not silently run with write tools.
func (req *ExecuteRequest) ApplyRunProfile(run *AgentRun) error {
	if req == nil || run == nil {
		return nil
	}
	profileID := strings.TrimSpace(derefString(run.Profile))
	if profileID == "" {
		return nil
	}
	if req.AgentDefinition == nil {
		return fmt.Errorf("run %s records profile %q but no agent definition was resolved", run.ID, profileID)
	}
	profile, ok := req.AgentDefinition.ProfileByID(profileID)
	if !ok || profile.ID == "" {
		return fmt.Errorf("run %s records profile %q, which agent definition %q no longer offers", run.ID, profileID, req.AgentDefinition.Name)
	}
	req.AgentDefinition = req.AgentDefinition.WithProfile(profile)
	req.Profile = profile.ID
	if profile.NoWriteCredentials {
		req.NoWriteCredentials = true
	}
	return nil
}

// ProfileByID resolves a selectable profile by id. An empty id is the default
// (build) profile: the definition as written, which is not an error.
func (d *AgentDefinition) ProfileByID(id string) (AgentProfile, bool) {
	if strings.TrimSpace(id) == "" {
		return AgentProfile{}, true
	}
	if d == nil {
		return AgentProfile{}, false
	}
	for _, p := range d.Profiles() {
		if p.ID == id {
			return p, true
		}
	}
	return AgentProfile{}, false
}

// WithProfile returns the definition a run in this profile executes with. It
// copies the definition rather than mutating it: definitions are shared (the
// repository caches them, and a resume re-reads the row), so a profile applied
// in place would leak into the next build run.
//
// The empty profile returns the definition unchanged.
func (d *AgentDefinition) WithProfile(p AgentProfile) *AgentDefinition {
	if d == nil || p.ID == "" {
		return d
	}

	effective := *d

	if len(p.BannedTools) > 0 {
		effective.BannedTools = unionToolNames(d.BannedTools, p.BannedTools)
	}

	if suffix := strings.TrimSpace(p.SystemPromptSuffix); suffix != "" {
		base := ""
		if d.SystemPrompt != nil {
			base = strings.TrimSpace(*d.SystemPrompt)
		}
		merged := suffix
		if base != "" {
			merged = base + "\n\n" + suffix
		}
		effective.SystemPrompt = &merged
	}

	if p.NoWriteCredentials {
		effective.SandboxConfig = stripSandboxCredentials(d.SandboxConfig)
		// A credential-denying run must not change state through a tool. Every
		// delegation tool starts a run provisioned and credentialed on its own,
		// and the state-change tools author or advance runs — the invariant cannot
		// depend on a profile remembering to name each one.
		effective.BannedTools = unionToolNames(effective.BannedTools, credentialDeniedTools)
	}

	return &effective
}

// unionToolNames returns a new slice holding first then the members of second
// that are not already present, preserving order. It never aliases its inputs,
// so the caller's definition is not modified.
func unionToolNames(first, second []string) []string {
	out := make([]string, 0, len(first)+len(second))
	seen := make(map[string]bool, len(first)+len(second))
	for _, group := range [][]string{first, second} {
		for _, name := range group {
			name = strings.TrimSpace(name)
			if name == "" || seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// stripSandboxCredentials removes every git credential a workspace config could
// provision with, leaving the repository source and branch intact so the run
// still gets a checkout. It leaves unknown keys alone: the config is a JSONB
// document and a round trip must not drop a field this package does not model.
//
// All three credential sources are cleared, because provisioning resolves them
// in the order git_token_secret_ref → git_token → env_vars
// (sandbox.ResolveGitTokenForConfig). git_credential_source_id is deliberately
// kept: it is a reference to an admin-written project source, not a credential
// value, and the run's read-only path mints a contents:read token from it
// (issue #1680). Dropping it would leave a plan run unable to read a private
// fixed repository.
func stripSandboxCredentials(cfg map[string]any) map[string]any {
	if len(cfg) == 0 {
		return cfg
	}
	b, err := json.Marshal(cfg)
	if err != nil {
		return cfg
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return cfg
	}

	delete(out, "git_token_secret_ref")
	delete(out, "git_token")

	if raw, ok := out["env_vars"]; ok {
		if env, ok := raw.(map[string]any); ok {
			for key := range env {
				if sandbox.IsGitTokenEnvKey(key) {
					delete(env, key)
				}
			}
			out["env_vars"] = env
		}
	}
	return out
}
