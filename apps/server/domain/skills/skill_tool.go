package skills

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"

	"github.com/emergent-company/emergent.memory/pkg/embeddings"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// SkillListThreshold is the maximum number of skills before semantic retrieval kicks in.
// When total agent-visible skills ≤ SkillListThreshold, all are listed in the tool description.
// Above this threshold, pgvector semantic search is used to select the top SkillTopK most
// relevant skills for inclusion.
const SkillListThreshold = 50

// SkillTopK is the number of semantically relevant skills to include when the full set
// exceeds SkillListThreshold.
const SkillTopK = 10

// SkillRepo is the subset of Repository used by the skill tool and the agent
// executor (available-skill discovery and semantic retrieval).
type SkillRepo interface {
	FindForAgent(ctx context.Context, projectID string, orgID string) ([]*Skill, error)
	FindRelevant(ctx context.Context, projectID string, orgID string, vec []float32, topK int) ([]*Skill, error)
}

// skillUsageRecorder is an optional capability of SkillRepo. *Repository
// implements it; unit-test fakes need not. A load is counted when the body is
// served — not when one supporting file is read (that is not a second load).
type skillUsageRecorder interface {
	RecordSkillLoad(ctx context.Context, load SkillLoad)
}

// skillFileRepo is the optional bundle-file capability of SkillRepo.
// *Repository implements it; a fake without it still serves the skill body,
// which is what a body-only deployment (or a test) needs.
type skillFileRepo interface {
	ListFiles(ctx context.Context, skillID uuid.UUID) ([]SkillFileMeta, error)
	FilesBySkillIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]SkillFileMeta, error)
	GetFile(ctx context.Context, skillID uuid.UUID, path string) (*SkillFile, error)
}

// SkillToolDeps holds the dependencies needed by BuildSkillTool.
type SkillToolDeps struct {
	Repo             SkillRepo
	EmbeddingsSvc    *embeddings.Service
	Logger           *slog.Logger
	ProjectID        string
	OrgID            string // org context for org-scoped skill resolution
	TriggerMessage   string // agent run trigger message (used as query for semantic retrieval)
	AgentName        string
	AgentDescription string
	// Provenance of a load. These are the run's own ids, so the load event can
	// be attributed to the agent definition, the runtime agent and the run
	// without joining the trace afterwards. Empty when there is no run.
	AgentID           string   // kb.agents.id
	AgentDefinitionID string   // kb.agent_definitions.id
	RunID             string   // kb.agent_runs.id
	Skills            []string // declared skill names from agent definition; ["*"] means all
	AutoLoadSkills    bool     // also expose skills named "{agentSlug}." (see SelectForAgent)
	// AutoLoadSkillsExcept names learned skills this agent must not auto-load.
	// It subtracts from the prefix set only; an explicit declaration still wins.
	AutoLoadSkillsExcept []string
	// Layout is where this run's skills were materialised, or nil when they were
	// not (no workspace, a write failure, or a skill with no files). It only
	// adds a directory to the catalog and the tool result; nothing depends on
	// it being set.
	Layout *SkillLayout
	// NeedsSandbox names the skills whose stored bundle contains an executable
	// file in a run that has no workspace, so their scripts cannot run here. It
	// is computed ONCE per run by the executor (SkillsNeedingSandbox, one
	// file-metadata read) and threaded into both catalog builders so the system
	// instruction and this tool's description cannot disagree about a skill. It
	// is nil for a run with a workspace, where the scripts do run — so nothing
	// is marked there.
	NeedsSandbox map[string]bool
}

