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

	require.NotNil(t, sm.Files, "a directory import always describes a bundle, even an empty one")
	byPath := map[string]SkillFileManifest{}
	for _, f := range *sm.Files {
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

// A hand-written JSON manifest that says nothing about files leaves the stored
// bundle alone; a directory tree, even an empty one, is authoritative. Passing
// nil through SkillFiles is how the two are distinguished at the store.
func TestSkillFiles_DistinguishesAbsentFromEmpty(t *testing.T) {
	files, replace := SkillFiles(nil)
	assert.Nil(t, files)
	assert.False(t, replace, "an absent files key must not delete a bundle")

	empty := []SkillFileManifest{}
	files, replace = SkillFiles(&empty)
	assert.NotNil(t, files, "authoritative empty must be non-nil so the store can tell it apart from nil")
	assert.Empty(t, files)
	assert.True(t, replace)

	one := []SkillFileManifest{{Path: "a.md", Content: []byte("a")}}
	files, replace = SkillFiles(&one)
	require.True(t, replace)
	require.Len(t, files, 1)
	assert.Equal(t, skills.FileModeData, files[0].Mode, "mode 0 means 0644")
}

// The optional agentskills.io frontmatter fields are parsed and queryable, not
// parsed and dropped.
func TestLoadBlueprintLayout_CarriesOptionalFrontmatter(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "skills", "optional-fields")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(
		"---\n"+
			"name: optional-fields\n"+
			"description: Carries every optional field.\n"+
			"license: Apache-2.0\n"+
			"compatibility: Requires jq and git.\n"+
			"allowed-tools: Bash(git:*) Bash(jq:*) Read\n"+
			"metadata:\n"+
			"  author: someone\n"+
			"  tags:\n"+
			"    - one\n"+
			"    - two\n"+
			"---\n\nbody\n"), 0o644))

	desc, err := loadBlueprintDir(os.DirFS(dir), ".", "fallback")
	require.NoError(t, err)
	require.Len(t, desc.Skills, 1)

	sm := desc.Skills[0]
	assert.Equal(t, "Apache-2.0", sm.License)
	assert.Equal(t, "Requires jq and git.", sm.Compatibility)
	assert.Equal(t, []string{"Bash(git:*)", "Bash(jq:*)", "Read"}, sm.AllowedTools,
		"the space-separated string form is what upstream skills use")
	require.NotNil(t, sm.Metadata)
	assert.Equal(t, "someone", sm.Metadata["author"])
	_, isSlice := sm.Metadata["tags"].([]any)
	assert.True(t, isSlice, "nested/sequence metadata is opaque and must not fail the import")

	md := mergeSkillMetadata(nil, sm)
	require.NotNil(t, md)
	assert.Equal(t, "Apache-2.0", md.License)
	assert.Equal(t, "Requires jq and git.", md.Compatibility)
	assert.Equal(t, []string{"Bash(git:*)", "Bash(jq:*)", "Read"}, md.AllowedTools)
}

// A subdirectory under skills/ that is not a skill (no SKILL.md) is skipped
// with a warning; a directory that has one is still validated strictly.
func TestLoadBlueprintLayout_SkipsDirectoriesThatAreNotSkills(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLayoutSkill(t, dir, "real-skill")
	notASkill := filepath.Join(dir, "skills", "archive")
	require.NoError(t, os.MkdirAll(notASkill, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(notASkill, "README.md"), []byte("notes\n"), 0o644))

	desc, err := loadBlueprintDir(os.DirFS(dir), ".", "fallback")
	require.NoError(t, err)
	require.Len(t, desc.Skills, 1)
	assert.Equal(t, "real-skill", desc.Skills[0].Name)
}

func TestSkillBundle_ListFilesIsMetadataOnly(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()
	_, projectID := seedProject(t, db)

	dir := t.TempDir()
	name := "meta-" + uuid.NewString()[:8]
	writeProjectVersion(t, dir, "1.0.0")
	skillDir := writeLayoutSkill(t, dir, name)
	require.NoError(t, os.MkdirAll(filepath.Join(skillDir, "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "scripts", "x.sh"),
		[]byte("#!/bin/sh\nsecret-body\n"), 0o755))

	_, err := svc.ImportFromLocalDir(ctx, projectID, &LocalImportRequest{Root: dir, Apply: true})
	require.NoError(t, err)

	all, err := svc.skillsRepo.FindAll(ctx, nil, nil)
	require.NoError(t, err)
	sk := findSkillByName(t, all, name)
	require.NotNil(t, sk.Metadata)
	assert.Equal(t, "A bundled skill.", sk.Description)
	assert.NotEmpty(t, sk.Metadata.FilesHash, "the bundle hash is recorded server-side")
	assert.Empty(t, sk.Metadata.License, "an unspecified optional field is not invented")

	// The bundle content survives the round trip and is addressed by path.
	got, err := svc.skillsRepo.GetFile(ctx, sk.ID, "scripts/x.sh")
	require.NoError(t, err)
	assert.Contains(t, string(got.Content), "secret-body")
}

// A symlinked skills/<name> directory is skipped with a warning: following it
// would make the imported bundle depend on where the repository was checked
// out, and the walker refuses symlinks inside a bundle anyway.
func TestLoadBlueprintLayout_SkipsSymlinkedSkillDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLayoutSkill(t, dir, "real-skill")

	external := t.TempDir()
	extSkill := filepath.Join(external, "linked-skill")
	require.NoError(t, os.MkdirAll(extSkill, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(extSkill, "SKILL.md"),
		[]byte("---\nname: linked-skill\ndescription: Linked.\n---\nbody\n"), 0o644))
	require.NoError(t, os.Symlink(extSkill, filepath.Join(dir, "skills", "linked-skill")),
		"the importer's symlink rule cannot be tested without creating one")

	desc, err := loadBlueprintDir(os.DirFS(dir), ".", "fallback")
	require.NoError(t, err, "a symlinked skill directory must not fail the import")
	require.Len(t, desc.Skills, 1)
	assert.Equal(t, "real-skill", desc.Skills[0].Name)
}

