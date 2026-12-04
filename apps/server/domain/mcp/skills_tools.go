package mcp

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/skills"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// ============================================================================
// Skills Tool Definitions
// ============================================================================

func skillsToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:          "skill-list",
			OutputSchema:  objectOutputSchema(),
			RequiredScope: "skills:read",
			Description:   "List skills available to the current project. Returns id, name, description, and scope — use skill-get to retrieve full content for a specific skill.",
			InputSchema: InputSchema{
				Type:       "object",
				Properties: map[string]PropertySchema{},
				Required:   []string{},
			},
		},
		{
			Name:          "skill-get",
			OutputSchema:  objectOutputSchema(),
			RequiredScope: "skills:read",
			Description:   "Get a single skill by its UUID or name. Returns the full skill including content, description, scope, metadata and the metadata of its supporting files — use skill-file-get to read one of those files.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"skill_id": {
						Type:        "string",
						Description: "UUID or name of the skill to retrieve (e.g. 'caveman' or a full UUID)",
					},
				},
				Required: []string{"skill_id"},
			},
		},
		{
			Name:          "skill-file-get",
			OutputSchema:  objectOutputSchema(),
			RequiredScope: "skills:read",
			Description:   "Read one supporting file of a skill as text, without a sandbox workspace. Returns at most 64 KiB; a larger file is truncated and says so, and a binary file is reported by path and size instead of being inlined.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"skill_id": {
						Type:        "string",
						Description: "UUID or name of the skill that owns the file",
					},
					"path": {
						Type:        "string",
						Description: "File path relative to the skill directory, exactly as listed by skill-get (e.g. 'references/api.md')",
					},
				},
				Required: []string{"skill_id", "path"},
			},
		},
		{
			Name:          "skill-file-put",
			OutputSchema:  objectOutputSchema(),
			RequiredScope: "skills:write",
			Description:   "Write one supporting file of a skill. The file is added or replaced; every other stored file is preserved. Content is plain text (`content`) or base64 (`content_base64`) for binary files. Use this to iterate on a bundle without resending its whole file set.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"skill_id": {
						Type:        "string",
						Description: "UUID of the skill that owns the file",
					},
					"path": {
						Type:        "string",
						Description: "File path relative to the skill directory (e.g. 'scripts/run.sh'). Parent directories are created implicitly.",
					},
					"content": {
						Type:        "string",
						Description: "Plain-text file content. Mutually exclusive with content_base64.",
					},
					"content_base64": {
						Type:        "string",
						Description: "Base64-encoded bytes for a file that is not valid UTF-8. Mutually exclusive with content.",
					},
					"mode": {
						Type:        "integer",
						Description: "Stored permission: 420 (0644, the default) or 493 (0755, executable).",
					},
				},
				Required: []string{"skill_id", "path"},
			},
		},
		{
			Name:          "skill-create",
			OutputSchema:  objectOutputSchema(),
			RequiredScope: "skills:write",
			Description:   "Create a new project-scoped skill. Returns the created skill's id, name, description, and scope.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"name": {
						Type:        "string",
						Description: "Skill name (lowercase alphanumeric with hyphens, e.g. 'my-skill')",
					},
					"description": {
						Type:        "string",
						Description: "Human-readable description of what this skill does",
					},
					"content": {
						Type:        "string",
						Description: "The skill content / instructions",
					},
					"files": skillFilesSchema(),
				},
				Required: []string{"name"},
			},
		},
		{
			Name:          "skill-update",
			OutputSchema:  objectOutputSchema(),
			RequiredScope: "skills:write",
			Description:   "Update an existing skill's description, content, metadata, or bundle. A present `files` array replaces the whole bundle in the same call as the body update; omit it to leave the files untouched.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"skill_id": {
						Type:        "string",
						Description: "UUID of the skill to update",
					},
					"description": {
						Type:        "string",
						Description: "New description (optional)",
					},
					"content": {
						Type:        "string",
						Description: "New content (optional)",
					},
					"files": skillFilesSchema(),
				},
				Required: []string{"skill_id"},
			},
		},
		{
			Name:          "skill-patch",
			OutputSchema:  objectOutputSchema(),
			RequiredScope: "skills:write",
			Description:   "Extend an existing learned skill by replacing an exact, unique substring of its content. Prefer this over skill-update for learned skills: `old` must occur exactly once.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"skill_id": {
						Type:        "string",
						Description: "UUID of the skill to patch",
					},
					"old": {
						Type:        "string",
						Description: "Exact substring of the current content to replace. Must occur exactly once.",
					},
					"new": {
						Type:        "string",
						Description: "Replacement text",
					},
				},
				Required: []string{"skill_id", "old", "new"},
			},
		},
		{
			Name:          "skill-delete",
			OutputSchema:  objectOutputSchema(),
			RequiredScope: "skills:write",
			Description:   "Delete a skill by its UUID.",
			InputSchema: InputSchema{
				Type: "object",
				Properties: map[string]PropertySchema{
					"skill_id": {
						Type:        "string",
						Description: "UUID of the skill to delete",
					},
				},
				Required: []string{"skill_id"},
			},
		},
	}
}

