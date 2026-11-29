package sources

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/agents"
)

// SourceTriggerInvocationResolver resolves an auto-start board item's invocation
// from the server-owned source trigger row. Graph properties only carry the
// trigger id; trusting an invocation blob from them would let a project writer
// attach a write credential to an arbitrary issue item.
type SourceTriggerInvocationResolver struct {
	repo   *Repository
	agents *agents.Repository
}

func NewSourceTriggerInvocationResolver(repo *Repository, agentsRepo *agents.Repository) *SourceTriggerInvocationResolver {
	return &SourceTriggerInvocationResolver{repo: repo, agents: agentsRepo}
}

func (r *SourceTriggerInvocationResolver) ResolveSourceTriggerInvocation(ctx context.Context, projectID, sourceID, triggerID string) (*agents.AgentInvocation, error) {
	trigger, err := r.lookupSourceTrigger(ctx, projectID, sourceID, triggerID)
	if err != nil {
		return nil, err
	}
	return agents.NormalizeInvocation(trigger.Invocation), nil
}

// ResolveSourceTriggerRow proves the board item's `source_trigger_id` property
// names a live row in kb.source_triggers and reports the lane that row is bound
// to. The graph property is writable by project users, so dispatch eligibility
// and routing are decided from this row, never from the property bag (issue
// #1438).
//
// The item must also name the source the trigger belongs to. Both fields are
// written together by the issue dispatch (props always carries source_id), so a
// pointer without one was not written by us and its proof is reduced to "any
// trigger id in this project"; fail closed instead. With the source named, the
// row must belong to exactly that source (lookupSourceTrigger).
func (r *SourceTriggerInvocationResolver) ResolveSourceTriggerRow(ctx context.Context, projectID, sourceID, triggerID string) (*agents.SourceTriggerRow, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil, fmt.Errorf("sources: source trigger pointer %s names no source", triggerID)
	}
	trigger, err := r.lookupSourceTrigger(ctx, projectID, sourceID, triggerID)
	if err != nil {
		return nil, err
	}
	return &agents.SourceTriggerRow{
		TriggerID: trigger.ID.String(),
		SourceID:  trigger.SourceID.String(),
		AgentName: r.triggerAgentName(ctx, projectID, trigger.AgentID),
	}, nil
}

// triggerAgentName resolves the lane name from the server-owned agent row. An
// unresolvable agent yields an empty lane, which makes the board skip the item
// rather than fan it out to every listener.
func (r *SourceTriggerInvocationResolver) triggerAgentName(ctx context.Context, projectID string, agentID uuid.UUID) string {
	if r == nil || r.agents == nil || agentID == uuid.Nil {
		return ""
	}
	pid := projectID
	agent, err := r.agents.FindByID(ctx, agentID.String(), &pid)
	if err != nil || agent == nil {
		return ""
	}
	return strings.TrimSpace(agent.Name)
}

// lookupSourceTrigger parses the ids, loads the row scoped to the project, and
// refuses a row that belongs to a different source than the item claims.
func (r *SourceTriggerInvocationResolver) lookupSourceTrigger(ctx context.Context, projectID, sourceID, triggerID string) (*SourceTrigger, error) {
	projectUUID, err := uuid.Parse(strings.TrimSpace(projectID))
	if err != nil {
		return nil, fmt.Errorf("sources: invalid project id")
	}
	triggerUUID, err := uuid.Parse(strings.TrimSpace(triggerID))
	if err != nil {
		return nil, fmt.Errorf("sources: invalid source trigger id")
	}
	if r == nil || r.repo == nil {
		return nil, fmt.Errorf("sources: source trigger resolver is not wired")
	}
	trigger, err := r.repo.FindSourceTriggerByID(ctx, projectUUID, triggerUUID)
	if err != nil {
		return nil, err
	}
	if sourceID != "" && trigger.SourceID.String() != sourceID {
		return nil, fmt.Errorf("sources: trigger %s does not belong to source %s", triggerID, sourceID)
	}
	return trigger, nil
}
