package sandboximages

import (
	"errors"
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// Handler provides HTTP endpoints for workspace image management.
type Handler struct {
	svc *Service
}

// NewHandler creates a new workspace images handler.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// List returns all sandbox images for the current project.
// @Summary      List sandbox images
// @Description  Returns all registered sandbox images (built-in and custom) for the project
// @Tags         sandbox-images
// @Produce      json
// @Success      200 {object} ListResponse[SandboxImageDTO]
// @Failure      401 {object} apperror.Error
// @Failure      500 {object} apperror.Error
// @Router       /api/admin/sandbox-images [get]
func (h *Handler) List(c *echo.Context) error {
	user := auth.MustGetUser(c)
	if user.ProjectID == "" {
		return apperror.NewBadRequest("X-Project-ID header is required")
	}

	images, err := h.svc.List(c.Request().Context(), user.ProjectID)
	if err != nil {
		return apperror.NewInternal("failed to list workspace images", err)
	}

	dtos := make([]SandboxImageDTO, len(images))
	for i, img := range images {
		dtos[i] = img.ToDTO()
	}
	return c.JSON(http.StatusOK, ListResponse[SandboxImageDTO]{Data: dtos})
}

// Get returns a single sandbox image by ID.
// @Summary      Get sandbox image
// @Description  Returns details of a specific sandbox image
// @Tags         sandbox-images
// @Produce      json
// @Param        id path string true "Image ID"
// @Success      200 {object} APIResponse[SandboxImageDTO]
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/admin/sandbox-images/{id} [get]
func (h *Handler) Get(c *echo.Context) error {
	user := auth.MustGetUser(c)
	if user.ProjectID == "" {
		return apperror.NewBadRequest("X-Project-ID header is required")
	}

	id := c.Param("id")
	if id == "" {
		return apperror.NewBadRequest("image ID is required")
	}

	img, err := h.svc.Get(c.Request().Context(), user.ProjectID, id)
	if err != nil {
		return apperror.NewInternal("failed to get workspace image", err)
	}
	if img == nil {
		return apperror.NewNotFound("workspace_image", id)
	}

	return c.JSON(http.StatusOK, APIResponse[SandboxImageDTO]{Data: img.ToDTO()})
}

// Create registers a new sandbox image.
// @Summary      Create sandbox image
// @Description  Registers a new sandbox image. For Docker refs, triggers background pull.
// @Tags         sandbox-images
// @Accept       json
// @Produce      json
// @Param        body body CreateSandboxImageRequest true "Image details"
// @Success      201 {object} APIResponse[SandboxImageDTO]
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      409 {object} apperror.Error
// @Router       /api/admin/sandbox-images [post]
func (h *Handler) Create(c *echo.Context) error {
	user := auth.MustGetUser(c)
	if user.ProjectID == "" {
		return apperror.NewBadRequest("X-Project-ID header is required")
	}

	var req CreateSandboxImageRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	img, err := h.svc.Create(c.Request().Context(), user.ProjectID, &req)
	if err != nil {
		if errors.Is(err, ErrNameRequired) || errors.Is(err, ErrDockerRefInvalid) {
			return apperror.NewBadRequest(err.Error())
		}
		if errors.Is(err, ErrNameConflict) {
			return c.JSON(http.StatusConflict, map[string]string{
				"error":   "conflict",
				"message": err.Error(),
			})
		}
		return apperror.NewInternal("failed to create workspace image", err)
	}

	return c.JSON(http.StatusCreated, APIResponse[SandboxImageDTO]{Data: img.ToDTO()})
}

// Repin changes a custom image's docker_ref in place and re-runs its pull.
// @Summary      Repin sandbox image
// @Description  Updates docker_ref on a custom image and re-triggers the pull. Only docker_ref is mutable; a failed pull restores the previous ref and marks the image error.
// @Tags         sandbox-images
// @Accept       json
// @Produce      json
// @Param        id path string true "Image ID"
// @Param        body body UpdateSandboxImageRequest true "New docker_ref"
// @Success      200 {object} APIResponse[SandboxImageDTO]
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/admin/sandbox-images/{id} [patch]
func (h *Handler) Repin(c *echo.Context) error {
	user := auth.MustGetUser(c)
	if user.ProjectID == "" {
		return apperror.NewBadRequest("X-Project-ID header is required")
	}

	id := c.Param("id")
	if id == "" {
		return apperror.NewBadRequest("image ID is required")
	}

	var req UpdateSandboxImageRequest
	if err := c.Bind(&req); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}

	img, err := h.svc.Repin(c.Request().Context(), user.ProjectID, id, &req, RepinActor{
		UserID:    user.ID,
		UserEmail: user.Email,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrNotFound):
			return apperror.NewNotFound("workspace_image", id)
		case errors.Is(err, ErrBuiltInImmutable),
			errors.Is(err, ErrDockerRefRequired),
			errors.Is(err, ErrDockerRefInvalid),
			errors.Is(err, ErrImmutableField):
			return apperror.NewBadRequest(err.Error())
		default:
			return apperror.NewInternal("failed to repin workspace image", err)
		}
	}

	return c.JSON(http.StatusOK, APIResponse[SandboxImageDTO]{Data: img.ToDTO()})
}

// Delete removes a custom sandbox image.
// @Summary      Delete sandbox image
// @Description  Removes a custom sandbox image. Built-in images cannot be deleted.
// @Tags         sandbox-images
// @Param        id path string true "Image ID"
// @Success      204
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/admin/sandbox-images/{id} [delete]
func (h *Handler) Delete(c *echo.Context) error {
	user := auth.MustGetUser(c)
	if user.ProjectID == "" {
		return apperror.NewBadRequest("X-Project-ID header is required")
	}

	id := c.Param("id")
	if id == "" {
		return apperror.NewBadRequest("image ID is required")
	}

	err := h.svc.Delete(c.Request().Context(), user.ProjectID, id)
	if err != nil {
		if err == ErrNotFound {
			return apperror.NewNotFound("workspace_image", id)
		}
		if err == ErrBuiltInImmutable {
			return apperror.NewBadRequest(err.Error())
		}
		return apperror.NewInternal("failed to delete workspace image", err)
	}

	return c.NoContent(http.StatusNoContent)
}
