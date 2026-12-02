package main

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
)

// runStatusSubmitted is the canonical "enqueued, waiting for a worker" run
// status the work board branches on. The web-ui is a separate Go module and
// cannot import apps/server/pkg/runstatus, so the value is mirrored here. 00113
// renamed the old "queued" spelling to this, and a literal comparison against
// the old name silently matched nothing (issue #992).
const runStatusSubmitted = "submitted"

// WorkItem is one board card: a board-enabled work object (graph object) joined
// to its latest run's execution status. Mirrors the server's WorkItemDTO.
type WorkItem struct {
	ProjectID   string `json:"projectId"`
	CanonicalID string `json:"canonicalId"`
	Type        string `json:"type"`
	// Name is the object's first-class human title; empty when it has none.
	Name string `json:"name"`
	// Ref is the display-only "#<12 hex>" identity derived from the canonical id.
	Ref         string         `json:"ref"`
	Key         string         `json:"key"`
	Status      string         `json:"status"`
	Assignee    string         `json:"assignee"`
	Version     int            `json:"version"`
	NeedsReview bool           `json:"needsReview"`
	UpdatedAt   string         `json:"updatedAt"`
	Properties  map[string]any `json:"properties"`

	LatestRunStatus       string `json:"latestRunStatus"`
	LatestRunFailureClass string `json:"latestRunFailureClass"`
	LatestRunID           string `json:"latestRunId"`
	LatestRunAgentName    string `json:"latestRunAgentName,omitempty"`
	IsWorking             bool   `json:"isWorking"`
	NextRunAt             string `json:"nextRunAt,omitempty"`
	RunCount              int    `json:"runCount"`
	Blocked               bool   `json:"blocked"`
	BlockReason           string `json:"blockReason,omitempty"`
	BlockedAt             string `json:"blockedAt,omitempty"`

	Unroutable bool `json:"unroutable"`
	// Stalled is the server's verdict for an item nobody is working on: ready,
	// no live run, no pending job, past the stall threshold. StalledReason is
	// the last diagnostic (latest run status/failure class). Never re-derived
	// here (issue #1438).
	Stalled       bool   `json:"stalled"`
	StalledReason string `json:"stalledReason,omitempty"`

	// LatestRunQueued is true while the latest run waits for a worker: the run
	// is queued and its dispatch job is still pending. A card cannot tell that
	// from "running" without it, and a queued item is exactly what looks hung.
	LatestRunQueued bool `json:"latestRunQueued"`
	// LatestRunAgeSeconds is how long the latest run has existed, queued or
	// executing. Paired with LatestRunQueued so the badge says "queued · 49m"
	// instead of repeating the status.
	LatestRunAgeSeconds int `json:"latestRunAgeSeconds"`
}

// AgentQueueStat is one dispatch queue's depth, reduced from the queue list for
// the board's readout. The board renders it as a strip so an operator can answer
// "is the agent busy or stopped?" with one look: waiting work with nothing
// processing is a stopped consumer, while the same wait with a run in flight is a
// queue doing its job.
type AgentQueueStat struct {
	Queue                string `json:"queue"`
	Pending              int    `json:"pending"`
	Processing           int    `json:"processing"`
	OldestPendingSeconds int    `json:"oldestPendingSeconds"`
	// Stalled is the server's starvation verdict for this queue: work is due and
	// nothing is processing it. Rendered as a warning; never re-derived here.
	Stalled bool `json:"stalled"`
}

// QueueStats fetches the project's dispatch queue depth. It reuses the queue
// list endpoint — the depth is already part of a queue's read — rather than a
// second route that would return the same numbers under a different name.
func (m *MemoryClient) QueueStats(ctx context.Context) ([]AgentQueueStat, error) {
	queues, err := m.ListAgentQueues(ctx, m.projectIDFor(ctx))
	if err != nil {
		return nil, err
	}
	out := make([]AgentQueueStat, 0, len(queues))
	for _, q := range queues {
		out = append(out, AgentQueueStat{
			Queue:                q.Name,
			Pending:              q.Pending,
			Processing:           q.Processing,
			OldestPendingSeconds: q.OldestPendingSeconds,
			Stalled:              q.Stalled,
		})
	}
	return out, nil
}

// WorkItemRun is a compact run summary in a work-item detail response. It
// mirrors the server's WorkItemRunDTO, including the fields the preview's run
// history needs to name the agent and show how far the run got.
type WorkItemRun struct {
	ID           string         `json:"id"`
	AgentName    string         `json:"agentName,omitempty"`
	Status       string         `json:"status"`
	StartedAt    string         `json:"startedAt"`
	CompletedAt  *string        `json:"completedAt"`
	DurationMs   *int           `json:"durationMs,omitempty"`
	StepCount    int            `json:"stepCount"`
	MaxSteps     *int           `json:"maxSteps,omitempty"`
	ErrorMessage *string        `json:"errorMessage"`
	FailureClass *string        `json:"failureClass"`
	Summary      map[string]any `json:"summary"`
}

