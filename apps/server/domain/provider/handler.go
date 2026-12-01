package provider

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/pkg/adk"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// Handler handles HTTP requests for the provider domain.
type Handler struct {
	creds    *CredentialService
	catalog  *ModelCatalogService
	repo     *Repository
	registry *Registry
	usage    *UsageService
}

// NewHandler creates a new provider handler.
func NewHandler(creds *CredentialService, catalog *ModelCatalogService, repo *Repository, registry *Registry, usage *UsageService) *Handler {
	return &Handler{creds: creds, catalog: catalog, repo: repo, registry: registry, usage: usage}
}

// ProviderDefinitionResponse is the read-only, API-facing projection of a
// vendor registry definition. It exposes the vendor's wire protocol, auth
// style, model types, default endpoints, extra config fields, and localized
// names, and never serializes the raw Icon bytes.
type ProviderDefinitionResponse struct {
	Type             ProviderType         `json:"type"`
	DisplayName      string               `json:"displayName"`
	Description      string               `json:"description"`
	Protocol         Protocol             `json:"protocol"`
	Auth             AuthStyle            `json:"auth"`
	RerankAPI        RerankAPI            `json:"rerankApi,omitempty"`
	TranscriptionAPI TranscriptionAPI     `json:"transcriptionApi,omitempty"`
	ModelTypes       []ModelType          `json:"modelTypes,omitempty"`
	DefaultBaseURLs  map[ModelType]string `json:"defaultBaseUrls,omitempty"`
	ExtraFields      []ExtraField         `json:"extraFields,omitempty"`
	CredentialLabel  *CredentialLabel     `json:"credentialLabel,omitempty"`
	Order            int                  `json:"order"`
	Names            map[string]string    `json:"names,omitempty"`
	// IconDataURI is the vendor brand mark as a base64 data URI; the raw SVG
	// bytes are never serialized.
	IconDataURI string `json:"iconDataUri,omitempty"`
}

func toProviderDefinitionResponse(def *ProviderDefinition) ProviderDefinitionResponse {
	resp := ProviderDefinitionResponse{
		Type:             def.Type,
		DisplayName:      def.DisplayName,
		Description:      def.Description,
		Protocol:         def.Protocol,
		Auth:             def.Auth,
		RerankAPI:        def.RerankAPI,
		TranscriptionAPI: def.TranscriptionAPI,
		ModelTypes:       def.ModelTypes,
		DefaultBaseURLs:  def.DefaultBaseURLs,
		ExtraFields:      def.ExtraFields,
		CredentialLabel:  def.CredentialLabel,
		Order:            def.Order,
		Names:            def.Names,
	}
	if len(def.Icon) > 0 {
		resp.IconDataURI = "data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString(def.Icon)
	}
	return resp
}

// networkDisabledErr returns the standard bad-request error when the
// LLM_NETWORK_DISABLED kill switch is on. The live credential-verification
// endpoints short-circuit here so they never resolve/decrypt credentials and
// never issue an outbound request; the error is a normal 400, not a panic.
func (h *Handler) networkDisabledErr() error {
	if h != nil && h.catalog.NetworkDisabled() {
		return apperror.ErrBadRequest.WithMessage("provider test failed: " + adk.ErrNetworkDisabled.Error())
	}
	return nil
}

// --- Project Provider Config Endpoints ---

// ListProjectProviders returns all provider configs for a specific project.
// @Summary List project-level provider configs
// @Param projectId path string true "Project ID"
// @Success 200 {array} ProjectProviderConfigResponse
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /projects/{projectId}/providers [get]
func (h *Handler) ListProjectProviders(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.ErrBadRequest.WithMessage("projectId is required")
	}

	resp, err := h.creds.ListProjectConfigs(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, resp)
}

// ListProjectConfigs returns all project-level provider configs for projects in an org.
// @Summary List project-level provider config overrides for an org
// @Param orgId path string true "Organization ID"
// @Success 200 {array} ProjectProviderConfigResponse
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /organizations/{orgId}/project-providers [get]
func (h *Handler) ListProjectConfigs(c *echo.Context) error {
	orgID := c.Param("orgId")

	resp, err := h.creds.ListProjectConfigsByOrg(c.Request().Context(), orgID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, resp)
}

