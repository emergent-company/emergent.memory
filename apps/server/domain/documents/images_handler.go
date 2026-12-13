package documents

import (
	"net/http"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// ListImages handles GET /api/documents/:id/images
// @Summary      List a document's images
// @Description  Return the images extracted from a document (figures, page renders), ordered by page. Bytes are not included; fetch a short-lived URL from the image endpoint.
// @Tags         documents
// @Accept       json
// @Produce      json
// @Param        X-Project-ID header string true "Project ID"
// @Param        id path string true "Document ID"
// @Success      200 {object} map[string][]DocumentImage
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/documents/{id}/images [get]
// @Security     bearerAuth
func (h *Handler) ListImages(c *echo.Context) error {
	user := auth.MustGetUser(c)

	if user.ProjectID == "" {
		return apperror.NewBadRequest("x-project-id header required")
	}

	documentID := c.Param("id")
	if documentID == "" {
		return apperror.NewBadRequest("document id required")
	}

	if h.images == nil {
		return c.JSON(http.StatusOK, map[string]any{"images": []DocumentImage{}})
	}

	images, err := h.images.ListByDocument(c.Request().Context(), user.ProjectID, documentID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, map[string]any{"images": images})
}

// GetImage handles GET /api/documents/:id/images/:imageId
// @Summary      Download a document image
// @Description  Redirect to a short-lived signed URL for one extracted image. Usable directly as an <img src>.
// @Tags         documents
// @Accept       json
// @Produce      json
// @Param        X-Project-ID header string true "Project ID"
// @Param        id path string true "Document ID"
// @Param        imageId path string true "Image ID"
// @Success      307
// @Failure      400 {object} apperror.Error
// @Failure      401 {object} apperror.Error
// @Failure      404 {object} apperror.Error
// @Router       /api/documents/{id}/images/{imageId} [get]
// @Security     bearerAuth
func (h *Handler) GetImage(c *echo.Context) error {
	user := auth.MustGetUser(c)

	if user.ProjectID == "" {
		return apperror.NewBadRequest("x-project-id header required")
	}

	documentID := c.Param("id")
	if documentID == "" {
		return apperror.NewBadRequest("document id required")
	}

	imageID := c.Param("imageId")
	if imageID == "" {
		return apperror.NewBadRequest("image id required")
	}

	if h.images == nil {
		return apperror.NewServiceUnavailable("Image storage is not configured", nil)
	}

	url, err := h.images.SignedURL(c.Request().Context(), user.ProjectID, documentID, imageID)
	if err != nil {
		return err
	}

	return c.Redirect(http.StatusTemporaryRedirect, url)
}