// BuildSkillTool creates the `skill` ADK tool for an agent run.
//
// Selection algorithm:
//   - Fetch all agent-visible skills (global + org-scoped + project-scoped, merged).
//   - If total ≤ SkillListThreshold: include all in the tool description.
//   - If total > SkillListThreshold: embed the trigger message and retrieve
//     the top SkillTopK by cosine similarity. On embedding error, fall back to all.
//
// The tool itself performs an exact name lookup in an in-memory map built at
// construction time. Returns an error if the name is not found.
func BuildSkillTool(ctx context.Context, deps SkillToolDeps) (tool.Tool, error) {
	// Fetch all skills accessible to this agent
	all, err := deps.Repo.FindForAgent(ctx, deps.ProjectID, deps.OrgID)
	if err != nil {
		return nil, fmt.Errorf("skills: failed to load skills for agent: %w", err)
	}

	if len(all) == 0 {
		return nil, nil // nothing to expose
	}

	// Filter to declared skill names when an explicit list is provided (not wildcard).
	all = filterByDeclaredSkills(deps, all)
	if len(all) == 0 {
		return nil, nil // declared skills not found
	}

	// Determine which skills to advertise in the tool description
	advertised := all
	if len(all) > SkillListThreshold {
		advertised = selectRelevantSkills(ctx, deps, all)
	}

	// Build name → skill lookup map from the full set (exact lookup is always global)
	byName := make(map[string]*Skill, len(all))
	for _, s := range all {
		byName[s.Name] = s
	}

	// Bundle reads are an optional capability: without it the tool serves the
	// body exactly as it did before bundles existed.
	files, _ := deps.Repo.(skillFileRepo)
	loader := &skillLoader{
		byName:       byName,
		deps:         deps,
		files:        files,
		layout:       deps.Layout,
		needsSandbox: deps.NeedsSandbox,
	}

	// Build the available_skills XML block for the tool description
	desc := buildSkillListXML(advertised, len(all), deps.Layout, deps.NeedsSandbox)

	inputSchema := &jsonschema.Schema{
		Type: "object",
		Properties: map[string]*jsonschema.Schema{
			"name": {
				Type:        "string",
				Description: "The exact name of the skill to load (e.g. 'my-skill')",
			},
			"path": {
				Type: "string",
				Description: "Optional: read one supporting file of the skill instead of its body. " +
					"Use a path listed by a previous skill result (e.g. 'references/api.md').",
			},
		},
		Required: []string{"name"},
	}

	return functiontool.New(
		functiontool.Config{
			Name:        "skill",
			Description: desc,
			InputSchema: inputSchema,
		},
		func(ctx agent.Context, args map[string]any) (map[string]any, error) {
			return loader.load(ctx, args), nil
		},
	)
}

// skillLoader holds the resolved skill set a run's `skill` tool serves. It is
// separated from the functiontool closure so the call logic is exercised
// directly in tests without constructing an ADK invocation context.
type skillLoader struct {
	byName map[string]*Skill
	deps   SkillToolDeps
	files  skillFileRepo // nil when the repo has no bundle-file capability
	layout *SkillLayout  // nil when nothing was materialised into a workspace
	// needsSandbox names the skills whose scripts cannot run in this run (no
	// workspace). It is the executor's one file-map read for the whole run, so
	// the result cannot contradict the catalog the model was given.
	needsSandbox map[string]bool
}

