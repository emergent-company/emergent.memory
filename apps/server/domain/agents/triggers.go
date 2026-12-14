package agents

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/emergent-company/emergent.memory/domain/events"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/scheduler"
	"github.com/emergent-company/emergent.memory/pkg/logger"
)

// activeRunChecker reports whether a non-terminal agent run already exists for
// the given agent and reaction target object. Implemented by *Repository.
type activeRunChecker interface {
	HasActiveRunForAgentObject(ctx context.Context, agentID, objectID, objectType string) (bool, error)
}

// TriggerService manages trigger registration for agents.
// Scheduling config lives on Agent (runtime entity), not AgentDefinition (config).
// It registers cron schedules in the scheduler and provides hooks for event-driven triggers.
type TriggerService struct {
	scheduler *scheduler.Scheduler
	executor  *AgentExecutor
	repo      *Repository
	events    *events.Service
	log       *slog.Logger

	// workObjects is the graph surface used to resolve the HEAD version at
	// dispatch and to perform the claim transition. Nil in unit tests that only
	// exercise trigger registration and the legacy inline path.
	workObjects WorkObjectStore
	// workInvocation resolves a source trigger's invocation from its server-owned
	// row. Nil falls back to the agent work rule.
	workInvocation WorkInvocationResolver
	// workClaim claims the live GitHub issue a source-dispatched item references
	// at the moment its run starts (issue #1729). Nil keeps the legacy no-claim
	// path used by unit tests and deployments without a GitHub source.
	workClaim WorkIssueClaimer

	// activeRuns backs ConcurrencyStrategy=skip. nil fails open (no checker wired,
	// e.g. unit tests).
	activeRuns activeRunChecker
	// dispatch executes a matched reaction trigger. Overridable in tests.
	dispatch func(ctx context.Context, agent *Agent, projectID, objectType, objectID string) error

	// mu protects eventListeners
	mu             sync.RWMutex
	eventListeners map[string][]*Agent // eventKey -> agents
}

// SetWorkObjectStore injects the graph work-object surface after construction.
// It is optional: without it, object-driven dispatch falls back to the legacy
// inline path (or skips when a HEAD lookup is required).
func (ts *TriggerService) SetWorkObjectStore(store WorkObjectStore) {
	ts.workObjects = store
}

// SetWorkInvocationResolver installs the source-trigger invocation resolver.
func (ts *TriggerService) SetWorkInvocationResolver(r WorkInvocationResolver) {
	ts.workInvocation = r
}

// SetWorkIssueClaimer installs the run-start issue claimer. Without one a
// source-dispatched item starts unclaimed, as before issue #1729.
func (ts *TriggerService) SetWorkIssueClaimer(c WorkIssueClaimer) {
	ts.workClaim = c
}

// NewTriggerService creates a new TriggerService.
func NewTriggerService(
	sched *scheduler.Scheduler,
	executor *AgentExecutor,
	repo *Repository,
	eventService *events.Service,
	log *slog.Logger,
) *TriggerService {
	ts := &TriggerService{
		scheduler:      sched,
		executor:       executor,
		repo:           repo,
		events:         eventService,
		log:            log.With(logger.Scope("agents.triggers")),
		eventListeners: make(map[string][]*Agent),
	}
	if repo != nil {
		ts.activeRuns = repo
		// Tie trigger teardown to the row delete: any repository Delete /
		// DeleteAgentsBySourceBlueprint tears down the matching in-memory
		// registrations in the same step, so callers cannot forget to do it.
		repo.AddAgentDeletionListener(ts.removeAgentTriggers)
		// Tie trigger reconciliation to out-of-repository restore inserts: the
		// backup restorer rewrites kb.agents with raw SQL, so without this a
		// re-created agent keeps a stale registration (old config) and a newly
		// added restored agent gets none. The listener reloads each restored id
		// and reconciles it from the restored row.
		repo.AddAgentRestoreListener(ts.reconcileRestoredAgents)
	}
	ts.dispatch = func(ctx context.Context, agent *Agent, projectID, objectType, objectID string) error {
		return ts.executeTriggeredAgent(ctx, agent.ID, projectID, objectType, objectID)
	}

	// Subscribe to all events
	if ts.events != nil {
		ts.events.Subscribe("*", ts.onEntityEvent)
	}

	return ts
}

// onEntityEvent handles incoming events from the global event bus.
//
// The historical global "drop all agent-originated events" gate has moved into
// per-agent matching (see shouldTriggerAgentForActor), so each ReactionConfig's
// IgnoreAgentTriggered/IgnoreSelfTriggered flags are honoured. The originating
// actor is carried down so an agent that opts in can be told apart from another.
func (ts *TriggerService) onEntityEvent(evt events.EntityEvent) {
	// Map entity event type to reaction event type
	var reactionType ReactionEventType
	switch evt.Type {
	case events.EventTypeCreated:
		reactionType = EventTypeCreated
	case events.EventTypeUpdated:
		reactionType = EventTypeUpdated
	case events.EventTypeDeleted:
		reactionType = EventTypeDeleted
	case events.EventTypeStatusChanged:
		reactionType = EventTypeStatusChanged
	case events.EventTypeAssigned:
		reactionType = EventTypeAssigned
	default:
		return // Unsupported event type
	}

	// Determine object type. Fallback to the entity type string
	objType := string(evt.Entity)
	if evt.ObjectType != "" {
		objType = evt.ObjectType
	}

	// For single entity events
	if evt.ID != nil {
		input := map[string]any{
			"id": *evt.ID,
		}
		if evt.Version != nil {
			input["version"] = *evt.Version
		}
		if evt.Data != nil {
			input["data"] = evt.Data
		}

		ts.handleEvent(context.Background(), objType, reactionType, evt.ProjectID, input, evt.Actor)
	}

	// For batch entity events
	if len(evt.IDs) > 0 {
		for _, id := range evt.IDs {
			input := map[string]any{
				"id": id,
			}
			if evt.Data != nil {
				input["data"] = evt.Data
			}
			ts.handleEvent(context.Background(), objType, reactionType, evt.ProjectID, input, evt.Actor)
		}
	}
}

// triggerTaskName returns the scheduler task name for an agent.
func triggerTaskName(agentID string) string {
	return "agent:" + agentID
}

// eventKey builds a lookup key for event routing.
// Format: "objectType:eventType" (e.g., "document:created").
func eventKey(objectType string, event ReactionEventType) string {
	return objectType + ":" + string(event)
}

