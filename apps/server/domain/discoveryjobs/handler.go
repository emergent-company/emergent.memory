package discoveryjobs

import (
	"errors"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// Handler handles HTTP requests for discovery jobs
type Handler struct {
	svc *Service
}

// NewHandler creates a new discovery jobs handler
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// StartDiscovery handles POST /discovery-jobs/projects/:projectId/start
// @Summary      Start discovery job
// @Description  Initiates a discovery job to analyze documents and extract graph object types and relationships
// @Tags         discovery-jobs
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Param        request body StartDiscoveryRequest true "Discovery configuration"
// @Success      200 {object} StartDiscoveryResponse "Discovery job started"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /discovery-jobs/projects/{projectId}/start [post]
// @Security     bearerAuth
func (h *Handler) StartDiscovery(c *echo.Context) error {

	projectIDStr := c.Param("projectId")
	projectID, err := uuid.Parse(projectIDStr)
	if err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid project ID")
	}

	var req StartDiscoveryRequest
	if err := c.Bind(&req); err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid request body")
	}

	// Scope decides whether document_ids is required; the service validates it
	// (scope=project resolves the ids server-side).
	result, err := h.svc.StartDiscovery(c.Request().Context(), projectID, &req)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, result)
}

// RetryDiscovery handles POST /discovery-jobs/:jobId/retry
// @Summary      Retry a discovery job
// @Description  Re-runs a finished (completed, failed or cancelled) discovery job over the same documents. The new job records trigger=manual.
// @Tags         discovery-jobs
// @Accept       json
// @Produce      json
// @Param        jobId path string true "Job ID (UUID)"
// @Param        request body RetryDiscoveryRequest false "Optional overrides (batch_size)"
// @Success      200 {object} StartDiscoveryResponse "Retry started"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Job not found"
// @Failure      409 {object} apperror.Error "Job is still running"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /discovery-jobs/{jobId}/retry [post]
// @Security     bearerAuth
func (h *Handler) RetryDiscovery(c *echo.Context) error {
	jobIDStr := c.Param("jobId")
	jobID, err := uuid.Parse(jobIDStr)
	if err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid job ID")
	}

	var req RetryDiscoveryRequest
	// An absent body is valid: the stored job config supplies everything. A
	// chunked request reports ContentLength -1, so EOF is tolerated as "no
	// body" instead of being reported as malformed.
	if c.Request().Body != nil && c.Request().ContentLength != 0 {
		if err := c.Bind(&req); err != nil && !errors.Is(err, io.EOF) {
			return apperror.ErrBadRequest.WithMessage("invalid request body")
		}
	}

	result, err := h.svc.RetryDiscovery(c.Request().Context(), jobID, &req)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, result)
}

// GetJobStatus handles GET /discovery-jobs/:jobId
// @Summary      Get discovery job status
// @Description  Retrieves the current status, progress, and results of a discovery job
// @Description  Each discovered type reports "parent": the canonical supertype the run resolved it under when it aligned onto a shipped catalog type (Movie -> CreativeWork). The model never supplies it, and a discovered name the catalog does not know carries no parent, which reads as a child of the reserved root Thing.
// @Tags         discovery-jobs
// @Accept       json
// @Produce      json
// @Param        jobId path string true "Job ID (UUID)"
// @Success      200 {object} JobStatusResponse "Job status details"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Job not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /discovery-jobs/{jobId} [get]
// @Security     bearerAuth
func (h *Handler) GetJobStatus(c *echo.Context) error {

	jobIDStr := c.Param("jobId")
	jobID, err := uuid.Parse(jobIDStr)
	if err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid job ID")
	}

	result, err := h.svc.GetJobStatus(c.Request().Context(), jobID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, result)
}

// ListJobs handles GET /discovery-jobs/projects/:projectId
// @Summary      List discovery jobs
// @Description  Returns all discovery jobs for a project
// @Tags         discovery-jobs
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID (UUID)"
// @Success      200 {array} JobListItem "List of jobs"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /discovery-jobs/projects/{projectId} [get]
// @Security     bearerAuth
func (h *Handler) ListJobs(c *echo.Context) error {

	projectIDStr := c.Param("projectId")
	projectID, err := uuid.Parse(projectIDStr)
	if err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid project ID")
	}

	result, err := h.svc.ListJobsForProject(c.Request().Context(), projectID)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, result)
}