// skillFilesSchema is the `files` argument shared by skill-create and
// skill-update. It mirrors the REST authoring DTO (path, text or base64
// content, mode) so one set of bundle rules validates every authoring surface.
func skillFilesSchema() PropertySchema {
	return PropertySchema{
		Type:        "array",
		Description: "Supporting files of the bundle. On create they are written with the body atomically; on update the array is the complete new set (a file absent from it is deleted, and an empty array clears the bundle). Never include SKILL.md — the body belongs in `content`.",
		Items: &PropertySchema{
			Type: "object",
			Properties: map[string]PropertySchema{
				"path": {
					Type:        "string",
					Description: "File path relative to the skill directory (e.g. 'scripts/run.sh')",
				},
				"content": {
					Type:        "string",
					Description: "Plain-text content. Mutually exclusive with content_base64.",
				},
				"content_base64": {
					Type:        "string",
					Description: "Base64 bytes for a file that is not valid UTF-8.",
				},
				"mode": {
					Type:        "integer",
					Description: "420 (0644, the default) or 493 (0755, executable).",
				},
			},
			Required: []string{"path"},
		},
	}
}

// ============================================================================
// Skills Tool Handlers
// ============================================================================

// skillListSummary is a slim view of a skill for list responses.
// Omits Content to keep agent context small — use skill-get for full content.
type skillListSummary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Scope       string `json:"scope,omitempty"`
}

func (s *Service) executeListSkills(ctx context.Context, projectID string) (*ToolResult, error) {
	projectIDPtr := &projectID
	all, err := s.skillsRepo.FindAll(ctx, projectIDPtr, nil)
	if err != nil {
		return nil, fmt.Errorf("list_skills: %w", err)
	}
	// Return slim summaries — omit Content to keep agent context small.
	// Use skill-get to retrieve full content for a specific skill.
	summaries := make([]skillListSummary, len(all))
	for i, sk := range all {
		summaries[i] = skillListSummary{
			ID:          sk.ID.String(),
			Name:        sk.Name,
			Description: sk.Description,
			Scope:       sk.Scope(),
		}
	}
	return s.wrapResult(summaries)
}