// SyncAllTriggers scans all enabled agents and registers their triggers.
// Called on server startup.
func (ts *TriggerService) SyncAllTriggers(ctx context.Context) error {
	// Sync scheduled agents (cron)
	cronAgents, err := ts.repo.FindEnabledByTriggerType(ctx, TriggerTypeSchedule)
	if err != nil {
		return fmt.Errorf("failed to load scheduled agents: %w", err)
	}

	// Sync reaction agents (events)
	reactionAgents, err := ts.repo.FindEnabledByTriggerType(ctx, TriggerTypeReaction)
	if err != nil {
		return fmt.Errorf("failed to load reaction agents: %w", err)
	}

	ts.log.Info("syncing agent triggers",
		slog.Int("scheduled", len(cronAgents)),
		slog.Int("reaction", len(reactionAgents)),
	)

	cronCount, cronFailures := ts.syncCronTriggers(cronAgents)

	eventCount := 0
	for _, agent := range reactionAgents {
		if agent.ReactionConfig == nil || len(agent.ReactionConfig.Events) == 0 {
			ts.log.Warn("reaction agent has no reaction config or events, skipping",
				slog.String("agent", agent.Name),
				slog.String("agent_id", agent.ID),
			)
			continue
		}
		ts.registerEventTrigger(agent)
		eventCount++
	}

	ts.log.Info("agent triggers synced",
		slog.Int("cron", cronCount),
		slog.Int("event", eventCount),
	)

	// A scheduled agent whose trigger could not be registered stays
	// enabled=true in kb.agents, so it looks healthy through the API while it
	// never fires. kb.agents has no trigger-state column and there is no
	// side-channel to degrade the row without a migration, so the returned
	// aggregate (the caller logs it at startup) plus the per-agent Error log in
	// syncCronTriggers is the whole surface. Returning it also means a silent
	// skip can no longer look like a clean sync.
	if len(cronFailures) > 0 {
		return fmt.Errorf("failed to register cron triggers for %d scheduled agent(s): %s",
			len(cronFailures), strings.Join(cronFailures, "; "))
	}
	return nil
}

// syncCronTriggers registers a cron trigger for every enabled scheduled agent.
// One unregisterable agent must not stop the others, so failures are collected
// instead of aborting: it returns the number registered and a human-readable
// description (name + id + reason) of every agent left without a trigger.
func (ts *TriggerService) syncCronTriggers(cronAgents []*Agent) (int, []string) {
	var (
		registered int
		failures   []string
	)
	for _, agent := range cronAgents {
		reason := ""
		if agent.CronSchedule == "" {
			reason = "no cron expression"
		} else if err := ts.registerCronTrigger(agent); err != nil {
			reason = err.Error()
		}
		if reason == "" {
			registered++
			continue
		}

		// Error, not Warn: this agent is enabled but will never fire, and the
		// row itself carries no marker. The id names the row to fix.
		ts.log.Error("scheduled agent trigger not registered; agent will never fire",
			slog.String("agent", agent.Name),
			slog.String("agent_id", agent.ID),
			slog.String("project_id", agent.ProjectID),
			slog.String("schedule", agent.CronSchedule),
			slog.String("reason", reason),
		)
		failures = append(failures, fmt.Sprintf("%s (%s): %s", agent.Name, agent.ID, reason))
	}
	return registered, failures
}

// registerCronTrigger registers a cron schedule for an agent.
func (ts *TriggerService) registerCronTrigger(agent *Agent) error {
	taskName := triggerTaskName(agent.ID)

	// Validate minimum cron interval before registering. A conditional agent gets
	// the lower floor because its idle tick is nearly free.
	configuredFloor := 0
	if ts.executor != nil {
		configuredFloor = ts.executor.safeguards.MinCronIntervalMinutes
	}
	minMinutes := MinCronIntervalForAgent(agent, configuredFloor)
	if err := ValidateCronInterval(agent.CronSchedule, minMinutes); err != nil {
		return fmt.Errorf("cron validation failed for agent %q: %w", agent.Name, err)
	}

	// Capture for closure
	agentID := agent.ID
	projectID := agent.ProjectID

	// The scheduler uses seconds-precision (6-field) cron, while agent
	// schedules are standard 5-field expressions (validated above). Prefix a
	// zero seconds field so the scheduler parses it.
	schedule := "0 " + agent.CronSchedule
	err := ts.scheduler.AddCronTask(taskName, schedule, func(ctx context.Context) error {
		return ts.executeTriggeredAgent(ctx, agentID, projectID, "", "")
	})
	if err != nil {
		return fmt.Errorf("invalid cron expression %q: %w", agent.CronSchedule, err)
	}

	ts.log.Info("registered cron trigger",
		slog.String("agent", agent.Name),
		slog.String("agent_id", agent.ID),
		slog.String("project_id", agent.ProjectID),
		slog.String("schedule", agent.CronSchedule),
	)
	return nil
}

// registerEventTrigger registers event listeners for a reaction agent.
// It registers listeners for all combinations of object types and events from the ReactionConfig.
func (ts *TriggerService) registerEventTrigger(agent *Agent) {
	ts.mu.Lock()
	defer ts.mu.Unlock()

	if agent.ReactionConfig == nil {
		return
	}

	rc := agent.ReactionConfig
	objectTypes := rc.ObjectTypes
	if len(objectTypes) == 0 {
		// Wildcard: listen for all object types via a special key
		objectTypes = []string{"*"}
	}

	for _, objType := range objectTypes {
		for _, evt := range rc.Events {
			key := eventKey(objType, evt)
			ts.eventListeners[key] = append(ts.eventListeners[key], agent)
		}
	}

	ts.log.Info("registered event trigger",
		slog.String("agent", agent.Name),
		slog.String("agent_id", agent.ID),
		slog.String("project_id", agent.ProjectID),
		slog.Any("object_types", rc.ObjectTypes),
		slog.Any("events", rc.Events),
	)
}

// SyncAgentTrigger updates the trigger registration for a single agent.
// Call this when an agent is created or updated.
func (ts *TriggerService) SyncAgentTrigger(agent *Agent) {
	// First, remove any existing trigger for this agent
	ts.RemoveAgentTrigger(agent.ID)

	if !agent.Enabled {
		return
	}

	switch agent.TriggerType {
	case TriggerTypeSchedule:
		if agent.CronSchedule == "" {
			return
		}
		if err := ts.registerCronTrigger(agent); err != nil {
			ts.log.Error("failed to register cron trigger on sync",
				slog.String("agent", agent.Name),
				slog.String("agent_id", agent.ID),
				slog.String("error", err.Error()),
			)
		}
	case TriggerTypeReaction:
		if agent.ReactionConfig == nil || len(agent.ReactionConfig.Events) == 0 {
			return
		}
		ts.registerEventTrigger(agent)
	}
}

// RemoveAgentTrigger removes all trigger registrations for an agent.
// Call this when an agent is deleted or disabled.
func (ts *TriggerService) RemoveAgentTrigger(agentID string) {
	// Remove from scheduler
	ts.scheduler.RemoveTask(triggerTaskName(agentID))

	// Remove from event listeners
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for key, agents := range ts.eventListeners {
		filtered := make([]*Agent, 0, len(agents))
		for _, a := range agents {
			if a.ID != agentID {
				filtered = append(filtered, a)
			}
		}
		if len(filtered) == 0 {
			delete(ts.eventListeners, key)
		} else {
			ts.eventListeners[key] = filtered
		}
	}
}

