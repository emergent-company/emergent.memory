package agents

import (
	"context"
	"log/slog"

	"github.com/emergent-company/emergent.memory/domain/sandbox"
	"github.com/emergent-company/emergent.memory/domain/skills"
)

// skillMaterializeTimeoutMs bounds every exec the materialiser issues through
// the production adapter. Materialisation runs on the run's critical path
// before the first model call, so an unbounded exec — a wedged shell, a
// container that stopped answering — would hang the run instead of degrading
// to the store-backed file read path. The bound matches the hook install in
// domain/sandbox/checkout.go.
const skillMaterializeTimeoutMs = 60000

// sandboxSkillWriter adapts a provisioned workspace to skills.WorkspaceWriter.
// It lives here, not in either domain, so domain/skills does not import
// domain/sandbox and the dependency stays one-way.
type sandboxSkillWriter struct {
	provider   sandbox.Provider
	providerID string
}

func (w sandboxSkillWriter) Exec(ctx context.Context, command string) (string, int, error) {
	res, err := w.provider.Exec(ctx, w.providerID, &sandbox.ExecRequest{
		Command:   command,
		TimeoutMs: skillMaterializeTimeoutMs,
	})
	if err != nil {
		return "", 0, err
	}
	return res.Stdout, res.ExitCode, nil
}

func (w sandboxSkillWriter) WriteFile(ctx context.Context, path string, content []byte) error {
	return w.provider.WriteFile(ctx, w.providerID, &sandbox.FileWriteRequest{
		FilePath: path,
		// A Go string carries arbitrary bytes, so a binary bundle file survives
		// the provider's base64 transport.
		Content: string(content),
	})
}

// runHasWorkspace reports whether the run has a usable workspace. It mirrors
// term for term the predicate runPipeline uses to add the workspace tools
// (executor.go:4090) and the workspace instruction (executor.go:4272), so "has
// a workspace" means one thing in the code. The Degraded term is belt and
// braces: provisionWorkspace turns a degraded result into a run failure
// (executor.go:3607-3612) instead of returning it, so runPipeline never sees
// one — the term is here because the two call sites carry it, and this must not
// drift from them.
func runHasWorkspace(wsResult *sandbox.ProvisioningResult) bool {
	return wsResult != nil && wsResult.Workspace != nil && !wsResult.Degraded
}

// resolveSkillNeedsSandbox computes, once per run, the skills whose stored file
// set contains an executable while the run has nowhere to run it. The mark is
// present only when the run has no workspace — a workspace can run the script,
// so nothing is flagged there and no read is paid for it.
//
// The selection matches the two builders exactly: the skill tool's declared set
// (including the legacy "skill"-in-tools wildcard) and the prompt's
// SelectForAgent set are the same set, because both call SelectForAgent.
//
// excludedLearnedSkills returns the learned skills this definition must not
// auto-load. It lives in the skill-capture blob (see
// skills.AgentSkillCapture.ExcludedSkills), so the list needs no migration and
// travels with the agent definition the same way its capture policy does.
func excludedLearnedSkills(def *AgentDefinition) []string {
	if def == nil || def.SkillCapture == nil {
		return nil
	}
	return def.SkillCapture.ExcludedSkills
}

// A nil result is the common case and means "mark nothing": no workspace
// question, no skill opted in, no bundle capability, or a read failure. The
// catalog then reads exactly as it did before this mark existed.
func (ae *AgentExecutor) resolveSkillNeedsSandbox(ctx context.Context, req ExecuteRequest, wsResult *sandbox.ProvisioningResult) map[string]bool {
	if ae == nil || ae.skillRepo == nil || req.AgentDefinition == nil {
		return nil
	}
	def := req.AgentDefinition

	// Only a run that can carry the skill tool (or the prompt block) has a
	// catalog to mark: skills/auto-load declared, or the legacy "skill" entry.
	optedIn := len(def.Skills) > 0 || def.AutoLoadSkills
	if !optedIn {
		for _, t := range def.Tools {
			if t == "skill" {
				optedIn = true
				break
			}
		}
	}
	if !optedIn || runHasWorkspace(wsResult) {
		return nil
	}

	all, err := ae.skillRepo.FindForAgent(ctx, req.ProjectID, req.OrgID)
	if err != nil || len(all) == 0 {
		return nil
	}

	// The legacy opt-in advertises every skill, exactly like buildSkillTool.
	declared := def.Skills
	if len(declared) == 0 && !def.AutoLoadSkills {
		declared = []string{"*"}
	}
	matched := skills.SelectForAgent(declared, def.AutoLoadSkills, def.Name, excludedLearnedSkills(def), all)
	return skills.SkillsNeedingSandbox(ctx, ae.skillRepo, matched)
}

// materializeSkills writes the run's matched skills into its workspace before
// the first model call and records where they landed on req.SkillLayout.
//
// It selects with the same rule that builds the catalog (skills.SelectForAgent),
// so exactly the skills the model is told about — and no others — are written.
// Failure is never fatal: the run proceeds with the skill body and the
// store-backed file read path, and no workspace path is advertised.
func (ae *AgentExecutor) materializeSkills(ctx context.Context, run *AgentRun, req *ExecuteRequest, wsResult *sandbox.ProvisioningResult) {
	if ae == nil || req == nil || run == nil {
		return
	}
	if ae.skillRepo == nil || ae.provisioner == nil || wsResult == nil || wsResult.Workspace == nil {
		return
	}
	def := req.AgentDefinition
	if def == nil || (len(def.Skills) == 0 && !def.AutoLoadSkills) {
		return
	}
	// Bundle bytes are an optional capability of the repo interface; a repo
	// without it serves the body and nothing is materialised.
	reader, ok := ae.skillRepo.(skills.BundleReader)
	if !ok {
		return
	}

	all, err := ae.skillRepo.FindForAgent(ctx, req.ProjectID, req.OrgID)
	if err != nil || len(all) == 0 {
		return
	}
	matched := skills.SelectForAgent(def.Skills, def.AutoLoadSkills, def.Name, excludedLearnedSkills(def), all)
	if len(matched) == 0 {
		return
	}

	provider, err := ae.provisioner.GetProviderForWorkspace(wsResult.Workspace)
	if err != nil {
		ae.log.Warn("skill materialisation skipped: no provider for workspace",
			slog.String("run_id", run.ID),
			slog.String("error", err.Error()),
		)
		return
	}

	ae.applySkillLayout(ctx, run, req, reader, matched,
		sandboxSkillWriter{provider: provider, providerID: wsResult.Workspace.ProviderWorkspaceID})
}

// applySkillLayout writes the matched skills through w and records the layout on
// req. A failure is logged and leaves req.SkillLayout nil, so nothing advertises
// a directory that is missing or half-written; the run continues with the
// store-backed file read path. Split out of materializeSkills so the degradation
// path is exercised with a failing writer instead of a live sandbox.
func (ae *AgentExecutor) applySkillLayout(ctx context.Context, run *AgentRun, req *ExecuteRequest, reader skills.BundleReader, matched []*skills.Skill, w skills.WorkspaceWriter) {
	layout, err := skills.Materialize(ctx, w, reader, matched)
	if err != nil {
		ae.log.Warn("skill materialisation failed; continuing with the store-backed file read path",
			slog.String("run_id", run.ID),
			slog.String("error", err.Error()),
		)
		return
	}
	req.SkillLayout = layout
}
