package agents

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
)

// WorkItemHeadDTO is the response projection of a work item's HEAD.
type WorkItemHeadDTO struct {
	ProjectID   string `json:"projectId"`
	CanonicalID string `json:"canonicalId"`
	Type        string `json:"type"`
	Key         string `json:"key"`
	Status      string `json:"status"`
	Assignee    string `json:"assignee"`
	Version     int    `json:"version"`
}

// WorkItemActionDTO is the response for a human action on a work item.
type WorkItemActionDTO struct {
	Item      *WorkItemHeadDTO `json:"item"`
	Round     int              `json:"round,omitempty"`
	Escalated bool             `json:"escalated,omitempty"`
	RunID     string           `json:"runId,omitempty"`
}

// RequestChangesWorkItemDTO is the request body for request-changes.
type RequestChangesWorkItemDTO struct {
	// Feedback is required (non-empty) review feedback recorded as a new round.
	Feedback string `json:"feedback"`
}

// UnblockWorkItemDTO is the request body for unblock.
type UnblockWorkItemDTO struct {
	Note string `json:"note"`
}

// ReassignWorkItemDTO is the request body for reassign. An empty assignee
// clears the lane (any listener may claim).
type ReassignWorkItemDTO struct {
	Assignee string `json:"assignee"`
}

// AddWorkItemCommentDTO is the request body for adding a durable comment.
type AddWorkItemCommentDTO struct {
	// Body is required (non-empty) comment text recorded as a durable note.
	Body string `json:"body"`
}

// UpdateWorkItemStatusDTO is the request body for the set-status action.
type UpdateWorkItemStatusDTO struct {
	// Status is the exact work status to set (must be non-empty).
	Status string `json:"status"`
}

// WorkItemDTO is the board-card projection returned by the list endpoint: the
// work object's HEAD joined to its latest run's execution status, plus the
// derived unroutable flag.
type WorkItemDTO struct {
	ProjectID   string `json:"projectId"`
	CanonicalID string `json:"canonicalId"`
	Type        string `json:"type"`
	// Name is the HEAD's first-class human title (the `name` column), empty when
	// the object has none. Ref is the display-only "#<12 hex>" identity.
	Name                  string `json:"name"`
	Ref                   string `json:"ref"`
	Key                   string `json:"key"`
	Status                string `json:"status"`
	Assignee              string `json:"assignee"`
	Version               int    `json:"version"`
	NeedsReview           bool   `json:"needsReview"`
	UpdatedAt             string `json:"updatedAt"`
	LatestRunStatus       string `json:"latestRunStatus,omitempty"`
	LatestRunFailureClass string `json:"latestRunFailureClass,omitempty"`
	LatestRunID           string `json:"latestRunId,omitempty"`
	LatestRunAgentName    string `json:"latestRunAgentName,omitempty"`
	// LatestRunQueued is true while the latest run waits for a worker (the run
	// is queued and no worker has claimed its newest dispatch job), and
	// LatestRunAgeSeconds is how long that run has existed. Together they are
	// the difference between "queued · 49m" (a backlog draining) and a stuck
	// item; the card cannot infer either from LatestRunStatus, which reads
	// "submitted" for both.
	LatestRunQueued     bool `json:"latestRunQueued"`
	LatestRunAgeSeconds int  `json:"latestRunAgeSeconds"`
	IsWorking           bool `json:"isWorking"`
	// ClaimedByRunID/ClaimedByAgentName name the run and agent holding the
	// item's work claim. A claim is execution ownership, not the routing lane:
	// Assignee says who should pick the item up, these say who has it now.
	ClaimedByRunID     string `json:"claimedByRunId,omitempty"`
	ClaimedByAgentName string `json:"claimedByAgentName,omitempty"`
	ClaimedAt          string `json:"claimedAt,omitempty"`
	ClaimExpiresAt     string `json:"claimExpiresAt,omitempty"`
	NextRunAt          string `json:"nextRunAt,omitempty"`
	RunCount           int    `json:"runCount"`
	Blocked            bool   `json:"blocked"`
	BlockReason        string `json:"blockReason,omitempty"`
	BlockFailureClass  string `json:"blockFailureClass,omitempty"`
	BlockedAt          string `json:"blockedAt,omitempty"`
	Unroutable         bool   `json:"unroutable"`
	// Stalled marks a ready item with no live run and no pending job for longer
	// than the stall threshold; StalledReason carries the last diagnostic
	// (issue #1438).
	Stalled       bool   `json:"stalled"`
	StalledReason string `json:"stalledReason,omitempty"`
	// Properties is the HEAD's property bag, so a card can render the same
	// excerpt the objects page renders without a second fetch.
	Properties map[string]any `json:"properties,omitempty"`
}