// removeAgentTriggers removes registrations for a batch of deleted agent ids.
// It is registered as a repository deletion listener so a single delete that
// removes many runtime agents (e.g. blueprint Unapply) tears all of them down.
func (ts *TriggerService) removeAgentTriggers(agentIDs []string) {
	for _, id := range agentIDs {
		ts.RemoveAgentTrigger(id)
	}
}

// SyncProjectAgents reconciles the trigger registrations of every runtime agent
// in a project against the project's current deletion state.
//
// The startup path (FindEnabledByTriggerType) already skips agents of a
// soft-deleted project, so a restart after a delete leaves them unregistered.
// The runtime path had no equivalent: MarkPendingDeletion only wrote the project
// row, so a scheduled agent kept waking and failing against a project the UI
// reported as gone until the next process start (#1287). Projects call this on
// every deletion-state transition: a deleted project unregisters its agents in
// the same request, and a restore re-registers them.
//
// It is idempotent — SyncAgentTrigger removes any existing registration before
// adding the current one — so a retry, an overlapping startup sync, or a
// repeated call all converge on the database state. A project row that is gone
// (hard purge) leaves nothing to reconcile, but any stale registration is
// still torn down.
func (ts *TriggerService) SyncProjectAgents(ctx context.Context, projectID string) error {
	if ts.repo == nil || projectID == "" {
		return nil
	}

	agents, err := ts.repo.FindAll(ctx, projectID)
	if err != nil {
		return fmt.Errorf("failed to load agents for project %s: %w", projectID, err)
	}
	if len(agents) == 0 {
		return nil
	}

	found, deleted, err := ts.repo.ProjectDeletionState(ctx, projectID)
	if err != nil {
		return fmt.Errorf("failed to read deletion state for project %s: %w", projectID, err)
	}
	// A missing project row cannot have live agents (the FK cascade removes
	// them), but a caller may still be holding a stale registration: treat it
	// like a deleted project and remove rather than re-register.
	stop := !found || deleted

	removed := 0
	for _, agent := range agents {
		if stop || !agent.Enabled {
			ts.RemoveAgentTrigger(agent.ID)
			removed++
			continue
		}
		ts.SyncAgentTrigger(agent)
	}

	ts.log.Info("reconciled agent triggers for project",
		slog.String("project_id", projectID),
		slog.Bool("project_deleted", stop),
		slog.Int("agents", len(agents)),
		slog.Int("removed", removed),
	)
	return nil
}

// reconcileRestoredAgents re-registers triggers for agents an overwrite restore
// re-created or newly added. It reloads each restored id from the database and
// runs SyncAgentTrigger, which removes any existing registration before adding
// the restored one, so it is idempotent: a repeated reconciliation, an
// overlapping startup SyncAllTriggers, or a concurrent restore all converge on
// the restored configuration. A restored row that is already gone (a concurrent
// restore removed it again) is skipped.
func (ts *TriggerService) reconcileRestoredAgents(ctx context.Context, projectID string, agentIDs []string) {
	for _, id := range agentIDs {
		agent, err := ts.repo.FindByID(ctx, id, &projectID)
		if err != nil {
			ts.log.Warn("failed to load restored agent for trigger reconciliation",
				slog.String("agent_id", id),
				slog.String("project_id", projectID),
				slog.String("error", err.Error()),
			)
			continue
		}
		if agent == nil {
			continue
		}
		ts.SyncAgentTrigger(agent)
	}
}

// HandleEvent dispatches an event to all registered agents for that event type.
// objectType is the type of object the event pertains to (e.g., "document").
// eventType is the type of event (e.g., "created", "updated", "deleted").
// The input map provides context about the event (e.g., object ID, project ID).
func (ts *TriggerService) HandleEvent(ctx context.Context, objectType string, eventType ReactionEventType, projectID string, input map[string]any) {
	ts.handleEvent(ctx, objectType, eventType, projectID, input, nil)
}

// handleEvent is the actor-aware dispatch path shared by HandleEvent (actor nil:
// external/manual callers) and onEntityEvent (the originating event actor).
func (ts *TriggerService) handleEvent(ctx context.Context, objectType string, eventType ReactionEventType, projectID string, input map[string]any, actor *events.ActorContext) {
	ts.mu.RLock()
	// Collect agents matching either the specific object type or the wildcard
	specificKey := eventKey(objectType, eventType)
	wildcardKey := eventKey("*", eventType)

	var matchedAgents []*Agent
	matchedAgents = append(matchedAgents, ts.eventListeners[specificKey]...)
	matchedAgents = append(matchedAgents, ts.eventListeners[wildcardKey]...)
	ts.mu.RUnlock()

	if len(matchedAgents) == 0 {
		return
	}

	objectID, _ := input["id"].(string)

	// Deduplicate (an agent could match both specific and wildcard)
	seen := make(map[string]bool)
	for _, agent := range matchedAgents {
		if seen[agent.ID] {
			continue
		}
		seen[agent.ID] = true

		// Only trigger agents that belong to the same project
		if agent.ProjectID != projectID {
			continue
		}

		// Value predicates run against the current HEAD, not the event payload:
		// `updated` carries changed paths, not the whole property set.
		if agent.ReactionConfig != nil && len(agent.ReactionConfig.Match) > 0 {
			if ts.workObjects == nil {
				continue
			}
			head, herr := ts.workObjects.GetHeadObject(ctx, projectID, objectID)
			if herr != nil || head == nil || !reactionMatchesHead(agent.ReactionConfig, head) {
				continue
			}
		}

		// Per-agent agent-origin gate, replacing the old global drop.
		if !shouldTriggerAgentForActor(agent, actor) {
			ts.log.Info("skipping agent-originated event for agent",
				slog.String("object_type", objectType),
				slog.String("event", string(eventType)),
				slog.String("agent", agent.Name),
				slog.String("agent_id", agent.ID),
				slog.String("actor_type", string(actor.ActorType)),
				slog.String("actor_id", actor.ActorID),
			)
			continue
		}

		if ts.skipForConcurrency(ctx, agent, objectType, objectID) {
			continue
		}

		matched := agent
		go func() {
			ts.dispatchMatchedAgent(ctx, matched, objectType, eventType, projectID, input)
		}()
	}
}

