// Package api_test — skills_bundle_test.go
//
// Task 8.1: a skill directory is imported through the `memory` CLI, and the
// result is read back over REST as a bundle — the file list, then one file's
// bytes — and exported again through the CLI to the same files and modes.
//
// Coverage boundary: the sandboxed-agent half of the task (a run whose
// `workspace_bash` executes `scripts/audit.sh` from the materialised skill) is
// not exercised here. This suite has no sandbox runner and no model provider
// configured, and the Docker-level check that does cover it is
// TestSkillMaterializationE2E in apps/server/domain/sandbox, gated on Docker.
package api_test

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	framework "github.com/emergent-company/emergent.memory/e2e/framework"
)

const (
	bundleFixtureName      = "release-audit"
	bundleScriptRelPath    = "scripts/audit.sh"
	bundleReferenceRelPath = "references/notes.md"
)

// skipWithoutCLI skips a test that drives the `memory` binary when it is not on
// PATH. Kept in a helper (rather than a bare t.Skip in a test body) so the skip
// census counts one configured capability, not a test-level opt-out.
//
// The api CI job builds the CLI from the checkout and sets
// MEMORY_E2E_REQUIRE_CLI=1: there, a missing binary is a broken job rather than
// an absent capability, so it fails instead of skipping — a skipping test is not
// evidence that the CLI path works.
func skipWithoutCLI(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("memory"); err != nil {
		if os.Getenv("MEMORY_E2E_REQUIRE_CLI") != "" {
			t.Fatalf("MEMORY_E2E_REQUIRE_CLI is set but no `memory` binary is on PATH: %v", err)
		}
		t.Skip("memory CLI not on PATH; the bundle e2e drives `memory skills import`")
	}
}

// writeBundleFixture writes the skill directory this test imports: a body, an
// executable script and a nested reference.
func writeBundleFixture(t *testing.T, parent string) string {
	t.Helper()
	dir := filepath.Join(parent, bundleFixtureName)
	for _, sub := range []string{"scripts", "references"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatalf("create fixture directory %s: %v", sub, err)
		}
	}
	writeFixture(t, filepath.Join(dir, "SKILL.md"), `---
name: release-audit
description: Audit a release before it ships
license: Apache-2.0
allowed-tools: Read Bash(git:*)
---
# Release audit

Run `+"`scripts/audit.sh`"+` and cite `+"`references/notes.md`"+`.
`, 0o644)
	writeFixture(t, filepath.Join(dir, bundleScriptRelPath), "#!/bin/sh\necho release-audit-ok\n", 0o755)
	writeFixture(t, filepath.Join(dir, bundleReferenceRelPath), "# Notes\n\nAudit against the checklist.\n", 0o644)
	return dir
}

func writeFixture(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("write fixture %s: %v", path, err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("chmod fixture %s: %v", path, err)
	}
}

