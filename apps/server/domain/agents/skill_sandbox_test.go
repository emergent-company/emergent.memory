package agents

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/sandbox"
	"github.com/emergent-company/emergent.memory/domain/skills"
)

// sandboxFileRepo is a SkillRepo with the bundle-file capability (the same
// structural shape *skills.Repository has), counting the batch file reads so a
// test can prove the mark costs one read per run rather than one per site.
type sandboxFileRepo struct {
	all        []*skills.Skill
	files      map[uuid.UUID][]skills.SkillFile
	filesReads int
}

func (r *sandboxFileRepo) FindForAgent(context.Context, string, string) ([]*skills.Skill, error) {
	return r.all, nil
}

func (r *sandboxFileRepo) FindRelevant(context.Context, string, string, []float32, int) ([]*skills.Skill, error) {
	return r.all, nil
}

func (r *sandboxFileRepo) ListFiles(_ context.Context, id uuid.UUID) ([]skills.SkillFileMeta, error) {
	return metasOf(r.files[id]), nil
}

func (r *sandboxFileRepo) FilesBySkillIDs(_ context.Context, ids []uuid.UUID) (map[uuid.UUID][]skills.SkillFileMeta, error) {
	r.filesReads++
	out := make(map[uuid.UUID][]skills.SkillFileMeta, len(ids))
	for _, id := range ids {
		if metas := metasOf(r.files[id]); len(metas) > 0 {
			out[id] = metas
		}
	}
	return out, nil
}

func (r *sandboxFileRepo) GetFile(_ context.Context, id uuid.UUID, path string) (*skills.SkillFile, error) {
	for _, f := range r.files[id] {
		if f.Path == path {
			file := f
			return &file, nil
		}
	}
	return nil, nil
}

func metasOf(files []skills.SkillFile) []skills.SkillFileMeta {
	out := make([]skills.SkillFileMeta, len(files))
	for i, f := range files {
		out[i] = f.Meta()
	}
	return out
}

// sandboxFixture builds an agent that declares two skills: one whose bundle
// stores an executable and one whose files are data only.
func sandboxFixture() (*sandboxFileRepo, *skills.Skill, *skills.Skill) {
	scripted := &skills.Skill{ID: uuid.New(), Name: "deploy-checklist", Description: "Deploy steps.", Content: "body"}
	bodyOnly := &skills.Skill{ID: uuid.New(), Name: "code-review", Description: "Review steps.", Content: "body"}
	repo := &sandboxFileRepo{
		all: []*skills.Skill{scripted, bodyOnly},
		files: map[uuid.UUID][]skills.SkillFile{
			scripted.ID: {
				{SkillID: scripted.ID, Path: "SKILL.md", Content: []byte("body"), Mode: skills.FileModeData},
				{SkillID: scripted.ID, Path: "scripts/deploy.sh", Content: []byte("#!/bin/sh\n"), Mode: skills.FileModeExec},
			},
			bodyOnly.ID: {
				{SkillID: bodyOnly.ID, Path: "references/api.md", Content: []byte("# API\n"), Mode: skills.FileModeData},
			},
		},
	}
	return repo, scripted, bodyOnly
}

func sandboxRequest() ExecuteRequest {
	return ExecuteRequest{
		ProjectID: "proj-1",
		AgentDefinition: &AgentDefinition{
			Name:   "diane",
			Skills: []string{"deploy-checklist", "code-review"},
		},
	}
}

// TestResolveSkillNeedsSandbox_NoWorkspace is the delta's first scenario: with
// no workspace, the skill whose store holds a 0755 file is marked, the data-only
// skill is not, and the run pays for one file-metadata read.
func TestResolveSkillNeedsSandbox_NoWorkspace(t *testing.T) {
	repo, scripted, bodyOnly := sandboxFixture()
	ae := newTestExecutorWithSkills(repo)

	need := ae.resolveSkillNeedsSandbox(context.Background(), sandboxRequest(), nil)

	assert.Equal(t, map[string]bool{scripted.Name: true}, need)
	assert.False(t, need[bodyOnly.Name], "a body-only skill never carries the note")
	assert.Equal(t, 1, repo.filesReads, "one file-metadata read per run, not one per site")
}

// TestResolveSkillNeedsSandbox_WorkspaceUnmarked is the "A sandboxed run is
// unaffected" scenario: with a usable workspace nothing is marked, and the mark
// costs no read at all.
func TestResolveSkillNeedsSandbox_WorkspaceUnmarked(t *testing.T) {
	repo, _, _ := sandboxFixture()
	ae := newTestExecutorWithSkills(repo)
	ws := &sandbox.ProvisioningResult{Workspace: &sandbox.AgentSandbox{ID: "ws-1"}}

	need := ae.resolveSkillNeedsSandbox(context.Background(), sandboxRequest(), ws)

	assert.Nil(t, need)
	assert.Equal(t, 0, repo.filesReads, "a workspace run pays nothing for a mark it never shows")
}

