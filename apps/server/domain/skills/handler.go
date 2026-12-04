package skills

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/domain/superadmin"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// Handler handles HTTP requests for skills.
type Handler struct {
	repo      *Repository
	proposals *ProposalService
	log       *slog.Logger
	// superadmin gates global skill create/update/delete; nil when the superadmin
	// feature is disabled. A nil module FAILS CLOSED — absence of the dependency
	// is not permission, so global mutations are denied rather than let through.
	superadmin *superadmin.Repository
	// imports is the outbound half of POST /api/skills/import: the source
	// resolver and the fetch hops it needs. It is wired by configureImports so a
	// process (or a test of another route) that does not build it answers 503 on
	// that one endpoint rather than failing to construct the handler.
	imports *ImportSupport
}

// NewHandler creates a new skills handler.
func NewHandler(repo *Repository, log *slog.Logger, superadmin *superadmin.Repository) *Handler {
	return &Handler{
		repo:       repo,
		proposals:  NewProposalService(repo, log),
		log:        log.With(logger.Scope("skills.handler")),
		superadmin: superadmin,
	}
}

// --- Global skill endpoints ---

// ListGlobalSkills handles GET /api/skills
// @Summary      List global skills
// @Description  List all global (built-in, project- and org-independent) skills
// @Tags         skills
// @Produce      json
// @Success      200 {object} ListSkillsResponse
// @Failure      401 {object} apperror.Error
// @Router       /api/skills [get]
// @Security     bearerAuth
func (h *Handler) ListGlobalSkills(c *echo.Context) error {

	skills, err := h.repo.FindAll(c.Request().Context(), nil, nil)
	if err != nil {
		return err
	}

	dtos, err := h.withFiles(c.Request().Context(), skills)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, ListSkillsResponse{Data: dtos})
}

// CreateGlobalSkill handles POST /api/skills
// @Summary      Create a global skill
// @Description  Create a new global skill available to all agents. Superadmin only.
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        body body CreateSkillDTO true "Skill to create"
// @Success      201 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      403 {object} apperror.Error
// @Failure      409 {object} apperror.Error
// @Router       /api/skills [post]
// @Security     bearerAuth
func (h *Handler) CreateGlobalSkill(c *echo.Context) error {
	if err := h.requireSuperadminFull(c); err != nil {
		return err
	}

	var dto CreateSkillDTO
	if err := c.Bind(&dto); err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid request body")
	}
	if err := ValidateCreateSkill(dto, h.repo.MaxContentSize()); err != nil {
		return err
	}

	skill := &Skill{
		Name:        dto.Name,
		Description: dto.Description,
		Content:     dto.Content,
		Metadata:    dto.Metadata,
		ProjectID:   nil, // global
		OrgID:       nil,
	}

	out, err := h.createSkillWithBundle(c.Request().Context(), skill, dto)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusCreated, out)
}

// GetSkill handles GET /api/skills/:id
// @Summary      Get a skill
// @Description  Get a skill by ID
// @Tags         skills
// @Produce      json
// @Param        id path string true "Skill ID (UUID)"
// @Success      200 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/skills/{id} [get]
// @Security     bearerAuth
func (h *Handler) GetSkill(c *echo.Context) error {

	id, err := parseSkillID(c)
	if err != nil {
		return err
	}

	skill, err := h.repo.FindByID(c.Request().Context(), id)
	if err != nil {
		return err
	}

	if err := h.repo.AuthorizeSkillAccess(c.Request().Context(), skill); err != nil {
		return err
	}

	dto, err := h.skillWithFiles(c.Request().Context(), skill)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, dto)
}

// UpdateGlobalSkill handles PATCH /api/skills/:id
// @Summary      Update a global skill
// @Description  Partially update a global skill. Superadmin_full only. Regenerates embedding if description changes.
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        id   path string true "Skill ID (UUID)"
// @Param        body body UpdateSkillDTO true "Fields to update"
// @Success      200 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      403 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/skills/{id} [patch]
// @Security     bearerAuth
func (h *Handler) UpdateGlobalSkill(c *echo.Context) error {
	if err := h.requireSuperadminFull(c); err != nil {
		return err
	}
	return h.UpdateSkill(c)
}