// SaveProjectConfig stores provider credentials and model selections for a project.
// @Summary Configure project-level provider
// @Param projectId path string true "Project ID"
// @Param provider path string true "Provider name (google, google-vertex, openai, or deepseek)"
// @Param body body UpsertProviderConfigRequest true "Provider config"
// @Success 200 {object} ProviderConfigResponse
// @Failure 400 {object} apperror.Error
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /projects/{projectId}/providers/{provider} [put]
func (h *Handler) SaveProjectConfig(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.ErrBadRequest.WithMessage("projectId is required")
	}
	provider := ProviderType(c.Param("provider"))

	var req UpsertProviderConfigRequest
	if err := c.Bind(&req); err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid request body")
	}

	resp, err := h.creds.UpsertProjectConfig(c.Request().Context(), projectID, provider, req)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, resp)
}

// GetProjectConfig returns the stored config metadata (no secrets) for a project's provider.
// @Summary Get project-level provider config
// @Param projectId path string true "Project ID"
// @Param provider path string true "Provider name"
// @Success 200 {object} ProviderConfigResponse
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Failure 404 {object} apperror.Error
// @Router /projects/{projectId}/providers/{provider} [get]
func (h *Handler) GetProjectConfig(c *echo.Context) error {
	projectID := c.Param("projectId")
	provider := ProviderType(c.Param("provider"))

	resp, err := h.creds.GetProjectConfig(c.Request().Context(), projectID, provider)
	if err != nil {
		return err
	}
	if resp == nil {
		return apperror.ErrNotFound.WithMessage("no provider config found for this project and provider")
	}
	return c.JSON(http.StatusOK, resp)
}

// DeleteProjectConfig removes a provider config for a project.
// @Summary Delete project-level provider config
// @Param projectId path string true "Project ID"
// @Param provider path string true "Provider name"
// @Success 200 {object} map[string]string
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /projects/{projectId}/providers/{provider} [delete]
func (h *Handler) DeleteProjectConfig(c *echo.Context) error {
	projectID := c.Param("projectId")
	provider := ProviderType(c.Param("provider"))

	if err := h.creds.DeleteProjectConfig(c.Request().Context(), projectID, provider); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]string{"status": "deleted"})
}

// --- Model Catalog ---

// ListModels returns the cached model catalog for a provider.
// @Summary List available models for a provider
// @Param provider path string true "Provider name"
// @Param type query string false "Filter by model type (embedding or generative)"
// @Success 200 {array} ProviderSupportedModel
// @Failure 401 {object} apperror.Error
// @Router /providers/{provider}/models [get]
func (h *Handler) ListModels(c *echo.Context) error {
	provider := ProviderType(c.Param("provider"))

	var modelType *ModelType
	if mt := c.QueryParam("type"); mt != "" {
		t := ModelType(mt)
		modelType = &t
	}

	models, err := h.catalog.ListModels(c.Request().Context(), provider, modelType)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, models)
}

// ListAllModels returns the cached model catalog across all providers.
// @Summary List all available LLM models
// @Tags providers
// @Produce json
// @Param type query string false "Filter by model type (embedding or generative)"
// @Success 200 {array} ProviderSupportedModel
// @Failure 401 {object} apperror.Error
// @Router /v1/models [get]
func (h *Handler) ListAllModels(c *echo.Context) error {
	var modelType *ModelType
	if mt := c.QueryParam("type"); mt != "" {
		t := ModelType(mt)
		modelType = &t
	}

	models, err := h.catalog.ListAllModels(c.Request().Context(), modelType)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, models)
}

// ListPricing returns all global retail pricing rows (per provider and model,
// per-modality USD prices per 1M tokens). Read-only; pricing is managed by the
// internal sync.
// @Summary List global retail pricing
// @Success 200 {array} ProviderPricing
// @Failure 401 {object} apperror.Error
// @Router /pricing [get]
func (h *Handler) ListPricing(c *echo.Context) error {
	rows, err := h.repo.ListPricing(c.Request().Context())
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, rows)
}

