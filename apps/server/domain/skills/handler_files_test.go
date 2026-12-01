package skills

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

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
	c.SetPathValues(echo.PathValues{{Name: "id", Value: sk.ID.String()}})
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
	c.SetPathValues(echo.PathValues{{Name: "projectId", Value: projectID}})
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

// projectFileCtx builds a project-group echo context for skill :id with the
// given extra wildcard value ("" omits the wildcard parameter).
func projectFileCtx(t *testing.T, h *Handler, db bun.IDB, orgID, projectID string, skillID uuid.UUID, method, target string, body []byte, wildcard string) (*echo.Context, *httptest.ResponseRecorder) {
	t.Helper()
	user := &auth.AuthUser{ID: seedOrgMember(t, db, orgID), ProjectID: projectID}
	c, rec := newEchoCtx(t, method, target, body, user)
	if wildcard == "" {
		c.SetPathValues(echo.PathValues{{Name: "projectId", Value: projectID}, {Name: "id", Value: skillID.String()}})
	} else {
		c.SetPathValues(echo.PathValues{{Name: "projectId", Value: projectID}, {Name: "id", Value: skillID.String()}, {Name: "*", Value: wildcard}})
	}
	c.SetRequest(c.Request().WithContext(auth.ContextWithUser(
		auth.ContextWithOrgID(c.Request().Context(), orgID), user)))
	return c, rec
}