// UpdateSkill implements the shared partial-update logic for org- and
// project-scoped skill endpoints.
func (h *Handler) UpdateSkill(c *echo.Context) error {

	id, err := parseSkillID(c)
	if err != nil {
		return err
	}

	var dto UpdateSkillDTO
	if err := c.Bind(&dto); err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid request body")
	}
	if err := ValidateUpdateSkill(dto, h.repo.MaxContentSize()); err != nil {
		return err
	}

	// A present `files` array replaces the bundle in the same transaction as the
	// body update; an absent one leaves the stored files untouched.
	files, err := FilesFromDTO(dto.Files)
	if err != nil {
		return err
	}
	skill, err := h.repo.UpdateWithFiles(c.Request().Context(), id, &dto, files)
	if err != nil {
		return err
	}

	out, err := h.skillWithFiles(c.Request().Context(), skill)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, out)
}

// DeleteGlobalSkill handles DELETE /api/skills/:id
// @Summary      Delete a global skill
// @Description  Delete a global skill by ID. Superadmin_full only.
// @Tags         skills
// @Produce      json
// @Param        id path string true "Skill ID (UUID)"
// @Success      204
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      403 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/skills/{id} [delete]
// @Security     bearerAuth
func (h *Handler) DeleteGlobalSkill(c *echo.Context) error {
	if err := h.requireSuperadminFull(c); err != nil {
		return err
	}
	return h.DeleteSkill(c)
}

// DeleteSkill implements the shared delete logic for org- and project-scoped
// skill endpoints.
func (h *Handler) DeleteSkill(c *echo.Context) error {

	id, err := parseSkillID(c)
	if err != nil {
		return err
	}

	if err := h.repo.Delete(c.Request().Context(), id); err != nil {
		return err
	}

	return c.NoContent(http.StatusNoContent)
}

// --- Org-scoped skill endpoints ---

// ListOrgSkills handles GET /api/orgs/:orgId/skills
// @Summary      List org skills
// @Description  List all org-scoped skills for the given organization
// @Tags         skills
// @Produce      json
// @Param        orgId path string true "Organization ID (UUID)"
// @Success      200 {object} ListSkillsResponse
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Router       /api/orgs/{orgId}/skills [get]
// @Security     bearerAuth
func (h *Handler) ListOrgSkills(c *echo.Context) error {

	orgID := c.Param("orgId")
	if orgID == "" {
		return apperror.ErrBadRequest.WithMessage("orgId is required")
	}

	if err := h.requireOrgMember(c, orgID); err != nil {
		return err
	}

	skills, err := h.repo.FindAll(c.Request().Context(), nil, &orgID)
	if err != nil {
		return err
	}

	dtos, err := h.withFiles(c.Request().Context(), skills)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, ListSkillsResponse{Data: dtos})
}

// CreateOrgSkill handles POST /api/orgs/:orgId/skills
// @Summary      Create an org skill
// @Description  Create a skill scoped to the given organization
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        orgId path string true "Organization ID (UUID)"
// @Param        body  body CreateSkillDTO true "Skill to create"
// @Success      201 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      409 {object} apperror.Error
// @Router       /api/orgs/{orgId}/skills [post]
// @Security     bearerAuth
func (h *Handler) CreateOrgSkill(c *echo.Context) error {

	orgID := c.Param("orgId")
	if orgID == "" {
		return apperror.ErrBadRequest.WithMessage("orgId is required")
	}

	if err := h.requireOrgMember(c, orgID); err != nil {
		return err
	}

	var dto CreateSkillDTO
	if err := c.Bind(&dto); err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid request body")
	}
	if err := ValidateCreateSkill(dto, h.repo.MaxContentSize()); err != nil {
		return err
	}

	skill := &Skill{
		Name:        dto.Name,
		Description: dto.Description,
		Content:     dto.Content,
		Metadata:    dto.Metadata,
		ProjectID:   nil,
		OrgID:       &orgID,
	}

	out, err := h.createSkillWithBundle(c.Request().Context(), skill, dto)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusCreated, out)
}

