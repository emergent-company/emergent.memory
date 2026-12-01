package skills

import (
	"encoding/base64"
	"net/http"
	"path"
	"strconv"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// --- Global skill file endpoints ---

// ListGlobalSkillFiles handles GET /api/skills/:id/files.
// @Summary      List a skill's files
// @Description  List the metadata of a skill bundle's stored files. Bytes are not included; use the download route for one file.
// @Tags         skills
// @Produce      json
// @Param        id path string true "Skill ID (UUID)"
// @Success      200 {object} ListSkillFilesResponse
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/skills/{id}/files [get]
// @Security     bearerAuth
func (h *Handler) ListGlobalSkillFiles(c *echo.Context) error {
	skill, err := h.authorizedSkill(c)
	if err != nil {
		return err
	}
	return h.listSkillFiles(c, skill)
}

// DownloadGlobalSkillFile handles GET /api/skills/:id/files/*path.
// @Summary      Download one skill file
// @Description  Return one stored file raw, with its content type sniffed and a Content-Disposition attachment header.
// @Tags         skills
// @Produce      application/octet-stream
// @Param        id   path string true "Skill ID (UUID)"
// @Param        path path string true "File path relative to the skill directory"
// @Success      200 {file} binary
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/skills/{id}/files/{path} [get]
// @Security     bearerAuth
func (h *Handler) DownloadGlobalSkillFile(c *echo.Context) error {
	skill, err := h.authorizedSkill(c)
	if err != nil {
		return err
	}
	return h.downloadSkillFile(c, skill)
}

// PutGlobalSkillFiles handles PUT /api/skills/:id/files.
// @Summary      Replace a skill's files
// @Description  Replace a global skill's whole bundle. Superadmin_full only.
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        id   path string true "Skill ID (UUID)"
// @Param        body body PutSkillFilesDTO true "Complete new file set"
// @Success      200 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      403 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/skills/{id}/files [put]
// @Security     bearerAuth
func (h *Handler) PutGlobalSkillFiles(c *echo.Context) error {
	if err := h.requireSuperadminFull(c); err != nil {
		return err
	}
	skill, err := h.skillByID(c)
	if err != nil {
		return err
	}
	return h.putSkillFiles(c, skill)
}

// --- Org-scoped skill file endpoints ---

// ListOrgSkillFiles handles GET /api/orgs/:orgId/skills/:id/files.
// @Summary      List an org skill's files
// @Description  List the metadata of an org-scoped skill's stored files.
// @Tags         skills
// @Produce      json
// @Param        orgId path string true "Organization ID (UUID)"
// @Param        id    path string true "Skill ID (UUID)"
// @Success      200 {object} ListSkillFilesResponse
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/orgs/{orgId}/skills/{id}/files [get]
// @Security     bearerAuth
func (h *Handler) ListOrgSkillFiles(c *echo.Context) error {
	skill, err := h.requireOrgSkillOfPath(c)
	if err != nil {
		return err
	}
	return h.listSkillFiles(c, skill)
}

// DownloadOrgSkillFile handles GET /api/orgs/:orgId/skills/:id/files/*path.
// @Summary      Download one org skill file
// @Description  Return one stored file of an org-scoped skill raw.
// @Tags         skills
// @Produce      application/octet-stream
// @Param        orgId path string true "Organization ID (UUID)"
// @Param        id    path string true "Skill ID (UUID)"
// @Param        path  path string true "File path relative to the skill directory"
// @Success      200 {file} binary
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/orgs/{orgId}/skills/{id}/files/{path} [get]
// @Security     bearerAuth
func (h *Handler) DownloadOrgSkillFile(c *echo.Context) error {
	skill, err := h.requireOrgSkillOfPath(c)
	if err != nil {
		return err
	}
	return h.downloadSkillFile(c, skill)
}

// PutOrgSkillFiles handles PUT /api/orgs/:orgId/skills/:id/files.
// @Summary      Replace an org skill's files
// @Description  Replace an org-scoped skill's whole bundle.
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        orgId path string true "Organization ID (UUID)"
// @Param        id    path string true "Skill ID (UUID)"
// @Param        body  body PutSkillFilesDTO true "Complete new file set"
// @Success      200 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/orgs/{orgId}/skills/{id}/files [put]
// @Security     bearerAuth
func (h *Handler) PutOrgSkillFiles(c *echo.Context) error {
	skill, err := h.requireOrgSkillOfPath(c)
	if err != nil {
		return err
	}
	return h.putSkillFiles(c, skill)
}

// --- Project-scoped skill file endpoints ---

// ListProjectSkillFiles handles GET /api/projects/:projectId/skills/:id/files.
// @Summary      List a project skill's files
// @Description  List the metadata of a project-scoped skill's stored files.
// @Tags         skills
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        id        path string true "Skill ID (UUID)"
// @Success      200 {object} ListSkillFilesResponse
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/projects/{projectId}/skills/{id}/files [get]
// @Security     bearerAuth
func (h *Handler) ListProjectSkillFiles(c *echo.Context) error {
	skill, err := h.requireProjectSkillOfPath(c)
	if err != nil {
		return err
	}
	return h.listSkillFiles(c, skill)
}

// DownloadProjectSkillFile handles GET /api/projects/:projectId/skills/:id/files/*path.
// @Summary      Download one project skill file
// @Description  Return one stored file of a project-scoped skill raw.
// @Tags         skills
// @Produce      application/octet-stream
// @Param        projectId path string true "Project ID (UUID)"
// @Param        id        path string true "Skill ID (UUID)"
// @Param        path      path string true "File path relative to the skill directory"
// @Success      200 {file} binary
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/projects/{projectId}/skills/{id}/files/{path} [get]
// @Security     bearerAuth
func (h *Handler) DownloadProjectSkillFile(c *echo.Context) error {
	skill, err := h.requireProjectSkillOfPath(c)
	if err != nil {
		return err
	}
	return h.downloadSkillFile(c, skill)
}

// PutProjectSkillFiles handles PUT /api/projects/:projectId/skills/:id/files.
// @Summary      Replace a project skill's files
// @Description  Replace a project-scoped skill's whole bundle.
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        id        path string true "Skill ID (UUID)"
// @Param        body      body PutSkillFilesDTO true "Complete new file set"
// @Success      200 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/projects/{projectId}/skills/{id}/files [put]
// @Security     bearerAuth
func (h *Handler) PutProjectSkillFiles(c *echo.Context) error {
	skill, err := h.requireProjectSkillOfPath(c)
	if err != nil {
		return err
	}
	return h.putSkillFiles(c, skill)
}

// --- Shared file logic ---

// authorizedSkill resolves :id and enforces tier-based read authority. It is the
// global-group counterpart of requireOrgSkillOfPath / requireProjectSkillOfPath.
func (h *Handler) authorizedSkill(c *echo.Context) (*Skill, error) {
	skill, err := h.skillByID(c)
	if err != nil {
		return nil, err
	}
	if err := h.repo.AuthorizeSkillAccess(c.Request().Context(), skill); err != nil {
		return nil, err
	}
	return skill, nil
}

// skillByID resolves :id with no authority check; callers apply the gate that
// matches their route group.
func (h *Handler) skillByID(c *echo.Context) (*Skill, error) {
	id, err := parseSkillID(c)
	if err != nil {
		return nil, err
	}
	return h.repo.FindByID(c.Request().Context(), id)
}

// requireOrgSkillOfPath applies the org-group gate: membership of :orgId, then
// that the addressed skill belongs to that org.
func (h *Handler) requireOrgSkillOfPath(c *echo.Context) (*Skill, error) {
	orgID := c.Param("orgId")
	if err := h.requireOrgMember(c, orgID); err != nil {
		return nil, err
	}
	return h.requireOrgSkill(c, orgID)
}

// requireProjectSkillOfPath applies the project-group gate: membership of the
// org owning :projectId, then that the addressed skill belongs to the project.
func (h *Handler) requireProjectSkillOfPath(c *echo.Context) (*Skill, error) {
	projectID := c.Param("projectId")
	if _, err := h.requireProjectMember(c, projectID); err != nil {
		return nil, err
	}
	return h.requireProjectSkill(c, projectID)
}

// listSkillFiles returns the metadata of a skill's stored files, never bytes.
func (h *Handler) listSkillFiles(c *echo.Context, skill *Skill) error {
	files, err := h.repo.ListFiles(c.Request().Context(), skill.ID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, ListSkillFilesResponse{Files: files})
}

// downloadSkillFile returns one stored file raw. The content type is sniffed
// from the bytes rather than trusted from the stored path, and the response is
// always an attachment so a stored HTML file cannot execute in the API origin.
func (h *Handler) downloadSkillFile(c *echo.Context, skill *Skill) error {
	filePath := c.Param("*")
	file, err := h.repo.GetFile(c.Request().Context(), skill.ID, filePath)
	if err != nil {
		return err
	}

	contentType := http.DetectContentType(file.Content)
	c.Response().Header().Set(echo.HeaderContentDisposition,
		"attachment; filename="+strconv.Quote(path.Base(file.Path)))
	c.Response().Header().Set("X-Content-Type-Options", "nosniff")
	return c.Blob(http.StatusOK, contentType, file.Content)
}

// putSkillFiles replaces a skill's whole file set. The body is the complete new
// set: a file absent from it is deleted, which is what makes a removal durable.
// An explicit empty array clears the bundle.
func (h *Handler) putSkillFiles(c *echo.Context, skill *Skill) error {
	var dto PutSkillFilesDTO
	if err := c.Bind(&dto); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}
	if dto.Files == nil {
		return apperror.NewValidation("files is required (send an empty array to clear the bundle)")
	}

	files := make([]SkillFile, 0, len(dto.Files))
	for _, f := range dto.Files {
		content, err := base64.StdEncoding.DecodeString(f.ContentBase64)
		if err != nil {
			return apperror.NewValidationf("file %q: invalid base64 content", f.Path)
		}
		mode := f.Mode
		if mode == 0 {
			mode = FileModeData
		}
		files = append(files, SkillFile{Path: f.Path, Content: content, Mode: mode})
	}

	if _, err := h.repo.ReplaceFiles(c.Request().Context(), skill.ID, files); err != nil {
		return err
	}

	out, err := h.skillWithFiles(c.Request().Context(), skill)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, out)
}