// dispatchMatchedAgent routes a matched reaction agent to either the
// object-driven enqueue path (definition has a work config or queued dispatch
// mode) or the inline execution path.
func (ts *TriggerService) dispatchMatchedAgent(ctx context.Context, agent *Agent, objectType string, eventType ReactionEventType, projectID string, input map[string]any) {
	var agentDef *AgentDefinition
	if ts.repo != nil {
		var err error
		agentDef, err = ts.repo.ResolveDefinitionForAgent(ctx, agent)
		if err != nil {
			ts.log.Warn("failed to resolve definition for matched agent",
				slog.String("agent_id", agent.ID),
				slog.String("error", err.Error()),
			)
		}
	}
	if ts.shouldEnqueueWork(agentDef) {
		ts.enqueueWorkRun(ctx, agent, agentDef, objectType, eventType, projectID, input)
		return
	}

	objectID, _ := input["id"].(string)
	ts.log.Info("executing event-triggered agent",
		slog.String("object_type", objectType),
		slog.String("event", string(eventType)),
		slog.String("agent", agent.Name),
		slog.String("agent_id", agent.ID),
		slog.String("project_id", projectID),
	)
	if err := ts.dispatch(ctx, agent, projectID, objectType, objectID); err != nil {
		ts.log.Error("event-triggered agent execution failed",
			slog.String("object_type", objectType),
			slog.String("event", string(eventType)),
			slog.String("agent", agent.Name),
			slog.String("agent_id", agent.ID),
			slog.String("error", err.Error()),
		)
	}
}

// shouldEnqueueWork reports whether a reaction dispatch for the given definition
// must enqueue a run (object-driven work) rather than execute inline. A
// definition without a work config keeps today's inline behaviour.
func (ts *TriggerService) shouldEnqueueWork(def *AgentDefinition) bool {
	if def == nil {
		return false
	}
	return def.DispatchMode == DispatchModeQueued || !def.WorkConfig.IsZero()
}

// enqueueWorkRun performs the object-driven dispatch: assignee routing, dispatch
// dedup against kb.agent_processing_log, and enqueue of a run linked to the work
// object via subject_object_id / subject_object_type.
func (ts *TriggerService) enqueueWorkRun(ctx context.Context, agent *Agent, agentDef *AgentDefinition, objectType string, eventType ReactionEventType, projectID string, input map[string]any) {
	// For graph objects the event ID is already the object's canonical_id
	// (graph/service.go emitObjectCreated passes obj.CanonicalID).
	canonicalID, _ := input["id"].(string)
	if canonicalID != "" {
		if blocked, berr := ts.repo.IsWorkBlocked(ctx, canonicalID); berr == nil && blocked {
			return
		}
	}
	if canonicalID == "" {
		ts.log.Warn("cannot enqueue work run: missing object id",
			slog.String("agent_id", agent.ID),
			slog.String("object_type", objectType),
		)
		return
	}

	// Assignee routing: an assigned object wakes only the listener whose name
	// matches the assignee (project scoping was already applied by handleEvent).
	data, _ := input["data"].(map[string]any)
	assignee, _ := data["assignee"].(string)
	if assignee != "" && agent.Name != assignee {
		return // not the assigned lane
	}
	// A backfilled GitHub issue is created unassigned. It must wait for a human
	// assignment; otherwise a bulk import starts a run for every historical
	// issue. Auto-start items are created with the trigger agent as assignee,
	// and a source-trigger item is ours even when the mirrored assignee was
	// lost, so the skip needs the loaded HEAD (issue #1438).

	// Pickup match: rules-based agents match an (objectType, status) trigger
	// row (status_changed and created-in-status); legacy agents keep the 4-way
	// signal match (created always; updated by changed paths; status_changed by
	// triggerStatuses; assigned by assignee == name).
	matchedTrigger, ok := matchWorkPickup(eventType, agent, agentDef, objectType, data)
	if !ok {
		return
	}

	// Rework-dispatch ownership: when this status_changed event was emitted by a
	// request-changes transition, it carries the owning agent's id under
	// "rework_agent_id". The request-changes action has already enqueued the
	// feedback-carrying rework run directly; a second dispatch here could win the
	// revision→in_progress claim without the feedback and execute the rework
	// blind. Suppress only the owner — a different work agent that also declares
	// the revision status must still dispatch.
	if ownerID, ok := data["rework_agent_id"].(string); ok && ownerID != "" && ownerID == agent.ID {
		return
	}

	// Load the HEAD once: it supplies the invocation for auto-start items and
	// the fallback version for the batch path. Trigger invocation is never read
	// from the mutable graph properties; only the server-owned trigger id is.
	var head *graph.WorkObjectHead
	if ts.workObjects != nil {
		var herr error
		head, herr = ts.workObjects.GetHeadObject(ctx, projectID, canonicalID)
		if herr != nil {
			ts.log.Warn("failed to resolve work object",
				slog.String("agent_id", agent.ID),
				slog.String("canonical_id", canonicalID),
				slog.String("error", herr.Error()),
			)
			return
		}
		if head == nil {
			return // object gone
		}
	}
	// The rule's conditions narrow which objects it picks up on this path too:
	// the reconciler applies the same filter, so a condition cannot be enforced
	// on one dispatch path and ignored on the other. An object whose properties
	// fail the rule is skipped before the claim, so no run and no claim is
	// written for it. `head == nil` here means no work-object store is wired
	// (tests, the batch path), so there are no properties to evaluate and the
	// caller's input already decided the status.
	if head != nil && !agentDef.RuleMatchesObject(objectType, reactionProperties(head)) {
		ts.log.Info("skipping object-driven run: rule conditions reject the object",
			slog.String("object_type", objectType),
			slog.String("agent", agent.Name),
			slog.String("project_id", projectID),
			slog.String("canonical_id", canonicalID),
		)
		return
	}
	if skipUnassignedIssue(ctx, ts.workInvocation, projectID, objectType, assignee, head) {
		return
	}
	// A source-dispatched item whose lane markers are both gone cannot be
	// routed: an empty assignee matches every listener of the type, so this
	// would start duplicate runs (issue #1438).
	if unrouteableSourceDispatch(ctx, ts.workInvocation, projectID, head) {
		ts.log.Info("skipping object-driven run: source-dispatched item has no lane",
			slog.String("object_type", objectType),
			slog.String("project_id", projectID),
			slog.String("canonical_id", canonicalID),
		)
		return
	}
	// A board item mirrored from a GitHub issue another lane already claimed
	// must not start a second run. The claim lives in the issue's labels
	// (`status: in-progress`, `manager: <lane>`), so it is visible here without
	// a GitHub round trip — and a duplicate coding run is work thrown away.
	if skipForeignIssueClaim(objectType, head) {
		ts.log.Info("skipping object-driven run: issue claimed by another lane",
			slog.String("object_type", objectType),
			slog.String("agent", agent.Name),
			slog.String("project_id", projectID),
			slog.String("canonical_id", canonicalID),
		)
		return
	}
	// This is a fresh dispatch the work rule picked up, so it is the moment the
	// live GitHub issue is claimed (issue #1729). A run can start on an issue no
	// delivery ever claimed — a new issue may wait in an entry lane until a human
	// moves it into a lane the rule triggers on — so the claim cannot live at
	// ingest. The mirror guard above is a fast pre-check; this confirms against
	// GitHub at the moment it matters. A peer's claim stops the run, and a
	// degraded claim write degrades instead of cancelling it (issue #1438).
	claimDegraded, mayStart := claimWorkIssue(ctx, ts.workClaim, ts.workInvocation, ts.log, projectID, objectType, agent.Name, head)
	if !mayStart {
		return
	}
	version, hasVersion := intFromInput(input["version"])
	if !hasVersion {
		if head == nil {
			ts.log.Warn("cannot resolve work object version: no work object store",
				slog.String("agent_id", agent.ID),
				slog.String("canonical_id", canonicalID),
			)
			return
		}
		version = head.Version
	}

	// Dedup + enqueue atomically on (agent_id, graph_object_id, object_version,
	// event_type): the processing-log dispatch slot is claimed and the queued run
	// enqueued in a single transaction, so a repeated created delivery yields a
	// single run and a failed enqueue leaves no orphaned log row to suppress
	// redelivery.
	maxAttempts := 1
	if agentDef != nil && agentDef.WorkConfig.RetryPolicy.MaxAttempts > 0 {
		maxAttempts = agentDef.WorkConfig.RetryPolicy.MaxAttempts
	}
	maxPendingJobs := 0
	if ts.executor != nil {
		maxPendingJobs = ts.executor.safeguards.MaxPendingJobs
	}

	logEntry := &AgentProcessingLog{
		AgentID:       agent.ID,
		GraphObjectID: canonicalID,
		ObjectVersion: version,
		EventType:     eventType,
		Status:        ProcessingStatusPending,
	}
	meta := workPickupTriggerMetadata(eventType, data)
	mergeWorkObjectMetadata(meta, head)
	if claimDegraded != "" {
		meta["claim_degraded"] = claimDegraded
	}
	if matchedTrigger != nil && matchedTrigger.Status != "" {
		meta["work_claim_status"] = matchedTrigger.Status
	}
	inv := workRunInvocation(ctx, ts.workInvocation, projectID, head, matchedTrigger, agentDef)
	trusted := workRunTrustedType(objectType)
	if head != nil {
		trusted = workRunTrusted(head)
	}
	opts := CreateRunQueuedOptions{
		SubjectObjectID:   &canonicalID,
		SubjectObjectType: &objectType,
		TrustedInternal:   trusted,
		MaxPendingJobs:    maxPendingJobs,
		TriggerMetadata:   meta,
		Invocation:        inv,
		SourceTriggerID:   workSourceTriggerID(head),
		SourceSubject:     workSourceSubject(head),
	}
	if inv != nil {
		opts.Priority = inv.Priority
	}
	if matchedTrigger != nil && matchedTrigger.Prompt != "" {
		prompt := matchedTrigger.Prompt
		opts.TriggerMessage = &prompt
	}
	run, claimed, err := ts.repo.EnqueueWorkRunDeduped(ctx, logEntry, agent.ID, maxAttempts, opts)
	if err != nil {
		if isBudgetFailure(err) {
			ts.parkBudgetRefusedWork(ctx, agent, objectType, canonicalID, projectID, head, err)
			return
		}
		ts.log.Warn("failed to enqueue work run",
			slog.String("agent_id", agent.ID),
			slog.String("canonical_id", canonicalID),
			slog.String("error", err.Error()),
		)
		return
	}
	if !claimed {
		return // already dispatched
	}

	ts.log.Info("enqueued object-driven work run",
		slog.String("object_type", objectType),
		slog.String("event", string(eventType)),
		slog.String("agent", agent.Name),
		slog.String("agent_id", agent.ID),
		slog.String("project_id", projectID),
		slog.String("canonical_id", canonicalID),
		slog.Int("object_version", version),
		slog.String("run_id", run.ID),
	)
}

