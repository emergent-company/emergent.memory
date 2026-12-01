package skills

import (
	"net/http"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle/catalog"
)

type catalogListResponse struct {
	Skills []CatalogEntryDTO `json:"skills"`
	Count  int               `json:"count"`
}

func TestHandler_ListCatalogSkills(t *testing.T) {
	h := &Handler{}
	c, rec := newEchoCtx(t, http.MethodGet, "/api/skill-catalog", nil, nil)

	require.NoError(t, h.ListCatalogSkills(c))
	assert.Equal(t, http.StatusOK, rec.Code)

	body := decodeResponse[catalogListResponse](t, rec)
	assert.Equal(t, len(body.Skills), body.Count)
	require.NotEmpty(t, body.Skills)

	bySource := map[string]int{}
	for _, e := range body.Skills {
		assert.NotEmpty(t, e.Name)
		assert.NotEmpty(t, e.Description)
		bySource[e.Source]++
	}
	assert.Greater(t, bySource[catalog.SourceBuiltin], 0)
	assert.Greater(t, bySource[catalog.SourceCurated], 0, "the curated source must be browsable")
}

func TestHandler_ListCatalogSkillsFiltersSource(t *testing.T) {
	h := &Handler{}
	c, rec := newEchoCtx(t, http.MethodGet, "/api/skill-catalog?source=curated", nil, nil)

	require.NoError(t, h.ListCatalogSkills(c))
	body := decodeResponse[catalogListResponse](t, rec)
	require.NotEmpty(t, body.Skills)
	for _, e := range body.Skills {
		assert.Equal(t, catalog.SourceCurated, e.Source)
		assert.True(t, catalog.PermissiveLicenses[e.License], "%s must carry a permissive licence", e.Name)
	}
}

func TestHandler_ListCatalogSkillsRejectsUnknownSource(t *testing.T) {
	h := &Handler{}
	c, _ := newEchoCtx(t, http.MethodGet, "/api/skill-catalog?source=community", nil, nil)

	err := h.ListCatalogSkills(c)
	assert.ErrorContains(t, err, "unknown source")
}

func TestHandler_GetCatalogSkill(t *testing.T) {
	h := &Handler{}
	c, rec := newEchoCtx(t, http.MethodGet, "/api/skill-catalog/brainstorming", nil, nil)
	c.SetPathValues(echo.PathValues{{Name: "name", Value: "brainstorming"}})

	require.NoError(t, h.GetCatalogSkill(c))
	assert.Equal(t, http.StatusOK, rec.Code)

	body := decodeResponse[CatalogEntryDetailDTO](t, rec)
	assert.Equal(t, "brainstorming", body.Name)
	assert.Equal(t, catalog.SourceCurated, body.Source)
	assert.NotEmpty(t, body.SkillMD)
	assert.NotEmpty(t, body.License)
	assert.NotEmpty(t, body.Files, "brainstorming ships supporting files")
	for _, f := range body.Files {
		assert.NotEmpty(t, f.Path)
		assert.NotZero(t, f.Size)
	}
}

func TestHandler_GetCatalogSkillNotFound(t *testing.T) {
	h := &Handler{}
	c, _ := newEchoCtx(t, http.MethodGet, "/api/skill-catalog/nope", nil, nil)
	c.SetPathValues(echo.PathValues{{Name: "name", Value: "nope"}})

	err := h.GetCatalogSkill(c)
	assert.ErrorContains(t, err, "not in the catalog")
}