// load implements one `skill` call: the body plus its file list, or one file by
// path. An unknown name lists the names it does have; an unknown path lists the
// paths the skill does store.
func (l *skillLoader) load(ctx context.Context, args map[string]any) map[string]any {
	name, _ := args["name"].(string)
	if name == "" {
		return map[string]any{"error": "name is required"}
	}

	s, ok := l.byName[name]
	if !ok {
		available := make([]string, 0, len(l.byName))
		for n := range l.byName {
			available = append(available, n)
		}
		return map[string]any{
			"error":           fmt.Sprintf("skill %q not found", name),
			"available_names": available,
		}
	}

	// Count the load only when the body is served. A `path` request reads one
	// supporting file of a skill the caller already loaded, so counting it again
	// would inflate the number by the number of files read.
	filePath, _ := args["path"].(string)
	if filePath != "" {
		return readSkillFile(ctx, s, filePath, l.files, l.layout, l.needsSandbox[s.Name])
	}

	// Runtime telemetry is best-effort and optional: the SkillRepo interface
	// used by tests does not have to record usage.
	if recorder, ok := l.deps.Repo.(skillUsageRecorder); ok {
		recorder.RecordSkillLoad(ctx, SkillLoad{
			SkillID:           s.ID,
			ProjectID:         l.deps.ProjectID,
			AgentID:           l.deps.AgentID,
			AgentDefinitionID: l.deps.AgentDefinitionID,
			RunID:             l.deps.RunID,
			ActorType:         "agent",
			ActorID:           l.deps.AgentDefinitionID,
			Source:            LoadSourceAgentTool,
		})
	}

	content := fmt.Sprintf("<skill_content name=%q>\n%s\n</skill_content>", s.Name, s.Content)
	result := map[string]any{"content": content}
	if dir := l.layout.PathFor(s.Name); dir != "" {
		result["files_path"] = dir
	}
	if l.files != nil {
		if metas, err := l.files.ListFiles(ctx, s.ID); err == nil && len(metas) > 0 {
			result["files"] = fileMetadataList(metas)
		}
	}
	// The run cannot run this skill's scripts (it has no workspace), and the
	// executor's one file-map read says this skill stores an executable. The
	// same sentence is in the catalog entry the model already read.
	if l.needsSandbox[s.Name] {
		result["sandbox_note"] = SandboxUnavailableNote
	}
	return result
}

// readSkillFile serves one stored file as text. A path the skill does not store
// is answered with the paths it does store, so the model can correct itself
// without another catalog read.
//
// needsSandbox says this skill's scripts cannot run in this run (no workspace).
// It only adds the note when the file being served is itself a script: a
// SKILL.md or a reference document is not executable, so "scripts are
// unavailable" would be false and pure noise there. Knowing the file is the
// only way to tell the two apart, which is why the note belongs on this branch
// at all — a model that just read a skill's deploy script is exactly the model
// about to try running it.
func readSkillFile(ctx context.Context, s *Skill, filePath string, files skillFileRepo, layout *SkillLayout, needsSandbox bool) map[string]any {
	if files == nil {
		return map[string]any{
			"error": fmt.Sprintf("skill %q: supporting files are not available in this run", s.Name),
		}
	}

	f, err := files.GetFile(ctx, s.ID, filePath)
	if err != nil {
		available := make([]string, 0)
		if metas, lerr := files.ListFiles(ctx, s.ID); lerr == nil {
			for _, m := range metas {
				available = append(available, m.Path)
			}
		}
		return map[string]any{
			"error":           fmt.Sprintf("skill %q has no file %q", s.Name, filePath),
			"available_paths": available,
		}
	}

	read := ReadTextFile(f)
	out := map[string]any{
		"skill": s.Name,
		"path":  read.Path,
		"size":  read.Size,
		"mode":  read.Mode,
	}
	if dir := layout.PathFor(s.Name); dir != "" {
		out["files_path"] = dir
	}
	// Same condition as every other site — the run has no workspace and this
	// skill stores a script — plus the file being served is itself executable.
	if needsSandbox && read.Mode&0o111 != 0 {
		out["sandbox_note"] = SandboxUnavailableNote
	}
	if read.Binary {
		out["binary"] = true
		out["message"] = read.Message
		return out
	}
	out["content"] = read.Content
	if read.Truncated {
		out["truncated"] = true
		out["message"] = read.Message
	}
	return out
}

// fileMetadataList renders file metadata for a tool result: paths, sizes and
// modes, never bytes.
func fileMetadataList(metas []SkillFileMeta) []map[string]any {
	out := make([]map[string]any, len(metas))
	for i, m := range metas {
		out[i] = map[string]any{"path": m.Path, "size": m.Size, "mode": m.Mode}
	}
	return out
}