// UpdateOrgSkill handles PATCH /api/orgs/:orgId/skills/:id
// @Summary      Update an org skill
// @Description  Partially update an org-scoped skill
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        orgId path string true "Organization ID (UUID)"
// @Param        id    path string true "Skill ID (UUID)"
// @Param        body  body UpdateSkillDTO true "Fields to update"
// @Success      200 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/orgs/{orgId}/skills/{id} [patch]
// @Security     bearerAuth
func (h *Handler) UpdateOrgSkill(c *echo.Context) error {
	orgID := c.Param("orgId")
	if err := h.requireOrgMember(c, orgID); err != nil {
		return err
	}
	if _, err := h.requireOrgSkill(c, orgID); err != nil {
		return err
	}
	return h.UpdateSkill(c)
}

// DeleteOrgSkill handles DELETE /api/orgs/:orgId/skills/:id
// @Summary      Delete an org skill
// @Description  Delete an org-scoped skill
// @Tags         skills
// @Produce      json
// @Param        orgId path string true "Organization ID (UUID)"
// @Param        id    path string true "Skill ID (UUID)"
// @Success      204
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/orgs/{orgId}/skills/{id} [delete]
// @Security     bearerAuth
func (h *Handler) DeleteOrgSkill(c *echo.Context) error {
	orgID := c.Param("orgId")
	if err := h.requireOrgMember(c, orgID); err != nil {
		return err
	}
	if _, err := h.requireOrgSkill(c, orgID); err != nil {
		return err
	}
	return h.DeleteSkill(c)
}

// --- Project-scoped skill endpoints ---

// ListProjectSkills handles GET /api/projects/:projectId/skills
// @Summary      List project skills
// @Description  List all skills available to agents in the project (global + org + project-scoped, merged). Archived skills are excluded by default; pass includeArchived=true for a management listing that includes them. Agents never retrieve or auto-load archived skills either way.
// @Tags         skills
// @Produce      json
// @Param        projectId       path  string true  "Project ID (UUID)"
// @Param        includeArchived query bool   false "Include archived skills (default false)"
// @Success      200 {object} ListSkillsResponse
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Router       /api/projects/{projectId}/skills [get]
// @Security     bearerAuth
func (h *Handler) ListProjectSkills(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.ErrBadRequest.WithMessage("projectId is required")
	}

	orgID, err := h.requireProjectMember(c, projectID)
	if err != nil {
		return err
	}

	includeArchived := false
	if raw := c.QueryParam("includeArchived"); raw != "" {
		includeArchived, err = strconv.ParseBool(raw)
		if err != nil {
			return apperror.ErrBadRequest.WithMessage("includeArchived must be a boolean")
		}
	}

	// The listing variant only widens the lifecycle filter, never the project
	// or org scope: archived rows from another project stay invisible.
	skills, err := h.repo.FindForProjectListing(c.Request().Context(), projectID, orgID, includeArchived)
	if err != nil {
		return err
	}

	dtos, err := h.withFiles(c.Request().Context(), skills)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, ListSkillsResponse{Data: dtos})
}

// CreateProjectSkill handles POST /api/projects/:projectId/skills
// @Summary      Create a project skill
// @Description  Create a skill scoped to the given project
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        body      body CreateSkillDTO true "Skill to create"
// @Success      201 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      409 {object} apperror.Error
// @Router       /api/projects/{projectId}/skills [post]
// @Security     bearerAuth
func (h *Handler) CreateProjectSkill(c *echo.Context) error {

	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.ErrBadRequest.WithMessage("projectId is required")
	}

	if _, err := h.requireProjectMember(c, projectID); err != nil {
		return err
	}

	var dto CreateSkillDTO
	if err := c.Bind(&dto); err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid request body")
	}
	if err := ValidateCreateSkill(dto, h.repo.MaxContentSize()); err != nil {
		return err
	}

	skill := &Skill{
		Name:        dto.Name,
		Description: dto.Description,
		Content:     dto.Content,
		Metadata:    dto.Metadata,
		ProjectID:   &projectID,
		OrgID:       nil,
	}

	out, err := h.createSkillWithBundle(c.Request().Context(), skill, dto)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusCreated, out)
}

