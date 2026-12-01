package agents

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/skills"
)

// fakeSkillWriter is a skills.WorkspaceWriter that records what was written.
type fakeSkillWriter struct {
	home string
	ops  []string
	fail bool
}

func (f *fakeSkillWriter) Exec(_ context.Context, command string) (string, int, error) {
	if strings.Contains(command, `printf %s "$HOME"`) {
		return f.home, 0, nil
	}
	f.ops = append(f.ops, "exec "+command)
	return "", 0, nil
}

func (f *fakeSkillWriter) WriteFile(_ context.Context, path string, _ []byte) error {
	if f.fail {
		return errors.New("workspace unavailable")
	}
	f.ops = append(f.ops, "write "+path)
	return nil
}

// fakeBundleRepo is a SkillRepo with the bundle-file capability, so a test can
// exercise the whole materialisation path.
type fakeBundleRepo struct {
	all   []*skills.Skill
	files map[uuid.UUID][]skills.SkillFile
}

func (r *fakeBundleRepo) FindForAgent(context.Context, string, string) ([]*skills.Skill, error) {
	return r.all, nil
}

func (r *fakeBundleRepo) FindRelevant(context.Context, string, string, []float32, int) ([]*skills.Skill, error) {
	return r.all, nil
}

func (r *fakeBundleRepo) ListFilesWithContent(_ context.Context, id uuid.UUID) ([]skills.SkillFile, error) {
	return r.files[id], nil
}

func materializeFixture() (*fakeBundleRepo, *skills.Skill) {
	sk := &skills.Skill{ID: uuid.New(), Name: "deploy-checklist", Description: "Deploy steps.", Content: "body"}
	return &fakeBundleRepo{
		all: []*skills.Skill{sk},
		files: map[uuid.UUID][]skills.SkillFile{
			sk.ID: {
				{SkillID: sk.ID, Path: "scripts/greet.sh", Content: []byte("#!/bin/sh\n"), Mode: skills.FileModeExec},
				{SkillID: sk.ID, Path: "references/note.md", Content: []byte("# Note\n"), Mode: skills.FileModeData},
			},
		},
	}, sk
}

// TestSandboxSkillWriter_BoundsExec pins the production adapter's timeout. Every
// other provider call in domain/sandbox bounds its exec (checkout.go bounds
// clone, push/pull and hook install); the materialiser runs on the critical path
// before the first model call, so an unbounded exec could hang the run instead
// of degrading to the store-backed read path (#1635).
func TestSandboxSkillWriter_BoundsExec(t *testing.T) {
	provider := newTestProvider()
	w := sandboxSkillWriter{provider: provider, providerID: "ws-1"}

	_, _, err := w.Exec(context.Background(), `printf %s "$HOME"`)
	require.NoError(t, err)

	require.NotNil(t, provider.lastExecReq)
	assert.Equal(t, skillMaterializeTimeoutMs, provider.lastExecReq.TimeoutMs,
		"the production adapter must pass a timeout, like every other provider call")
	assert.Greater(t, provider.lastExecReq.TimeoutMs, 0)
}

// TestApplySkillLayout_RecordsPaths is the successful half of 5.2: the layout is
// recorded and names the directory the workspace holds.
func TestApplySkillLayout_RecordsPaths(t *testing.T) {
	repo, sk := materializeFixture()
	ae := newTestExecutorWithSkills(repo)
	w := &fakeSkillWriter{home: "/home/agent"}

	req := ExecuteRequest{ProjectID: "p"}
	ae.applySkillLayout(context.Background(), &AgentRun{ID: "run-1"}, &req, repo, []*skills.Skill{sk}, w)

	require.NotNil(t, req.SkillLayout)
	assert.Equal(t, "/home/agent/.memory/skills", req.SkillLayout.Root)
	assert.Equal(t, "/home/agent/.memory/skills/deploy-checklist", req.SkillLayout.PathFor("deploy-checklist"))
	assert.Contains(t, w.ops, "write /home/agent/.memory/skills/deploy-checklist/scripts/greet.sh")
	assert.Contains(t, w.ops, "exec chmod 0755 -- '/home/agent/.memory/skills/deploy-checklist/scripts/greet.sh'")
}

