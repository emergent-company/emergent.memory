package skills

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// bundleRepo is a SkillRepo plus the optional bundle-file capability. A value
// whose files map is nil can be used as a repo without that capability by
// passing it as the narrower SkillRepo.
type bundleRepo struct {
	all   []*Skill
	files map[uuid.UUID][]SkillFile
}

func (r *bundleRepo) FindForAgent(context.Context, string, string) ([]*Skill, error) {
	return r.all, nil
}

func (r *bundleRepo) FindRelevant(context.Context, string, string, []float32, int) ([]*Skill, error) {
	return r.all, nil
}

func (r *bundleRepo) ListFiles(_ context.Context, skillID uuid.UUID) ([]SkillFileMeta, error) {
	metas := make([]SkillFileMeta, len(r.files[skillID]))
	for i, f := range r.files[skillID] {
		metas[i] = SkillFileMeta{Path: f.Path, Size: len(f.Content), Mode: f.Mode, SHA256: f.SHA256}
	}
	return metas, nil
}

func (r *bundleRepo) FilesBySkillIDs(_ context.Context, ids []uuid.UUID) (map[uuid.UUID][]SkillFileMeta, error) {
	out := make(map[uuid.UUID][]SkillFileMeta, len(ids))
	for _, id := range ids {
		for _, f := range r.files[id] {
			out[id] = append(out[id], SkillFileMeta{Path: f.Path, Size: len(f.Content), Mode: f.Mode, SHA256: f.SHA256})
		}
	}
	return out, nil
}

func (r *bundleRepo) GetFile(_ context.Context, skillID uuid.UUID, path string) (*SkillFile, error) {
	for _, f := range r.files[skillID] {
		if f.Path == path {
			ff := f
			return &ff, nil
		}
	}
	return nil, apperror.NewNotFound("skill file", path)
}

// loaderFor builds the loader BuildSkillTool builds, over one repo set.
func loaderFor(repo *bundleRepo, all []*Skill) *skillLoader {
	byName := make(map[string]*Skill, len(all))
	for _, s := range all {
		byName[s.Name] = s
	}
	files, _ := any(repo).(skillFileRepo)
	return &skillLoader{byName: byName, deps: SkillToolDeps{Repo: repo}, files: files}
}

func ingestSkill() (*Skill, *bundleRepo) {
	sk := &Skill{ID: uuid.New(), Name: "ingest", Description: "Ingest files.", Content: "# Ingest\nStep one."}
	repo := &bundleRepo{
		all: []*Skill{sk},
		files: map[uuid.UUID][]SkillFile{
			sk.ID: {
				{SkillID: sk.ID, Path: "references/api.md", Content: []byte("# API\n"), Mode: FileModeData},
				{SkillID: sk.ID, Path: "scripts/run.py", Content: []byte("print('hi')\n"), Mode: FileModeExec},
				{SkillID: sk.ID, Path: "assets/blob.bin", Content: []byte{0xff, 0x00}, Mode: FileModeData},
			},
		},
	}
	return sk, repo
}

// TestSkillTool_LoadListsFiles is the agent-skill-catalog scenario "Loading a
// skill lists its files": the body plus paths and sizes, no bytes.
func TestSkillTool_LoadListsFiles(t *testing.T) {
	sk, repo := ingestSkill()
	loader := loaderFor(repo, []*Skill{sk})

	out := loader.load(context.Background(), map[string]any{"name": "ingest"})

	content, _ := out["content"].(string)
	assert.Contains(t, content, "# Ingest", "the skill body is still returned")

	files, ok := out["files"].([]map[string]any)
	require.True(t, ok)
	require.Len(t, files, 3)
	assert.Equal(t, "references/api.md", files[0]["path"])
	assert.Equal(t, len("# API\n"), files[0]["size"])
	assert.Equal(t, "scripts/run.py", files[1]["path"])
	assert.Equal(t, FileModeExec, files[1]["mode"])
}