// ListProviderDefinitions returns the set of supported LLM vendor definitions
// from the registry, in display order. Read-only: the registry is the single
// source of truth for the selectable vendors and their wire/auth/config
// metadata.
// @Summary List supported provider (vendor) definitions
// @Tags providers
// @Produce json
// @Success 200 {array} ProviderDefinitionResponse
// @Failure 401 {object} apperror.Error
// @Router /provider-definitions [get]
func (h *Handler) ListProviderDefinitions(c *echo.Context) error {
	defs := h.registry.List()
	resp := make([]ProviderDefinitionResponse, 0, len(defs))
	for _, d := range defs {
		resp = append(resp, toProviderDefinitionResponse(d))
	}
	return c.JSON(http.StatusOK, resp)
}

// --- Usage & Cost Summary ---

// GetProjectUsageSummary returns aggregated token usage and estimated costs for a project.
// @Summary Get project LLM usage summary
// @Param projectId path string true "Project ID"
// @Param since query string false "Start time (RFC3339)"
// @Param until query string false "End time (RFC3339)"
// @Success 200 {object} UsageSummaryResponse
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /projects/{projectId}/usage [get]
func (h *Handler) GetProjectUsageSummary(c *echo.Context) error {
	projectID := c.Param("projectId")

	if err := h.creds.assertCallerOwnsProject(c.Request().Context(), projectID); err != nil {
		return err
	}

	since, until := parseTimeRange(c)
	rows, err := h.repo.GetProjectUsageSummary(c.Request().Context(), projectID, since, until)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, UsageSummaryResponse{
		Note: "Costs shown are estimates based on retail pricing and may not reflect your actual provider invoice.",
		Data: rows,
	})
}

// GetProjectBudget returns the project's position in both spending windows.
//
// It is the read side of the budget feature: the usage page renders the
// remaining budget and reset dates from it, the sidebar badge derives its state
// from it, and the gateway's "reset budget now" control re-reads it. The period
// arithmetic lives on the server (internal/budgetwindow), so gateway code never
// recomputes a week boundary that could disagree with what enforces the cap.
//
// @Summary Get project budget state
// @Description Returns the weekly and monthly spending windows for a project: cap, threshold, spend, remaining, percent used, period start/end and status (ok | warning | exhausted).
// @Tags projects
// @Produce json
// @Param projectId path string true "Project ID"
// @Success 200 {object} BudgetState
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Failure 404 {object} apperror.Error
// @Router /projects/{projectId}/usage/budget [get]
func (h *Handler) GetProjectBudget(c *echo.Context) error {
	projectID := c.Param("projectId")

	if err := h.creds.assertCallerOwnsProject(c.Request().Context(), projectID); err != nil {
		return err
	}

	state, err := h.usage.GetBudgetState(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, state)
}

// GetOrgUsageSummary returns aggregated token usage and estimated costs for an organization.
// @Summary Get org LLM usage summary
// @Param orgId path string true "Organization ID"
// @Param since query string false "Start time (RFC3339)"
// @Param until query string false "End time (RFC3339)"
// @Success 200 {object} UsageSummaryResponse
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /organizations/{orgId}/usage [get]
func (h *Handler) GetOrgUsageSummary(c *echo.Context) error {
	orgID := c.Param("orgId")

	ctx := c.Request().Context()
	if err := assertCallerOwnsOrg(ctx, h.repo, orgID); err != nil {
		return err
	}

	since, until := parseTimeRange(c)
	rows, err := h.repo.GetOrgUsageSummary(ctx, orgID, since, until)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, UsageSummaryResponse{
		Note: "Costs shown are estimates based on retail pricing and may not reflect your actual provider invoice.",
		Data: rows,
	})
}

// GetProjectUsageTimeSeries returns time-bucketed usage for a project.
// @Summary Get project LLM usage time series
// @Param projectId path string true "Project ID"
// @Param granularity query string false "Bucket size: day (default), week, or month"
// @Param since query string false "Start time (RFC3339)"
// @Param until query string false "End time (RFC3339)"
// @Success 200 {object} UsageTimeSeriesResponse
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /projects/{projectId}/usage/timeseries [get]
func (h *Handler) GetProjectUsageTimeSeries(c *echo.Context) error {
	projectID := c.Param("projectId")

	if err := h.creds.assertCallerOwnsProject(c.Request().Context(), projectID); err != nil {
		return err
	}

	granularity := c.QueryParam("granularity")
	since, until := parseTimeRange(c)
	rows, err := h.repo.GetProjectUsageTimeSeries(c.Request().Context(), projectID, granularity, since, until)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, UsageTimeSeriesResponse{
		Note: "Costs shown are estimates based on retail pricing and may not reflect your actual provider invoice.",
		Data: rows,
	})
}

