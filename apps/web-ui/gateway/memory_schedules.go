package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
)

// --- scheduled agents (memory runtime agents, kb.agents) ---

// ScheduledAgent mirrors memory's AgentDTO for runtime scheduled agents
// (table kb.agents). Field names are camelCase on the wire. Timestamps are
// RFC3339 strings. StrategyType has no server default — the gateway always
// uses "definition" (config resolved via agentDefinitionId).
type ScheduledAgent struct {
	ID                  string  `json:"id"`
	ProjectID           string  `json:"projectId"`
	Name                string  `json:"name"`
	StrategyType        string  `json:"strategyType"`
	Prompt              *string `json:"prompt"`
	CronSchedule        string  `json:"cronSchedule"`
	Enabled             bool    `json:"enabled"`
	TriggerType         string  `json:"triggerType"`
	Description         *string `json:"description"`
	LastRunAt           *string `json:"lastRunAt"`
	LastRunStatus       *string `json:"lastRunStatus"`
	ConsecutiveFailures int     `json:"consecutiveFailures"`
	// DisabledReason is the breaker's own note on why an agent was disabled
	// ("consecutive failures: …", a quota or budget diagnosis). Empty when the
	// agent is enabled or was disabled by hand without a note.
	DisabledReason    *string `json:"disabledReason,omitempty"`
	AgentDefinitionID *string `json:"agentDefinitionId,omitempty"`
	// Config is the agent's free-form config JSONB. The scheduling-relevant keys
	// are "triggerCondition" (declared preconditions an unattended tick must
	// satisfy) and "concurrency" (overlap policy); everything else in it — a
	// consolidation lane's source/merge_cap/queue_limit, for example — is
	// carried through untouched.
	//
	// No omitempty on purpose: memory's UpdateAgent replaces config wholesale
	// when the field is present (`if dto.Config != nil`), and a nil map marshals
	// as JSON null, which memory reads as absent and preserves. An intentionally
	// empty config marshals as {} and does replace. That distinction is what
	// makes "clear every key" expressible; see scheduleTriggerForm.applyTo.
	Config    map[string]any `json:"config"`
	CreatedAt string         `json:"createdAt"`
	UpdatedAt string         `json:"updatedAt"`
}

// ScheduledAgentRun mirrors memory's AgentRunDTO (table kb.agent_runs) for one
// execution of a scheduled agent.
type ScheduledAgentRun struct {
	ID            string         `json:"id"`
	AgentID       string         `json:"agentId"`
	AgentName     string         `json:"agentName,omitempty"`
	Status        string         `json:"status"`
	StartedAt     string         `json:"startedAt"`
	CompletedAt   *string        `json:"completedAt"`
	Summary       map[string]any `json:"summary"`
	ErrorMessage  *string        `json:"errorMessage"`
	FailureClass  *string        `json:"failureClass,omitempty"`
	TriggerSource *string        `json:"triggerSource"`
	// SkipReason explains why a run was skipped (status "skipped") — e.g.
	// "pending_work_min(consolidation_pairs)=0 (min 1)" for a tick whose trigger
	// condition did not hold. Nil for a run that actually executed. Memory's
	// AgentRunDTO already carries it (dto.go SkipReason); the gateway used to
	// drop it, which left a skipped tick with no explanation.
	SkipReason *string `json:"skipReason,omitempty"`
	// SubjectObjectID links the run to the board/work object it was dispatched
	// for. Nil for a run that was not object-driven. The health readout joins it
	// to the board's item projection so a failing agent's row can name the work
	// it is failing on.
	SubjectObjectID *string `json:"subjectObjectId,omitempty"`
	// SessionID is the thread identity a chat/session run belongs to. Nil for a
	// run with no thread (a scheduled, manual, webhook or extraction run). The
	// run page reads it to route the reader back to the session instead of the
	// schedules list.
	SessionID *string `json:"sessionId,omitempty"`
}

// AgentTriggerCheck mirrors one entry of memory's trigger-metadata response: a
// registered trigger check type and the JSON Schema its params are validated
// against (the same schema write-time validation uses).
type AgentTriggerCheck struct {
	Type         string          `json:"type"`
	ParamsSchema json.RawMessage `json:"paramsSchema"`
}

// AgentTriggerMetadata mirrors GET /api/projects/:id/agent-trigger-metadata —
// the two open registries an agent's triggerCondition is built from. The
// endpoint is read-only and needs no DB access; the schedules form renders its
// pending-work picker from WorkSources.
type AgentTriggerMetadata struct {
	Checks      []AgentTriggerCheck `json:"checks"`
	WorkSources []string            `json:"workSources"`
}

// TriggerResult is the bare (unwrapped) response of POST /agents/:id/trigger:
// {success, runId?, message?, error?}.
type TriggerResult struct {
	Success bool    `json:"success"`
	RunID   *string `json:"runId,omitempty"`
	Message *string `json:"message,omitempty"`
	Error   *string `json:"error,omitempty"`
}

func (m *MemoryClient) scheduledAgentPath(ctx context.Context, id string) string {
	return "/api/projects/" + m.projectIDFor(ctx) + "/agents/" + url.PathEscape(id)
}

