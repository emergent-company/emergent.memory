package skills

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// A single-skill read carries the bundle's file metadata — paths, sizes, modes
// and hashes — and never its bytes. The bytes live behind the per-file read
// surface so a list response does not ship every bundle.
func TestHandler_GetSkill_CarriesFileMetadataOnly(t *testing.T) {
	h, db, orgID, projectID := newOrgSkillHandler(t)
	ctx := context.Background()

	sk := testSkill("bundle-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, sk))
	_, err := h.repo.ReplaceFiles(ctx, sk.ID, []SkillFile{
		mkFile("scripts/run.sh", "#!/bin/sh\necho secret-bytes\n", FileModeExec),
		mkFile("references/api.md", "# API\n", FileModeData),
	})
	require.NoError(t, err)

	user := &auth.AuthUser{ID: seedOrgMember(t, db, orgID), ProjectID: projectID}
	c, rec := newEchoCtx(t, http.MethodGet, "/api/skills/"+sk.ID.String(), nil, user)
	c.SetParamNames("id")
	c.SetParamValues(sk.ID.String())
	c.SetRequest(c.Request().WithContext(auth.ContextWithUser(
		auth.ContextWithOrgID(c.Request().Context(), orgID), user)))

	require.NoError(t, h.GetSkill(c))
	require.Equal(t, http.StatusOK, rec.Code)

	dto := decodeResponse[SkillDTO](t, rec)
	require.Len(t, dto.Files, 2)
	byPath := map[string]SkillFileMeta{}
	for _, f := range dto.Files {
		byPath[f.Path] = f
	}
	exec := byPath["scripts/run.sh"]
	assert.Equal(t, FileModeExec, exec.Mode)
	assert.NotEmpty(t, exec.SHA256)
	assert.Positive(t, exec.Size)
	assert.NotContains(t, rec.Body.String(), "secret-bytes", "file bytes must never be in the response")
}

// A list page attaches every skill's file metadata in one query — the DTO must
// carry `files` for a bundled skill and omit the key for a body-only one.
func TestHandler_ListProjectSkills_CarriesFileMetadata(t *testing.T) {
	h, db, orgID, projectID := newOrgSkillHandler(t)
	ctx := context.Background()

	bundled := testSkill("bundled-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, bundled))
	_, err := h.repo.ReplaceFiles(ctx, bundled.ID, []SkillFile{mkFile("scripts/x.sh", "x", FileModeExec)})
	require.NoError(t, err)
	plain := testSkill("plain-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, plain))

	user := &auth.AuthUser{ID: seedOrgMember(t, db, orgID), ProjectID: projectID}
	c, rec := newEchoCtx(t, http.MethodGet, "/api/projects/"+projectID+"/skills", nil, user)
	c.SetParamNames("projectId")
	c.SetParamValues(projectID)
	c.SetRequest(c.Request().WithContext(auth.ContextWithUser(
		auth.ContextWithOrgID(c.Request().Context(), orgID), user)))

	require.NoError(t, h.ListProjectSkills(c))
	require.Equal(t, http.StatusOK, rec.Code)

	byID := map[uuid.UUID]*SkillDTO{}
	for _, dto := range decodeResponse[ListSkillsResponse](t, rec).Data {
		byID[uuid.MustParse(dto.ID)] = dto
	}
	require.Len(t, byID[bundled.ID].Files, 1)
	assert.Equal(t, "scripts/x.sh", byID[bundled.ID].Files[0].Path)
	assert.Empty(t, byID[plain.ID].Files)

	// A struct decode cannot tell an absent `files` key from an empty array, and
	// the difference is the contract: a body-only skill omits it entirely, so a
	// client can tell "no bundle" from "bundle not returned here".
	var raw struct {
		Skills []map[string]any `json:"skills"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &raw))
	seen := 0
	for _, s := range raw.Skills {
		id, _ := s["id"].(string)
		_, hasFiles := s["files"]
		switch uuid.MustParse(id) {
		case bundled.ID:
			assert.True(t, hasFiles, "a bundled skill serialises the files key")
			seen++
		case plain.ID:
			assert.False(t, hasFiles, "a body-only skill omits the files key entirely")
			seen++
		}
	}
	assert.Equal(t, 2, seen, "both seeded skills must be in the response")
}