// GetProjectUsageByAgent returns a project's usage broken down by the agent
// that caused it.
// @Summary Get project LLM usage by agent
// @Description Aggregates token counts and estimated cost per agent for a range. Spend that no agent run produced (direct API and embedding calls) is returned as a row with an empty agentId/agentName, so the rows always add up to the project total.
// @Param projectId path string true "Project ID"
// @Param since query string false "Start time (RFC3339)"
// @Param until query string false "End time (RFC3339)"
// @Success 200 {object} UsageByAgentResponse
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /projects/{projectId}/usage/by-agent [get]
func (h *Handler) GetProjectUsageByAgent(c *echo.Context) error {
	projectID := c.Param("projectId")

	if err := h.creds.assertCallerOwnsProject(c.Request().Context(), projectID); err != nil {
		return err
	}

	since, until := parseTimeRange(c)
	rows, err := h.repo.GetProjectUsageByAgent(c.Request().Context(), projectID, since, until)
	if err != nil {
		return err
	}

	// The run total is the sum of the per-agent counts: agent groups partition
	// runs (a run has exactly one agent), and the unattributed bucket has none.
	var runCount int64
	for _, row := range rows {
		runCount += row.RunCount
	}

	return c.JSON(http.StatusOK, UsageByAgentResponse{
		Note:     usageNote,
		Data:     rows,
		RunCount: runCount,
	})
}

// GetProjectUsageRuns returns the project's per-run cost log.
// @Summary List project agent runs with cost
// @Description One row per agent run that recorded usage in the range, most recent activity first, with token counts, event count and estimated cost. Runs that spent nothing are absent. limit defaults to 50 and is capped at 200; offset pages through the ordered list.
// @Param projectId path string true "Project ID"
// @Param since query string false "Start time (RFC3339)"
// @Param until query string false "End time (RFC3339)"
// @Param agentId query string false "Only runs of this agent"
// @Param limit query int false "Page size (default 50, max 200)"
// @Param offset query int false "Rows to skip"
// @Success 200 {object} UsageRunListResponse
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /projects/{projectId}/usage/runs [get]
func (h *Handler) GetProjectUsageRuns(c *echo.Context) error {
	projectID := c.Param("projectId")

	if err := h.creds.assertCallerOwnsProject(c.Request().Context(), projectID); err != nil {
		return err
	}

	since, until := parseTimeRange(c)
	limit, offset := parseUsagePaging(c)
	scope := usageRunScope{
		projectID: projectID,
		agentID:   c.QueryParam("agentId"),
		since:     since,
		until:     until,
	}

	ctx := c.Request().Context()
	rows, err := h.repo.GetProjectUsageRuns(ctx, scope, limit, offset)
	if err != nil {
		return err
	}
	total, err := h.repo.CountProjectUsageRuns(ctx, scope)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, UsageRunListResponse{
		Note:   usageNote,
		Data:   rows,
		Total:  total,
		Limit:  limit,
		Offset: offset,
	})
}

// usageNote is the disclaimer every usage response carries: the figures are
// retail-price estimates, never a provider invoice.
const usageNote = "Costs shown are estimates based on retail pricing and may not reflect your actual provider invoice."

// parseUsagePaging reads limit/offset for the run log. limit defaults to 50 and
// anything outside [1, 200] is clamped rather than rejected, so a hand-edited
// URL degrades instead of erroring; a negative offset is treated as 0.
func parseUsagePaging(c *echo.Context) (limit, offset int) {
	limit = 50
	if raw := c.QueryParam("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = min(n, 200)
		}
	}
	if raw := c.QueryParam("offset"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			offset = n
		}
	}
	return limit, offset
}

// GetOrgUsageTimeSeries returns time-bucketed usage for an organization.
// @Summary Get org LLM usage time series
// @Param orgId path string true "Organization ID"
// @Param granularity query string false "Bucket size: day (default), week, or month"
// @Param since query string false "Start time (RFC3339)"
// @Param until query string false "End time (RFC3339)"
// @Success 200 {object} UsageTimeSeriesResponse
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /organizations/{orgId}/usage/timeseries [get]
func (h *Handler) GetOrgUsageTimeSeries(c *echo.Context) error {
	orgID := c.Param("orgId")

	ctx := c.Request().Context()
	if err := assertCallerOwnsOrg(ctx, h.repo, orgID); err != nil {
		return err
	}

	granularity := c.QueryParam("granularity")
	since, until := parseTimeRange(c)
	rows, err := h.repo.GetOrgUsageTimeSeries(ctx, orgID, granularity, since, until)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, UsageTimeSeriesResponse{
		Note: "Costs shown are estimates based on retail pricing and may not reflect your actual provider invoice.",
		Data: rows,
	})
}

