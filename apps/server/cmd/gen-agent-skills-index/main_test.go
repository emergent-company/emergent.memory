package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/agentskills"
)

func writeSkill(t *testing.T, root, name, description, extra string) {
	t.Helper()
	dir := filepath.Join(root, "skills", name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	body := "---\nname: " + name + "\ndescription: " + description + "\n---\n\n# " + name + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644))
	if extra != "" {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.md"), []byte(extra), 0o644))
	}
}

func runGenerator(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestRunWritesAndChecksArtifacts(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "alpha", "Alpha skill.", "")
	writeSkill(t, root, "beta", "Beta skill.", "reference\n")

	args := []string{
		"-root", root,
		"-skills", "skills",
		"-out", "out",
		"-marketplace", ".claude-plugin/marketplace.json",
	}

	code, stdout, stderr := runGenerator(t, args...)
	require.Equal(t, 0, code, "generator failed: %s", stderr)
	assert.Contains(t, stdout, "wrote 2 skills")

	indexJSON, err := os.ReadFile(filepath.Join(root, "out", "index.json"))
	require.NoError(t, err)
	var index agentskills.Index
	require.NoError(t, json.Unmarshal(indexJSON, &index))
	require.Len(t, index.Skills, 2)
	assert.Equal(t, agentskills.ArtifactTypeSkillMD, index.Skills[0].Type)
	assert.Equal(t, agentskills.ArtifactTypeArchive, index.Skills[1].Type)

	assert.FileExists(t, filepath.Join(root, "out", "alpha", "SKILL.md"))
	assert.FileExists(t, filepath.Join(root, "out", "beta.tar.gz"))
	assert.FileExists(t, filepath.Join(root, ".claude-plugin", "marketplace.json"))

	code, stdout, stderr = runGenerator(t, append(args, "-check")...)
	require.Equal(t, 0, code, "freshly generated artifacts must pass -check: %s", stderr)
	assert.Contains(t, stdout, "OK (2 skills)")

	// Editing a skill makes both the served artifact and the digest stale.
	writeSkill(t, root, "alpha", "Alpha skill, edited.", "")
	code, _, stderr = runGenerator(t, append(args, "-check")...)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "out of date")

	// Regenerating clears the drift.
	code, _, stderr = runGenerator(t, args...)
	require.Equal(t, 0, code, "regeneration failed: %s", stderr)
	code, _, _ = runGenerator(t, append(args, "-check")...)
	require.Equal(t, 0, code)

	// A missing marketplace is drift too.
	require.NoError(t, os.Remove(filepath.Join(root, ".claude-plugin", "marketplace.json")))
	code, _, stderr = runGenerator(t, append(args, "-check")...)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "regenerate")
}

func TestRunRemovesStaleArtifacts(t *testing.T) {
	root := t.TempDir()
	writeSkill(t, root, "alpha", "Alpha skill.", "")
	writeSkill(t, root, "beta", "Beta skill.", "")

	args := []string{"-root", root, "-skills", "skills", "-out", "out", "-marketplace", "marketplace.json"}
	code, _, stderr := runGenerator(t, args...)
	require.Equal(t, 0, code, "generator failed: %s", stderr)
	require.FileExists(t, filepath.Join(root, "out", "beta", "SKILL.md"))

	// Deleting a skill must delete its generated directory, not leave it
	// behind as an artifact the index no longer names.
	require.NoError(t, os.RemoveAll(filepath.Join(root, "skills", "beta")))
	code, _, stderr = runGenerator(t, args...)
	require.Equal(t, 0, code, "regeneration failed: %s", stderr)
	assert.NoFileExists(t, filepath.Join(root, "out", "beta", "SKILL.md"))
}

func TestRunFailsOnBrokenCatalog(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "skills", "alpha"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "skills", "alpha", "SKILL.md"), []byte("no frontmatter"), 0o644))

	code, _, stderr := runGenerator(t, "-root", root, "-skills", "skills", "-out", "out", "-marketplace", "marketplace.json")
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "alpha")
}
