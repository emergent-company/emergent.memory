package modelconfig

import (
	"net/http"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// errInvalidProjectID is returned when the :projectId path parameter is not a
// UUID. A dedicated code lets a client tell a malformed path from a rejection
// by the service layer.
var errInvalidProjectID = apperror.New(http.StatusBadRequest, "invalid_project_id", "invalid project id")

// Handler exposes model config endpoints.
type Handler struct {
	svc *Service
}

// NewHandler creates a new Handler.
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// GetProjectModelConfig godoc
// @Summary Get project model config
// @Tags model-config
// @Produce json
// @Param projectId path string true "Project ID"
// @Success 200 {object} ModelConfigResponse
// @Router /projects/{projectId}/model-config [get]
func (h *Handler) GetProjectModelConfig(c *echo.Context) error {
	projectID, err := uuid.Parse(c.Param("projectId"))
	if err != nil {
		return errInvalidProjectID
	}
	resp, err := h.svc.GetProjectModelConfig(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	if resp == nil {
		return c.JSON(http.StatusOK, ModelConfigResponse{})
	}
	return c.JSON(http.StatusOK, resp)
}

// UpsertProjectModelConfig godoc
// @Summary Set project model config (partial update)
// @Description Updates the supplied model fields; omitted or empty fields keep their stored value. Set clearGenerative/clearEmbedding to remove one field; use DELETE to clear the whole config.
// @Tags model-config
// @Accept json
// @Produce json
// @Param projectId path string true "Project ID"
// @Param body body UpsertModelConfigRequest true "Model config"
// @Success 200 {object} ModelConfigResponse
// @Router /projects/{projectId}/model-config [put]
func (h *Handler) UpsertProjectModelConfig(c *echo.Context) error {
	projectID, err := uuid.Parse(c.Param("projectId"))
	if err != nil {
		return errInvalidProjectID
	}
	var req UpsertModelConfigRequest
	if err := c.Bind(&req); err != nil {
		return apperror.New(http.StatusBadRequest, "invalid_request_body", "invalid request body")
	}
	resp, err := h.svc.UpsertProjectModelConfig(c.Request().Context(), projectID, req)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, resp)
}

// DeleteProjectModelConfig godoc
// @Summary Clear project model config
// @Tags model-config
// @Param projectId path string true "Project ID"
// @Success 204
// @Router /projects/{projectId}/model-config [delete]
func (h *Handler) DeleteProjectModelConfig(c *echo.Context) error {
	projectID, err := uuid.Parse(c.Param("projectId"))
	if err != nil {
		return errInvalidProjectID
	}
	if err := h.svc.DeleteProjectModelConfig(c.Request().Context(), projectID); err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

// GetEffectiveModelConfig godoc
// @Summary Get effective model config for a project (resolved)
// @Tags model-config
// @Produce json
// @Param projectId path string true "Project ID"
// @Success 200 {object} EffectiveModelConfig
// @Router /projects/{projectId}/model-config/effective [get]
func (h *Handler) GetEffectiveModelConfig(c *echo.Context) error {
	projectID, err := uuid.Parse(c.Param("projectId"))
	if err != nil {
		return errInvalidProjectID
	}
	resp, err := h.svc.ResolveEffectiveModels(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, resp)
}