// CancelJob handles DELETE /discovery-jobs/:jobId
// @Summary      Cancel discovery job
// @Description  Cancels a running discovery job
// @Tags         discovery-jobs
// @Accept       json
// @Produce      json
// @Param        jobId path string true "Job ID (UUID)"
// @Success      200 {object} CancelJobResponse "Job cancelled"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Job not found"
// @Failure      409 {object} apperror.Error "Job already in a terminal state (completed, failed, or cancelled)"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /discovery-jobs/{jobId} [delete]
// @Security     bearerAuth
func (h *Handler) CancelJob(c *echo.Context) error {

	jobIDStr := c.Param("jobId")
	jobID, err := uuid.Parse(jobIDStr)
	if err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid job ID")
	}

	if err := h.svc.CancelJob(c.Request().Context(), jobID); err != nil {
		return err
	}

	return c.JSON(http.StatusOK, CancelJobResponse{
		Message: "Discovery job cancelled",
	})
}

// FinalizeDiscovery handles POST /discovery-jobs/:jobId/finalize
// @Summary      Finalize discovery job
// @Description  Creates or extends a schema from discovered types and relationships
// @Description  A selected type may carry "parent", the canonical supertype the job discovered it under, so the finalised pack keeps the catalog's tree edge. Omitted, the type is installed as a child of the reserved root Thing.
// @Tags         discovery-jobs
// @Accept       json
// @Produce      json
// @Param        X-Project-ID header string true "Project ID"
// @Param        jobId path string true "Job ID (UUID)"
// @Param        request body FinalizeDiscoveryRequest true "Finalization configuration"
// @Success      200 {object} FinalizeDiscoveryResponse "Template pack created"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Job not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /discovery-jobs/{jobId}/finalize [post]
// @Security     bearerAuth
func (h *Handler) FinalizeDiscovery(c *echo.Context) error {

	jobIDStr := c.Param("jobId")
	jobID, err := uuid.Parse(jobIDStr)
	if err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid job ID")
	}

	// Get project ID from headers
	projectIDStr := c.Request().Header.Get("X-Project-ID")
	if projectIDStr == "" {
		return apperror.ErrBadRequest.WithMessage("X-Project-ID header required")
	}
	projectID, err := uuid.Parse(projectIDStr)
	if err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid project ID")
	}

	var req FinalizeDiscoveryRequest
	if err := c.Bind(&req); err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid request body")
	}

	if req.PackName == "" {
		return apperror.ErrBadRequest.WithMessage("packName is required")
	}
	if req.Mode != "create" && req.Mode != "extend" {
		return apperror.ErrBadRequest.WithMessage("mode must be 'create' or 'extend'")
	}
	if len(req.IncludedTypes) == 0 {
		return apperror.ErrBadRequest.WithMessage("includedTypes is required and cannot be empty")
	}

	result, err := h.svc.FinalizeDiscovery(c.Request().Context(), jobID, projectID, &req)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, result)
}

// ReviewPack handles GET /discovery-jobs/packs/:packId/review
// @Summary      Review a pending discovery pack
// @Description  Returns what an install of a pending discovery pack would do, type by type: each type's parent and ancestor chain, whether the project already holds it, which catalogue ancestors the install materialises, any type the install would refuse, and the proposed extensions of already-registered types. Writes nothing.
// @Tags         discovery-jobs
// @Accept       json
// @Produce      json
// @Param        X-Project-ID header string true "Project ID"
// @Param        packId path string true "Schema pack ID (UUID)"
// @Success      200 {object} PackReview "Install preview"
// @Failure      400 {object} apperror.Error "Bad request"
// @Failure      401 {object} apperror.Error "Unauthorized"
// @Failure      404 {object} apperror.Error "Pack not found"
// @Failure      500 {object} apperror.Error "Internal server error"
// @Router       /discovery-jobs/packs/{packId}/review [get]
// @Security     bearerAuth
func (h *Handler) ReviewPack(c *echo.Context) error {
	packID, err := uuid.Parse(c.Param("packId"))
	if err != nil {
		return apperror.NewBadRequest("invalid pack ID")
	}

	// The project comes from the header, the way the finalize route reads it:
	// this route has no project segment, and the pack alone does not name the
	// project whose tree it must be proved against.
	projectIDStr := c.Request().Header.Get("X-Project-ID")
	if projectIDStr == "" {
		return apperror.NewBadRequest("X-Project-ID header required")
	}
	projectID, err := uuid.Parse(projectIDStr)
	if err != nil {
		return apperror.NewBadRequest("invalid project ID")
	}

	review, err := h.svc.ReviewPack(c.Request().Context(), projectID, packID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, review)
}
