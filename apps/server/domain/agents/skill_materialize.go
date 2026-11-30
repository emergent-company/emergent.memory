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
	matched := skills.SelectForAgent(def.Skills, def.AutoLoadSkills, def.Name, all)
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