// Applying a JSON manifest that says nothing about files leaves an existing
// bundle untouched, while a directory manifest that describes an empty tree
// clears it. This is the contract the pointer field exists for.
func TestApplySkills_BundleReplacementIsExplicit(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()

	name := "apply-" + uuid.NewString()[:8]
	manifest := func() SkillManifest {
		return SkillManifest{Name: name, Description: "A skill.", Content: "body"}
	}

	_, err := svc.applySkills(ctx, []SkillManifest{manifest()}, nil)
	require.NoError(t, err)
	all, err := svc.skillsRepo.FindAll(ctx, nil, nil)
	require.NoError(t, err)
	sk := findSkillByName(t, all, name)
	_, err = svc.skillsRepo.ReplaceFiles(ctx, sk.ID, []skills.SkillFile{
		{Path: "keep.md", Content: []byte("k"), Mode: skills.FileModeData},
	})
	require.NoError(t, err)

	// A manifest with no `files` key: the bundle is not described, so it stays.
	_, err = svc.applySkills(ctx, []SkillManifest{manifest()}, nil)
	require.NoError(t, err)
	files, err := svc.skillsRepo.ListFiles(ctx, sk.ID)
	require.NoError(t, err)
	assert.Len(t, files, 1, "an absent files key must not delete the bundle")

	// An empty, non-nil tree is authoritative: the file is removed.
	empty := []SkillFileManifest{}
	sm := manifest()
	sm.Files = &empty
	_, err = svc.applySkills(ctx, []SkillManifest{sm}, nil)
	require.NoError(t, err)
	files, err = svc.skillsRepo.ListFiles(ctx, sk.ID)
	require.NoError(t, err)
	assert.Empty(t, files)
}

// Re-applying a blueprint must not erase provenance the manifest did not set.
// The update path used to replace the whole metadata record with the manifest's
// view of it, so a license-only manifest wiped the marketplace install
// provenance (source, source_url) and any lifecycle state the curator holds.
func TestApplySkills_MetadataMergesOntoStoredProvenance(t *testing.T) {
	db := connectTestDB(t)
	svc, _, _ := newMigrationService(t, db)
	ctx := context.Background()

	name := "merge-" + uuid.NewString()[:8]
	prov := &SkillProvenance{Source: "marketplace", SourceURL: "https://example.test/listing"}
	first := SkillManifest{Name: name, Description: "A skill.", Content: "body", License: "Apache-2.0"}
	_, err := svc.applySkills(ctx, []SkillManifest{first}, prov)
	require.NoError(t, err)

	all, err := svc.skillsRepo.FindAll(ctx, nil, nil)
	require.NoError(t, err)
	sk := findSkillByName(t, all, name)
	require.NotNil(t, sk.Metadata)
	require.Equal(t, "marketplace", sk.Metadata.Source)
	require.Equal(t, "Apache-2.0", sk.Metadata.License)

	// Second apply names neither provenance nor license: both survive.
	second := SkillManifest{Name: name, Description: "A skill, revised.", Content: "body2"}
	_, err = svc.applySkills(ctx, []SkillManifest{second}, nil)
	require.NoError(t, err)
	all, err = svc.skillsRepo.FindAll(ctx, nil, nil)
	require.NoError(t, err)
	sk = findSkillByName(t, all, name)
	require.NotNil(t, sk.Metadata)
	assert.Equal(t, "marketplace", sk.Metadata.Source, "re-apply must not clear install provenance")
	assert.Equal(t, "https://example.test/listing", sk.Metadata.SourceURL)
	assert.Equal(t, "Apache-2.0", sk.Metadata.License, "an absent optional field is unchanged")

	// A field the manifest does provide still wins.
	third := second
	third.License = "MIT"
	_, err = svc.applySkills(ctx, []SkillManifest{third}, nil)
	require.NoError(t, err)
	all, err = svc.skillsRepo.FindAll(ctx, nil, nil)
	require.NoError(t, err)
	sk = findSkillByName(t, all, name)
	require.NotNil(t, sk.Metadata)
	assert.Equal(t, "MIT", sk.Metadata.License)
	assert.Equal(t, "marketplace", sk.Metadata.Source)
}