func (s *Service) executeGetSkill(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	idStr, _ := args["skill_id"].(string)
	if idStr == "" {
		return nil, toolArgErrorf("get_skill: 'skill_id' is required")
	}

	sk, err := s.lookupSkillRef(ctx, projectID, idStr)
	if err != nil {
		return nil, fmt.Errorf("get_skill: %w", err)
	}
	// Same-function authorizer: the read below is by UUID and could otherwise
	// cross a project boundary.
	if err := s.skillsRepo.AuthorizeSkillAccess(ctx, sk); err != nil {
		return nil, fmt.Errorf("get_skill: %w", err)
	}

	// The DTO carries the bundle's file metadata (paths, sizes, modes, hashes)
	// so the caller can ask skill-file-get for one of them. Bytes stay out of
	// the listing.
	files, err := s.skillsRepo.ListFiles(ctx, sk.ID)
	if err != nil {
		return nil, fmt.Errorf("get_skill: %w", err)
	}

	// Count the load at the point the body is served, not by scanning traces
	// afterwards: an external MCP client creates no kb.agent_runs row, so a
	// trace-backed count could never see it.
	//
	// Attribution follows the write stamp's precedence: a stamped actor wins,
	// otherwise the authenticated principal. A per-agent MCP endpoint stamps
	// actor_type='agent' with the agent DEFINITION id, so that load IS attributed
	// to the agent (source=mcp-get keeps it distinct from a native tool load).
	// Any other/unstamped caller stays unattributed: a bare MCP client creates no
	// run, so folding it into an agent's count would make the breakdown lie.
	// Attribute the load to the project the skill is actually visible in. A
	// project-scoped skill can be reached by id from a token for another project
	// (AuthorizeSkillAccess checks membership of the skill's org, not the
	// request's project), and recording that under the token's project would
	// surface another project's skill name in this project's report.
	loadProjectID := projectID
	if sk.ProjectID != nil {
		loadProjectID = *sk.ProjectID
	} else if sk.OrgID != nil {
		// Org-scoped: keep the loading project only when it belongs to the same
		// org; otherwise there is no project to attribute the load to.
		if orgID, orgErr := s.skillsRepo.GetOrgIDForProject(ctx, projectID); orgErr != nil || orgID != *sk.OrgID {
			loadProjectID = ""
		}
	}

	load := skills.SkillLoad{
		SkillID:   sk.ID,
		ProjectID: loadProjectID,
		Source:    skills.LoadSourceMCPGet,
		ActorType: graph.ActorSystem,
	}
	if actorType, actorID, ok := auth.ActorFromContext(ctx); ok {
		switch actorType {
		case graph.ActorAgent, graph.ActorUser, graph.ActorSource:
			load.ActorType = actorType
		default:
			// Unknown stamp: keep the load, bucket it as system. Never let
			// telemetry fail (and roll back the counter) on a provenance value
			// the event CHECK does not know.
			load.ActorType = graph.ActorSystem
		}
		if actorID != nil {
			load.ActorID = actorID.String()
			if actorType == graph.ActorAgent {
				load.AgentDefinitionID = actorID.String()
			}
		}
	} else if u := auth.UserFromContext(ctx); u != nil {
		load.ActorType = graph.ActorUser
		load.ActorID = u.ID
	}
	s.skillsRepo.RecordSkillLoad(ctx, load)

	return s.wrapResult(sk.ToDTO().WithFiles(files))
}

// skill-file-get reads one supporting file of a skill as text, with no sandbox
// workspace. The text/binary/truncation contract is skills.ReadTextFile, shared
// with the skill tool's `path` argument.
func (s *Service) executeGetSkillFile(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	idStr, _ := args["skill_id"].(string)
	if idStr == "" {
		return nil, toolArgErrorf("skill_file_get: 'skill_id' is required")
	}
	filePath, _ := args["path"].(string)
	if filePath == "" {
		return nil, toolArgErrorf("skill_file_get: 'path' is required")
	}

	sk, err := s.lookupSkillRef(ctx, projectID, idStr)
	if err != nil {
		return nil, fmt.Errorf("skill_file_get: %w", err)
	}
	// Same-function authorizer: GetFile is a by-UUID read of any stored file.
	if err := s.skillsRepo.AuthorizeSkillAccess(ctx, sk); err != nil {
		return nil, fmt.Errorf("skill_file_get: %w", err)
	}
	file, err := s.skillsRepo.GetFile(ctx, sk.ID, filePath)
	if err != nil {
		return nil, fmt.Errorf("skill_file_get: %w", err)
	}
	return s.wrapResult(skills.ReadTextFile(file))
}

