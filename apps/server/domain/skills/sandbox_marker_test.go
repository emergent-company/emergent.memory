package skills

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingFilesRepo is a SkillRepo with the bundle-file capability that counts
// the batch reads, so a test can prove the run pays for one and not one per
// advertising site.
type countingFilesRepo struct {
	bundleRepo
	calls int
	err   error
}

func (r *countingFilesRepo) FilesBySkillIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID][]SkillFileMeta, error) {
	r.calls++
	if r.err != nil {
		return nil, r.err
	}
	return r.bundleRepo.FilesBySkillIDs(ctx, ids)
}

// bodiesOnlyRepo is a SkillRepo without the bundle-file capability — a
// body-only deployment (or a test fake), which serves bodies as it always has.
type bodiesOnlyRepo struct {
	all []*Skill
}

func (r *bodiesOnlyRepo) FindForAgent(context.Context, string, string) ([]*Skill, error) {
	return r.all, nil
}

func (r *bodiesOnlyRepo) FindRelevant(context.Context, string, string, []float32, int) ([]*Skill, error) {
	return r.all, nil
}

// sandboxFixture holds three skills in one repo: one with an executable file,
// one with data files only, and one with no files at all.
func sandboxFixture() (*countingFilesRepo, []*Skill, map[string]*Skill) {
	scripted := &Skill{ID: uuid.New(), Name: "deploy", Description: "Deploy it.", Content: "# Deploy"}
	bodyOnly := &Skill{ID: uuid.New(), Name: "review", Description: "Review it.", Content: "# Review"}
	noFiles := &Skill{ID: uuid.New(), Name: "notes", Description: "Note it.", Content: "# Notes"}
	repo := &countingFilesRepo{bundleRepo: bundleRepo{
		all: []*Skill{scripted, bodyOnly, noFiles},
		files: map[uuid.UUID][]SkillFile{
			scripted.ID: {
				{SkillID: scripted.ID, Path: "SKILL.md", Content: []byte("# Deploy"), Mode: FileModeData},
				{SkillID: scripted.ID, Path: "scripts/deploy.sh", Content: []byte("#!/bin/sh\n"), Mode: FileModeExec},
			},
			bodyOnly.ID: {
				{SkillID: bodyOnly.ID, Path: "references/api.md", Content: []byte("# API\n"), Mode: FileModeData},
			},
		},
	}}
	return repo, []*Skill{scripted, bodyOnly, noFiles}, map[string]*Skill{
		"scripted": scripted,
		"bodyOnly": bodyOnly,
		"noFiles":  noFiles,
	}
}

// TestSkillsNeedingSandbox_MarksOnlyExecutables is the agent-skill-catalog
// scenario "A scripted skill in a workspace-less run says its scripts are
// unavailable", and its body-only counterpart: only the skill that stores a
// 0755 file is marked.
func TestSkillsNeedingSandbox_MarksOnlyExecutables(t *testing.T) {
	repo, selected, by := sandboxFixture()

	need := SkillsNeedingSandbox(context.Background(), repo, selected)

	assert.Equal(t, map[string]bool{by["scripted"].Name: true}, need)
	assert.Equal(t, 1, repo.calls, "the whole run pays for one file-metadata read")
}

// TestSkillsNeedingSandbox_MetadataFreeRow is the delta's "An already-stored
// scripted skill is covered" scenario: the mode lives in kb.skill_files, so a
// row written before importers stored provenance (Metadata == nil) is marked
// exactly like a fresh install.
func TestSkillsNeedingSandbox_MetadataFreeRow(t *testing.T) {
	sk := &Skill{ID: uuid.New(), Name: "legacy", Description: "Old install."}
	require.Nil(t, sk.Metadata, "the row predates provenance metadata")
	repo := &countingFilesRepo{bundleRepo: bundleRepo{
		all: []*Skill{sk},
		files: map[uuid.UUID][]SkillFile{
			sk.ID: {{SkillID: sk.ID, Path: "tools/run.sh", Content: []byte("#!/bin/sh\n"), Mode: FileModeExec}},
		},
	}}

	need := SkillsNeedingSandbox(context.Background(), repo, []*Skill{sk})

	assert.Equal(t, map[string]bool{"legacy": true}, need,
		"the answer comes from the stored file modes, not from metadata")
}

// TestSkillsNeedingSandbox_DegradesToNoMark pins D7's "a repo without the
// bundle capability emits no note": the same is true of a failed read, so a
// catalog never claims a skill is runnable on the strength of a guess.
func TestSkillsNeedingSandbox_DegradesToNoMark(t *testing.T) {
	t.Run("repo without file capability", func(t *testing.T) {
		sk := &Skill{ID: uuid.New(), Name: "deploy"}
		need := SkillsNeedingSandbox(context.Background(), &bodiesOnlyRepo{all: []*Skill{sk}}, []*Skill{sk})
		assert.Nil(t, need)
	})

	t.Run("file read fails", func(t *testing.T) {
		repo, selected, _ := sandboxFixture()
		repo.err = errors.New("boom")
		assert.Nil(t, SkillsNeedingSandbox(context.Background(), repo, selected))
	})
}