// selectRelevantSkills performs semantic retrieval when the skill set is large.
// Falls back to the full list on embedding error (with a warning log).
func selectRelevantSkills(ctx context.Context, deps SkillToolDeps, all []*Skill) []*Skill {
	query := deps.TriggerMessage
	if query == "" {
		query = deps.AgentName + " " + deps.AgentDescription
	}
	if query == "" {
		return all
	}

	vec, err := deps.EmbeddingsSvc.EmbedQuery(ctx, query)
	if err != nil {
		if !embeddings.IsNotConfigured(err) {
			deps.Logger.Warn("skills: failed to embed trigger message for semantic retrieval, using full skill list",
				logger.Error(err),
			)
		}
		return all
	}

	relevant, err := deps.Repo.FindRelevant(ctx, deps.ProjectID, deps.OrgID, vec, SkillTopK)
	if err != nil {
		deps.Logger.Warn("skills: semantic retrieval failed, using full skill list",
			logger.Error(err),
		)
		return all
	}

	if len(relevant) == 0 {
		return all
	}
	return relevant
}

// filterByDeclaredSkills narrows the loaded set to the skills this agent may
// see. It delegates to SelectForAgent — the one selection rule shared with the
// <available_skills> prompt block and the workspace materialiser — so the
// catalog the model reads and the set this tool can load cannot disagree.
//
// A declared name that matches no visible skill is logged: it is an authoring
// mistake worth surfacing, but not a runtime error.
func filterByDeclaredSkills(deps SkillToolDeps, all []*Skill) []*Skill {
	selected := SelectForAgent(deps.Skills, deps.AutoLoadSkills, deps.AgentName, deps.AutoLoadSkillsExcept, all)
	if deps.Logger != nil && len(deps.Skills) > 0 {
		present := make(map[string]struct{}, len(all))
		for _, s := range all {
			present[s.Name] = struct{}{}
		}
		for _, name := range deps.Skills {
			if name == "*" {
				continue
			}
			if _, ok := present[name]; !ok {
				deps.Logger.Warn("skills: declared skill not found for agent",
					slog.String("skill_name", name),
					slog.String("agent_name", deps.AgentName),
				)
			}
		}
	}
	return selected
}

// buildSkillListXML constructs the <available_skills> XML block that is injected
// into the skill tool's description so the LLM knows what skills are available.
// A skill whose files were materialised into the workspace names its directory;
// a body-only skill, or a run with no workspace, produces exactly the entry it
// produced before bundles existed. A skill whose stored files contain an
// executable, in a run with no workspace (needsSandbox), states that its scripts
// cannot run here — the same sentence the system instruction carries.
func buildSkillListXML(skills []*Skill, total int, layout *SkillLayout, needsSandbox map[string]bool) string {
	var b strings.Builder

	b.WriteString("Load a named skill to get detailed workflow instructions.\n\n")

	if total > SkillListThreshold {
		fmt.Fprintf(&b, "Showing %d most relevant skills (out of %d total). Call with the exact name.\n\n", len(skills), total)
	}

	b.WriteString("<available_skills>\n")
	for _, s := range skills {
		fmt.Fprintf(&b, "  <skill>\n")
		fmt.Fprintf(&b, "    <name>%s</name>\n", s.Name)
		fmt.Fprintf(&b, "    <description>%s</description>\n", s.Description)
		if dir := layout.PathFor(s.Name); dir != "" {
			fmt.Fprintf(&b, "    <files>supporting files are on disk at %s: %s</files>\n",
				dir, layout.FileList(s.Name, 20))
		}
		if needsSandbox[s.Name] {
			fmt.Fprintf(&b, "    <scripts>%s</scripts>\n", SandboxUnavailableNote)
		}
		fmt.Fprintf(&b, "  </skill>\n")
	}
	b.WriteString("</available_skills>\n\n")
	b.WriteString("Call this tool with {\"name\": \"<skill-name>\"} to load the full skill content.")

	return b.String()
}