// TestApplySkillLayout_WriteFailureDegrades is the agent-sandbox-workspace
// scenario "A write failure degrades to store reads": the failure is logged, no
// path is advertised, and nothing is returned that could fail the run.
func TestApplySkillLayout_WriteFailureDegrades(t *testing.T) {
	repo, sk := materializeFixture()
	ae := newTestExecutorWithSkills(repo)

	var logs strings.Builder
	ae.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	req := ExecuteRequest{ProjectID: "p"}
	ae.applySkillLayout(context.Background(), &AgentRun{ID: "run-1"}, &req, repo, []*skills.Skill{sk}, &fakeSkillWriter{fail: true})

	assert.Nil(t, req.SkillLayout, "a failed write must not advertise a workspace path")
	assert.Contains(t, logs.String(), "skill materialisation failed")
	assert.Contains(t, logs.String(), "deploy-checklist")
}

// TestBuildSkillsSystemPrompt_NamesMaterialisedPath is the agent-skill-catalog
// scenario "A materialised skill names its path".
func TestBuildSkillsSystemPrompt_NamesMaterialisedPath(t *testing.T) {
	repo, sk := materializeFixture()
	ae := newTestExecutorWithSkills(repo)

	req := ExecuteRequest{
		ProjectID: "p",
		AgentDefinition: &AgentDefinition{
			Name:   "diane",
			Skills: []string{"deploy-checklist"},
		},
		SkillLayout: &skills.SkillLayout{
			Root: "/home/agent/.memory/skills",
			Skills: []skills.MaterializedSkill{{
				Name: "deploy-checklist",
				Path: "/home/agent/.memory/skills/deploy-checklist",
				Files: []skills.MaterializedFile{
					{Path: "scripts/greet.sh", Size: 10, Mode: skills.FileModeExec},
					{Path: "references/note.md", Size: 7, Mode: skills.FileModeData},
				},
			}},
		},
	}

	prompt := ae.buildSkillsSystemPrompt(req)
	assert.Contains(t, prompt, "deploy-checklist")
	assert.Contains(t, prompt, "/home/agent/.memory/skills/deploy-checklist")
	assert.Contains(t, prompt, "scripts/greet.sh")
	assert.Contains(t, prompt, "references/note.md")
	_ = sk
}

// TestBuildSkillsSystemPrompt_BodyOnlyUnchanged is the "A body-only skill's entry
// is unchanged" scenario.
func TestBuildSkillsSystemPrompt_BodyOnlyUnchanged(t *testing.T) {
	repo, _ := materializeFixture()
	ae := newTestExecutorWithSkills(repo)

	req := ExecuteRequest{
		AgentDefinition: &AgentDefinition{Name: "diane", Skills: []string{"deploy-checklist"}},
	}
	prompt := ae.buildSkillsSystemPrompt(req)
	assert.Contains(t, prompt, "  - deploy-checklist: Deploy steps.\n")
	assert.NotContains(t, prompt, ".memory/skills")
	assert.NotContains(t, prompt, "on disk")
}

// TestBuildSkillsSystemPrompt_SandboxLessNamesNoPath is the "A sandbox-less run
// names no path" scenario: a skill that does have files, but no layout, produces
// the pre-bundle entry.
func TestBuildSkillsSystemPrompt_SandboxLessNamesNoPath(t *testing.T) {
	repo, _ := materializeFixture()
	ae := newTestExecutorWithSkills(repo)

	req := ExecuteRequest{
		AgentDefinition: &AgentDefinition{Name: "diane", Skills: []string{"deploy-checklist"}},
		SkillLayout:     nil,
	}
	prompt := ae.buildSkillsSystemPrompt(req)
	assert.NotContains(t, prompt, ".memory/skills")
	assert.NotContains(t, prompt, "scripts/greet.sh")
}