// WorkItemFeedback is one append-only rework round.
type WorkItemFeedback struct {
	Round     int    `json:"round"`
	Author    string `json:"author"`
	Text      string `json:"text"`
	RunID     string `json:"runId"`
	CreatedAt string `json:"createdAt"`
}

// WorkItemComment is one append-only durable comment.
type WorkItemComment struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	Body      string `json:"body"`
	ActorType string `json:"actorType"`
	RunID     string `json:"runId"`
	CreatedAt string `json:"createdAt"`
}

// WorkItemDetail is the card-drawer payload: the item joined to its feedback
// history, durable comments, and recent runs.
type WorkItemDetail struct {
	Item     *WorkItem          `json:"item"`
	Feedback []WorkItemFeedback `json:"feedback"`
	Comments []WorkItemComment  `json:"comments"`
	Runs     []WorkItemRun      `json:"runs"`
}

// WorkItemAction is the response of a human action (approve/retry/etc).
type WorkItemAction struct {
	Item      *WorkItemActionItem `json:"item"`
	Round     int                 `json:"round,omitempty"`
	Escalated bool                `json:"escalated,omitempty"`
	RunID     string              `json:"runId,omitempty"`
}

// WorkItemActionItem is the HEAD projection returned by a work-item action.
type WorkItemActionItem struct {
	ProjectID   string `json:"projectId"`
	CanonicalID string `json:"canonicalId"`
	Type        string `json:"type"`
	Key         string `json:"key"`
	Status      string `json:"status"`
	Assignee    string `json:"assignee"`
	Version     int    `json:"version"`
}

// BoardRun is one object-driven (board/work) agent run, mirroring the server's
// AgentRunDTO for kb.agent_runs rows with a non-null subject_object_id. These
// are the runs the work reconciler created for Kanban tasks, surfaced alongside
// work items in the board's "recent runs" list.
type BoardRun struct {
	ID        string `json:"id"`
	AgentID   string `json:"agentId"`
	AgentName string `json:"agentName,omitempty"`
	// AgentDefinitionID is the agent definition the run executed under. It is
	// the run's own FK when set, else the runtime agent's (memory's ToDTO
	// falls back to the loaded Agent relation) — which is the id space every
	// agent filter and grouping in the UI uses, unlike AgentID (a runtime
	// kb.agents row).
	AgentDefinitionID string         `json:"agentDefinitionId,omitempty"`
	Status            string         `json:"status"`
	StartedAt         string         `json:"startedAt"`
	CompletedAt       *string        `json:"completedAt"`
	Summary           map[string]any `json:"summary"`
	ErrorMessage      *string        `json:"errorMessage"`
	FailureClass      *string        `json:"failureClass,omitempty"`
	SubjectObjectID   *string        `json:"subjectObjectId,omitempty"`
}

func (m *MemoryClient) workItemsPath(ctx context.Context) string {
	return "/api/projects/" + url.PathEscape(m.projectIDFor(ctx)) + "/work-items"
}

// ListWorkItems lists the board projection of work items. status empty = all
// statuses; typeName empty = all board-enabled types. includeProperties asks for
// the HEAD property bag, which only a card excerpt needs — a run→item join over
// the full list must not pay for it.
func (m *MemoryClient) ListWorkItems(ctx context.Context, status, typeName string, limit int, includeProperties bool) ([]WorkItem, error) {
	q := url.Values{}
	if status != "" {
		q.Set("status", status)
	}
	if typeName != "" {
		q.Set("type", typeName)
	}
	if limit <= 0 {
		limit = 200
	}
	q.Set("limit", strconv.Itoa(limit))
	if includeProperties {
		q.Set("include", "properties")
	}
	var env successEnvelope[[]WorkItem]
	if err := m.do(ctx, http.MethodGet, m.workItemsPath(ctx)+"?"+q.Encode(), nil, &env); err != nil {
		return nil, err
	}
	if env.Data == nil {
		return []WorkItem{}, nil
	}
	return env.Data, nil
}

