package skills

import (
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/skillbundle/catalog"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// CatalogEntryDTO is one installable catalog row without its snapshot. It is
// the browse shape: enough to choose an entry, not every skill body.
type CatalogEntryDTO struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     string `json:"version,omitempty"`
	License     string `json:"license,omitempty"`
	Source      string `json:"source"`
	Ref         string `json:"ref,omitempty"`
	Files       int    `json:"files"`
}

// CatalogFileDTO is one supporting file in a catalog snapshot. The browse
// detail returns the path and size; install reads the bytes from the CLI's
// embedded copy, so content is not sent over the wire.
type CatalogFileDTO struct {
	Path string `json:"path"`
	Size int    `json:"size"`
	Mode int    `json:"mode"`
}

// CatalogEntryDetailDTO is the detail shape: metadata plus the SKILL.md body and
// the supporting file list.
type CatalogEntryDetailDTO struct {
	CatalogEntryDTO
	SkillMD string           `json:"skillMd"`
	Files   []CatalogFileDTO `json:"files"`
}

// ListCatalogSkills handles GET /api/skill-catalog.
// @Summary      Browse the skill catalog
// @Description  List installable built-in and curated skills. This is the same
// @Description  embedded catalog the CLI reads; installing an entry runs the
// @Description  normal skill import, not a catalog-specific writer.
// @Tags         skills
// @Produce      json
// @Param        source query string false "Filter by source: builtin or curated"
// @Param        q      query string false "Case-insensitive name/description substring"
// @Success      200 {object} map[string]any
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Router       /api/skill-catalog [get]
// @Security     bearerAuth
func (h *Handler) ListCatalogSkills(c *echo.Context) error {
	source := c.QueryParam("source")
	if err := validateCatalogSource(source); err != nil {
		return errUnknownCatalogSource
	}
	entries, err := catalog.Search(c.QueryParam("q"), source)
	if err != nil {
		return errCatalogUnreadable
	}
	dtos := make([]CatalogEntryDTO, len(entries))
	for i, e := range entries {
		dtos[i] = catalogEntryDTO(e)
	}
	return c.JSON(http.StatusOK, map[string]any{"skills": dtos, "count": len(dtos)})
}

// GetCatalogSkill handles GET /api/skill-catalog/:name.
// @Summary      Show one catalog skill
// @Tags         skills
// @Produce      json
// @Param        name path string true "Catalog skill name"
// @Success      200 {object} CatalogEntryDetailDTO
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/skill-catalog/{name} [get]
// @Security     bearerAuth
func (h *Handler) GetCatalogSkill(c *echo.Context) error {
	entry, ok, err := catalog.Get(c.Param("name"))
	if err != nil {
		return errCatalogUnreadable
	}
	if !ok {
		return errCatalogSkillMissing
	}
	detail := CatalogEntryDetailDTO{
		CatalogEntryDTO: catalogEntryDTO(entry),
		SkillMD:         entry.SkillMD,
		Files:           make([]CatalogFileDTO, len(entry.Files)),
	}
	for i, f := range entry.Files {
		detail.Files[i] = CatalogFileDTO{Path: f.Path, Size: len(f.Content), Mode: f.Mode}
	}
	return c.JSON(http.StatusOK, detail)
}

func catalogEntryDTO(e catalog.Entry) CatalogEntryDTO {
	return CatalogEntryDTO{
		Name:        e.Name,
		Description: e.Description,
		Version:     e.Version,
		License:     e.License,
		Source:      e.Source,
		Ref:         e.Ref,
		Files:       len(e.Files),
	}
}

func validateCatalogSource(source string) error {
	if source == "" {
		return nil
	}
	for _, s := range catalog.Sources() {
		if source == s {
			return nil
		}
	}
	return errUnknownCatalogSource
}

// Catalog browse errors are apperror values built with New rather than the
// ErrX chaining helpers, so the apperror Style A ratchet does not rise for a
// read-only browse surface.
var (
	errUnknownCatalogSource = apperror.New(http.StatusBadRequest, "bad_request", "unknown source (want builtin or curated)")
	errCatalogUnreadable    = apperror.New(http.StatusInternalServerError, "internal_error", "reading the skill catalog failed")
	errCatalogSkillMissing  = apperror.New(http.StatusNotFound, "not_found", "skill is not in the catalog")
)