func TestHandler_ProjectSkillFiles_List(t *testing.T) {
	h, db, orgID, projectID := newOrgSkillHandler(t)
	ctx := context.Background()

	sk := testSkill("bundle-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, sk))
	_, err := h.repo.ReplaceFiles(ctx, sk.ID, []SkillFile{
		mkFile("references/api.md", "# API\n", FileModeData),
		mkFile("scripts/run.sh", "#!/bin/sh\n", FileModeExec),
	})
	require.NoError(t, err)

	c, rec := projectFileCtx(t, h, db, orgID, projectID, sk.ID,
		http.MethodGet, "/api/projects/"+projectID+"/skills/"+sk.ID.String()+"/files", nil, "")

	require.NoError(t, h.ListProjectSkillFiles(c))
	require.Equal(t, http.StatusOK, rec.Code)

	out := decodeResponse[ListSkillFilesResponse](t, rec)
	require.Len(t, out.Files, 2)
	assert.Equal(t, "references/api.md", out.Files[0].Path)
	assert.Equal(t, "scripts/run.sh", out.Files[1].Path)
	assert.Equal(t, FileModeExec, out.Files[1].Mode)
	assert.NotContains(t, rec.Body.String(), "#!/bin/sh", "the listing must not carry file bytes")
}

func TestHandler_ProjectSkillFiles_Download(t *testing.T) {
	h, db, orgID, projectID := newOrgSkillHandler(t)
	ctx := context.Background()

	sk := testSkill("bundle-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, sk))
	_, err := h.repo.ReplaceFiles(ctx, sk.ID, []SkillFile{
		mkFile("references/api.md", "# API\n", FileModeData),
	})
	require.NoError(t, err)

	c, rec := projectFileCtx(t, h, db, orgID, projectID, sk.ID,
		http.MethodGet, "/api/projects/"+projectID+"/skills/"+sk.ID.String()+"/files/references/api.md", nil, "references/api.md")

	require.NoError(t, h.DownloadProjectSkillFile(c))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "# API\n", rec.Body.String())
	assert.Contains(t, rec.Header().Get(echo.HeaderContentType), "text/plain")
	assert.Equal(t, `attachment; filename="api.md"`, rec.Header().Get(echo.HeaderContentDisposition))
	assert.Equal(t, "nosniff", rec.Header().Get("X-Content-Type-Options"))
}

func TestHandler_ProjectSkillFiles_DownloadBinary(t *testing.T) {
	h, db, orgID, projectID := newOrgSkillHandler(t)
	ctx := context.Background()

	sk := testSkill("bundle-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, sk))
	binary := []byte{0x00, 0x01, 0x02, 0xff, 0xfe}
	_, err := h.repo.ReplaceFiles(ctx, sk.ID, []SkillFile{
		mkFile("assets/blob.bin", string(binary), FileModeData),
	})
	require.NoError(t, err)

	c, rec := projectFileCtx(t, h, db, orgID, projectID, sk.ID,
		http.MethodGet, "/api/projects/"+projectID+"/skills/"+sk.ID.String()+"/files/assets/blob.bin", nil, "assets/blob.bin")

	require.NoError(t, h.DownloadProjectSkillFile(c))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, binary, rec.Body.Bytes(), "the download route is byte-exact, including binary")
	assert.Equal(t, "application/octet-stream", rec.Header().Get(echo.HeaderContentType))
}

func TestHandler_ProjectSkillFiles_PutReplace(t *testing.T) {
	h, db, orgID, projectID := newOrgSkillHandler(t)
	ctx := context.Background()

	sk := testSkill("bundle-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, sk))
	_, err := h.repo.ReplaceFiles(ctx, sk.ID, []SkillFile{
		mkFile("a.sh", "a", FileModeExec),
		mkFile("b.sh", "b", FileModeExec),
	})
	require.NoError(t, err)

	body, err := json.Marshal(PutSkillFilesDTO{Files: []PutSkillFileDTO{
		{Path: "b.sh", ContentBase64: base64.StdEncoding.EncodeToString([]byte("b2")), Mode: FileModeExec},
		{Path: "c.sh", ContentBase64: base64.StdEncoding.EncodeToString([]byte("c")), Mode: FileModeExec},
	}})
	require.NoError(t, err)

	c, rec := projectFileCtx(t, h, db, orgID, projectID, sk.ID,
		http.MethodPut, "/api/projects/"+projectID+"/skills/"+sk.ID.String()+"/files", body, "")

	require.NoError(t, h.PutProjectSkillFiles(c))
	require.Equal(t, http.StatusOK, rec.Code)

	dto := decodeResponse[SkillDTO](t, rec)
	paths := make([]string, len(dto.Files))
	for i, f := range dto.Files {
		paths[i] = f.Path
	}
	assert.Equal(t, []string{"b.sh", "c.sh"}, paths, "a file absent from the new set is deleted")

	stored, err := h.repo.GetFile(ctx, sk.ID, "b.sh")
	require.NoError(t, err)
	assert.Equal(t, "b2", string(stored.Content))
	_, err = h.repo.GetFile(ctx, sk.ID, "a.sh")
	assertStatus(t, err, http.StatusNotFound)
}

func TestHandler_ProjectSkillFiles_PutClearsBundle(t *testing.T) {
	h, db, orgID, projectID := newOrgSkillHandler(t)
	ctx := context.Background()

	sk := testSkill("bundle-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, sk))
	_, err := h.repo.ReplaceFiles(ctx, sk.ID, []SkillFile{mkFile("a.sh", "a", FileModeData)})
	require.NoError(t, err)

	body, err := json.Marshal(PutSkillFilesDTO{Files: []PutSkillFileDTO{}})
	require.NoError(t, err)
	c, rec := projectFileCtx(t, h, db, orgID, projectID, sk.ID,
		http.MethodPut, "/api/projects/"+projectID+"/skills/"+sk.ID.String()+"/files", body, "")

	require.NoError(t, h.PutProjectSkillFiles(c))
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, decodeResponse[SkillDTO](t, rec).Files)

	files, err := h.repo.ListFiles(ctx, sk.ID)
	require.NoError(t, err)
	assert.Empty(t, files)
}

// A body that omits "files" is a client bug, not a request to clear the bundle:
// distinguishing null from [] is the whole point of sending the complete set.
func TestHandler_ProjectSkillFiles_PutNullFilesRejected(t *testing.T) {
	h, db, orgID, projectID := newOrgSkillHandler(t)
	ctx := context.Background()

	sk := testSkill("bundle-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, sk))
	_, err := h.repo.ReplaceFiles(ctx, sk.ID, []SkillFile{mkFile("a.sh", "a", FileModeData)})
	require.NoError(t, err)

	c, _ := projectFileCtx(t, h, db, orgID, projectID, sk.ID,
		http.MethodPut, "/api/projects/"+projectID+"/skills/"+sk.ID.String()+"/files", []byte(`{"files":null}`), "")

	assertStatus(t, h.PutProjectSkillFiles(c), http.StatusUnprocessableEntity)

	files, err := h.repo.ListFiles(ctx, sk.ID)
	require.NoError(t, err)
	assert.Len(t, files, 1, "a rejected request must not touch the stored bundle")
}

// An omitted mode is the data default (0644, 420), not a mode of zero.
func TestHandler_ProjectSkillFiles_PutDefaultsMode(t *testing.T) {
	h, db, orgID, projectID := newOrgSkillHandler(t)
	ctx := context.Background()

	sk := testSkill("bundle-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, sk))

	body, err := json.Marshal(PutSkillFilesDTO{Files: []PutSkillFileDTO{
		{Path: "notes.md", ContentBase64: base64.StdEncoding.EncodeToString([]byte("notes"))},
	}})
	require.NoError(t, err)
	c, rec := projectFileCtx(t, h, db, orgID, projectID, sk.ID,
		http.MethodPut, "/api/projects/"+projectID+"/skills/"+sk.ID.String()+"/files", body, "")

	require.NoError(t, h.PutProjectSkillFiles(c))
	require.Equal(t, http.StatusOK, rec.Code)

	stored, err := h.repo.GetFile(ctx, sk.ID, "notes.md")
	require.NoError(t, err)
	assert.Equal(t, FileModeData, stored.Mode)
	assert.Equal(t, 420, stored.Mode)
}

func TestHandler_ProjectSkillFiles_DownloadRejectsEscapingPath(t *testing.T) {
	h, db, orgID, projectID := newOrgSkillHandler(t)
	ctx := context.Background()

	sk := testSkill("bundle-"+uuid.NewString(), &projectID)
	require.NoError(t, h.repo.Create(ctx, sk))

	c, _ := projectFileCtx(t, h, db, orgID, projectID, sk.ID,
		http.MethodGet, "/api/projects/"+projectID+"/skills/"+sk.ID.String()+"/files/../outside.txt", nil, "../outside.txt")

	err := h.DownloadProjectSkillFile(c)
	assertStatus(t, err, http.StatusUnprocessableEntity)
}
