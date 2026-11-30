package blueprints

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/skills"
)

// writeLayoutSkill writes skills/<name>/SKILL.md under dir and returns the
// skill directory.
func writeLayoutSkill(t *testing.T, dir, name string) string {
	t.Helper()
	skillDir := filepath.Join(dir, "skills", name)
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: "+name+"\ndescription: A bundled skill.\n---\n\nUse scripts/x.sh.\n"), 0o644))
	return skillDir
}

func TestLoadBlueprintLayout_SkillCarriesFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	skillDir := writeLayoutSkill(t, dir, "bundled")
	require.NoError(t, os.MkdirAll(filepath.Join(skillDir, "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "scripts", "x.sh"),
		[]byte("#!/bin/sh\necho hi\n"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(skillDir, "references"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "references", "note.md"),
		[]byte("# note\n"), 0o644))

	desc, err := loadBlueprintDir(os.DirFS(dir), ".", "fallback")
	require.NoError(t, err)
	require.Len(t, desc.Skills, 1)

	sm := desc.Skills[0]
	assert.Equal(t, "bundled", sm.Name)
	assert.Equal(t, "A bundled skill.", sm.Description)
	assert.Contains(t, sm.Content, "Use scripts/x.sh.", "body must not carry the frontmatter")
	assert.NotContains(t, sm.Content, "description:")

	byPath := map[string]SkillFileManifest{}
	for _, f := range sm.Files {
		byPath[f.Path] = f
	}
	require.Len(t, byPath, 2, "SKILL.md is the body, not a file")
	assert.Equal(t, skills.FileModeExec, byPath["scripts/x.sh"].Mode)
	assert.Equal(t, skills.FileModeData, byPath["references/note.md"].Mode)
	assert.Equal(t, "#!/bin/sh\necho hi\n", string(byPath["scripts/x.sh"].Content))
}

func TestLoadBlueprintLayout_SkillNameMustMatchDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "skills", "directory-name")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: other-name\ndescription: Mismatched.\n---\nbody\n"), 0o644))

	_, err := loadBlueprintDir(os.DirFS(dir), ".", "fallback")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not match directory")
}

func TestLoadBlueprintLayout_MalformedSkillFailsTheImport(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLayoutSkill(t, dir, "good")
	badDir := filepath.Join(dir, "skills", "bad")
	require.NoError(t, os.MkdirAll(badDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(badDir, "SKILL.md"),
		[]byte("no frontmatter at all\n"), 0o644))

	_, err := loadBlueprintDir(os.DirFS(dir), ".", "fallback")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bad")
}

func TestImportLayoutSkillBundle_StoresAndReplacesFiles(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	dir := t.TempDir()
	name := "bundle-" + uuid.NewString()[:8]
	// A published blueprint version is reused unchanged on re-import, so a
	// genuine update needs a new version — the same rule the product applies to
	// every other blueprint artifact.
	writeProjectVersion(t, dir, "1.0.0")
	skillDir := writeLayoutSkill(t, dir, name)
	require.NoError(t, os.MkdirAll(filepath.Join(skillDir, "scripts"), 0o755))
	scriptPath := filepath.Join(skillDir, "scripts", "x.sh")
	require.NoError(t, os.WriteFile(scriptPath, []byte("#!/bin/sh\necho hi\n"), 0o755))

	_, err := svc.ImportFromLocalDir(ctx, projectID, &LocalImportRequest{Root: dir, Apply: true})
	require.NoError(t, err)

	all, err := svc.skillsRepo.FindAll(ctx, nil, nil)
	require.NoError(t, err)
	sk := findSkillByName(t, all, name)

	files, err := svc.skillsRepo.ListFiles(ctx, sk.ID)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "scripts/x.sh", files[0].Path)
	assert.Equal(t, skills.FileModeExec, files[0].Mode)

	// The directory tree is authoritative: dropping the script and re-applying
	// removes the stored file.
	require.NoError(t, os.Remove(scriptPath))
	writeProjectVersion(t, dir, "1.0.1")
	_, err = svc.ImportFromLocalDir(ctx, projectID, &LocalImportRequest{Root: dir, Apply: true})
	require.NoError(t, err)

	files, err = svc.skillsRepo.ListFiles(ctx, sk.ID)
	require.NoError(t, err)
	assert.Empty(t, files)
}

// writeProjectVersion writes the blueprint-layout metadata file, which also
// keeps a manifest file from being interpreted as a full descriptor.
func writeProjectVersion(t *testing.T, dir, version string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "project.yaml"),
		[]byte("name: bundle-blueprint\nversion: "+version+"\n"), 0o644))
}

func findSkillByName(t *testing.T, all []*skills.Skill, name string) *skills.Skill {
	t.Helper()
	for _, s := range all {
		if s.Name == name {
			return s
		}
	}
	require.FailNow(t, "skill not found", "name %q", name)
	return nil
}