// --- Project Pricing Overrides ---

// UpsertProjectPricingOverridesRequest is the request body for upserting a
// project pricing override. Prices are in USD per 1 million tokens.
type UpsertProjectPricingOverridesRequest struct {
	Provider ProviderType `json:"provider"`
	// ProviderSlug identifies the provider instance. When empty, Provider is
	// used as the slug (the default instance).
	ProviderSlug    string  `json:"providerSlug,omitempty"`
	Model           string  `json:"model"`
	TextInputPrice  float64 `json:"textInputPrice"`
	ImageInputPrice float64 `json:"imageInputPrice"`
	VideoInputPrice float64 `json:"videoInputPrice"`
	AudioInputPrice float64 `json:"audioInputPrice"`
	OutputPrice     float64 `json:"outputPrice"`
}

// ListProjectPricingOverrides returns all pricing overrides for a project.
// @Summary List project pricing overrides
// @Param projectId path string true "Project ID"
// @Success 200 {array} ProjectCustomPricing
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /projects/{projectId}/pricing-overrides [get]
func (h *Handler) ListProjectPricingOverrides(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.ErrBadRequest.WithMessage("projectId is required")
	}

	if err := h.creds.assertCallerOwnsProject(c.Request().Context(), projectID); err != nil {
		return err
	}

	overrides, err := h.repo.ListProjectCustomPricing(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, overrides)
}

// UpsertProjectPricingOverrides creates or updates a pricing override for a project.
// @Summary Upsert a project pricing override
// @Param projectId path string true "Project ID"
// @Param body body UpsertProjectPricingOverridesRequest true "Pricing override (USD per 1M tokens)"
// @Success 200 {object} ProjectCustomPricing
// @Failure 400 {object} apperror.Error
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /projects/{projectId}/pricing-overrides [put]
func (h *Handler) UpsertProjectPricingOverrides(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.ErrBadRequest.WithMessage("projectId is required")
	}

	var req UpsertProjectPricingOverridesRequest
	if err := c.Bind(&req); err != nil {
		return apperror.ErrBadRequest.WithMessage("invalid request body")
	}
	if req.Provider == "" {
		return apperror.ErrBadRequest.WithMessage("provider is required")
	}
	if req.Model == "" {
		return apperror.ErrBadRequest.WithMessage("model is required")
	}

	if err := h.creds.assertCallerOwnsProject(c.Request().Context(), projectID); err != nil {
		return err
	}

	entry := &ProjectCustomPricing{
		ProjectID:       projectID,
		Provider:        req.Provider,
		ProviderSlug:    ProviderSlug(firstNonEmpty(req.ProviderSlug, string(req.Provider))),
		Model:           req.Model,
		TextInputPrice:  req.TextInputPrice,
		ImageInputPrice: req.ImageInputPrice,
		VideoInputPrice: req.VideoInputPrice,
		AudioInputPrice: req.AudioInputPrice,
		OutputPrice:     req.OutputPrice,
	}
	if err := h.repo.UpsertProjectCustomPricing(c.Request().Context(), entry); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, entry)
}

// DeleteProjectPricingOverride removes a pricing override from a project.
// @Summary Delete a project pricing override
// @Param projectId path string true "Project ID"
// @Param provider path string true "Provider name (google, google-vertex, openai, or deepseek)"
// @Param model path string true "Model name"
// @Success 200 {object} map[string]string
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /projects/{projectId}/pricing-overrides/{provider}/{model} [delete]
func (h *Handler) DeleteProjectPricingOverride(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.ErrBadRequest.WithMessage("projectId is required")
	}
	provider := ProviderType(c.Param("provider"))
	model := c.Param("model")
	if provider == "" || model == "" {
		return apperror.ErrBadRequest.WithMessage("provider and model are required")
	}

	if err := h.creds.assertCallerOwnsProject(c.Request().Context(), projectID); err != nil {
		return err
	}

	if err := h.repo.DeleteProjectCustomPricing(c.Request().Context(), projectID, string(provider), model); err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]string{"status": "deleted"})
}