// ListScheduledAgents lists the project's runtime scheduled agents.
func (m *MemoryClient) ListScheduledAgents(ctx context.Context) ([]ScheduledAgent, error) {
	var env successEnvelope[[]ScheduledAgent]
	if err := m.do(ctx, http.MethodGet, "/api/projects/"+m.projectIDFor(ctx)+"/agents", nil, &env); err != nil {
		return nil, err
	}
	return env.Data, nil
}

// GetScheduledAgent fetches one runtime scheduled agent by id.
func (m *MemoryClient) GetScheduledAgent(ctx context.Context, id string) (*ScheduledAgent, error) {
	var env successEnvelope[ScheduledAgent]
	if err := m.do(ctx, http.MethodGet, m.scheduledAgentPath(ctx, id), nil, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// CreateScheduledAgent creates a runtime scheduled agent. ProjectID is forced
// to the client's project; strategyType must be set by the caller (memory has
// no server default).
func (m *MemoryClient) CreateScheduledAgent(ctx context.Context, in *ScheduledAgent) (*ScheduledAgent, error) {
	in.ProjectID = m.projectIDFor(ctx)
	var env successEnvelope[ScheduledAgent]
	if err := m.do(ctx, http.MethodPost, "/api/projects/"+m.projectIDFor(ctx)+"/agents", in, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// UpdateScheduledAgent partially updates a runtime scheduled agent.
func (m *MemoryClient) UpdateScheduledAgent(ctx context.Context, id string, in *ScheduledAgent) (*ScheduledAgent, error) {
	var env successEnvelope[ScheduledAgent]
	if err := m.do(ctx, http.MethodPatch, m.scheduledAgentPath(ctx, id), in, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// EnableScheduledAgent re-enables a disabled scheduled agent.
func (m *MemoryClient) EnableScheduledAgent(ctx context.Context, id string) (*ScheduledAgent, error) {
	var env successEnvelope[ScheduledAgent]
	if err := m.do(ctx, http.MethodPost, m.scheduledAgentPath(ctx, id)+"/enable", nil, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// SetScheduledAgentEnabled enables or disables a scheduled agent via a partial
// PATCH — memory's UpdateAgent applies only the provided (non-nil) fields.
func (m *MemoryClient) SetScheduledAgentEnabled(ctx context.Context, id string, enabled bool) (*ScheduledAgent, error) {
	var env successEnvelope[ScheduledAgent]
	if err := m.do(ctx, http.MethodPatch, m.scheduledAgentPath(ctx, id), map[string]any{"enabled": enabled}, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// DeleteScheduledAgent removes a scheduled agent. The response body is
// ignored; only the transport error matters.
func (m *MemoryClient) DeleteScheduledAgent(ctx context.Context, id string) error {
	return m.do(ctx, http.MethodDelete, m.scheduledAgentPath(ctx, id), nil, nil)
}

// TriggerScheduledAgent fires a scheduled agent immediately. The trigger
// response is a bare TriggerResult (NOT wrapped in the {success,data,error}
// envelope), so it is parsed directly.
func (m *MemoryClient) TriggerScheduledAgent(ctx context.Context, id string) (*TriggerResult, error) {
	var out TriggerResult
	if err := m.do(ctx, http.MethodPost, m.scheduledAgentPath(ctx, id)+"/trigger", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// triggerAgentRequest is the JSON body for POST /agents/:id/trigger. Unlike
// the scheduled auto-trigger (which sends no body), a webhook-triggered review
// carries a prompt and a context map.
type triggerAgentRequest struct {
	Prompt  string            `json:"prompt"`
	Context map[string]string `json:"context,omitempty"`
}

// TriggerAgent fires a runtime agent with an explicit prompt and context
// (e.g. a GitHub pull_request webhook; see source_events_dispatch.go in the server). The response is
// the same bare TriggerResult shape as TriggerScheduledAgent.
func (m *MemoryClient) TriggerAgent(ctx context.Context, agentID, prompt string, ctxValues map[string]string) (*TriggerResult, error) {
	var out TriggerResult
	body := triggerAgentRequest{Prompt: prompt, Context: ctxValues}
	if err := m.do(ctx, http.MethodPost, m.scheduledAgentPath(ctx, agentID)+"/trigger", body, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetAgentTriggerMetadata reads the registered trigger checks and pending-work
// sources. The response is wrapped in the standard success envelope.
func (m *MemoryClient) GetAgentTriggerMetadata(ctx context.Context) (*AgentTriggerMetadata, error) {
	var env successEnvelope[AgentTriggerMetadata]
	path := "/api/projects/" + m.projectIDFor(ctx) + "/agent-trigger-metadata"
	if err := m.do(ctx, http.MethodGet, path, nil, &env); err != nil {
		return nil, err
	}
	return &env.Data, nil
}

// ListScheduledAgentRuns lists the execution history of one scheduled agent.
func (m *MemoryClient) ListScheduledAgentRuns(ctx context.Context, id string) ([]ScheduledAgentRun, error) {
	var env successEnvelope[[]ScheduledAgentRun]
	if err := m.do(ctx, http.MethodGet, m.scheduledAgentPath(ctx, id)+"/runs", nil, &env); err != nil {
		return nil, err
	}
	return env.Data, nil
}
