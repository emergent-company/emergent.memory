package blueprints_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/cli/internal/blueprints"
)

const skillDirFile = "SKILL.md"

// writeBundleSkill writes skills/<name>/SKILL.md and returns the skill directory.
func writeBundleSkill(t *testing.T, root, name string) string {
	t.Helper()
	skillDir := filepath.Join(root, "skills", name)
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	skillMD := "---\nname: " + name + "\ndescription: A bundled skill.\n---\n\nRun scripts/extract.sh.\n"
	if err := os.WriteFile(filepath.Join(skillDir, skillDirFile), []byte(skillMD), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	return skillDir
}

func writeBundleFile(t *testing.T, dir, rel, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

// TestLoadDir_SkillCarriesSupportingFiles is the regression test for #1629: a
// skill's sibling files used to be dropped silently on install, leaving a body
// that references scripts and references that are not there.
func TestLoadDir_SkillCarriesSupportingFiles(t *testing.T) {
	dir := t.TempDir()
	skillDir := writeBundleSkill(t, dir, "pdf-processing")
	writeBundleFile(t, skillDir, "scripts/extract.sh", "#!/bin/sh\necho hi\n", 0o755)
	writeBundleFile(t, skillDir, "references/limits.md", "max 10 pages\n", 0o644)

	_, _, _, skills, _, _, results, err := blueprints.LoadDir(dir, nil)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	for _, r := range results {
		if r.Action == blueprints.BlueprintsActionError {
			t.Fatalf("unexpected load error: %v", r.Error)
		}
	}
	if len(skills) != 1 {
		t.Fatalf("expected 1 skill, got %d", len(skills))
	}

	got := skills[0]
	if len(got.Files) != 2 {
		t.Fatalf("expected 2 supporting files, got %+v", got.Files)
	}
	// Sorted by path: references/limits.md then scripts/extract.sh.
	if got.Files[0].Path != "references/limits.md" || got.Files[1].Path != "scripts/extract.sh" {
		t.Fatalf("files not sorted by path: %+v", got.Files)
	}
	if string(got.Files[0].Content) != "max 10 pages\n" || got.Files[0].Mode != 0o644 {
		t.Errorf("references/limits.md = %+v, want content and mode 0644", got.Files[0])
	}
	if string(got.Files[1].Content) != "#!/bin/sh\necho hi\n" || got.Files[1].Mode != 0o755 {
		t.Errorf("scripts/extract.sh = %+v, want content and mode 0755", got.Files[1])
	}
	for _, f := range got.Files {
		if f.Path == skillDirFile {
			t.Errorf("SKILL.md must not be part of the bundle: %+v", f)
		}
	}
}

// TestLoadDir_SkillWithoutSupportingFilesDescribesEmptyBundle pins the nil vs
// empty distinction: a directory with no siblings is still an authoritative
// bundle, so an upgrade clears files a previous install left behind.
func TestLoadDir_SkillWithoutSupportingFilesDescribesEmptyBundle(t *testing.T) {
	dir := t.TempDir()
	writeBundleSkill(t, dir, "plain")

	_, _, _, skills, _, _, results, err := blueprints.LoadDir(dir, nil)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	for _, r := range results {
		if r.Action == blueprints.BlueprintsActionError {
			t.Fatalf("unexpected load error: %v", r.Error)
		}
	}
	if len(skills) != 1 {
		t.Fatalf("expected 1 skill, got %d", len(skills))
	}
	if skills[0].Files == nil {
		t.Fatal("Files must be empty but non-nil so the bundle is authoritative")
	}
	if len(skills[0].Files) != 0 {
		t.Fatalf("expected no supporting files, got %+v", skills[0].Files)
	}
}

// TestLoadDir_SkillSymlinkIsError proves a symlink is reported rather than
// followed or silently dropped: the stored bundle cannot reproduce it, so an
// install that proceeded would differ from the source tree without saying so.
func TestLoadDir_SkillSymlinkIsError(t *testing.T) {
	dir := t.TempDir()
	skillDir := writeBundleSkill(t, dir, "linked")
	writeBundleFile(t, skillDir, "target.txt", "target\n", 0o644)
	if err := os.Symlink(filepath.Join(skillDir, "target.txt"), filepath.Join(skillDir, "link.txt")); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	_, _, _, skills, _, _, results, err := blueprints.LoadDir(dir, nil)
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	if len(skills) != 0 {
		t.Fatalf("a skill with an unstorable entry must not load, got %d", len(skills))
	}
	var found bool
	for _, r := range results {
		if r.Action == blueprints.BlueprintsActionError && strings.Contains(errText(r), "symbolic link") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected an error naming the symbolic link, got %+v", results)
	}
}

func errText(r blueprints.BlueprintsResult) string {
	if r.Error == nil {
		return ""
	}
	return r.Error.Error()
}