// toWorkItemDTO maps a work item to its wire projection. includeProperties
// decides whether the HEAD's property bag rides along: a card excerpt needs it,
// a bulk run→item join does not (the bag can hold a full body of text).
func toWorkItemDTO(it *graph.WorkItem, includeProperties bool) *WorkItemDTO {
	if it == nil {
		return nil
	}
	dto := &WorkItemDTO{
		ProjectID:             it.ProjectID,
		CanonicalID:           it.CanonicalID,
		Type:                  it.Type,
		Ref:                   it.Ref,
		Key:                   it.Key,
		Status:                it.Status,
		Assignee:              it.Assignee,
		Version:               it.Version,
		NeedsReview:           it.NeedsReview,
		UpdatedAt:             it.UpdatedAt.Format(time.RFC3339),
		LatestRunStatus:       it.LatestRunStatus,
		LatestRunFailureClass: it.LatestRunFailureClass,
		LatestRunID:           it.LatestRunID,
		LatestRunAgentName:    it.LatestRunAgentName,
		LatestRunQueued:       it.LatestRunQueued,
		LatestRunAgeSeconds:   it.LatestRunAgeSeconds,
		IsWorking:             it.IsWorking,
		ClaimedByRunID:        it.ClaimedByRunID,
		ClaimedByAgentName:    it.ClaimedByAgentName,
		ClaimedAt:             formatTimePtr(it.ClaimedAt),
		ClaimExpiresAt:        formatTimePtr(it.ClaimExpiresAt),
		RunCount:              it.RunCount,
		Blocked:               it.Blocked,
		BlockReason:           it.BlockReason,
		BlockFailureClass:     it.BlockFailureClass,
		Unroutable:            it.Unroutable,
		Stalled:               it.Stalled,
		StalledReason:         it.StalledReason,
		NextRunAt:             formatTimePtr(it.NextRunAt),
		BlockedAt:             formatTimePtr(it.BlockedAt),
	}
	if includeProperties {
		dto.Properties = it.Properties
	}
	if it.Name != nil {
		dto.Name = *it.Name
	}
	return dto
}

func formatTimePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

// WorkItemRunDTO is a compact run summary in the work-item detail response.
// AgentName, StepCount, MaxSteps and DurationMs are what make the drawer's run
// history legible: which agent ran, how far it got against its limit, and how
// long it took. They come from the run's preloaded Agent relation and its own
// columns, so no extra query is issued.
type WorkItemRunDTO struct {
	ID           string         `json:"id"`
	AgentName    string         `json:"agentName,omitempty"`
	Status       string         `json:"status"`
	StartedAt    time.Time      `json:"startedAt"`
	CompletedAt  *time.Time     `json:"completedAt"`
	DurationMs   *int           `json:"durationMs,omitempty"`
	StepCount    int            `json:"stepCount"`
	MaxSteps     *int           `json:"maxSteps,omitempty"`
	ErrorMessage *string        `json:"errorMessage,omitempty"`
	FailureClass *string        `json:"failureClass,omitempty"`
	Summary      map[string]any `json:"summary,omitempty"`
}

// toWorkItemRunDTO maps one run row onto the drawer's compact projection.
func toWorkItemRunDTO(run *AgentRun) WorkItemRunDTO {
	dto := WorkItemRunDTO{
		ID:           run.ID,
		Status:       string(run.Status),
		StartedAt:    run.StartedAt,
		CompletedAt:  run.CompletedAt,
		DurationMs:   run.DurationMs,
		StepCount:    run.StepCount,
		MaxSteps:     run.MaxSteps,
		ErrorMessage: run.ErrorMessage,
		FailureClass: run.FailureClass,
		Summary:      run.Summary,
	}
	if run.Agent != nil {
		dto.AgentName = run.Agent.Name
	}
	return dto
}

// WorkItemFeedbackDTO is a feedback round in the work-item detail response.
type WorkItemFeedbackDTO struct {
	Round     int    `json:"round"`
	Author    string `json:"author,omitempty"`
	Text      string `json:"text"`
	RunID     string `json:"runId,omitempty"`
	CreatedAt string `json:"createdAt"`
}