// lookupSkillRef resolves a skill reference that may be a UUID or a name. A
// UUID goes through the shared tier check (AuthorizeSkillAccess) so a
// cross-project/org read is refused (404) rather than leaked; a name searches
// project-scoped skills first, then global ones.
//
// The file calls in the callers are gated again, in their own function: the
// mcp-authz guard pairs a raw skills.Repository call with an Authorize* helper
// lexically, so a by-UUID ListFiles/GetFile cannot rely on this function's
// check. For a UUID ref the access check therefore runs twice — once here, so
// the skill is safe to return, and once at the file read. That is a membership
// read, not a second data read.
func (s *Service) lookupSkillRef(ctx context.Context, projectID, ref string) (*skills.Skill, error) {
	if id, err := uuid.Parse(ref); err == nil {
		sk, err := s.skillsRepo.FindByID(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := s.skillsRepo.AuthorizeSkillAccess(ctx, sk); err != nil {
			return nil, err
		}
		return sk, nil
	}

	for _, lookup := range []func() ([]*skills.Skill, error){
		func() ([]*skills.Skill, error) { return s.skillsRepo.FindAll(ctx, &projectID, nil) },
		func() ([]*skills.Skill, error) { return s.skillsRepo.FindAll(ctx, nil, nil) },
	} {
		all, err := lookup()
		if err != nil {
			return nil, err
		}
		for _, sk := range all {
			if sk.Name == ref {
				return sk, nil
			}
		}
	}
	return nil, notFoundf("skill_not_found", "skill %q not found", ref)
}

// executePutSkillFile adds or replaces one supporting file of a skill while
// preserving every other stored file. The storage contract is a whole-bundle
// replace, so the merge happens here: read the current set, swap the one path,
// write the result through the same validating repository call every other
// bundle writer uses. Authorization runs in this function because the write is
// by UUID and could otherwise cross a project or org boundary.
func (s *Service) executePutSkillFile(ctx context.Context, args map[string]any) (*ToolResult, error) {
	idStr, _ := args["skill_id"].(string)
	if idStr == "" {
		return nil, toolArgErrorf("skill_file_put: 'skill_id' is required")
	}
	filePath, _ := args["path"].(string)
	if filePath == "" {
		return nil, toolArgErrorf("skill_file_put: 'path' is required")
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return nil, toolArgErrorf("skill_file_put: invalid skill_id UUID: %w", err)
	}

	sk, err := s.skillsRepo.FindByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("skill_file_put: %w", err)
	}
	if err := s.skillsRepo.AuthorizeSkillWrite(ctx, sk); err != nil {
		return nil, fmt.Errorf("skill_file_put: %w", err)
	}
	if sk.IsLocked() {
		return nil, fmt.Errorf("skill_file_put: skill is locked; unlock it before editing")
	}

	entry := skills.PutSkillFileDTO{Path: filePath}
	entry.Content, _ = args["content"].(string)
	entry.ContentBase64, _ = args["content_base64"].(string)
	if mode, ok := args["mode"].(float64); ok {
		entry.Mode = int(mode)
	}
	one, err := skills.FilesFromDTO([]skills.PutSkillFileDTO{entry})
	if err != nil {
		return nil, fmt.Errorf("skill_file_put: %w", err)
	}

	existing, err := s.skillsRepo.ListFilesWithContent(ctx, sk.ID)
	if err != nil {
		return nil, fmt.Errorf("skill_file_put: %w", err)
	}
	merged := make([]skills.SkillFile, 0, len(existing)+1)
	for _, f := range existing {
		if f.Path != filePath {
			merged = append(merged, f)
		}
	}
	merged = append(merged, one[0])

	if _, err := s.skillsRepo.ReplaceFiles(ctx, sk.ID, merged); err != nil {
		return nil, fmt.Errorf("skill_file_put: %w", err)
	}
	metas, err := s.skillsRepo.ListFiles(ctx, sk.ID)
	if err != nil {
		return nil, fmt.Errorf("skill_file_put: %w", err)
	}
	return s.wrapResult(sk.ToDTO().WithFiles(metas))
}