// TestSkillTool_LoadOneFileByPath is the "Loading one file by path" scenario: the
// file text, and not the skill body.
func TestSkillTool_LoadOneFileByPath(t *testing.T) {
	sk, repo := ingestSkill()
	loader := loaderFor(repo, []*Skill{sk})

	out := loader.load(context.Background(), map[string]any{"name": "ingest", "path": "references/api.md"})

	assert.Equal(t, "# API\n", out["content"])
	assert.Equal(t, "references/api.md", out["path"])
	assert.Equal(t, "ingest", out["skill"])
	assert.NotContains(t, out, "files", "a file read returns the file, not the listing")
	body, _ := out["content"].(string)
	assert.NotContains(t, body, "# Ingest", "the skill body is not repeated")
}

// TestSkillTool_UnknownPathListsStoredPaths is the "Unknown path lists what
// exists" scenario.
func TestSkillTool_UnknownPathListsStoredPaths(t *testing.T) {
	sk, repo := ingestSkill()
	loader := loaderFor(repo, []*Skill{sk})

	out := loader.load(context.Background(), map[string]any{"name": "ingest", "path": "references/missing.md"})

	errText, _ := out["error"].(string)
	assert.Contains(t, errText, "references/missing.md")
	assert.ElementsMatch(t, []string{"references/api.md", "scripts/run.py", "assets/blob.bin"}, out["available_paths"])
}

func TestSkillTool_BinaryFileByPathIsRefused(t *testing.T) {
	sk, repo := ingestSkill()
	loader := loaderFor(repo, []*Skill{sk})

	out := loader.load(context.Background(), map[string]any{"name": "ingest", "path": "assets/blob.bin"})

	assert.Equal(t, true, out["binary"])
	assert.NotContains(t, out, "content")
	assert.Equal(t, 2, out["size"])
}

// TestSkillTool_BodyOnlySkillIsUnchanged pins that a skill with no files produces
// exactly the result shape it produced before bundles existed.
func TestSkillTool_BodyOnlySkillIsUnchanged(t *testing.T) {
	sk := &Skill{ID: uuid.New(), Name: "code-review", Description: "Review code.", Content: "# Review"}
	repo := &bundleRepo{all: []*Skill{sk}, files: map[uuid.UUID][]SkillFile{}}
	loader := loaderFor(repo, []*Skill{sk})

	out := loader.load(context.Background(), map[string]any{"name": "code-review"})

	assert.Equal(t, []string{"content"}, keysOf(out))
}

