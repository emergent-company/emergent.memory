package skills

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeExtractedTree materialises a file tree under a fresh directory and returns
// its root, the way an archive extractor leaves one behind.
func writeExtractedTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "extracted")
	require.NoError(t, os.MkdirAll(root, 0o755))
	for name, body := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(body), 0o644))
	}
	return root
}

// candidatePaths returns the plan paths and names of candidates, in order.
func candidatePaths(candidates []importCandidate) (paths, names []string) {
	for _, cand := range candidates {
		paths = append(paths, cand.path)
		names = append(names, cand.name)
	}
	return paths, names
}

// TestCandidatesFromTree_RootSkillDoesNotHideNestedSkills is the regression for an
// extraction root that holds a SKILL.md next to skill directories. The root used to
// be the single candidate — and the only thing rejectMultiSkillTree ever saw — so
// the nested skills vanished from the plan with no warning and a 201 installed one
// row. The root must take part in the same enumeration as any other directory, so
// the tree is refused with the paths it actually holds.
func TestCandidatesFromTree_RootSkillDoesNotHideNestedSkills(t *testing.T) {
	root := writeExtractedTree(t, map[string]string{
		"SKILL.md":      importSkillMD("root-skill", "MIT"),
		"pdf/SKILL.md":  importSkillMD("pdf", "MIT"),
		"xlsx/SKILL.md": importSkillMD("xlsx", "MIT"),
	})

	_, err := (&Handler{}).candidatesFromTree(root)
	appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
	assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
	assert.Contains(t, appErr.Message, "one skill per archive")
	assert.Contains(t, appErr.Message, "(the archive root)",
		"the root candidate is named, not silently preferred")
	assert.Contains(t, appErr.Message, "pdf")
	assert.Contains(t, appErr.Message, "xlsx")
}

// TestCandidatesFromTree_SingleShape covers the trees that resolve to one skill, or
// to none, and must keep behaving exactly as they did.
func TestCandidatesFromTree_SingleShape(t *testing.T) {
	t.Run("the root is the skill", func(t *testing.T) {
		root := writeExtractedTree(t, map[string]string{
			"SKILL.md":      importSkillMD("pdf", "MIT"),
			"references.md": "# ref\n",
		})

		candidates, err := (&Handler{}).candidatesFromTree(root)
		require.NoError(t, err)

		paths, names := candidatePaths(candidates)
		assert.Equal(t, []string{""}, paths)
		assert.Equal(t, []string{"pdf"}, names)
		require.Len(t, candidates[0].files, 1)
		assert.Equal(t, "references.md", candidates[0].files[0].Path)
	})

	t.Run("one skill directory", func(t *testing.T) {
		root := writeExtractedTree(t, map[string]string{
			"pdf/SKILL.md":  importSkillMD("pdf", "MIT"),
			"pdf/guide.txt": "guide\n",
		})

		candidates, err := (&Handler{}).candidatesFromTree(root)
		require.NoError(t, err)

		paths, names := candidatePaths(candidates)
		assert.Equal(t, []string{"pdf"}, paths)
		assert.Equal(t, []string{"pdf"}, names)
	})

	t.Run("two skill directories are refused", func(t *testing.T) {
		root := writeExtractedTree(t, map[string]string{
			"pdf/SKILL.md":  importSkillMD("pdf", "MIT"),
			"xlsx/SKILL.md": importSkillMD("xlsx", "MIT"),
		})

		_, err := (&Handler{}).candidatesFromTree(root)
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceInvalidTree, appErr.Code)
		assert.Contains(t, appErr.Message, "pdf, xlsx")
	})

	t.Run("no skill anywhere", func(t *testing.T) {
		root := writeExtractedTree(t, map[string]string{
			"docs/readme.md": "# nothing here\n",
		})

		_, err := (&Handler{}).candidatesFromTree(root)
		appErr := requireAppError(t, err, http.StatusUnprocessableEntity)
		assert.Equal(t, CodeSourceNoSkill, appErr.Code)
		assert.Contains(t, appErr.Message, "docs")
	})
}