// GetOrgUsageByProject returns aggregated usage for an org broken down by project.
// @Summary Get org LLM usage by project
// @Param orgId path string true "Organization ID"
// @Param since query string false "Start time (RFC3339)"
// @Param until query string false "End time (RFC3339)"
// @Success 200 {object} OrgUsageByProjectResponse
// @Failure 401 {object} apperror.Error
// @Failure 403 {object} apperror.Error
// @Router /organizations/{orgId}/usage/by-project [get]
func (h *Handler) GetOrgUsageByProject(c *echo.Context) error {
	orgID := c.Param("orgId")

	ctx := c.Request().Context()
	if err := assertCallerOwnsOrg(ctx, h.repo, orgID); err != nil {
		return err
	}

	since, until := parseTimeRange(c)
	rows, err := h.repo.GetOrgUsageByProject(ctx, orgID, since, until)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, OrgUsageByProjectResponse{
		Note: "Costs shown are estimates based on retail pricing and may not reflect your actual provider invoice.",
		Data: rows,
	})
}

// UsageSummaryResponse wraps usage rows with a note that costs are estimates.
type UsageSummaryResponse struct {
	Note string            `json:"note"`
	Data []UsageSummaryRow `json:"data"`
}

// UsageTimeSeriesResponse wraps time-series rows with a disclaimer note.
type UsageTimeSeriesResponse struct {
	Note string               `json:"note"`
	Data []UsageTimeSeriesRow `json:"data"`
}

// UsageByAgentResponse wraps the per-agent breakdown. RunCount is the total
// number of runs behind the rows (the sum of the per-agent counts) so a caller
// gets the project's run count without a second request.
type UsageByAgentResponse struct {
	Note     string            `json:"note"`
	Data     []UsageByAgentRow `json:"data"`
	RunCount int64             `json:"runCount"`
}

// UsageRunListResponse wraps one page of the per-run cost log together with the
// total row count for the same filter, which is what the page header and the
// "older" link need.
type UsageRunListResponse struct {
	Note   string        `json:"note"`
	Data   []UsageRunRow `json:"data"`
	Total  int           `json:"total"`
	Limit  int           `json:"limit"`
	Offset int           `json:"offset"`
}

// OrgUsageByProjectResponse wraps per-project rows with a disclaimer note.
type OrgUsageByProjectResponse struct {
	Note string                 `json:"note"`
	Data []OrgUsageByProjectRow `json:"data"`
}

// parseTimeRange extracts optional ?since= and ?until= query params.
// firstNonEmpty returns the first non-empty string.
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func parseTimeRange(c *echo.Context) (since, until *time.Time) {
	if s := c.QueryParam("since"); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			since = &t
		}
	}
	if u := c.QueryParam("until"); u != "" {
		if t, err := time.Parse(time.RFC3339, u); err == nil {
			until = &t
		}
	}
	return since, until
}

// TestProjectProviderResponse is the response body for the project provider test endpoint.
// Identical shape to TestProviderResponse but scoped to a project's credential config.
type TestProjectProviderResponse = TestProviderResponse

// testProjectProviderRequest is the OPTIONAL JSON body accepted by
// TestProjectProvider. When omitted (or when Model is empty), the endpoint runs
// the existing generate-then-embed test on the credential's configured models.
// When Model is set, the endpoint tests exactly that model; ModelType selects
// the test path ("generative" is the default, "embedding" runs the embed test).
type testProjectProviderRequest struct {
	Model     string `json:"model"`
	ModelType string `json:"modelType"`
}