// parkBudgetRefusedWork makes an enqueue-time spending refusal a visible,
// durable state instead of a lone WARN. The item is parked (failure_class
// budget) so the reconciler stops re-attempting it every tick, and every
// registered listener is told so a dependent required check can publish an
// unavailable reason rather than wait for a run that was never scheduled.
func (ts *TriggerService) parkBudgetRefusedWork(ctx context.Context, agent *Agent, objectType, canonicalID, projectID string, head *graph.WorkObjectHead, cause error) {
	reason := fmt.Sprintf("dispatch refused: %s", cause.Error())
	if ts.repo != nil {
		if err := ts.repo.ParkWorkItemForBudget(ctx, projectID, canonicalID, reason); err != nil {
			ts.log.Warn("failed to park work item after budget refusal",
				slog.String("canonical_id", canonicalID),
				slog.String("agent_id", agent.ID),
				slog.String("error", err.Error()),
			)
		}
		ts.repo.NotifyWorkBudgetParked(ctx, WorkBudgetParkedEvent{
			ProjectID:   projectID,
			CanonicalID: canonicalID,
			ObjectType:  objectType,
			AgentID:     agent.ID,
			AgentName:   agent.Name,
			Reason:      reason,
			Head:        head,
		})
	}
	ts.log.Warn("work dispatch refused by project budget; item parked",
		slog.String("object_type", objectType),
		slog.String("agent", agent.Name),
		slog.String("agent_id", agent.ID),
		slog.String("project_id", projectID),
		slog.String("canonical_id", canonicalID),
		slog.String("error", cause.Error()),
	)
}

