package agents

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
)

// ---------- ValidateWorkPickup ----------

func TestValidateWorkPickup(t *testing.T) {
	oneType := func() *ReactionConfig {
		return &ReactionConfig{ObjectTypes: []string{"Task"}, Events: []ReactionEventType{EventTypeCreated}, ConcurrencyStrategy: ConcurrencySkip}
	}
	tests := []struct {
		name          string
		hasWorkConfig bool
		rc            *ReactionConfig
		wantErr       bool
	}{
		{"inline agent bypasses validation", false, &ReactionConfig{ObjectTypes: []string{"a", "b"}, Events: []ReactionEventType{EventTypeCreated, EventTypeDeleted}}, false},
		{"work agent nil config rejected", true, nil, true},
		{"work agent zero object types rejected", true, &ReactionConfig{Events: []ReactionEventType{EventTypeCreated}}, true},
		{"work agent multiple object types rejected", true, &ReactionConfig{ObjectTypes: []string{"a", "b"}, Events: []ReactionEventType{EventTypeCreated}}, true},
		{"work agent zero signals rejected", true, &ReactionConfig{ObjectTypes: []string{"Task"}}, true},
		{"work agent multiple signals rejected", true, &ReactionConfig{ObjectTypes: []string{"Task"}, Events: []ReactionEventType{EventTypeCreated, EventTypeUpdated}}, true},
		{"work agent deleted signal rejected", true, &ReactionConfig{ObjectTypes: []string{"Task"}, Events: []ReactionEventType{EventTypeDeleted}}, true},
		{"work agent empty concurrency rejected", true, &ReactionConfig{ObjectTypes: []string{"Task"}, Events: []ReactionEventType{EventTypeCreated}}, true},
		{"work agent parallel concurrency rejected", true, &ReactionConfig{ObjectTypes: []string{"Task"}, Events: []ReactionEventType{EventTypeCreated}, ConcurrencyStrategy: ConcurrencyParallel}, true},
		{"work agent created ok", true, oneType(), false},
		{"work agent updated ok", true, &ReactionConfig{ObjectTypes: []string{"Task"}, Events: []ReactionEventType{EventTypeUpdated}, ConcurrencyStrategy: ConcurrencySkip}, false},
		{"work agent status_changed ok", true, &ReactionConfig{ObjectTypes: []string{"Task"}, Events: []ReactionEventType{EventTypeStatusChanged}, ConcurrencyStrategy: ConcurrencySkip}, false},
		{"work agent assigned ok", true, &ReactionConfig{ObjectTypes: []string{"Task"}, Events: []ReactionEventType{EventTypeAssigned}, ConcurrencyStrategy: ConcurrencySkip}, false},
		{"work agent skip concurrency ok", true, &ReactionConfig{ObjectTypes: []string{"Task"}, Events: []ReactionEventType{EventTypeCreated}, ConcurrencyStrategy: ConcurrencySkip}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateWorkPickup(tt.hasWorkConfig, tt.rc)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// ---------- TriggerStatusValues ----------

func TestTriggerStatusValues_Default(t *testing.T) {
	assert.Equal(t, []string{"ready"}, (AgentWorkConfig{}).TriggerStatusValues())
	assert.Equal(t, []string{"todo"}, (AgentWorkConfig{TriggerStatuses: []string{"todo"}}).TriggerStatusValues())
}

func TestAgentWorkConfigIsZero_IncludesTriggerStatuses(t *testing.T) {
	assert.True(t, (AgentWorkConfig{}).IsZero())
	assert.False(t, (AgentWorkConfig{TriggerStatuses: []string{"todo"}}).IsZero())
}

// ---------- workPickupMatch (4-way) ----------

func TestWorkPickupMatch(t *testing.T) {
	agent := makeTestAgent("a1", "researcher", "p1", &ReactionConfig{Properties: []string{"/title"}})
	def := &AgentDefinition{WorkConfig: AgentWorkConfig{TriggerStatuses: []string{"todo", "review"}}}

	tests := []struct {
		name      string
		eventType ReactionEventType
		data      map[string]any
		want      bool
	}{
		{"created always matches", EventTypeCreated, map[string]any{}, true},
		{"updated matches intersecting property", EventTypeUpdated, map[string]any{"properties": []string{"/title", "/body"}}, true},
		{"updated no intersection", EventTypeUpdated, map[string]any{"properties": []string{"/body"}}, false},
		{"updated no changed paths", EventTypeUpdated, map[string]any{}, false},
		{"status_changed matches trigger status", EventTypeStatusChanged, map[string]any{"status": "todo"}, true},
		{"status_changed not in trigger statuses", EventTypeStatusChanged, map[string]any{"status": "done"}, false},
		{"assigned matches agent name", EventTypeAssigned, map[string]any{"assignee": "researcher"}, true},
		{"assigned other name", EventTypeAssigned, map[string]any{"assignee": "someone-else"}, false},
		{"assigned empty assignee", EventTypeAssigned, map[string]any{}, false},
		{"deleted never matches", EventTypeDeleted, map[string]any{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, workPickupMatch(tt.eventType, agent, def, tt.data))
		})
	}

	// updated with no declared properties on the agent matches any emitted
	// change; updated with no changed paths still never matches.
	plain := makeTestAgent("a2", "researcher", "p1", &ReactionConfig{ObjectTypes: []string{"Task"}, Events: []ReactionEventType{EventTypeUpdated}})
	assert.True(t, workPickupMatch(EventTypeUpdated, plain, def, map[string]any{"properties": []string{"/title"}}))
	assert.False(t, workPickupMatch(EventTypeUpdated, plain, def, map[string]any{}))

	// updated with declared properties matches only on intersection.
	declared := makeTestAgent("a3", "researcher", "p1", &ReactionConfig{Properties: []string{"/title"}})
	assert.True(t, workPickupMatch(EventTypeUpdated, declared, def, map[string]any{"properties": []string{"/title", "/body"}}))
	assert.False(t, workPickupMatch(EventTypeUpdated, declared, def, map[string]any{"properties": []string{"/body"}}))
}

// TestMatchWorkPickupIssueCreatedLane pins the created-event half of the issue
// start gate for a *legacy* definition (no per-type work rules). The legacy
// 4-way signal matches every created object, but a new GitHub issue is created
// by a source delivery in the lane that delivery chose — the pack's initial
// `backlog` lane — so `created always matches` would start a run for an issue the
// dispatcher deliberately left idle, and the claim/start decisions would
// disagree. A rules-based definition already matches on (objectType, status);
// both must answer "the lane move starts it", and an assignment stays a start
// signal for every definition.
func TestMatchWorkPickupIssueCreatedLane(t *testing.T) {
	legacy := makeTestAgent("a1", "coding", "p1", &ReactionConfig{ObjectTypes: []string{"GitHubIssue"}, Events: []ReactionEventType{EventTypeCreated}})
	legacyDef := &AgentDefinition{ID: "d1", WorkConfig: AgentWorkConfig{}}
	ruled := &AgentDefinition{ID: "d2", WorkConfig: AgentWorkConfig{ObjectRules: []AgentObjectRule{
		{ObjectType: "GitHubIssue", Triggers: []AgentWorkTrigger{{Status: "ready"}}},
	}}}
	autoStart := &AgentDefinition{ID: "d3", WorkConfig: AgentWorkConfig{ObjectRules: []AgentObjectRule{
		{ObjectType: "GitHubIssue", Triggers: []AgentWorkTrigger{{Status: "backlog"}}},
	}}}

	tests := []struct {
		name       string
		def        *AgentDefinition
		objectType string
		eventType  ReactionEventType
		data       map[string]any
		want       bool
	}{
		{"legacy waits in backlog", legacyDef, "GitHubIssue", EventTypeCreated, map[string]any{"status": "backlog"}, false},
		{"legacy starts in ready", legacyDef, "GitHubIssue", EventTypeCreated, map[string]any{"status": "ready"}, true},
		{"legacy does not start a review lane", legacyDef, "GitHubIssue", EventTypeCreated, map[string]any{"status": "review"}, false},
		{"legacy unknown status is not blocked", legacyDef, "GitHubIssue", EventTypeCreated, map[string]any{}, true},
		{"legacy other type still matches created", legacyDef, "Task", EventTypeCreated, map[string]any{"status": "backlog"}, true},
		{"legacy assignment still starts", legacyDef, "GitHubIssue", EventTypeAssigned, map[string]any{"assignee": "coding"}, true},
		{"no definition waits in backlog", nil, "GitHubIssue", EventTypeCreated, map[string]any{"status": "backlog"}, false},
		{"no definition starts in ready", nil, "GitHubIssue", EventTypeCreated, map[string]any{"status": "ready"}, true},
		{"ready rule waits in backlog", ruled, "GitHubIssue", EventTypeCreated, map[string]any{"status": "backlog"}, false},
		{"ready rule starts in ready", ruled, "GitHubIssue", EventTypeCreated, map[string]any{"status": "ready"}, true},
		{"backlog rule auto-starts", autoStart, "GitHubIssue", EventTypeCreated, map[string]any{"status": "backlog"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, ok := matchWorkPickup(tt.eventType, legacy, tt.def, tt.objectType, tt.data)
			assert.Equal(t, tt.want, ok)
		})
	}

	// A legacy definition whose declared trigger statuses name the landing lane
	// is the opt-in: it starts on ingest exactly as before this gate.
	opted := &AgentDefinition{ID: "d4", WorkConfig: AgentWorkConfig{TriggerStatuses: []string{"backlog"}}}
	_, ok := matchWorkPickup(EventTypeCreated, legacy, opted, "GitHubIssue", map[string]any{"status": "backlog"})
	assert.True(t, ok, "triggerStatuses naming backlog restores auto-start on ingest")
	_, ok = matchWorkPickup(EventTypeStatusChanged, legacy, opted, "GitHubIssue", map[string]any{"status": "backlog"})
	assert.True(t, ok, "a board move into the declared lane still dispatches")
}

func TestWorkPickupTriggerMetadata(t *testing.T) {
	assert.Equal(t, map[string]any{"work_trigger_event": "created"}, workPickupTriggerMetadata(EventTypeCreated, map[string]any{}))
	assert.Equal(t, map[string]any{"work_trigger_event": "status_changed", "work_claim_status": "todo"}, workPickupTriggerMetadata(EventTypeStatusChanged, map[string]any{"status": "todo"}))
	assert.Equal(t, map[string]any{"work_trigger_event": "assigned"}, workPickupTriggerMetadata(EventTypeAssigned, map[string]any{"assignee": "researcher"}))
}

// ---------- claimWorkObject claim-source dispatch ----------

type claimTransition struct{ from, to string }
type claimReady struct{ ready, inProgress string }

type recordingWorkObjectStore struct {
	head            *graph.WorkObjectHead
	readyClaims     []claimReady
	transitionCalls []claimTransition
}

func (r *recordingWorkObjectStore) GetHeadObject(ctx context.Context, projectID, canonicalID string) (*graph.WorkObjectHead, error) {
	if r.head != nil {
		return r.head, nil
	}
	return &graph.WorkObjectHead{CanonicalID: canonicalID, Type: "Task", Version: 1, Status: "todo"}, nil
}
func (r *recordingWorkObjectStore) FindHeadByTypeAndKey(ctx context.Context, projectID, objType, key string) (*graph.WorkObjectHead, error) {
	return nil, nil
}
func (r *recordingWorkObjectStore) ClaimWorkObject(ctx context.Context, projectID, canonicalID, readyStatus, inProgressStatus string) (bool, error) {
	r.readyClaims = append(r.readyClaims, claimReady{readyStatus, inProgressStatus})
	return true, nil
}
func (r *recordingWorkObjectStore) TransitionWorkObject(ctx context.Context, projectID, canonicalID string, t graph.WorkObjectTransition) (bool, error) {
	r.transitionCalls = append(r.transitionCalls, claimTransition{t.FromStatus, t.ToStatus})
	return true, nil
}
func (r *recordingWorkObjectStore) CompleteWorkObject(ctx context.Context, projectID, canonicalID, inProgressStatus, doneStatus, reviewStatus string, requiresReview bool) (bool, error) {
	return true, nil
}
func (r *recordingWorkObjectStore) BlockWorkObject(ctx context.Context, projectID, canonicalID, inProgressStatus, blockedStatus string) (bool, error) {
	return true, nil
}
func (r *recordingWorkObjectStore) UnassignWorkObject(ctx context.Context, projectID, canonicalID, inProgressStatus, readyStatus string) (bool, error) {
	return true, nil
}
func (r *recordingWorkObjectStore) ApproveWorkObject(ctx context.Context, projectID, canonicalID, reviewStatus, doneStatus, reviewerID string) (bool, error) {
	return true, nil
}
func (r *recordingWorkObjectStore) RequestChangesWorkObject(ctx context.Context, projectID, canonicalID, reviewStatus, revisionStatus string, reworkAgentID *uuid.UUID) (bool, error) {
	return true, nil
}
func (r *recordingWorkObjectStore) ReassignWorkObject(ctx context.Context, projectID, canonicalID string, assignee *string) (bool, error) {
	return true, nil
}
func (r *recordingWorkObjectStore) UpdateWorkObjectStatus(ctx context.Context, projectID, canonicalID, status, reviewStatus string) (bool, error) {
	return true, nil
}
func (r *recordingWorkObjectStore) CancelWorkObject(ctx context.Context, projectID, canonicalID, blockedStatus string) (bool, error) {
	return true, nil
}
func (r *recordingWorkObjectStore) ListWorkObjectsByStatus(ctx context.Context, projectID, status string, olderThan time.Time, limit int) ([]*graph.WorkObjectHead, error) {
	return nil, nil
}
func (r *recordingWorkObjectStore) ListWorkItems(ctx context.Context, projectID, status, typeName string, limit int) ([]*graph.WorkItem, error) {
	return nil, nil
}
func (r *recordingWorkObjectStore) ListWorkItemsWorkingOn(ctx context.Context, projectID, agentDefinitionID string, limit int) ([]*graph.WorkItem, error) {
	return nil, nil
}
func (r *recordingWorkObjectStore) GetObjectTypeWorkConfig(ctx context.Context, projectID, typeName string) (*agents.ObjectTypeWorkConfig, error) {
	return nil, nil
}

func (r *recordingWorkObjectStore) ListWorkItemVersions(ctx context.Context, projectID, doneStatus string, since time.Time) ([]*graph.WorkItemVersion, error) {
	return nil, nil
}

func newClaimPool(store WorkObjectStore) *WorkerPool {
	pool := NewWorkerPool(nil, nil, testAgentLogger(), 0, time.Second)
	pool.SetWorkObjectStore(store)
	return pool
}

func runWithMetadata(event ReactionEventType, claimStatus string) *AgentRun {
	run := &AgentRun{SubjectObjectID: strPtr("obj-1")}
	if event != "" {
		meta := map[string]any{"work_trigger_event": string(event)}
		if claimStatus != "" {
			meta["work_claim_status"] = claimStatus
		}
		run.TriggerMetadata = meta
	}
	return run
}

func TestClaimWorkObject_PickupSources(t *testing.T) {
	agent := makeTestAgent("a1", "researcher", "p1", nil)
	def := &AgentDefinition{WorkConfig: AgentWorkConfig{TriggerStatuses: []string{"todo"}}}

	t.Run("status_changed asserts the matched status", func(t *testing.T) {
		store := &recordingWorkObjectStore{}
		pool := newClaimPool(store)
		claimed, err := pool.claimWorkObject(context.Background(), runWithMetadata(EventTypeStatusChanged, "todo"), agent, def)
		require.NoError(t, err)
		assert.True(t, claimed)
		assert.Empty(t, store.transitionCalls)
		assert.Empty(t, store.readyClaims)
	})

	t.Run("status_changed off the matched status is skipped", func(t *testing.T) {
		store := &recordingWorkObjectStore{head: &graph.WorkObjectHead{Status: "done"}}
		pool := newClaimPool(store)
		claimed, err := pool.claimWorkObject(context.Background(), runWithMetadata(EventTypeStatusChanged, "todo"), agent, def)
		require.NoError(t, err)
		assert.False(t, claimed)
	})

	t.Run("assigned claims the current status", func(t *testing.T) {
		store := &recordingWorkObjectStore{}
		pool := newClaimPool(store)
		claimed, err := pool.claimWorkObject(context.Background(), runWithMetadata(EventTypeAssigned, ""), agent, def)
		require.NoError(t, err)
		assert.True(t, claimed)
		assert.Empty(t, store.transitionCalls)
	})

	t.Run("created claims from ready", func(t *testing.T) {
		store := &recordingWorkObjectStore{head: &graph.WorkObjectHead{Status: "ready"}}
		pool := newClaimPool(store)
		claimed, err := pool.claimWorkObject(context.Background(), runWithMetadata(EventTypeCreated, ""), agent, def)
		require.NoError(t, err)
		assert.True(t, claimed)
		assert.Empty(t, store.transitionCalls)
	})

	t.Run("claim-status-only metadata asserts that status", func(t *testing.T) {
		store := &recordingWorkObjectStore{head: &graph.WorkObjectHead{Status: "todo"}}
		pool := newClaimPool(store)
		run := &AgentRun{SubjectObjectID: strPtr("obj-1"), TriggerMetadata: map[string]any{"work_claim_status": "todo"}}
		claimed, err := pool.claimWorkObject(context.Background(), run, agent, def)
		require.NoError(t, err)
		assert.True(t, claimed)
	})

	t.Run("legacy dispatch without metadata claims from ready", func(t *testing.T) {
		store := &recordingWorkObjectStore{head: &graph.WorkObjectHead{Status: "ready"}}
		pool := newClaimPool(store)
		claimed, err := pool.claimWorkObject(context.Background(), runWithMetadata("", ""), agent, def)
		require.NoError(t, err)
		assert.True(t, claimed)
	})
}

// ---------- reactionSubscribesToWork ----------

func TestReactionSubscribesToWork(t *testing.T) {
	assert.True(t, reactionSubscribesToWork(&ReactionConfig{Events: []ReactionEventType{EventTypeCreated}}))
	assert.True(t, reactionSubscribesToWork(&ReactionConfig{Events: []ReactionEventType{EventTypeStatusChanged}}))
	assert.False(t, reactionSubscribesToWork(&ReactionConfig{Events: []ReactionEventType{EventTypeUpdated}}))
	assert.False(t, reactionSubscribesToWork(&ReactionConfig{Events: []ReactionEventType{EventTypeAssigned}}))
}