// TestProjectProvider sends a live test call using a project's configured
// provider credentials. An optional JSON body ({model, modelType}) selects an
// explicit model to test instead of the credential's configured model.
// @Summary Test a project provider with a live generate call
// @Param projectId path string true "Project ID"
// @Param provider path string true "Provider name"
// @Param body body testProjectProviderRequest false "Optional model override"
// @Success 200 {object} TestProjectProviderResponse
// @Failure 400 {object} apperror.Error
// @Failure 401 {object} apperror.Error
// @Router /projects/{projectId}/providers/{provider}/test [post]
func (h *Handler) TestProjectProvider(c *echo.Context) error {
	projectID := c.Param("projectId")
	providerParam := c.Param("provider")
	p := ProviderType(providerParam)

	// fail is this handler's single apperror Style A call site: the lint
	// ratchet counts `.WithMessage` chains, so every bad-request path funnels
	// through here instead of chaining inline.
	fail := func(msg string) error { return apperror.ErrBadRequest.WithMessage(msg) }

	// Optional body: lets callers test an explicit model (generative or
	// embedding) rather than the credential's configured model. An empty body
	// (or an empty model) leaves behaviour byte-for-byte unchanged.
	var req testProjectProviderRequest
	if err := c.Bind(&req); err != nil {
		return fail("invalid request body")
	}
	if req.ModelType != "" &&
		req.ModelType != string(ModelTypeGenerative) &&
		req.ModelType != string(ModelTypeEmbedding) {
		return fail("invalid modelType: must be \"generative\" or \"embedding\"")
	}

	// Enforce project ownership before resolving credentials: the caller must
	// own the project whose provider credentials drive this outbound test call.
	// Ownership is derived from real org membership (see assertCallerOwnsProject).
	ctx := c.Request().Context()
	if err := h.creds.assertCallerOwnsProject(ctx, projectID); err != nil {
		return err
	}
	ctx = auth.ContextWithProjectID(ctx, projectID)

	if err := h.networkDisabledErr(); err != nil {
		return err
	}

	cred, err := h.creds.Resolve(ctx, p)
	if err != nil {
		return fail("failed to resolve credentials: " + err.Error())
	}
	if cred == nil {
		return fail("no credentials configured for provider " + providerParam + " on project " + projectID)
	}

	start := time.Now()

	// Explicit model override: run only the requested test path.
	if req.Model != "" && req.ModelType == string(ModelTypeEmbedding) {
		embModel, embErr := h.catalog.TestEmbedForModel(ctx, p, cred, req.Model)
		if embErr != nil {
			return fail("provider test failed: " + embErr.Error())
		}
		return c.JSON(http.StatusOK, TestProjectProviderResponse{
			Provider:       providerParam,
			Model:          req.Model,
			EmbeddingModel: embModel,
			EmbeddingOK:    embModel != "not supported",
			LatencyMs:      time.Since(start).Milliseconds(),
		})
	}

	if req.Model != "" {
		// Generative override (also the default when modelType is omitted).
		reply, genErr := h.catalog.TestGenerateForModel(ctx, p, cred, req.Model)
		if genErr != nil {
			return fail("provider test failed: " + genErr.Error())
		}
		return c.JSON(http.StatusOK, TestProjectProviderResponse{
			Provider:  providerParam,
			Model:     req.Model,
			Reply:     reply,
			LatencyMs: time.Since(start).Milliseconds(),
		})
	}

	// No body / empty model: existing behaviour unchanged.
	model, reply, err := h.catalog.TestGenerate(ctx, p, cred)
	if err != nil {
		return fail("provider test failed: " + err.Error())
	}

	embModel, embErr := h.catalog.TestEmbed(ctx, p, cred)
	resp := TestProjectProviderResponse{
		Provider:  providerParam,
		Model:     model,
		Reply:     reply,
		LatencyMs: time.Since(start).Milliseconds(),
	}
	if embErr != nil {
		resp.EmbeddingError = embErr.Error()
	} else {
		resp.EmbeddingModel = embModel
		resp.EmbeddingOK = embModel != "not supported"
	}

	return c.JSON(http.StatusOK, resp)
}

// TestProviderResponse is the response body for the provider test endpoint.
type TestProviderResponse struct {
	Provider       string `json:"provider"`
	Model          string `json:"model"`
	Reply          string `json:"reply"`
	LatencyMs      int64  `json:"latencyMs"`
	EmbeddingModel string `json:"embeddingModel,omitempty"`
	EmbeddingOK    bool   `json:"embeddingOk"`
	EmbeddingError string `json:"embeddingError,omitempty"`
}