// UpdateProjectSkill handles PATCH /api/projects/:projectId/skills/:id
// @Summary      Update a project skill
// @Description  Partially update a project-scoped skill
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        id        path string true "Skill ID (UUID)"
// @Param        body      body UpdateSkillDTO true "Fields to update"
// @Success      200 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/projects/{projectId}/skills/{id} [patch]
// @Security     bearerAuth
func (h *Handler) UpdateProjectSkill(c *echo.Context) error {
	projectID := c.Param("projectId")
	if _, err := h.requireProjectMember(c, projectID); err != nil {
		return err
	}
	if _, err := h.requireProjectSkill(c, projectID); err != nil {
		return err
	}
	return h.UpdateSkill(c)
}

// RestoreProjectSkill handles POST /api/projects/:projectId/skills/:id/restore
// @Summary      Restore an archived skill
// @Description  Returns an archived (or stale) skill to the active lifecycle state without replacing its metadata. Optionally pins it, which stops the curator from archiving it again.
// @Tags         skills
// @Accept       json
// @Produce      json
// @Param        projectId path string           true  "Project ID (UUID)"
// @Param        id        path string           true  "Skill ID (UUID)"
// @Param        body      body RestoreSkillDTO  false "Optional pin flag"
// @Success      200 {object} SkillDTO
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      403 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/projects/{projectId}/skills/{id}/restore [post]
// @Security     bearerAuth
func (h *Handler) RestoreProjectSkill(c *echo.Context) error {
	projectID := c.Param("projectId")
	if _, err := h.requireProjectMember(c, projectID); err != nil {
		return err
	}
	skill, err := h.requireProjectSkill(c, projectID)
	if err != nil {
		return err
	}
	var dto RestoreSkillDTO
	if err := c.Bind(&dto); err != nil && !errors.Is(err, io.EOF) {
		// An absent body is valid (defaults to pin=false); a malformed one is not.
		return apperror.ErrBadRequest.WithMessage("invalid request body")
	}
	restored, err := h.repo.RestoreSkill(c.Request().Context(), skill.ID, dto.Pin)
	if err != nil {
		return err
	}
	out, err := h.skillWithFiles(c.Request().Context(), restored)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, out)
}

// DeleteProjectSkill handles DELETE /api/projects/:projectId/skills/:id
// @Summary      Delete a project skill
// @Description  Delete a project-scoped skill
// @Tags         skills
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        id        path string true "Skill ID (UUID)"
// @Success      204
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/projects/{projectId}/skills/{id} [delete]
// @Security     bearerAuth
func (h *Handler) DeleteProjectSkill(c *echo.Context) error {
	projectID := c.Param("projectId")
	if _, err := h.requireProjectMember(c, projectID); err != nil {
		return err
	}
	if _, err := h.requireProjectSkill(c, projectID); err != nil {
		return err
	}
	return h.DeleteSkill(c)
}

// --- Helpers ---

// createSkillWithBundle inserts a skill and, when the request described a
// bundle, its files in one transaction: a bad file fails the whole create, so a
// body with no bundle is never stored behind a caller's back. FilesFromDTO
// returns nil for an absent `files` field, which is a body-only create.
func (h *Handler) createSkillWithBundle(ctx context.Context, skill *Skill, dto CreateSkillDTO) (*SkillDTO, error) {
	files, err := FilesFromDTO(dto.Files)
	if err != nil {
		return nil, err
	}
	if err := h.repo.CreateWithFiles(ctx, skill, files); err != nil {
		return nil, err
	}
	return h.skillWithFiles(ctx, skill)
}

// withFiles attaches each skill's file metadata to a page in one query. The
// bytes stay behind the per-file read surface: a list response carries paths,
// sizes, modes and hashes only.
func (h *Handler) withFiles(ctx context.Context, list []*Skill) ([]*SkillDTO, error) {
	ids := make([]uuid.UUID, len(list))
	for i, s := range list {
		ids[i] = s.ID
	}
	byID, err := h.repo.FilesBySkillIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	dtos := make([]*SkillDTO, 0, len(list))
	for _, s := range list {
		dtos = append(dtos, s.ToDTO().WithFiles(byID[s.ID]))
	}
	return dtos, nil
}

// skillWithFiles attaches one skill's file metadata for a single-skill response.
func (h *Handler) skillWithFiles(ctx context.Context, s *Skill) (*SkillDTO, error) {
	byID, err := h.repo.FilesBySkillIDs(ctx, []uuid.UUID{s.ID})
	if err != nil {
		return nil, err
	}
	return s.ToDTO().WithFiles(byID[s.ID]), nil
}

