package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/agentskills"
)

func skillFS(t *testing.T, skills map[string]map[string]string) fstest.MapFS {
	t.Helper()
	mfs := fstest.MapFS{}
	for name, files := range skills {
		for p, body := range files {
			mfs[name+"/"+p] = &fstest.MapFile{Data: []byte(body)}
		}
	}
	return mfs
}

func skillMD(name, description string) string {
	return "---\nname: " + name + "\ndescription: " + description + "\n---\n\n# " + name + "\n"
}

func runGenerator(t *testing.T, catalogFS fstest.MapFS, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runWithCatalog(args, &stdout, &stderr, catalogFS)
	return code, stdout.String(), stderr.String()
}

func TestRunWritesAndChecksArtifacts(t *testing.T) {
	root := t.TempDir()
	catalogFS := skillFS(t, map[string]map[string]string{
		"alpha": {"SKILL.md": skillMD("alpha", "Alpha skill.")},
		"beta":  {"SKILL.md": skillMD("beta", "Beta skill."), "notes.md": "reference\n"},
	})

	args := []string{
		"-root", root,
		"-skills-root", "catalog/builtin",
		"-out", "out",
		"-marketplace", ".claude-plugin/marketplace.json",
	}

	code, stdout, stderr := runGenerator(t, catalogFS, args...)
	require.Equal(t, 0, code, "generator failed: %s", stderr)
	assert.Contains(t, stdout, "wrote 2 skills")

	indexJSON, err := os.ReadFile(filepath.Join(root, "out", "index.json"))
	require.NoError(t, err)
	var index agentskills.Index
	require.NoError(t, json.Unmarshal(indexJSON, &index))
	require.Len(t, index.Skills, 2)
	assert.Equal(t, agentskills.ArtifactTypeSkillMD, index.Skills[0].Type)
	assert.Equal(t, agentskills.ArtifactTypeArchive, index.Skills[1].Type)

	// Only the index is committed: the skill bodies are served from the
	// catalog, so the generator must not copy them into the tree.
	assert.NoFileExists(t, filepath.Join(root, "out", "alpha", "SKILL.md"))
	assert.NoFileExists(t, filepath.Join(root, "out", "beta.tar.gz"))
	assert.FileExists(t, filepath.Join(root, ".claude-plugin", "marketplace.json"))

	code, stdout, stderr = runGenerator(t, catalogFS, append(args, "-check")...)
	require.Equal(t, 0, code, "freshly generated artifacts must pass -check: %s", stderr)
	assert.Contains(t, stdout, "OK (2 skills)")

	// Editing a skill makes the digest in the served index stale.
	edited := skillFS(t, map[string]map[string]string{
		"alpha": {"SKILL.md": skillMD("alpha", "Alpha skill, edited.")},
		"beta":  {"SKILL.md": skillMD("beta", "Beta skill."), "notes.md": "reference\n"},
	})
	code, _, stderr = runGenerator(t, edited, append(args, "-check")...)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "out of date")

	// Regenerating clears the drift.
	code, _, stderr = runGenerator(t, edited, args...)
	require.Equal(t, 0, code, "regeneration failed: %s", stderr)
	code, _, _ = runGenerator(t, edited, append(args, "-check")...)
	require.Equal(t, 0, code)

	// A missing marketplace is drift too.
	require.NoError(t, os.Remove(filepath.Join(root, ".claude-plugin", "marketplace.json")))
	code, _, stderr = runGenerator(t, edited, append(args, "-check")...)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "regenerate")
}

func TestRunRemovesStaleArtifacts(t *testing.T) {
	root := t.TempDir()
	catalogFS := skillFS(t, map[string]map[string]string{
		"alpha": {"SKILL.md": skillMD("alpha", "Alpha skill.")},
	})
	args := []string{"-root", root, "-out", "out", "-marketplace", "marketplace.json"}

	// An older build wrote one directory per skill beside the index; a
	// regeneration must remove it rather than leave it in the tree.
	stale := filepath.Join(root, "out", "beta")
	require.NoError(t, os.MkdirAll(stale, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(stale, "SKILL.md"), []byte("old"), 0o644))

	code, _, stderr := runGenerator(t, catalogFS, args...)
	require.Equal(t, 0, code, "generator failed: %s", stderr)
	assert.NoDirExists(t, stale)
	assert.FileExists(t, filepath.Join(root, "out", "index.json"))
}

func TestRunFailsOnBrokenCatalog(t *testing.T) {
	root := t.TempDir()
	// A directory with no SKILL.md is not a skill; the generator must refuse to
	// publish an index that names it.
	catalogFS := skillFS(t, map[string]map[string]string{
		"alpha": {"notes.md": "no frontmatter"},
	})

	code, _, stderr := runGenerator(t, catalogFS, "-root", root, "-out", "out", "-marketplace", "marketplace.json")
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "alpha")
}