// WorkItemStats reads the six work-item metric families — cycle time and
// throughput, dwell per phase, steps per item, daily activity, rework and
// backlog age — recomputed by the server from version history over window
// (7d, 30d or 90d). Callers normalise the window first: the API answers 400 for
// any other value.
func (m *MemoryClient) WorkItemStats(ctx context.Context, window string) (*WorkItemStatsResponse, error) {
	q := url.Values{}
	q.Set("window", window)
	var env successEnvelope[WorkItemStatsResponse]
	if err := m.do(ctx, http.MethodGet, m.workItemsPath(ctx)+"/stats?"+q.Encode(), nil, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// ListWorkItemsWorkingOn returns the items an agent definition is executing
// right now: the board projection of objects whose subject carries a live run
// attributed to the definition, newest first. It backs the agent dashboard's
// "Working on now" box, so limit is a plain cap (the server bounds it at 100).
func (m *MemoryClient) ListWorkItemsWorkingOn(ctx context.Context, agentDefinitionID string, limit int) ([]WorkItem, error) {
	if agentDefinitionID == "" {
		return []WorkItem{}, nil
	}
	q := url.Values{}
	q.Set("workingAgent", agentDefinitionID)
	if limit <= 0 {
		limit = 10
	}
	q.Set("limit", strconv.Itoa(limit))
	var env successEnvelope[[]WorkItem]
	if err := m.do(ctx, http.MethodGet, m.workItemsPath(ctx)+"?"+q.Encode(), nil, &env); err != nil {
		return nil, err
	}
	if env.Data == nil {
		return []WorkItem{}, nil
	}
	return env.Data, nil
}

// UnblockWorkItem clears a durable block and re-enqueues from the current status.
func (m *MemoryClient) UnblockWorkItem(ctx context.Context, canonicalID, note string) (*WorkItemAction, error) {
	body := map[string]any{}
	if note != "" {
		body["note"] = note
	}
	var env successEnvelope[WorkItemAction]
	if err := m.do(ctx, http.MethodPost, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID)+"/unblock", body, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// ListBoardRuns lists the project's object-driven (board/work) runs, newest
// first, capped at limit. These are kb.agent_runs rows with a non-null
// subject_object_id (the runs the work reconciler created for Kanban tasks).
func (m *MemoryClient) ListBoardRuns(ctx context.Context, limit int) ([]BoardRun, error) {
	q := url.Values{}
	if limit <= 0 {
		limit = 50
	}
	q.Set("limit", strconv.Itoa(limit))
	var env successEnvelope[[]BoardRun]
	if err := m.do(ctx, http.MethodGet, m.workItemsPath(ctx)+"/runs?"+q.Encode(), nil, &env); err != nil {
		return nil, err
	}
	if env.Data == nil {
		return []BoardRun{}, nil
	}
	return env.Data, nil
}

// GetWorkItem fetches one work item joined to its feedback and recent runs.
func (m *MemoryClient) GetWorkItem(ctx context.Context, canonicalID string) (*WorkItemDetail, error) {
	var env successEnvelope[WorkItemDetail]
	if err := m.do(ctx, http.MethodGet, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID), nil, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// ApproveWorkItem finalizes a work item in review.
func (m *MemoryClient) ApproveWorkItem(ctx context.Context, canonicalID string) (*WorkItemAction, error) {
	var env successEnvelope[WorkItemAction]
	if err := m.do(ctx, http.MethodPost, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID)+"/approve", nil, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// RequestChangesWorkItem returns a work item for rework with required feedback.
func (m *MemoryClient) RequestChangesWorkItem(ctx context.Context, canonicalID, feedback string) (*WorkItemAction, error) {
	var env successEnvelope[WorkItemAction]
	if err := m.do(ctx, http.MethodPost, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID)+"/request-changes", map[string]string{"feedback": feedback}, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// AddWorkComment posts a durable comment on a work item.
func (m *MemoryClient) AddWorkComment(ctx context.Context, canonicalID, body string) (*WorkItemAction, error) {
	var env successEnvelope[WorkItemAction]
	if err := m.do(ctx, http.MethodPost, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID)+"/comments", map[string]string{"body": body}, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// ClearWorkItemBlock removes a stale durable block without enqueueing a run.
func (m *MemoryClient) ClearWorkItemBlock(ctx context.Context, canonicalID string) (*WorkItemAction, error) {
	var env successEnvelope[WorkItemAction]
	if err := m.do(ctx, http.MethodPost, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID)+"/clear-block", nil, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// RetryWorkItem returns a blocked work item to ready and enqueues it.
func (m *MemoryClient) RetryWorkItem(ctx context.Context, canonicalID string) (*WorkItemAction, error) {
	var env successEnvelope[WorkItemAction]
	if err := m.do(ctx, http.MethodPost, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID)+"/retry", nil, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// ContinueWorkItem resumes a work item parked by a recoverable block
// (step_limit or budget).
func (m *MemoryClient) ContinueWorkItem(ctx context.Context, canonicalID string) (*WorkItemAction, error) {
	var env successEnvelope[WorkItemAction]
	if err := m.do(ctx, http.MethodPost, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID)+"/continue", nil, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// ReassignWorkItem sets or clears the assignee of a work item.
func (m *MemoryClient) ReassignWorkItem(ctx context.Context, canonicalID, assignee string) (*WorkItemAction, error) {
	var env successEnvelope[WorkItemAction]
	if err := m.do(ctx, http.MethodPost, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID)+"/reassign", map[string]string{"assignee": assignee}, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// SetWorkItemStatus sets a work item to an exact status.
func (m *MemoryClient) SetWorkItemStatus(ctx context.Context, canonicalID, status string) (*WorkItemAction, error) {
	var env successEnvelope[WorkItemAction]
	if err := m.do(ctx, http.MethodPost, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID)+"/status", map[string]string{"status": status}, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// CancelWorkItem closes a work item and cancels any in-flight run.
func (m *MemoryClient) CancelWorkItem(ctx context.Context, canonicalID string) (*WorkItemAction, error) {
	var env successEnvelope[WorkItemAction]
	if err := m.do(ctx, http.MethodPost, m.workItemsPath(ctx)+"/"+url.PathEscape(canonicalID)+"/cancel", nil, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}
