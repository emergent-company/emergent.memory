package agents

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// TestTriggerEnqueueSkipsObjectThatFailsRuleConditions pins the created /
// status_changed dispatch path, not only the reconciler: a work rule's
// properties narrow what wakes the agent on the event path too. A `severity
// equals high` rule must enqueue for a high-severity item and skip a low one.
// Without the gate on this path the low item would start a run and dedupe would
// then hide it from the reconciler, so this test fails if the gate is removed.
func TestTriggerEnqueueSkipsObjectThatFailsRuleConditions(t *testing.T) {
	ctx, db, repo, projectID := setupWorkObjectDispatch(t)
	defID := insertWorkDefinition(t, db, ctx, projectID, "triager",
		`{"objectRules":[{"objectType":"ResearchRequest","triggers":[{"status":"ready"}],"match":[{"path":"severity","operator":"equals","value":"high"}]}]}`)
	agentID := insertWorkAgent(t, db, ctx, projectID, "triager", defID)
	_, err := db.ExecContext(ctx,
		`UPDATE kb.agents SET trigger_type = 'reaction', reaction_config = '{"objectTypes":["ResearchRequest"],"events":["created","status_changed"]}'::jsonb WHERE id = ?`,
		agentID)
	require.NoError(t, err)

	agent, err := repo.FindByID(ctx, agentID, &projectID)
	require.NoError(t, err)
	def, err := repo.ResolveDefinitionForAgent(ctx, agent)
	require.NoError(t, err)

	dispatch := func(t *testing.T, canonicalID, severity string) {
		t.Helper()
		ts := newWorkTriggerService(repo)
		ts.SetWorkObjectStore(headWithProperties{
			fakeWorkObjectStore: &fakeWorkObjectStore{},
			head: &graph.WorkObjectHead{
				ProjectID:   projectID,
				CanonicalID: canonicalID,
				Status:      "ready",
				Type:        "ResearchRequest",
				Version:     1,
				Assignee:    "triager",
				Properties:  map[string]any{"severity": severity},
			},
		})
		input := map[string]any{
			"id":   canonicalID,
			"data": map[string]any{"status": "ready", "assignee": "triager"},
		}
		ts.enqueueWorkRun(ctx, agent, def, "ResearchRequest", EventTypeStatusChanged, projectID, input)
	}

	matchingID := uuid.NewString()
	rejectedID := uuid.NewString()
	insertWorkObject(t, db, ctx, projectID, matchingID, "match-1", "ready")
	insertWorkObject(t, db, ctx, projectID, rejectedID, "match-2", "ready")
	dispatch(t, matchingID, "high")
	dispatch(t, rejectedID, "low")

	require.Equal(t, 1, countQueuedRuns(t, db, ctx, agentID, matchingID),
		"an item that satisfies the rule conditions must start a run")
	require.Equal(t, 0, countQueuedRuns(t, db, ctx, agentID, rejectedID),
		"an item that fails the rule conditions must not start a run")
}
