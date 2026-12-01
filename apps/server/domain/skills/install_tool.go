package skills

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"

	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// SkillInstallStager is the narrow surface the install tool needs:
// *ProposalService implements it, and a fake stager can exercise the tool
// without a database.
type SkillInstallStager interface {
	StageInstall(ctx context.Context, req InstallStageRequest) (*InstallPlan, *SkillProposal, error)
}

// SkillInstallToolDeps holds the dependencies needed by
// BuildSkillInstallTool.
type SkillInstallToolDeps struct {
	Stager     SkillInstallStager
	ProjectID  string
	AgentID    *uuid.UUID
	AgentRunID *uuid.UUID
	AgentName  string
	Logger     *slog.Logger
}

// BuildSkillInstallTool creates the `propose_skill_install` ADK tool.
//
// The tool never installs anything: it validates the bundle the agent wants
// installed, renders the plan the reviewer will see, and stages it as a pending
// proposal in the project's inbox. A human approval writes the skill; a
// rejection or an invalid plan writes nothing.
func BuildSkillInstallTool(deps SkillInstallToolDeps) (tool.Tool, error) {
	if deps.Stager == nil {
		return nil, nil
	}
	proposer := &installProposer{deps: deps}

	inputSchema := &jsonschema.Schema{
		Type: "object",
		Properties: map[string]*jsonschema.Schema{
			"skill_md": {
				Type: "string",
				Description: "The complete SKILL.md document, including YAML frontmatter with `name` " +
					"(lowercase hyphenated) and `description`, followed by the Markdown body.",
			},
			"files": {
				Type:        "array",
				Description: "Supporting files of the skill directory (scripts, references). Do not repeat SKILL.md here.",
				Items: &jsonschema.Schema{
					Type: "object",
					Properties: map[string]*jsonschema.Schema{
						"path": {
							Type:        "string",
							Description: "Path relative to the skill directory, e.g. 'scripts/run.sh'.",
						},
						"content": {
							Type:        "string",
							Description: "The file's UTF-8 text.",
						},
						"mode": {
							Type:        "integer",
							Description: "420 (0644, data) or 493 (0755, executable). Defaults to 420.",
						},
					},
					Required: []string{"path", "content"},
				},
			},
			"source": {
				Type:        "string",
				Description: "Where the skill came from (URL, repo@ref#path, catalog name). Shown to the reviewer as provenance; it is never fetched.",
			},
			"reason": {
				Type:        "string",
				Description: "Why this run needs the skill. Shown to the reviewer next to the plan.",
			},
		},
		Required: []string{"skill_md"},
	}

	return functiontool.New(
		functiontool.Config{
			Name: "propose_skill_install",
			Description: "Propose installing a skill into this project. A skill is executable code, " +
				"so this does not install it: the plan (name, description, files, findings) is sent to " +
				"a human for approval, and only an approval writes the skill. Call this when a skill " +
				"you know would help the current run; it returns the staged proposal id and exactly " +
				"what the reviewer will see.",
			InputSchema: inputSchema,
		},
		func(ctx agent.Context, args map[string]any) (map[string]any, error) {
			return proposer.propose(ctx, args), nil
		},
	)
}

// installProposer separates the call logic from the functiontool closure so the
// argument handling is testable without an ADK invocation context.
type installProposer struct {
	deps SkillInstallToolDeps
}

// propose implements one call. Every failure is a result the model can correct
// on the next turn; only an unexpected stager failure is logged and surfaced.
func (p *installProposer) propose(ctx context.Context, args map[string]any) map[string]any {
	if p.deps.Stager == nil {
		return map[string]any{"error": "skill install is not available in this run"}
	}
	projectID, err := uuid.Parse(p.deps.ProjectID)
	if err != nil {
		return map[string]any{"error": "this run has no project to install into"}
	}

	skillMD, _ := args["skill_md"].(string)
	if skillMD == "" {
		return map[string]any{"error": "skill_md is required: a complete SKILL.md document with YAML frontmatter"}
	}
	files, err := installFilesFromArgs(args["files"])
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	source, _ := args["source"].(string)
	reason, _ := args["reason"].(string)

	plan, proposal, err := p.deps.Stager.StageInstall(ctx, InstallStageRequest{
		ProjectID:  projectID,
		AgentID:    p.deps.AgentID,
		AgentRunID: p.deps.AgentRunID,
		AgentName:  p.deps.AgentName,
		SourceRef:  source,
		Evidence:   reason,
		SkillMD:    skillMD,
		Files:      files,
	})
	if err != nil {
		// A validation refusal is the model's to fix; keep it terse and
		// actionable. An internal failure is logged for the operator.
		if p.deps.Logger != nil {
			p.deps.Logger.Info("skill install proposal refused",
				logger.Error(err),
				slog.String("project_id", projectID.String()),
			)
		}
		return map[string]any{"error": err.Error()}
	}

	result := map[string]any{
		"status":      "pending_approval",
		"proposal_id": proposal.ID.String(),
		"name":        plan.Name,
		"description": plan.Description,
		"message": "Staged for human approval. Nothing was installed; the skill is written only if " +
			"the reviewer approves this proposal.",
	}
	if len(plan.Files) > 0 {
		result["files"] = plan.Files
	}
	if plan.SourceRef != "" {
		result["source"] = plan.SourceRef
	}
	if len(plan.Warnings) > 0 {
		result["warnings"] = plan.Warnings
	}
	if len(plan.Findings) > 0 {
		result["findings"] = plan.Findings
	}
	return result
}

// installFilesFromArgs decodes the tool's files array. A malformed entry is a
// refusal, never a partially staged bundle.
func installFilesFromArgs(raw any) ([]InstallFileInput, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("files must be an array of {path, content, mode}")
	}
	out := make([]InstallFileInput, 0, len(items))
	for i, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("files[%d] must be an object with path and content", i)
		}
		path, _ := m["path"].(string)
		content, _ := m["content"].(string)
		if path == "" {
			return nil, fmt.Errorf("files[%d].path is required", i)
		}
		mode, err := intArg(m["mode"])
		if err != nil {
			return nil, fmt.Errorf("files[%d].mode: %w", i, err)
		}
		out = append(out, InstallFileInput{Path: path, Content: content, Mode: mode})
	}
	return out, nil
}

// intArg accepts the numeric shapes an ADK tool argument can arrive in.
func intArg(v any) (int, error) {
	switch n := v.(type) {
	case nil:
		return 0, nil
	case int:
		return n, nil
	case int32:
		return int(n), nil
	case int64:
		return int(n), nil
	case float64:
		if n != float64(int(n)) {
			return 0, fmt.Errorf("must be an integer")
		}
		return int(n), nil
	default:
		return 0, fmt.Errorf("must be an integer")
	}
}