// skillFileEntriesArg decodes an MCP `files` argument into the REST authoring
// shape. A nil argument means the call did not describe a bundle at all, which
// create and update treat differently from an empty array.
func skillFileEntriesArg(raw any) ([]skills.PutSkillFileDTO, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, toolArgErrorf("'files' must be an array of file objects")
	}
	out := make([]skills.PutSkillFileDTO, 0, len(items))
	for i, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, toolArgErrorf("'files[%d]' must be an object", i)
		}
		var f skills.PutSkillFileDTO
		f.Path, _ = m["path"].(string)
		f.Content, _ = m["content"].(string)
		f.ContentBase64, _ = m["content_base64"].(string)
		if mode, ok := m["mode"].(float64); ok {
			f.Mode = int(mode)
		}
		out = append(out, f)
	}
	return out, nil
}

func (s *Service) executeCreateSkill(ctx context.Context, projectID string, args map[string]any) (*ToolResult, error) {
	name, _ := args["name"].(string)
	description, _ := args["description"].(string)
	content, _ := args["content"].(string)

	fileEntries, err := skillFileEntriesArg(args["files"])
	if err != nil {
		return nil, fmt.Errorf("create_skill: %w", err)
	}
	files, err := skills.FilesFromDTO(fileEntries)
	if err != nil {
		return nil, fmt.Errorf("create_skill: %w", err)
	}

	// Shared validation (same rules as the REST handlers).
	dto := &skills.CreateSkillDTO{Name: name, Description: description, Content: content, Files: fileEntries}
	if err := skills.ValidateCreateSkill(*dto, s.skillsRepo.MaxContentSize()); err != nil {
		return nil, fmt.Errorf("create_skill: %w", err)
	}
	// The scan is a hard gate on the agent write surface. A credential or a
	// prompt-injection payload must never enter the shared skill library.
	if scan := skills.ScanSkill(name, content); !scan.Passed() {
		return nil, fmt.Errorf("create_skill: security scan failed: %s", scan.Findings[0].Message)
	}

	sk := &skills.Skill{
		Name:        name,
		Description: description,
		Content:     content,
		ProjectID:   &projectID,
	}
	if isAgentActor(ctx) {
		sk.Metadata = &skills.SkillMetadata{
			Source:         skills.SourceAgent,
			CreatedBy:      "agent",
			Author:         s.actingAgentName(ctx, projectID),
			LifecycleState: skills.SkillLifecycleActive,
		}
	}
	// Authorize BEFORE mutating. The bundle read-back below is a by-UUID read
	// that the mcp-authz guard requires to be paired with a shared Authorize*
	// helper in this function, but running that helper *after* CreateWithFiles
	// is the #1040 shape inverted: an unauthorized caller was handed an error
	// for a skill they had already created, and the row survived. Resolving the
	// write tier against the project the skill will live in refuses the caller
	// before anything is written, and the pairing below is then satisfied by a
	// check that ran first.
	if err := s.skillsRepo.AuthorizeSkillWrite(ctx, sk); err != nil {
		return nil, fmt.Errorf("create_skill: %w", err)
	}
	// One transaction: a rejected file fails the whole create, so a skill is
	// never stored with a bundle the caller did not ask for (or without one it
	// did). A nil files slice is the body-only create.
	if err := s.skillsRepo.CreateWithFiles(ctx, sk, files); err != nil {
		return nil, fmt.Errorf("create_skill: %w", err)
	}
	metas, err := s.skillsRepo.ListFiles(ctx, sk.ID)
	if err != nil {
		return nil, fmt.Errorf("create_skill: %w", err)
	}
	return s.wrapResult(sk.ToDTO().WithFiles(metas))
}