// TestBuildSkillListXML_SandboxNote pins the tool-description half of the
// requirement: the marked skill's entry carries the note, an unmarked skill's
// entry is unchanged, and a run with a workspace (nil map) never marks anything.
func TestBuildSkillListXML_SandboxNote(t *testing.T) {
	scripted := &Skill{Name: "deploy", Description: "Deploy it."}
	bodyOnly := &Skill{Name: "review", Description: "Review it."}
	entries := []*Skill{scripted, bodyOnly}

	noWorkspace := buildSkillListXML(entries, 2, nil, map[string]bool{"deploy": true})
	assert.Contains(t, noWorkspace, SandboxUnavailableNote)
	assert.Equal(t, 1, strings.Count(noWorkspace, SandboxUnavailableNote),
		"only the scripted skill's entry carries the note")

	withWorkspace := buildSkillListXML(entries, 2, nil, nil)
	assert.NotContains(t, withWorkspace, SandboxUnavailableNote)

	bodyOnlyRun := buildSkillListXML(entries, 2, nil, map[string]bool{})
	assert.NotContains(t, bodyOnlyRun, SandboxUnavailableNote)
}

// TestSkillTool_SandboxNote is the tool-result half: loading a marked skill's
// body says its scripts cannot run here, in the same sentence the catalog used.
func TestSkillTool_SandboxNote(t *testing.T) {
	sk, repo := ingestSkill()
	loader := loaderFor(repo, []*Skill{sk})
	loader.needsSandbox = map[string]bool{sk.Name: true}

	out := loader.load(context.Background(), map[string]any{"name": sk.Name})

	require.Equal(t, SandboxUnavailableNote, out["sandbox_note"])
	content, _ := out["content"].(string)
	assert.Contains(t, content, "# Ingest", "the body is still served")
}

// TestSkillTool_ReadPathSandboxNote is the branch that serves an actual script:
// reading a 0755 file from a marked skill in a workspace-less run says the
// scripts cannot run here. A plain document from the same skill does not — the
// sentence would be false — and a run with a workspace does not either.
func TestSkillTool_ReadPathSandboxNote(t *testing.T) {
	ctx := context.Background()

	t.Run("no workspace, executable file", func(t *testing.T) {
		sk, repo := ingestSkill()
		loader := loaderFor(repo, []*Skill{sk})
		loader.needsSandbox = SkillsNeedingSandbox(ctx, repo, []*Skill{sk})

		out := loader.load(ctx, map[string]any{"name": sk.Name, "path": "scripts/run.py"})

		assert.Equal(t, SandboxUnavailableNote, out["sandbox_note"])
		content, _ := out["content"].(string)
		assert.Contains(t, content, "print('hi')", "the file text is still served")
	})

	t.Run("no workspace, plain document", func(t *testing.T) {
		sk, repo := ingestSkill()
		loader := loaderFor(repo, []*Skill{sk})
		loader.needsSandbox = SkillsNeedingSandbox(ctx, repo, []*Skill{sk})

		out := loader.load(ctx, map[string]any{"name": sk.Name, "path": "references/api.md"})

		assert.NotContains(t, out, "sandbox_note",
			"a 0644 document is not a script; the note would be false")
	})

	t.Run("with a workspace, executable file", func(t *testing.T) {
		sk, repo := ingestSkill()
		loader := loaderFor(repo, []*Skill{sk})
		// A workspace run leaves the map nil: the script can run there.
		require.Nil(t, loader.needsSandbox)

		out := loader.load(ctx, map[string]any{"name": sk.Name, "path": "scripts/run.py"})

		assert.NotContains(t, out, "sandbox_note")
	})
}

// TestSkillTool_SandboxNote_Absent pins the two cases where the note must not
// appear: a run with a workspace (nil map) and a body-only skill.
func TestSkillTool_SandboxNote_Absent(t *testing.T) {
	t.Run("workspace run", func(t *testing.T) {
		sk, repo := ingestSkill()
		loader := loaderFor(repo, []*Skill{sk})
		assert.NotContains(t, loader.load(context.Background(), map[string]any{"name": sk.Name}), "sandbox_note")
	})

	t.Run("body-only skill", func(t *testing.T) {
		bodyOnly := &Skill{ID: uuid.New(), Name: "code-review", Description: "Review code.", Content: "# Review"}
		bare := &bundleRepo{all: []*Skill{bodyOnly}, files: map[uuid.UUID][]SkillFile{
			bodyOnly.ID: {{SkillID: bodyOnly.ID, Path: "references/a.md", Content: []byte("# A\n"), Mode: FileModeData}},
		}}
		// The mark is whatever the run's one read says: a skill with no
		// executable file never enters the map, so the result is unchanged.
		need := SkillsNeedingSandbox(context.Background(), &countingFilesRepo{bundleRepo: *bare}, []*Skill{bodyOnly})
		require.Nil(t, need)
		loader := loaderFor(bare, []*Skill{bodyOnly})
		loader.needsSandbox = need
		assert.NotContains(t, loader.load(context.Background(), map[string]any{"name": bodyOnly.Name}), "sandbox_note")
	})
}