// TestProvider sends a live "hello" generate call to verify provider credentials work end-to-end.
// @Summary Test a provider with a live generate call
// @Param provider path string true "Provider name (google, google-vertex, openai, or deepseek)"
// @Param projectId query string false "Project ID for credential resolution"
// @Param orgId query string false "Org ID for credential resolution"
// @Success 200 {object} TestProviderResponse
// @Failure 400 {object} apperror.Error
// @Failure 401 {object} apperror.Error
// @Router /providers/{provider}/test [post]
func (h *Handler) TestProvider(c *echo.Context) error {
	providerParam := c.Param("provider")
	if providerParam != string(ProviderGoogleAI) &&
		providerParam != string(ProviderVertexAI) &&
		providerParam != string(ProviderOpenAI) &&
		providerParam != string(ProviderDeepSeek) {
		return apperror.ErrBadRequest.WithMessage("provider must be google, google-vertex, openai, or deepseek")
	}
	p := ProviderType(providerParam)

	ctx := c.Request().Context()
	if projectID := c.QueryParam("projectId"); projectID != "" {
		// Enforce project ownership before resolving credentials (mirrors
		// TestProjectProvider). Ownership is derived from real org membership.
		if err := h.creds.assertCallerOwnsProject(ctx, projectID); err != nil {
			return err
		}
		ctx = auth.ContextWithProjectID(ctx, projectID)
	}
	// The ?orgId query param is intentionally not injected into the auth context:
	// credential resolution is project-scoped only (org-level config is
	// deprecated), so writing a request-controlled org into the context would be
	// an untrusted-org injection with no effect (issue #841 sibling audit).

	if err := h.networkDisabledErr(); err != nil {
		return err
	}

	cred, err := h.creds.Resolve(ctx, p)
	if err != nil {
		return apperror.ErrBadRequest.WithMessage("failed to resolve credentials: " + err.Error())
	}
	if cred == nil {
		return apperror.ErrBadRequest.WithMessage("no credentials configured for provider " + providerParam)
	}

	start := time.Now()
	model, reply, err := h.catalog.TestGenerate(ctx, p, cred)
	if err != nil {
		return apperror.ErrBadRequest.WithMessage("provider test failed: " + err.Error())
	}

	embModel, embErr := h.catalog.TestEmbed(ctx, p, cred)
	resp := TestProviderResponse{
		Provider:  providerParam,
		Model:     model,
		Reply:     reply,
		LatencyMs: time.Since(start).Milliseconds(),
	}
	if embErr != nil {
		resp.EmbeddingError = embErr.Error()
	} else {
		resp.EmbeddingModel = embModel
		resp.EmbeddingOK = embModel != "not supported"
	}

	return c.JSON(http.StatusOK, resp)
}

// GetCurrentUserUsageSummary returns aggregated LLM usage for the authenticated user.
// @Summary Get current user LLM usage summary
// @Param since query string false "Start time (RFC3339)"
// @Param until query string false "End time (RFC3339)"
// @Success 200 {object} UsageSummaryResponse
// @Failure 401 {object} apperror.Error
// @Router /users/me/usage [get]
func (h *Handler) GetCurrentUserUsageSummary(c *echo.Context) error {
	user := auth.MustGetUser(c)

	since, until := parseTimeRange(c)
	rows, err := h.repo.GetUserUsageSummary(c.Request().Context(), user.ID, since, until)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, UsageSummaryResponse{
		Note: "Costs shown are estimates based on retail pricing and may not reflect your actual provider invoice.",
		Data: rows,
	})
}

// GetCurrentUserUsageTimeSeries returns time-bucketed LLM usage for the authenticated user.
// @Summary Get current user LLM usage time series
// @Param since query string false "Start time (RFC3339)"
// @Param until query string false "End time (RFC3339)"
// @Param granularity query string false "Bucket size: day (default), week, month"
// @Success 200 {object} UsageTimeSeriesResponse
// @Failure 401 {object} apperror.Error
// @Router /users/me/usage/timeseries [get]
func (h *Handler) GetCurrentUserUsageTimeSeries(c *echo.Context) error {
	user := auth.MustGetUser(c)

	granularity := c.QueryParam("granularity")
	since, until := parseTimeRange(c)
	rows, err := h.repo.GetUserUsageTimeSeries(c.Request().Context(), user.ID, granularity, since, until)
	if err != nil {
		return err
	}

	return c.JSON(http.StatusOK, UsageTimeSeriesResponse{
		Note: "Costs shown are estimates based on retail pricing and may not reflect your actual provider invoice.",
		Data: rows,
	})
}