// WorkItemCommentDTO is a durable comment in the work-item detail response.
type WorkItemCommentDTO struct {
	ID        string `json:"id"`
	Author    string `json:"author,omitempty"`
	Body      string `json:"body"`
	ActorType string `json:"actorType,omitempty"`
	RunID     string `json:"runId,omitempty"`
	CreatedAt string `json:"createdAt"`
}

// WorkItemDetailDTO is the card-drawer projection: the work item joined to its
// feedback history, durable comments, and recent runs.
type WorkItemDetailDTO struct {
	Item     *WorkItemDTO          `json:"item"`
	Feedback []WorkItemFeedbackDTO `json:"feedback"`
	Comments []WorkItemCommentDTO  `json:"comments"`
	Runs     []WorkItemRunDTO      `json:"runs"`
}

// GetWorkItem handles GET /api/projects/:projectId/work-items/:canonicalId
//
// @Summary      Get a work item
// @Description  Returns one work item joined to its latest run, its feedback history, and its recent runs
// @Tags         agents
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Success      200 {object} APIResponse[WorkItemDetailDTO] "Work item detail"
// @Failure      404 {object} apperror.Error "Not found"
// @Router       /api/projects/{projectId}/work-items/{canonicalId} [get]
// @Security     bearerAuth
func (h *Handler) GetWorkItem(c *echo.Context) error {
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	detail, err := h.workActions.GetWorkItemDetail(c.Request().Context(), projectID, canonicalID)
	if err != nil {
		return err
	}
	dto := &WorkItemDetailDTO{
		Item:     toWorkItemDTO(detail.Item, true),
		Feedback: make([]WorkItemFeedbackDTO, 0, len(detail.Feedback)),
		Comments: make([]WorkItemCommentDTO, 0, len(detail.Comments)),
		Runs:     make([]WorkItemRunDTO, 0, len(detail.Runs)),
	}
	for _, fb := range detail.Feedback {
		if fb == nil {
			continue
		}
		fdto := WorkItemFeedbackDTO{Round: fb.Round, Text: fb.Text, CreatedAt: fb.CreatedAt.Format(time.RFC3339)}
		if fb.Author != nil {
			fdto.Author = *fb.Author
		}
		if fb.RunID != nil {
			fdto.RunID = *fb.RunID
		}
		dto.Feedback = append(dto.Feedback, fdto)
	}
	for _, cm := range detail.Comments {
		if cm == nil {
			continue
		}
		cdto := WorkItemCommentDTO{ID: cm.ID, Body: cm.Body, CreatedAt: cm.CreatedAt.Format(time.RFC3339)}
		if cm.Author != nil {
			cdto.Author = *cm.Author
		}
		if cm.ActorType != nil {
			cdto.ActorType = *cm.ActorType
		}
		if cm.RunID != nil {
			cdto.RunID = *cm.RunID
		}
		dto.Comments = append(dto.Comments, cdto)
	}
	for _, run := range detail.Runs {
		if run == nil {
			continue
		}
		dto.Runs = append(dto.Runs, toWorkItemRunDTO(run))
	}
	return c.JSON(http.StatusOK, SuccessResponse(dto))
}

// ListWorkItems handles GET /api/projects/:projectId/work-items
//
// @Summary      List work items
// @Description  Returns the board projection of board-enabled work items (object HEAD joined to latest run), newest first, with `limit` applied per object type. Filterable by status, type, or the agent definition currently working on them (`workingAgent`). Property bags are only included on request (`include=properties`): a board page renders a card excerpt from them, while a caller that only needs identities (a run→item join over 1000 items) should not pay for the full text.
// @Tags         agents
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        status query string false "Filter by work status"
// @Param        type query string false "Filter by object type"
// @Param        workingAgent query string false "Only items with a live run owned by this agent definition ID (newest first, a plain cap)"
// @Param        limit query int false "Max items per type (default 200, max 1000); 10 (max 100) when workingAgent is set"
// @Param        include query string false "Comma-separated extras; the only supported value is `properties` (the HEAD property bag, for a card excerpt)"
// @Success      200 {object} APIResponse[[]WorkItemDTO] "Work items"
// @Router       /api/projects/{projectId}/work-items [get]
// @Security     bearerAuth
func (h *Handler) ListWorkItems(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}
	includeProperties := false
	for _, want := range strings.Split(c.QueryParam("include"), ",") {
		if strings.TrimSpace(want) == "properties" {
			includeProperties = true
		}
	}
	ctx := c.Request().Context()

	// workingAgent selects the "currently executing" read: the items a single
	// agent definition owns a live run for. It is a different selector, not a
	// filter — the cap is per agent, so it keeps its own limit bounds.
	if agentDefinitionID := c.QueryParam("workingAgent"); agentDefinitionID != "" {
		limit := 10
		if v := c.QueryParam("limit"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				limit = min(n, 100)
			}
		}
		items, err := h.workActions.ListWorkItemsWorkingOn(ctx, projectID, agentDefinitionID, limit)
		if err != nil {
			return err
		}
		return h.writeWorkItems(c, items, includeProperties)
	}

	limit := 200
	if v := c.QueryParam("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = min(n, 1000)
		}
	}
	items, err := h.workActions.ListWorkItems(ctx, projectID, c.QueryParam("status"), c.QueryParam("type"), limit)
	if err != nil {
		return err
	}
	return h.writeWorkItems(c, items, includeProperties)
}