// intFromInput extracts an int from an event input value that may be a plain
// int (in-process events) or a float64 (JSON-decoded events).
func intFromInput(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

// matchWorkPickup resolves the pickup rule for a dispatch. Rules-based agents
// match (objectType, status) trigger rows for status_changed and created, and
// allow assigned routing for any type they declare. Legacy agents fall back to
// workPickupMatch with no trigger row.
func matchWorkPickup(eventType ReactionEventType, agent *Agent, agentDef *AgentDefinition, objectType string, data map[string]any) (*AgentWorkTrigger, bool) {
	if agentDef == nil || len(agentDef.WorkConfig.ObjectRules) == 0 {
		if !workPickupMatch(eventType, agent, agentDef, data) {
			return nil, false
		}
		// A brand-new GitHub issue is created by a source delivery, in the lane
		// that delivery chose — which is the pack's initial `backlog` lane, not a
		// pickup lane. `Created` matches every status by design, so without this
		// the legacy 4-way signal would start a run for an issue the dispatcher
		// deliberately left idle, and the two would disagree about what starts
		// work. The lane move (or an assignment) is the start signal; the same
		// question gates the claim at ingest (sources.githubIssueStartAllowed).
		// Only the legacy branch needs it: the rules-based branch above already
		// matches on (objectType, status).
		if eventType == EventTypeCreated && objectType == "GitHubIssue" {
			if status, _ := data["status"].(string); status != "" &&
				!workConfigOf(agentDef).allowsLegacyStatus(status) {
				return nil, false
			}
		}
		return nil, true
	}
	switch eventType {
	case EventTypeCreated, EventTypeStatusChanged:
		status, _ := data["status"].(string)
		if tr := agentDef.WorkConfig.MatchWorkTrigger(objectType, status); tr != nil {
			return tr, true
		}
		return nil, false
	case EventTypeUpdated:
		// `updated` exists for two rule-authored shapes: the review lane a
		// producer mints and updates in place (a new head keeps the lane at its
		// pickup status and changes only properties), and any rule whose Match
		// names a property fact (so a producer mirroring a changed fact — such
		// as checks_state — wakes the configured reaction without the source
		// dispatching it). A plain content edit (title/body) on a rule with no
		// condition still wakes nothing, and an item parked out of its pickup
		// status stays parked.
		status, _ := data["status"].(string)
		tr := agentDef.WorkConfig.MatchWorkTrigger(objectType, status)
		if tr == nil {
			return nil, false
		}
		if objectType == ReviewLaneObjectType {
			return tr, true
		}
		rule := agentDef.WorkConfig.RuleFor(objectType)
		if rule == nil || !ruleHasPropertyCondition(rule.Match) {
			return nil, false
		}
		if !updatedPathsMatchRule(rule, stringSliceAny(data["properties"])) {
			return nil, false
		}
		return tr, true
	case EventTypeAssigned:
		return firstTriggerForType(agentDef, objectType), true
	default:
		if !workPickupMatch(eventType, agent, agentDef, data) {
			return nil, false
		}
		return firstTriggerForType(agentDef, objectType), true
	}
}

// updatedPathsMatchRule reports whether a changed property path intersects one
// of the rule's non-status conditions. A change to an unrelated field (the
// title on an issue whose rule matches checks_state) must not wake the rule.
func updatedPathsMatchRule(rule *AgentObjectRule, changed []string) bool {
	if rule == nil || len(changed) == 0 {
		return false
	}
	for _, match := range rule.Match {
		path := strings.TrimSpace(match.Path)
		if path == "" || path == "/" || path == "/status" || path == "/assignee" {
			continue
		}
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		for _, p := range changed {
			p = strings.TrimSpace(p)
			if p == "" {
				continue
			}
			if !strings.HasPrefix(p, "/") {
				p = "/" + p
			}
			if p == path || strings.HasPrefix(p, path+"/") || strings.HasPrefix(path, p+"/") {
				return true
			}
		}
	}
	return false
}

// firstTriggerForType returns the first trigger row for an object type, used to
// carry a prompt on assigned/updated dispatches that have no status payload.
func firstTriggerForType(agentDef *AgentDefinition, objectType string) *AgentWorkTrigger {
	if agentDef == nil {
		return nil
	}
	if r := agentDef.WorkConfig.RuleFor(objectType); r != nil && len(r.Triggers) > 0 {
		return &r.Triggers[0]
	}
	return nil
}

// workPickupMatch evaluates the 4-way pickup signal for an object-driven
// dispatch: created always matches; updated matches when the emitted changed
// property paths intersect the agent's declared properties (or, when the agent
// declares no properties, any emitted change); status_changed matches when the
// emitted status is in the agent's trigger statuses; assigned matches when the
// emitted assignee equals the agent's name.
func workPickupMatch(eventType ReactionEventType, agent *Agent, agentDef *AgentDefinition, data map[string]any) bool {
	switch eventType {
	case EventTypeCreated:
		return true
	case EventTypeUpdated:
		paths := stringSliceAny(data["properties"])
		if len(paths) == 0 {
			return false
		}
		// Empty declared properties means "any emitted content change": the
		// updated emit only fires for a real change (the no-op guard already
		// suppressed non-changes), so a listener with no property filter wakes
		// on every updated event rather than never.
		if agent == nil || agent.ReactionConfig == nil || len(agent.ReactionConfig.Properties) == 0 {
			return true
		}
		return slicesIntersect(paths, agent.ReactionConfig.Properties)
	case EventTypeStatusChanged:
		status, _ := data["status"].(string)
		if status == "" {
			return false
		}
		for _, s := range workConfigOf(agentDef).TriggerStatusValues() {
			if s == status {
				return true
			}
		}
		return false
	case EventTypeAssigned:
		assignee, _ := data["assignee"].(string)
		return assignee != "" && agent != nil && assignee == agent.Name
	default:
		return false
	}
}

// workPickupTriggerMetadata records the claim-source hint for the worker so the
// object-driven claim CASes from the right status: status_changed from the
// matched status; assigned from the HEAD's current status; created/updated from
// the ready status (the default claim).
func workPickupTriggerMetadata(eventType ReactionEventType, data map[string]any) map[string]any {
	meta := map[string]any{"work_trigger_event": string(eventType)}
	if eventType == EventTypeStatusChanged {
		if status, ok := data["status"].(string); ok && status != "" {
			meta["work_claim_status"] = status
		}
	}
	return meta
}

// stringSliceAny extracts a []string from a value that may be a []string
// (in-process events) or a []any (JSON-decoded events). Returns nil otherwise.
func stringSliceAny(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, e := range s {
			if str, ok := e.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

// slicesIntersect reports whether two string slices share at least one element.
func slicesIntersect(a, b []string) bool {
	set := make(map[string]bool, len(a))
	for _, s := range a {
		set[s] = true
	}
	for _, s := range b {
		if set[s] {
			return true
		}
	}
	return false
}

// shouldTriggerAgentForActor applies the per-agent agent-origin gate.
//
// A nil actor or a non-agent actor (user/system) always triggers — this is the
// common path and the pre-existing HTTP behaviour. For an agent-originated event:
//
//   - IgnoreAgentTriggered: nil (unset) or true → skip. Only an explicit false
//     opts the agent in to agent-originated events.
//   - When the originating agent is THIS agent, IgnoreSelfTriggered is also
//     consulted: nil (unset) or true → skip, only explicit false allows it.
//
// Both flags defaulting to nil therefore reproduce exactly the historical
// "all agent-originated events are ignored" behaviour.
func shouldTriggerAgentForActor(agent *Agent, actor *events.ActorContext) bool {
	if actor == nil || actor.ActorType != events.ActorAgent {
		return true
	}

	rc := agent.ReactionConfig
	// nil config cannot opt in; unset or true means ignore.
	if rc == nil || rc.IgnoreAgentTriggered == nil || *rc.IgnoreAgentTriggered {
		return false
	}

	if isSelfTrigger(agent, actor) {
		return rc.IgnoreSelfTriggered != nil && !*rc.IgnoreSelfTriggered
	}
	return true
}

// isSelfTrigger reports whether the originating agent is this candidate agent.
//
// The canonical actor id for actor_type='agent' is the agent DEFINITION id
// (kb.agent_definitions.id), stamped at the run boundary — not the runtime
// kb.agents id. Agents without a linked definition are never attributed as an
// agent actor, so they cannot be a "self" trigger.
func isSelfTrigger(agent *Agent, actor *events.ActorContext) bool {
	if agent == nil || actor == nil || actor.ActorID == "" || agent.AgentDefinitionID == nil {
		return false
	}
	return *agent.AgentDefinitionID == actor.ActorID
}

// skipForConcurrency enforces ConcurrencyStrategy=skip. The "same object" key is
// (agent id, subject object id, subject object type): the object identity is
// recorded on each reaction run's trigger_metadata at dispatch time, and an
// active (non-terminal) run with the same key means the new trigger is dropped.
//
// Empty and "parallel" strategies never consult the checker. A missing object id
// or unavailable checker fails open (proceed) so a transient lookup problem
// cannot silently swallow triggers.
func (ts *TriggerService) skipForConcurrency(ctx context.Context, agent *Agent, objectType, objectID string) bool {
	rc := agent.ReactionConfig
	if rc == nil || rc.ConcurrencyStrategy != ConcurrencySkip {
		return false
	}
	if objectID == "" || ts.activeRuns == nil {
		return false
	}

	active, err := ts.activeRuns.HasActiveRunForAgentObject(ctx, agent.ID, objectID, objectType)
	if err != nil {
		ts.log.Warn("could not check active runs for concurrency skip, proceeding",
			slog.String("agent_id", agent.ID),
			slog.String("object_id", objectID),
			slog.String("object_type", objectType),
			slog.String("error", err.Error()),
		)
		return false
	}
	if active {
		ts.log.Warn("skipping trigger: active run already exists for agent + object",
			slog.String("agent_id", agent.ID),
			slog.String("object_id", objectID),
			slog.String("object_type", objectType),
		)
	}
	return active
}

// inlineWorkBinding resolves the trusted source subject and work-object identity
// metadata for an inline reaction run. The source subject is the only field the
// implicit credential path may use; the metadata is context for the model. A
// missing object/store/head yields (nil, nil) and leaves the run unchanged.
func (ts *TriggerService) inlineWorkBinding(ctx context.Context, projectID, objectID string) (*SourceSubject, map[string]any) {
	if objectID == "" || ts.workObjects == nil {
		return nil, nil
	}
	head, err := ts.workObjects.GetHeadObject(ctx, projectID, objectID)
	if err != nil || head == nil {
		return nil, nil
	}
	meta := map[string]any{}
	mergeWorkObjectMetadata(meta, head)
	return workSourceSubject(head), meta
}

// executeTriggeredAgent looks up the agent and its corresponding AgentDefinition,
// then executes it via the AgentExecutor.
//
// objectType/objectID are the reaction target object, recorded on the run's
// trigger_metadata as subjectObjectType/subjectObjectId so that
// ConcurrencyStrategy=skip can find in-flight runs for the same agent + object.
// Cron triggers pass empty values.
func (ts *TriggerService) executeTriggeredAgent(ctx context.Context, agentID string, projectID string, objectType string, objectID string) error {
	// Check pending job queue depth before executing.
	// This prevents cron triggers from flooding the queue when the agent is backed up.
	maxPendingJobs := ts.executor.safeguards.MaxPendingJobs
	if maxPendingJobs <= 0 {
		maxPendingJobs = 10 // safe fallback
	}
	count, err := ts.repo.CountPendingJobsForAgent(ctx, agentID)
	if err != nil {
		// Fail-open: log warning and proceed so a DB hiccup doesn't halt agents.
		ts.log.Warn("could not check pending job count, proceeding with execution",
			slog.String("agent_id", agentID),
			slog.String("error", err.Error()),
		)
	} else if count >= maxPendingJobs {
		ts.log.Warn("skipping cron trigger, queue full",
			slog.String("agent_id", agentID),
			slog.Int("pending_jobs", count),
			slog.Int("max_pending_jobs", maxPendingJobs),
		)
		return nil
	}

	// Look up the runtime agent
	agent, err := ts.repo.FindByID(ctx, agentID, &projectID)
	if err != nil {
		return fmt.Errorf("failed to find agent %s: %w", agentID, err)
	}
	if agent == nil {
		return fmt.Errorf("agent %s not found (may have been deleted)", agentID)
	}
	// Re-read the row rather than trusting the registration: an agent can be
	// disabled after its trigger was registered — by an operator through the API,
	// which re-syncs, or by the circuit breaker, which does not. An inline run has
	// no job row to fail, so the cheap correct answer is not to start one.
	if !agent.Enabled {
		ts.log.Info("skipping inline run for disabled agent",
			slog.String("agent", agent.Name),
			slog.String("agent_id", agent.ID),
			slog.String("trigger_type", string(agent.TriggerType)),
		)
		return nil
	}

	// Trigger guards, before any model work. A scheduled tick is single-flight by
	// default (a previous run of the same agent is still active), and an agent may
	// declare a precondition that must hold. A suppression here costs one DB
	// query and leaves a skipped run row; today it costs a full model run that
	// discovers it has nothing to do.
	triggerSource := string(TriggerTypeReaction)
	scheduled := objectID == ""
	if scheduled {
		triggerSource = string(TriggerTypeSchedule)
	}
	if out := gateTrigger(ctx, ts.repo, agent, projectID, triggerSource,
		scheduled && agent.TriggerType == TriggerTypeSchedule, ts.log); out.Suppressed {
		return nil
	}

	// Look up the corresponding AgentDefinition for config (system prompt, tools, etc.)
	var agentDef *AgentDefinition
	agentDef, _ = ts.repo.ResolveDefinitionForAgent(ctx, agent)

	// Build user message
	userMessage := fmt.Sprintf("Scheduled execution of agent %q", agent.Name)
	if agent.Prompt != nil && *agent.Prompt != "" {
		userMessage = *agent.Prompt
	}

	// Use max_steps from definition if available, otherwise from agent
	var maxSteps *int
	if agentDef != nil && agentDef.MaxSteps != nil {
		maxSteps = agentDef.MaxSteps
	}

	// Resolve org ID for the agent's project so the tracking model can attribute
	// LLM usage events to the correct tenant.
	orgID, _ := ts.repo.GetOrgIDByProjectID(ctx, projectID)

	// Reaction dispatches record the target object on the run so
	// ConcurrencyStrategy=skip can key on (agent, subjectObjectId, subjectObjectType).
	var triggerMetadata map[string]any
	if objectID != "" {
		triggerMetadata = map[string]any{
			"subjectObjectId":   objectID,
			"subjectObjectType": objectType,
		}
	}

	// Carry the reaction target as a trusted request field for the
	// plain-reaction-agent work-status exemption. This is separate from
	// TriggerMetadata because metadata is also settable by agent tools
	// (trigger_agent/call_agent) and must never authorize a status write.
	var subjectObjectID, subjectObjectType *string
	if objectID != "" {
		subjectObjectID = &objectID
		subjectObjectType = &objectType
	}

	// Inline reaction runs need the same trusted source binding as queued work
	// runs: a source-derived object carries repo/issue identity in the
	// dispatcher-written HEAD, and the implicit source credential requires that
	// column (never the model-settable trigger metadata). Enrich the metadata for
	// context too, but mint only from SourceSubject.
	sourceSubject, workMetadata := ts.inlineWorkBinding(ctx, projectID, objectID)
	if len(workMetadata) > 0 {
		if triggerMetadata == nil {
			triggerMetadata = map[string]any{}
		}
		for k, v := range workMetadata {
			triggerMetadata[k] = v
		}
	}

	// A scheduled single-flight agent takes a hard claim in the same transaction
	// that inserts its run. The read-only gate above is the cheap pre-filter; this
	// is what closes the check-then-act window between two replicas.
	var workLease *WorkLeaseRequest
	if scheduled && agent.TriggerType == TriggerTypeSchedule {
		cfg := agent.ConcurrencyConfig()
		if cfg.OnOverlap != ConcurrencyOnOverlapParallel {
			workLease = &WorkLeaseRequest{
				ProjectID:     projectID,
				Scope:         WorkLeaseScopeAgentRun,
				TargetID:      agent.ID,
				MaxConcurrent: cfg.MaxConcurrentRuns,
			}
		}
	}

	// Execute the agent
	result, err := ts.executor.Execute(ctx, ExecuteRequest{
		Agent:             agent,
		AgentDefinition:   agentDef,
		ProjectID:         projectID,
		OrgID:             orgID,
		UserMessage:       userMessage,
		MaxSteps:          maxSteps,
		TriggerMetadata:   triggerMetadata,
		SubjectObjectID:   subjectObjectID,
		SubjectObjectType: subjectObjectType,
		SourceSubject:     sourceSubject,
		TrustedInternal:   true, // scheduled runs are a trusted surface (full internal coordination)
		WorkLease:         workLease,
	})
	if result != nil && result.Cleanup != nil {
		defer result.Cleanup()
	}
	// Losing the atomic claim is a normal suppression, not an execution fault:
	// record the skipped run (naming the holder) and report success, exactly as
	// the read-only gate does.
	if leaseHeld, ok := errors.AsType[*WorkLeaseHeldError](err); ok {
		recordWorkLeaseSkip(ctx, ts.repo, agent, triggerSource, leaseHeld, ts.log)
		return nil
	}
	// An inline run is the one shape that fires with nobody asking, so it must
	// account for its failures the way a queued run does. Without this the
	// circuit breaker is unreachable from cron: the run is recorded `failed`, the
	// scheduler logs one line, and the agent row stays `enabled` with
	// `consecutive_failures = 0` for as long as the misconfiguration lasts —
	// measured at 720 consecutive failures over 30 days on four prod agents
	// (#1279).
	//
	// A budget block is the exception, and it has to be: `Execute` refuses before
	// a run starts when the project's budget window is exhausted, which is not
	// the agent's fault and happens to every agent in the project at once.
	// Counting it would auto-disable every cron agent in a frozen project within
	// five ticks, which is the opposite of what the queued path does
	// (worker_pool.go:343, work_transitions.go:114) and of what the enqueue path
	// above already does with the same error.
	if err != nil {
		if !isBudgetFailure(err) {
			ts.recordFailure(ctx, agent)
		}
		return fmt.Errorf("agent execution failed: %w", err)
	}
	switch {
	case result != nil && result.Status == RunStatusError:
		// Execute can also end in error without returning one (a malformed tool
		// call, an LLM safety block). The queued path counts that as a failure;
		// counting it here keeps the two paths from disagreeing about what a
		// broken agent looks like.
		ts.recordFailure(ctx, agent)
	case result != nil && result.Status == RunStatusSuccess:
		// Mirror the queued path's reset, or an agent that recovers stays one
		// failure away from tripping the breaker for ever.
		if resetErr := ts.repo.ResetFailureCounter(ctx, agent.ID); resetErr != nil {
			ts.log.Warn("failed to reset failure counter",
				slog.String("agent_id", agent.ID),
				slog.String("error", resetErr.Error()),
			)
		}
	}

	ts.log.Info("triggered agent execution completed",
		slog.String("agent", agent.Name),
		slog.String("agent_id", agent.ID),
		slog.String("run_id", result.RunID),
		slog.String("status", string(result.Status)),
		slog.Int("steps", result.Steps),
		slog.Duration("duration", result.Duration),
	)
	return nil
}

// recordFailure records a failed inline (cron or legacy reaction) run and, when
// that failure trips the circuit breaker, removes the agent's registration. The
// removal is not cosmetic: the breaker writes the row directly, and the
// handler-level re-sync (SyncAgentTrigger) only runs on the API paths, so without
// it a disabled cron task keeps waking every tick until the next process start.
func (ts *TriggerService) recordFailure(ctx context.Context, agent *Agent) {
	if recordAgentFailure(ctx, ts.repo, ts.executor.safeguards.ConsecutiveFailureThreshold, ts.log, agent) {
		ts.RemoveAgentTrigger(agent.ID)
	}
}

// GetEventListeners returns the agents registered for a given event key (for testing/debugging).
// eventKey format: "objectType:eventType"
func (ts *TriggerService) GetEventListeners(key string) []*Agent {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.eventListeners[key]
}

// DefaultMinCronIntervalMinutes is the fallback minimum cron interval used when
// no executor safeguard is configured. The agents HTTP handler and blueprint
// apply both validate against this same floor (and against the configured
// AGENT_MIN_CRON_INTERVAL_MINUTES when set) so neither can persist a schedule
// the trigger service will refuse to register (#354). Note: the MCP
// create/update-agent tools still write cron_schedule unvalidated.
const DefaultMinCronIntervalMinutes = 15

// ValidateCronInterval parses the given cron expression and returns an error if
// the interval between consecutive executions is shorter than minMinutes.
// This prevents agents from being scheduled too frequently and causing queue explosions.
//
// Exported because blueprint apply validates the same way the agents create
// handler does: the server-side apply path does not go through the handler, and
// a schedule it cannot register leaves an enabled agent that never fires (#354).
func ValidateCronInterval(cronExpr string, minMinutes int) error {
	parser := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
	schedule, err := parser.Parse(cronExpr)
	if err != nil {
		return fmt.Errorf("invalid cron expression %q: %w", cronExpr, err)
	}

	now := time.Now()
	next1 := schedule.Next(now)
	next2 := schedule.Next(next1)
	interval := next2.Sub(next1)

	minDuration := time.Duration(minMinutes) * time.Minute
	if interval < minDuration {
		return fmt.Errorf("cron interval %.0fm is below minimum %dm (expression: %q)", interval.Minutes(), minMinutes, cronExpr)
	}
	return nil
}
