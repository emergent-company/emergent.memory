package skills

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An absent files field and an empty one mean different things: absent leaves
// the bundle alone, [] replaces it with nothing. FilesFromDTO must preserve that
// distinction through the nil slice.
func TestFilesFromDTO_NilMeansNoBundle(t *testing.T) {
	files, err := FilesFromDTO(nil)
	require.NoError(t, err)
	assert.Nil(t, files, "an absent files field must not describe a bundle")
}

func TestFilesFromDTO_TextContentDefaultsToDataMode(t *testing.T) {
	files, err := FilesFromDTO([]PutSkillFileDTO{
		{Path: "references/api.md", Content: "# API\n"},
	})
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "references/api.md", files[0].Path)
	assert.Equal(t, "# API\n", string(files[0].Content))
	assert.Equal(t, FileModeData, files[0].Mode)
}

func TestFilesFromDTO_Base64CarriesBinaryAndKeepsMode(t *testing.T) {
	raw := []byte{0x00, 0x01, 0xff, 0xfe}
	files, err := FilesFromDTO([]PutSkillFileDTO{
		{Path: "scripts/run.sh", ContentBase64: base64.StdEncoding.EncodeToString(raw), Mode: FileModeExec},
	})
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, raw, files[0].Content)
	assert.Equal(t, FileModeExec, files[0].Mode)
}

func TestFilesFromDTO_RejectsBothContentForms(t *testing.T) {
	_, err := FilesFromDTO([]PutSkillFileDTO{
		{Path: "notes.md", Content: "text", ContentBase64: base64.StdEncoding.EncodeToString([]byte("bytes"))},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not both")
}

func TestFilesFromDTO_RejectsInvalidBase64(t *testing.T) {
	_, err := FilesFromDTO([]PutSkillFileDTO{
		{Path: "blob.bin", ContentBase64: "not-base64!"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid base64")
}

// A create or update that omits files must not be read as "clear the bundle";
// an explicit empty array must. The DTO decode is where that contract lives.
func TestAuthoringDTOs_FilesPresenceRoundTrip(t *testing.T) {
	var absent UpdateSkillDTO
	require.NoError(t, json.Unmarshal([]byte(`{"content":"body"}`), &absent))
	assert.Nil(t, absent.Files)

	var present UpdateSkillDTO
	require.NoError(t, json.Unmarshal([]byte(`{"files":[]}`), &present))
	assert.NotNil(t, present.Files)
	files, err := FilesFromDTO(present.Files)
	require.NoError(t, err)
	assert.NotNil(t, files, "an empty array is an explicit empty bundle")

	var created CreateSkillDTO
	require.NoError(t, json.Unmarshal([]byte(`{"name":"x","files":[{"path":"a.md","content":"hi"}]}`), &created))
	require.Len(t, created.Files, 1)
	assert.Equal(t, "hi", created.Files[0].Content)
}

// A create whose files cannot be decoded must fail before any repository call;
// the handler relies on this conversion for that.
func TestCreateSkillDTO_FilesDecodeStopsBadCreate(t *testing.T) {
	dto := CreateSkillDTO{
		Name:    "bad-bundle",
		Content: "body",
		Files:   []PutSkillFileDTO{{Path: "x.md", ContentBase64: "%%%"}},
	}
	_, err := FilesFromDTO(dto.Files)
	require.Error(t, err)
}