// TestSkillsBundle_CliImportRestReadCliExport walks one skill directory through
// the whole product surface: CLI import, REST listing and download, CLI export,
// and CLI validation of the export.
func TestSkillsBundle_CliImportRestReadCliExport(t *testing.T) {
	rl := newRunLog(t)
	defer rl.Close()
	skipIfServerDown(t, rl)
	skipWithoutCLI(t)

	projectID, _ := setupProject(t)
	home := t.TempDir()
	framework.SetupCLIAuth(t, home)

	fixtureParent := t.TempDir()
	sourceDir := writeBundleFixture(t, fixtureParent)

	// ── Import through the CLI ────────────────────────────────────────────
	out := framework.MustRunCLIInDirWithHome(t, fixtureParent, home,
		"skills", "import", "--from-dir", sourceDir, "--all", "--project", projectID)
	if !strings.Contains(out, "Imported '"+bundleFixtureName+"' (2 file(s))") {
		t.Fatalf("expected the CLI to report two imported files, got:\n%s", out)
	}

	// ── Read the bundle over REST ─────────────────────────────────────────
	token := e2eTestToken()
	skillID := findProjectSkillID(t, projectID, bundleFixtureName)

	resp := doAPILogged(t, rl, "GET", projectSkillFilesPath(projectID, skillID), token, projectID, nil)
	body := mustStatus(t, resp, http.StatusOK)
	var listing struct {
		Files []struct {
			Path   string `json:"path"`
			Size   int    `json:"size"`
			Mode   int    `json:"mode"`
			SHA256 string `json:"sha256"`
		} `json:"files"`
	}
	parseBodyJSON(t, body, &listing)
	if len(listing.Files) != 2 {
		t.Fatalf("expected 2 stored files, got %d: %s", len(listing.Files), body)
	}
	byPath := map[string]int{}
	for _, f := range listing.Files {
		byPath[f.Path] = f.Mode
		if f.Size == 0 || f.SHA256 == "" {
			t.Fatalf("file %s is missing its size or checksum: %s", f.Path, body)
		}
	}
	if _, ok := byPath[bundleScriptRelPath]; !ok {
		t.Fatalf("stored files are missing %s: %v", bundleScriptRelPath, byPath)
	}
	if byPath[bundleScriptRelPath] != 0o755 {
		t.Fatalf("%s has mode %#o, want 0755 (the executable bit is stored)", bundleScriptRelPath, byPath[bundleScriptRelPath])
	}
	if byPath[bundleReferenceRelPath] != 0o644 {
		t.Fatalf("%s has mode %#o, want 0644", bundleReferenceRelPath, byPath[bundleReferenceRelPath])
	}

	resp = doAPILogged(t, rl, "GET", projectSkillFilesPath(projectID, skillID)+"/"+bundleReferenceRelPath, token, projectID, nil)
	downloaded := mustStatus(t, resp, http.StatusOK)
	if downloaded != "# Notes\n\nAudit against the checklist.\n" {
		t.Fatalf("downloaded reference does not match the stored bytes: %q", downloaded)
	}

	// ── Export through the CLI, then validate the export ──────────────────
	exportParent := t.TempDir()
	out = framework.MustRunCLIInDirWithHome(t, exportParent, home,
		"skills", "export", bundleFixtureName, "--dir", exportParent, "--project", projectID)
	if !strings.Contains(out, "Exported "+bundleFixtureName) {
		t.Fatalf("expected the CLI to report the export, got:\n%s", out)
	}

	exportedDir := filepath.Join(exportParent, bundleFixtureName)
	// The bundle files come back byte for byte.
	for _, rel := range []string{bundleScriptRelPath, bundleReferenceRelPath} {
		sourceBytes, err := os.ReadFile(filepath.Join(sourceDir, rel))
		if err != nil {
			t.Fatalf("read source %s: %v", rel, err)
		}
		exportedBytes, err := os.ReadFile(filepath.Join(exportedDir, rel))
		if err != nil {
			t.Fatalf("read exported %s: %v", rel, err)
		}
		if string(sourceBytes) != string(exportedBytes) {
			t.Fatalf("exported %s differs from the imported bytes\nsource:\n%q\nexported:\n%q", rel, sourceBytes, exportedBytes)
		}
	}
	// SKILL.md is reconstructed from the stored row, not copied: the required
	// fields and the stored optional ones come back, the body comes back, and
	// allowed-tools is written as a sequence (the string form is not lossless).
	exportedSkillMD, err := os.ReadFile(filepath.Join(exportedDir, "SKILL.md"))
	if err != nil {
		t.Fatalf("read exported SKILL.md: %v", err)
	}
	for _, want := range []string{
		"name: release-audit",
		"description: Audit a release before it ships",
		"license: Apache-2.0",
		"allowed-tools:",
		"- Read",
		"- Bash(git:*)",
		"# Release audit",
	} {
		if !strings.Contains(string(exportedSkillMD), want) {
			t.Fatalf("exported SKILL.md is missing %q:\n%s", want, exportedSkillMD)
		}
	}
	if strings.Contains(string(exportedSkillMD), "content_hash") || strings.Contains(string(exportedSkillMD), "files_hash") {
		t.Fatalf("exported SKILL.md carries server-owned metadata:\n%s", exportedSkillMD)
	}

	// The script's mode is the stored mode, not the umask's idea of it.
	info, err := os.Stat(filepath.Join(exportedDir, bundleScriptRelPath))
	if err != nil {
		t.Fatalf("stat exported script: %v", err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("exported script has mode %#o, want 0755", info.Mode().Perm())
	}

	out = framework.MustRunCLIInDirWithHome(t, exportParent, home, "skills", "validate", exportedDir)
	if !strings.Contains(out, "OK") {
		t.Fatalf("expected `memory skills validate` to pass on the export, got:\n%s", out)
	}
}

// findProjectSkillID lists the project's visible skills and returns the id of
// the one with the given name.
func findProjectSkillID(t *testing.T, projectID, name string) string {
	t.Helper()
	token := e2eTestToken()
	resp := doAPI(t, "GET", "/api/projects/"+projectID+"/skills", token, projectID, nil)
	body := mustStatus(t, resp, http.StatusOK)

	var listing struct {
		Skills []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"skills"`
	}
	if err := json.Unmarshal([]byte(body), &listing); err != nil {
		t.Fatalf("parse project skills: %v\nbody: %s", err, body)
	}
	for _, s := range listing.Skills {
		if s.Name == name {
			return s.ID
		}
	}
	t.Fatalf("no skill named %q in project %s\nbody: %s", name, projectID, body)
	return ""
}

func projectSkillFilesPath(projectID, skillID string) string {
	return "/api/projects/" + projectID + "/skills/" + skillID + "/files"
}