func (s *Service) executeUpdateSkill(ctx context.Context, args map[string]any) (*ToolResult, error) {
	idStr, _ := args["skill_id"].(string)
	if idStr == "" {
		return nil, toolArgErrorf("update_skill: 'skill_id' is required")
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return nil, toolArgErrorf("update_skill: invalid skill_id UUID: %w", err)
	}

	// Authorize before mutating: same tier resolution as the REST write routes,
	// so a cross-project/org update is refused (404) and global writes (which
	// require superadmin_full on the REST surface) are refused here too.
	sk, err := s.skillsRepo.FindByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("update_skill: %w", err)
	}
	if err := s.skillsRepo.AuthorizeSkillWrite(ctx, sk); err != nil {
		return nil, fmt.Errorf("update_skill: %w", err)
	}
	if sk.IsLocked() {
		return nil, fmt.Errorf("update_skill: skill is locked; unlock it before editing")
	}

	dto := &skills.UpdateSkillDTO{}

	if v, ok := args["description"].(string); ok {
		dto.Description = &v
	}
	if v, ok := args["content"].(string); ok {
		dto.Content = &v
	}
	// A present `files` array is the complete new bundle and replaces the stored
	// set in the same transaction as the body update; absent leaves it alone.
	fileEntries, err := skillFileEntriesArg(args["files"])
	if err != nil {
		return nil, fmt.Errorf("update_skill: %w", err)
	}
	files, err := skills.FilesFromDTO(fileEntries)
	if err != nil {
		return nil, fmt.Errorf("update_skill: %w", err)
	}

	// Shared validation (same rules as the REST handlers).
	if err := skills.ValidateUpdateSkill(*dto, s.skillsRepo.MaxContentSize()); err != nil {
		return nil, fmt.Errorf("update_skill: %w", err)
	}
	if dto.Content != nil {
		if scan := skills.ScanSkill(sk.Name, *dto.Content); !scan.Passed() {
			return nil, fmt.Errorf("update_skill: security scan failed: %s", scan.Findings[0].Message)
		}
	}

	updated, err := s.skillsRepo.UpdateWithFiles(ctx, id, dto, files)
	if err != nil {
		return nil, fmt.Errorf("update_skill: %w", err)
	}
	metas, err := s.skillsRepo.ListFiles(ctx, updated.ID)
	if err != nil {
		return nil, fmt.Errorf("update_skill: %w", err)
	}
	return s.wrapResult(updated.ToDTO().WithFiles(metas))
}

func (s *Service) executeDeleteSkill(ctx context.Context, args map[string]any) (*ToolResult, error) {
	idStr, _ := args["skill_id"].(string)
	if idStr == "" {
		return nil, toolArgErrorf("delete_skill: 'skill_id' is required")
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return nil, toolArgErrorf("delete_skill: invalid skill_id UUID: %w", err)
	}

	// Authorize before mutating: same tier resolution as the REST write routes,
	// so a cross-project/org delete is refused (404) and global deletes (which
	// require superadmin_full on the REST surface) are refused here too.
	sk, err := s.skillsRepo.FindByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("delete_skill: %w", err)
	}
	if err := s.skillsRepo.AuthorizeSkillWrite(ctx, sk); err != nil {
		return nil, fmt.Errorf("delete_skill: %w", err)
	}
	if sk.IsLocked() {
		return nil, fmt.Errorf("delete_skill: skill is locked; unlock it before deleting")
	}

	if err := s.skillsRepo.Delete(ctx, id); err != nil {
		return nil, fmt.Errorf("delete_skill: %w", err)
	}
	return s.wrapResult(map[string]any{"success": true, "skill_id": idStr})
}

