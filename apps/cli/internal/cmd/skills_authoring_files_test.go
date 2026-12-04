package cmd

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --file is a bundle directory, read with the same walker as `skills import`:
// SKILL.md supplies the body and every sibling is a supporting file.
func TestSkillFilesFromBundleDir(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "my-skill")
	require.NoError(t, os.MkdirAll(filepath.Join(skillDir, "scripts"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: my-skill\ndescription: A test skill\n---\n# Body\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "scripts", "run.sh"),
		[]byte("#!/bin/sh\necho hi\n"), 0o755))

	body, files, err := skillFilesFromBundleDir(skillDir)
	require.NoError(t, err)
	assert.Contains(t, body, "# Body")
	require.Len(t, files, 1)
	assert.Equal(t, "scripts/run.sh", files[0].Path)
	assert.Equal(t, 0o755, files[0].Mode)

	content, err := base64.StdEncoding.DecodeString(files[0].ContentBase64)
	require.NoError(t, err)
	assert.Equal(t, "#!/bin/sh\necho hi\n", string(content))
}

func TestSkillFilesFromBundleDir_BodyOnlyHasNoFiles(t *testing.T) {
	root := t.TempDir()
	skillDir := filepath.Join(root, "plain")
	require.NoError(t, os.MkdirAll(skillDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: plain\ndescription: d\n---\nbody\n"), 0o644))

	_, files, err := skillFilesFromBundleDir(skillDir)
	require.NoError(t, err)
	assert.Empty(t, files)
}

// A directory that is not a valid skill bundle is refused before any request is
// made, so create/update cannot store a bundle the import path would reject.
func TestSkillFilesFromBundleDir_RejectsMissingSkillMD(t *testing.T) {
	dir := t.TempDir()
	_, _, err := skillFilesFromBundleDir(dir)
	require.Error(t, err)
}
