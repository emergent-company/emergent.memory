package mcp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/skills"
)

// The MCP files argument is the REST authoring shape carried as decoded JSON:
// absent means "no bundle described", an array means "this is the bundle".
func TestSkillFileEntriesArg_PreservesAbsence(t *testing.T) {
	files, err := skillFileEntriesArg(nil)
	require.NoError(t, err)
	assert.Nil(t, files)
}

func TestSkillFileEntriesArg_DecodesTextAndMode(t *testing.T) {
	files, err := skillFileEntriesArg([]any{
		map[string]any{
			"path":    "scripts/run.sh",
			"content": "#!/bin/sh\necho hi\n",
			"mode":    float64(493),
		},
		map[string]any{
			"path":           "blob.bin",
			"content_base64": "AAH//g==",
		},
	})
	require.NoError(t, err)
	require.Len(t, files, 2)
	assert.Equal(t, "scripts/run.sh", files[0].Path)
	assert.Equal(t, "#!/bin/sh\necho hi\n", files[0].Content)
	assert.Equal(t, 493, files[0].Mode)
	assert.Equal(t, "blob.bin", files[1].Path)
	assert.Equal(t, "AAH//g==", files[1].ContentBase64)

	// The REST converter accepts the decoded entries unchanged, so MCP and REST
	// share one set of bundle rules rather than two.
	stored, err := skills.FilesFromDTO(files)
	require.NoError(t, err)
	require.Len(t, stored, 2)
	assert.Equal(t, skills.FileModeExec, stored[0].Mode)
	assert.Equal(t, []byte{0x00, 0x01, 0xff, 0xfe}, stored[1].Content)
}

func TestSkillFileEntriesArg_RejectsNonArray(t *testing.T) {
	_, err := skillFileEntriesArg(map[string]any{"path": "x"})
	require.Error(t, err)
}

func TestSkillFileEntriesArg_RejectsNonObjectEntry(t *testing.T) {
	_, err := skillFileEntriesArg([]any{"not-an-object"})
	require.Error(t, err)
}

// skill-file-put is a write-scope tool and skill-create/update advertise the
// files argument, so an agent can author a runnable bundle in one call.
func TestSkillToolDefinitions_AdvertiseBundleAuthoring(t *testing.T) {
	defs := skillsToolDefinitions()
	byName := map[string]ToolDefinition{}
	for _, d := range defs {
		byName[d.Name] = d
	}

	_, ok := byName["skill-file-put"]
	assert.True(t, ok, "skill-file-put must be a tool")
	assert.Equal(t, "skills:write", byName["skill-file-put"].RequiredScope)

	for _, name := range []string{"skill-create", "skill-update"} {
		d, ok := byName[name]
		require.True(t, ok, name)
		_, hasFiles := d.InputSchema.Properties["files"]
		assert.True(t, hasFiles, "%s must advertise files", name)
	}
}