// requireOrgMember asserts the authenticated caller is a member of orgID.
// Returns 401 when no authenticated user is present, 403 when the caller is not
// a member. The caller's org is derived from real membership (issue #849), never
// from the :orgId path parameter.
func (h *Handler) requireOrgMember(c *echo.Context, orgID string) error {
	ctx := c.Request().Context()
	user, err := auth.RequireUser(ctx)
	if err != nil {
		return apperror.ErrUnauthorized.WithMessage("authentication required")
	}
	ok, err := h.repo.IsUserOrgMember(ctx, orgID, user.ID)
	if err != nil {
		return err
	}
	if !ok {
		return apperror.ErrForbidden.WithMessage("access to organization skills denied")
	}
	return nil
}

// requireProjectMember asserts the authenticated caller is a member of the org
// that owns projectID. Returns 401 when no user is present, 404 when the project
// does not exist, 403 when the caller is not a member. The owning org is looked
// up server-side (issue #849/#850), so a project addressed by a foreign caller
// can never self-satisfy the check. It returns the resolved owning org so
// callers (e.g. ListProjectSkills) can reuse it without a second lookup.
func (h *Handler) requireProjectMember(c *echo.Context, projectID string) (string, error) {
	ctx := c.Request().Context()
	user, err := auth.RequireUser(ctx)
	if err != nil {
		return "", apperror.ErrUnauthorized.WithMessage("authentication required")
	}
	orgID, err := h.repo.GetOrgIDForProject(ctx, projectID)
	if err != nil {
		return "", err
	}
	ok, err := h.repo.IsUserOrgMember(ctx, orgID, user.ID)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", apperror.ErrForbidden.WithMessage("access to project skills denied")
	}
	return orgID, nil
}

// requireOrgSkill asserts the skill addressed by :id belongs to orgID. It
// returns 404 when the skill does not exist OR belongs to a different org, so
// the response does not leak the existence of a cross-tenant skill (issue #849).
func (h *Handler) requireOrgSkill(c *echo.Context, orgID string) (*Skill, error) {
	id, err := parseSkillID(c)
	if err != nil {
		return nil, err
	}
	skill, err := h.repo.FindByID(c.Request().Context(), id)
	if err != nil {
		return nil, err
	}
	if skill.OrgID == nil || *skill.OrgID != orgID {
		return nil, apperror.NewNotFound("skill", id.String())
	}
	return skill, nil
}

// requireProjectSkill asserts the skill addressed by :id belongs to projectID.
// It returns 404 when the skill does not exist OR belongs to a different
// project, mirroring requireOrgSkill's existence-oracle avoidance.
func (h *Handler) requireProjectSkill(c *echo.Context, projectID string) (*Skill, error) {
	id, err := parseSkillID(c)
	if err != nil {
		return nil, err
	}
	skill, err := h.repo.FindByID(c.Request().Context(), id)
	if err != nil {
		return nil, err
	}
	if skill.ProjectID == nil || *skill.ProjectID != projectID {
		return nil, apperror.NewNotFound("skill", id.String())
	}
	return skill, nil
}

// requireSuperadminFull denies the request unless the authenticated user holds
// an active superadmin_full grant. A nil superadmin module (feature disabled)
// fails closed: the absence of the dependency is not permission, so the request
// is denied rather than let through.
func (h *Handler) requireSuperadminFull(c *echo.Context) error {
	if h.superadmin == nil {
		return apperror.ErrForbidden
	}
	user := auth.MustGetUser(c)
	ok, err := h.superadmin.IsSuperadminFull(c.Request().Context(), user.ID)
	if err != nil {
		return apperror.NewInternal("failed to check superadmin status", err)
	}
	if !ok {
		return apperror.ErrForbidden
	}
	return nil
}

// parseSkillID extracts and parses the :id path parameter.
func parseSkillID(c *echo.Context) (uuid.UUID, error) {
	idStr := c.Param("id")
	if idStr == "" {
		return uuid.Nil, apperror.ErrBadRequest.WithMessage("id is required")
	}
	id, err := uuid.Parse(idStr)
	if err != nil {
		return uuid.Nil, apperror.ErrBadRequest.WithMessage("invalid skill ID")
	}
	return id, nil
}