// TestResolveSkillNeedsSandbox_DegradedWorkspaceHasNoWorkspace pins the
// predicate: a degraded provisioning attempt is recorded as "no workspace" by
// runPipeline, so it is marked like one.
func TestResolveSkillNeedsSandbox_DegradedWorkspaceHasNoWorkspace(t *testing.T) {
	repo, scripted, _ := sandboxFixture()
	ae := newTestExecutorWithSkills(repo)
	ws := &sandbox.ProvisioningResult{
		Workspace: &sandbox.AgentSandbox{ID: "ws-1"},
		Degraded:  true,
	}

	need := ae.resolveSkillNeedsSandbox(context.Background(), sandboxRequest(), ws)

	assert.True(t, need[scripted.Name])
}

// TestResolveSkillNeedsSandbox_MetadataFreeRow is the delta's "An already-stored
// scripted skill is covered" scenario: a row installed before provenance
// existed carries no metadata and is still marked, because the mode lives in
// kb.skill_files.
func TestResolveSkillNeedsSandbox_MetadataFreeRow(t *testing.T) {
	legacy := &skills.Skill{ID: uuid.New(), Name: "legacy-deploy", Description: "Old install.", Content: "body"}
	require.Nil(t, legacy.Metadata)
	repo := &sandboxFileRepo{
		all: []*skills.Skill{legacy},
		files: map[uuid.UUID][]skills.SkillFile{
			legacy.ID: {{SkillID: legacy.ID, Path: "run.sh", Content: []byte("#!/bin/sh\n"), Mode: skills.FileModeExec}},
		},
	}
	ae := newTestExecutorWithSkills(repo)
	req := ExecuteRequest{
		ProjectID:       "proj-1",
		AgentDefinition: &AgentDefinition{Name: "diane", Skills: []string{"legacy-deploy"}},
	}

	need := ae.resolveSkillNeedsSandbox(context.Background(), req, nil)

	assert.True(t, need["legacy-deploy"])
}

// TestSkillCatalog_SandboxNoteAgreesAcrossSites is the requirement's core: the
// system instruction and the skill tool's description must never disagree about
// a skill. One run, one computed map, both builders read it.
func TestSkillCatalog_SandboxNoteAgreesAcrossSites(t *testing.T) {
	repo, scripted, bodyOnly := sandboxFixture()
	ae := newTestExecutorWithSkills(repo)
	req := sandboxRequest()
	req.SkillNeedsSandbox = ae.resolveSkillNeedsSandbox(context.Background(), req, nil)
	require.Equal(t, 1, repo.filesReads)

	// The mark is decided once for the run and both builders read that one map.
	assert.Equal(t, map[string]bool{scripted.Name: true}, req.SkillNeedsSandbox)
	assert.False(t, req.SkillNeedsSandbox[bodyOnly.Name], "a body-only skill never carries the note")

	prompt := ae.buildSkillsSystemPrompt(req)
	tool, err := ae.buildSkillTool(context.Background(), &AgentRun{ID: "run-1"}, req)
	require.NoError(t, err)
	require.NotNil(t, tool)
	description := tool.Description()

	for name, text := range map[string]string{"system instruction": prompt, "tool description": description} {
		assert.Contains(t, text, skills.SandboxUnavailableNote, "%s must carry the note", name)
		assert.Equal(t, 1, strings.Count(text, skills.SandboxUnavailableNote),
			"%s: only the scripted skill's entry carries the note", name)
		assert.Less(t, strings.Index(text, scripted.Name), strings.Index(text, skills.SandboxUnavailableNote),
			"%s: the note follows the scripted skill's entry", name)
	}
}

// TestSkillCatalog_WorkspaceRunHasNoNote is the "A sandboxed run is unaffected"
// scenario at the catalog level: neither builder carries the note, and the
// scripted skill's entry is exactly what it was before this mark existed.
func TestSkillCatalog_WorkspaceRunHasNoNote(t *testing.T) {
	repo, _, _ := sandboxFixture()
	ae := newTestExecutorWithSkills(repo)
	ws := &sandbox.ProvisioningResult{Workspace: &sandbox.AgentSandbox{ID: "ws-1"}}

	req := sandboxRequest()
	req.SkillNeedsSandbox = ae.resolveSkillNeedsSandbox(context.Background(), req, ws)

	prompt := ae.buildSkillsSystemPrompt(req)
	tool, err := ae.buildSkillTool(context.Background(), &AgentRun{ID: "run-1"}, req)
	require.NoError(t, err)
	require.NotNil(t, tool)

	assert.NotContains(t, prompt, skills.SandboxUnavailableNote)
	assert.NotContains(t, tool.Description(), skills.SandboxUnavailableNote)
	assert.Equal(t, 0, repo.filesReads)
}