// writeWorkItems renders the work-item DTO list shared by every selector on
// GET /work-items.
func (h *Handler) writeWorkItems(c *echo.Context, items []*graph.WorkItem, includeProperties bool) error {
	out := make([]*WorkItemDTO, 0, len(items))
	for _, it := range items {
		out = append(out, toWorkItemDTO(it, includeProperties))
	}
	return c.JSON(http.StatusOK, SuccessResponse(out))
}

func toWorkItemHeadDTO(h *graph.WorkObjectHead) *WorkItemHeadDTO {
	if h == nil {
		return nil
	}
	return &WorkItemHeadDTO{
		ProjectID:   h.ProjectID,
		CanonicalID: h.CanonicalID,
		Type:        h.Type,
		Key:         h.Key,
		Status:      h.Status,
		Assignee:    h.Assignee,
		Version:     h.Version,
	}
}

func (h *Handler) workActionParams(c *echo.Context) (projectID, canonicalID string, err error) {
	projectID = c.Param("projectId")
	canonicalID = c.Param("canonicalId")
	if projectID == "" || canonicalID == "" {
		return "", "", apperror.NewBadRequest("projectId and canonicalId are required")
	}
	return projectID, canonicalID, nil
}

// ListBoardRuns handles GET /api/projects/:projectId/work-items/runs
//
// @Summary      List board runs
// @Description  Returns the project's object-driven (board/work) agent runs — kb.agent_runs rows with a non-null subject_object_id — newest first
// @Tags         agents
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        limit query int false "Max runs (default 50, max 500)"
// @Success      200 {object} APIResponse[[]AgentRunDTO] "Board runs"
// @Router       /api/projects/{projectId}/work-items/runs [get]
// @Security     bearerAuth
func (h *Handler) ListBoardRuns(c *echo.Context) error {
	projectID := c.Param("projectId")
	if projectID == "" {
		return apperror.NewBadRequest("projectId is required")
	}
	limit := 50
	if v := c.QueryParam("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = min(n, 500)
		}
	}
	runs, err := h.repo.ListBoardRunsByProjectID(c.Request().Context(), projectID, limit)
	if err != nil {
		return apperror.NewInternal("failed to list board runs", err)
	}
	out := make([]*AgentRunDTO, 0, len(runs))
	for _, run := range runs {
		out = append(out, run.ToDTO())
	}
	return c.JSON(http.StatusOK, SuccessResponse(out))
}

// ApproveWorkItem handles POST /api/projects/:projectId/work-items/:canonicalId/approve
//
// @Summary      Approve a work item
// @Description  Finalizes a work item in review: sets reviewed_by/reviewed_at, clears needs_review, and moves it to done
// @Tags         agents
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Success      200 {object} APIResponse[WorkItemActionDTO] "Approved"
// @Failure      404 {object} apperror.Error "Not found"
// @Failure      409 {object} apperror.Error "Not in review"
// @Router       /api/projects/{projectId}/work-items/{canonicalId}/approve [post]
// @Security     bearerAuth
func (h *Handler) ApproveWorkItem(c *echo.Context) error {
	user := auth.MustGetUser(c)
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	res, err := h.workActions.Approve(c.Request().Context(), projectID, canonicalID, user.ID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SuccessResponse(&WorkItemActionDTO{Item: toWorkItemHeadDTO(res.Head)}))
}

