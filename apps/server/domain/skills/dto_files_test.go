package skills

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A skill DTO carries file metadata and never file bytes: the bytes stay behind
// the per-file endpoint so a list response does not ship every bundle.
func TestSkillDTO_FilesAreMetadataOnly(t *testing.T) {
	dto := (&Skill{
		Name:        "bundled",
		Description: "A skill with files.",
		Content:     "# body",
	}).ToDTO().WithFiles([]SkillFileMeta{
		{Path: "scripts/x.sh", Size: 18, Mode: FileModeExec, SHA256: strings.Repeat("a", 64)},
	})

	raw, err := json.Marshal(dto)
	require.NoError(t, err)

	var decoded struct {
		Files []map[string]any `json:"files"`
	}
	require.NoError(t, json.Unmarshal(raw, &decoded))
	require.Len(t, decoded.Files, 1)
	assert.Equal(t, "scripts/x.sh", decoded.Files[0]["path"])
	assert.EqualValues(t, FileModeExec, decoded.Files[0]["mode"])
	assert.Contains(t, decoded.Files[0], "size")
	assert.Contains(t, decoded.Files[0], "sha256")
	assert.NotContains(t, decoded.Files[0], "content", "file bytes must never be part of the DTO")
	assert.NotContains(t, string(raw), "#!/bin/sh")
}

func TestSkillDTO_NoFilesOmitted(t *testing.T) {
	raw, err := json.Marshal((&Skill{Name: "plain", Description: "d", Content: "c"}).ToDTO())
	require.NoError(t, err)
	assert.NotContains(t, string(raw), `"files"`)
}

func TestSkillFile_Executable(t *testing.T) {
	assert.True(t, (&SkillFile{Mode: FileModeExec}).Executable())
	assert.False(t, (&SkillFile{Mode: FileModeData}).Executable())
}