// executePatchSkill replaces one exact, unique substring of a skill's content.
// It is the low-risk write the capture prompt teaches: the model quotes the
// text it is extending, so a concurrent edit fails closed instead of
// overwriting the base.
func (s *Service) executePatchSkill(ctx context.Context, args map[string]any) (*ToolResult, error) {
	idStr, _ := args["skill_id"].(string)
	if idStr == "" {
		return nil, toolArgErrorf("patch_skill: 'skill_id' is required")
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return nil, toolArgErrorf("patch_skill: invalid skill_id UUID: %w", err)
	}
	oldText, _ := args["old"].(string)
	newText, _ := args["new"].(string)
	if strings.TrimSpace(oldText) == "" {
		return nil, toolArgErrorf("patch_skill: 'old' is required and must be a unique substring")
	}
	if newText == "" {
		return nil, toolArgErrorf("patch_skill: 'new' is required")
	}

	sk, err := s.skillsRepo.FindByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("patch_skill: %w", err)
	}
	if err := s.skillsRepo.AuthorizeSkillWrite(ctx, sk); err != nil {
		return nil, fmt.Errorf("patch_skill: %w", err)
	}
	if sk.IsLocked() {
		return nil, fmt.Errorf("patch_skill: skill is locked; unlock it before editing")
	}

	content, err := skills.ApplyPatch(sk.Content, oldText, newText)
	if err != nil {
		return nil, fmt.Errorf("patch_skill: %w", err)
	}
	if scan := skills.ScanSkill(sk.Name, content); !scan.Passed() {
		return nil, fmt.Errorf("patch_skill: security scan failed: %s", scan.Findings[0].Message)
	}
	dto := &skills.UpdateSkillDTO{Content: &content}
	if err := skills.ValidateUpdateSkill(*dto, s.skillsRepo.MaxContentSize()); err != nil {
		return nil, fmt.Errorf("patch_skill: %w", err)
	}
	updated, err := s.skillsRepo.Update(ctx, id, dto)
	if err != nil {
		return nil, fmt.Errorf("patch_skill: %w", err)
	}
	if updated.ProjectID != nil {
		s.skillsRepo.RecordSkillPatch(ctx, updated.ID, *updated.ProjectID)
	}
	return s.wrapResult(updated.ToDTO())
}

// isAgentActor reports whether the call is attributed to an agent rather than a
// human user, so a tool-created skill is marked agent-created (and therefore
// eligible for the curator). Unknown attribution stays manual.
func isAgentActor(ctx context.Context) bool {
	actorType, _, ok := auth.ActorFromContext(ctx)
	return ok && strings.EqualFold(actorType, "agent")
}

// actingAgentName returns the display name of the agent definition this call is
// attributed to, or "" when there is no agent actor or it cannot be resolved.
// The foreground skill tools must carry it into Metadata.Author: the lifecycle
// announcement names the producer from there, and without it an agent-written
// skill is announced as a bare skill name instead of "created by agent <name>".
func (s *Service) actingAgentName(ctx context.Context, projectID string) string {
	actorType, actorID, ok := auth.ActorFromContext(ctx)
	if !ok || actorID == nil || !strings.EqualFold(actorType, "agent") || s.skillsRepo == nil {
		return ""
	}
	// Routed through the skills repository, which owns the project filter: the
	// MCP layer must not issue raw SQL against another domain's tables, because
	// nothing there can prove the read is scoped to the caller's project. A
	// definition in another project resolves to "" (unattributed).
	name, err := s.skillsRepo.AgentDefinitionName(ctx, projectID, *actorID)
	if err != nil {
		if s.log != nil {
			s.log.Warn("create_skill: failed to resolve acting agent name",
				"agent_id", actorID.String(), "error", err)
		}
		return ""
	}
	return name
}