// RequestChangesWorkItem handles POST /api/projects/:projectId/work-items/:canonicalId/request-changes
//
// @Summary      Request changes on a work item
// @Description  Returns a work item in review to revision, records feedback, and enqueues a rework run (or escalates at the revision cap)
// @Tags         agents
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Param        body body RequestChangesWorkItemDTO true "Feedback"
// @Success      200 {object} APIResponse[WorkItemActionDTO] "Changes requested"
// @Failure      400 {object} apperror.Error "Empty feedback"
// @Failure      409 {object} apperror.Error "Not in review"
// @Router       /api/projects/{projectId}/work-items/{canonicalId}/request-changes [post]
// @Security     bearerAuth
func (h *Handler) RequestChangesWorkItem(c *echo.Context) error {
	user := auth.MustGetUser(c)
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	var dto RequestChangesWorkItemDTO
	if err := c.Bind(&dto); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}
	res, err := h.workActions.RequestChanges(c.Request().Context(), projectID, canonicalID, user.ID, dto.Feedback)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SuccessResponse(&WorkItemActionDTO{
		Item:      toWorkItemHeadDTO(res.Head),
		Round:     res.Round,
		Escalated: res.Escalated,
		RunID:     res.RunID,
	}))
}

// AddWorkItemComment handles POST /api/projects/:projectId/work-items/:canonicalId/comments
//
// @Summary      Comment on a work item
// @Description  Records a durable human comment on a work item (append-only; never transitions the item)
// @Tags         agents
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Param        body body AddWorkItemCommentDTO true "Comment"
// @Success      200 {object} APIResponse[WorkItemActionDTO] "Comment added"
// @Failure      400 {object} apperror.Error "Empty comment"
// @Failure      404 {object} apperror.Error "Not found"
// @Router       /api/projects/{projectId}/work-items/{canonicalId}/comments [post]
// @Security     bearerAuth
func (h *Handler) AddWorkItemComment(c *echo.Context) error {
	user := auth.MustGetUser(c)
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	var dto AddWorkItemCommentDTO
	if err := c.Bind(&dto); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}
	res, err := h.workActions.AddComment(c.Request().Context(), projectID, canonicalID, user.ID, dto.Body)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SuccessResponse(&WorkItemActionDTO{Item: toWorkItemHeadDTO(res.Head)}))
}

// RetryWorkItem handles POST /api/projects/:projectId/work-items/:canonicalId/retry
//
// @Summary      Retry a work item
// @Description  Returns a blocked work item to ready and enqueues it; also retries an unblocked item whose latest run is terminal with no live run
// @Tags         agents
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Success      200 {object} APIResponse[WorkItemActionDTO] "Retried"
// @Failure      409 {object} apperror.Error "Not blocked"
// @Router       /api/projects/{projectId}/work-items/{canonicalId}/retry [post]
// @Security     bearerAuth
func (h *Handler) RetryWorkItem(c *echo.Context) error {
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	res, err := h.workActions.Retry(c.Request().Context(), projectID, canonicalID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SuccessResponse(&WorkItemActionDTO{
		Item:  toWorkItemHeadDTO(res.Head),
		RunID: res.RunID,
	}))
}

// ContinueWorkItem handles POST /api/projects/:projectId/work-items/:canonicalId/continue
//
// @Summary      Continue a recoverably blocked work item
// @Description  Clears a step_limit or budget block and dispatches a continuation run; refuses while the project is over its spending cap
// @Tags         agents
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Success      200 {object} APIResponse[WorkItemActionDTO] "Continued"
// @Failure      409 {object} apperror.Error "Not continuable, or project over cap"
// @Router       /api/projects/{projectId}/work-items/{canonicalId}/continue [post]
// @Security     bearerAuth
func (h *Handler) ContinueWorkItem(c *echo.Context) error {
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	res, err := h.workActions.Continue(c.Request().Context(), projectID, canonicalID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SuccessResponse(&WorkItemActionDTO{
		Item:  toWorkItemHeadDTO(res.Head),
		RunID: res.RunID,
	}))
}

// UnblockWorkItem handles POST /api/projects/:projectId/work-items/:canonicalId/unblock
//
// @Summary      Unblock a work item
// @Description  Clears the durable block, resets the failure budget, and re-enqueues from the current status with an optional note
// @Tags         agents
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Success      200 {object} APIResponse[WorkItemActionDTO] "Unblocked"
// @Failure      409 {object} apperror.Error "Not blocked"
// @Router       /api/projects/{projectId}/work-items/{canonicalId}/unblock [post]
// @Security     bearerAuth
func (h *Handler) UnblockWorkItem(c *echo.Context) error {
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	var dto UnblockWorkItemDTO
	_ = c.Bind(&dto) // body is optional
	note := strings.TrimSpace(dto.Note)
	if note == "" {
		note = strings.TrimSpace(c.FormValue("note"))
	}
	res, err := h.workActions.Unblock(c.Request().Context(), projectID, canonicalID, note)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SuccessResponse(&WorkItemActionDTO{
		Item:  toWorkItemHeadDTO(res.Head),
		RunID: res.RunID,
	}))
}