// TestSkillTool_RepoWithoutFileCapabilityServesBody pins the degradation path: a
// repo that does not implement bundle files serves the body as today, and a path
// read says files are unavailable rather than inventing content.
func TestSkillTool_RepoWithoutFileCapabilityServesBody(t *testing.T) {
	sk := &Skill{ID: uuid.New(), Name: "code-review", Description: "Review code.", Content: "# Review"}
	repo := &bundleRepo{all: []*Skill{sk}}
	loader := &skillLoader{
		byName: map[string]*Skill{sk.Name: sk},
		deps:   SkillToolDeps{Repo: repo},
	}

	out := loader.load(context.Background(), map[string]any{"name": "code-review"})
	assert.Equal(t, []string{"content"}, keysOf(out))

	out = loader.load(context.Background(), map[string]any{"name": "code-review", "path": "references/x.md"})
	errText, _ := out["error"].(string)
	assert.Contains(t, errText, "not available")
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestBuildSkillListXML_NamesMaterialisedPath pins the agent-skill-catalog
// requirement that the `skill` tool's own catalog names the directory, and that a
// nil layout leaves the entry exactly as it was before bundles existed.
func TestBuildSkillListXML_NamesMaterialisedPath(t *testing.T) {
	sk := &Skill{Name: "deploy-checklist", Description: "Deploy steps."}
	layout := &SkillLayout{
		Root: "/home/a/.memory/skills",
		Skills: []MaterializedSkill{{
			Name:  "deploy-checklist",
			Path:  "/home/a/.memory/skills/deploy-checklist",
			Files: []MaterializedFile{{Path: "scripts/greet.sh", Size: 5, Mode: FileModeExec}},
		}},
	}

	withLayout := buildSkillListXML([]*Skill{sk}, 1, layout, nil)
	assert.Contains(t, withLayout, "/home/a/.memory/skills/deploy-checklist")
	assert.Contains(t, withLayout, "scripts/greet.sh")

	withoutLayout := buildSkillListXML([]*Skill{sk}, 1, nil, nil)
	assert.NotContains(t, withoutLayout, "/home/a/.memory/skills")
	assert.Contains(t, withoutLayout, "<name>deploy-checklist</name>")
}

// TestSkillTool_ResultNamesMaterialisedPath pins that a materialised skill's tool
// result tells the model where the files are on disk.
func TestSkillTool_ResultNamesMaterialisedPath(t *testing.T) {
	sk, repo := ingestSkill()
	loader := loaderFor(repo, []*Skill{sk})
	loader.layout = &SkillLayout{
		Root: "/home/a/.memory/skills",
		Skills: []MaterializedSkill{{
			Name:  sk.Name,
			Path:  "/home/a/.memory/skills/ingest",
			Files: []MaterializedFile{{Path: "references/api.md", Size: 6, Mode: FileModeData}},
		}},
	}

	out := loader.load(context.Background(), map[string]any{"name": "ingest"})
	assert.Equal(t, "/home/a/.memory/skills/ingest", out["files_path"])
}

// recordingRepo is a bundleRepo that also implements the optional load counter,
// so a test can see exactly which calls were counted.
type recordingRepo struct {
	*bundleRepo
	loads []SkillLoad
}

func (r *recordingRepo) RecordSkillLoad(_ context.Context, load SkillLoad) {
	r.loads = append(r.loads, load)
}

// TestSkillTool_CountsBodyLoadsOnly pins the counting rule: serving a skill body
// is one load, reading one of its files is not a load at all, and a name the
// tool does not have is not a load either. Counting file reads would multiply a
// skill's number by the number of files the model happened to open.
func TestSkillTool_CountsBodyLoadsOnly(t *testing.T) {
	sk, base := ingestSkill()
	repo := &recordingRepo{bundleRepo: base}
	loader := &skillLoader{
		byName: map[string]*Skill{sk.Name: sk},
		deps: SkillToolDeps{
			Repo:              repo,
			ProjectID:         "11111111-1111-1111-1111-111111111111",
			AgentID:           "22222222-2222-2222-2222-222222222222",
			AgentDefinitionID: "33333333-3333-3333-3333-333333333333",
			RunID:             "44444444-4444-4444-4444-444444444444",
		},
		files: repo,
	}
	ctx := context.Background()

	// A file read is not a load.
	out := loader.load(ctx, map[string]any{"name": sk.Name, "path": "references/api.md"})
	require.NotNil(t, out["content"])
	assert.Empty(t, repo.loads)

	// A body read is exactly one load, carrying the run's provenance.
	loader.load(ctx, map[string]any{"name": sk.Name})
	require.Len(t, repo.loads, 1)
	load := repo.loads[0]
	assert.Equal(t, sk.ID, load.SkillID)
	assert.Equal(t, "11111111-1111-1111-1111-111111111111", load.ProjectID)
	assert.Equal(t, "22222222-2222-2222-2222-222222222222", load.AgentID)
	assert.Equal(t, "33333333-3333-3333-3333-333333333333", load.AgentDefinitionID)
	assert.Equal(t, "44444444-4444-4444-4444-444444444444", load.RunID)
	assert.Equal(t, LoadSourceAgentTool, load.Source)
	assert.Equal(t, "agent", load.ActorType)
	assert.Equal(t, load.AgentDefinitionID, load.ActorID)

	// An unknown name is answered with the catalogue, not counted.
	loader.load(ctx, map[string]any{"name": "no-such-skill"})
	assert.Len(t, repo.loads, 1)
}

// TestSkillTool_RepoWithoutCounterStillServes pins that the counter is optional:
// a SkillRepo that does not implement it (a unit-test fake, or a deployment
// before the table existed) still serves the skill.
func TestSkillTool_RepoWithoutCounterStillServes(t *testing.T) {
	sk, repo := ingestSkill()
	loader := loaderFor(repo, []*Skill{sk})
	out := loader.load(context.Background(), map[string]any{"name": sk.Name})
	assert.Contains(t, out["content"], "# Ingest")
}