// ClearWorkItemBlock handles POST /api/projects/:projectId/work-items/:canonicalId/clear-block
//
// @Summary      Clear a stale work-item block
// @Description  Removes a durable block without enqueuing a new run
// @Tags         agents
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Success      200 {object} APIResponse[WorkItemActionDTO] "Cleared"
// @Failure      409 {object} apperror.Error "Not blocked"
// @Router       /api/projects/{projectId}/work-items/{canonicalId}/clear-block [post]
// @Security     bearerAuth
func (h *Handler) ClearWorkItemBlock(c *echo.Context) error {
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	res, err := h.workActions.ClearBlock(c.Request().Context(), projectID, canonicalID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SuccessResponse(&WorkItemActionDTO{
		Item: toWorkItemHeadDTO(res.Head),
	}))
}

// ReassignWorkItem handles POST /api/projects/:projectId/work-items/:canonicalId/reassign
//
// @Summary      Reassign a work item
// @Description  Sets or clears the assignee of a work item (empty assignee clears it)
// @Tags         agents
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Param        body body ReassignWorkItemDTO true "Assignee"
// @Success      200 {object} APIResponse[WorkItemActionDTO] "Reassigned"
// @Failure      404 {object} apperror.Error "Not found"
// @Router       /api/projects/{projectId}/work-items/{canonicalId}/reassign [post]
// @Security     bearerAuth
func (h *Handler) ReassignWorkItem(c *echo.Context) error {
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	var dto ReassignWorkItemDTO
	if err := c.Bind(&dto); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}
	assignee := &dto.Assignee
	res, err := h.workActions.Reassign(c.Request().Context(), projectID, canonicalID, assignee)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SuccessResponse(&WorkItemActionDTO{Item: toWorkItemHeadDTO(res.Head)}))
}

// UpdateWorkItemStatus handles POST /api/projects/:projectId/work-items/:canonicalId/status
//
// @Summary      Set a work item status
// @Description  Sets a work item to an exact status (needs_review is set when the target is the review status)
// @Tags         agents
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Param        body body UpdateWorkItemStatusDTO true "Status"
// @Success      200 {object} APIResponse[WorkItemActionDTO] "Status set"
// @Failure      400 {object} apperror.Error "Empty or disallowed status"
// @Failure      403 {object} apperror.Error "Non-project member or missing agents:write scope"
// @Failure      404 {object} apperror.Error "Not found"
// @Failure      409 {object} apperror.Error "Conflict"
// @Router       /api/projects/{projectId}/work-items/{canonicalId}/status [post]
// @Security     bearerAuth
func (h *Handler) UpdateWorkItemStatus(c *echo.Context) error {
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	var dto UpdateWorkItemStatusDTO
	if err := c.Bind(&dto); err != nil {
		return apperror.NewBadRequest("invalid request body")
	}
	res, err := h.workActions.SetStatus(c.Request().Context(), projectID, canonicalID, dto.Status)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SuccessResponse(&WorkItemActionDTO{Item: toWorkItemHeadDTO(res.Head)}))
}

// CancelWorkItem handles POST /api/projects/:projectId/work-items/:canonicalId/cancel
//
// @Summary      Cancel a work item
// @Description  Closes a work item (cancelled, a terminal status distinct from blocked) and cancels any in-flight run
// @Tags         agents
// @Accept       json
// @Produce      json
// @Param        projectId path string true "Project ID"
// @Param        canonicalId path string true "Work item canonical ID"
// @Success      200 {object} APIResponse[WorkItemActionDTO] "Cancelled"
// @Failure      409 {object} apperror.Error "Already done"
// @Router       /api/projects/{projectId}/work-items/{canonicalId}/cancel [post]
// @Security     bearerAuth
func (h *Handler) CancelWorkItem(c *echo.Context) error {
	projectID, canonicalID, err := h.workActionParams(c)
	if err != nil {
		return err
	}
	res, err := h.workActions.Cancel(c.Request().Context(), projectID, canonicalID)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, SuccessResponse(&WorkItemActionDTO{Item: toWorkItemHeadDTO(res.Head)}))
}
