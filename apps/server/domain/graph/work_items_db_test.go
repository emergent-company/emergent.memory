package graph_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// TestListWorkItems_JoinsLatestRun verifies the board projection: board-enabled
// objects are joined to their latest run (execution status + failure class +
// run count) keyed on subject_object_id = canonical_id, ordered by updated_at,
// and filterable by status and type.
func TestListWorkItems_JoinsLatestRun(t *testing.T) {
	ctx, svc, projectID, _, db := setupTwoProjectService(t)

	// A single schema pack declaring BoardTask + Research board-enabled.
	schemaID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'board-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, schemaID, `[{"name":"BoardTask","boardEnabled":true},{"name":"Research","boardEnabled":true}]`).Exec(ctx)
	require.NoError(t, err)

	assignmentID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas (id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, assignmentID, projectID, schemaID).Exec(ctx)
	require.NoError(t, err)

	ready := "ready"
	blocked := "blocked"
	nameA := "Ship the release notes"
	objA, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       "BoardTask",
		Key:        strPtr("a-1"),
		Name:       &nameA,
		Status:     &ready,
		Properties: map[string]any{"description": "Draft the 0.99 release notes."},
	}, nil)
	require.NoError(t, err)
	objB, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "Research", Key: strPtr("b-1"), Status: &blocked,
	}, nil)
	require.NoError(t, err)

	// A runtime agent (kb.agents) plus two runs for objA: an older success run and
	// a newer error run — the projection must pick the newest (error, with its
	// failure class).
	agentID := uuid.NewString()
	_, err = db.NewRaw(`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id) VALUES (?,?,?,?,?)`,
		agentID, "board-agent", "graph", "", projectID.String()).Exec(ctx)
	require.NoError(t, err)

	insertRun := func(subjectCanonical string, status, failureClass string, createdAt time.Time) {
		var fc any
		if failureClass != "" {
			fc = failureClass
		}
		_, err = db.NewRaw(`
			INSERT INTO kb.agent_runs (id, agent_id, status, subject_object_id, failure_class, started_at, created_at)
			VALUES (?, ?, ?, ?::uuid, ?, NOW(), ?)`,
			uuid.NewString(), agentID, status, subjectCanonical, fc, createdAt).Exec(ctx)
		require.NoError(t, err)
	}
	insertRun(objA.CanonicalID.String(), "success", "", time.Now().Add(-time.Hour))
	insertRun(objA.CanonicalID.String(), "error", "deterministic", time.Now())

	// Filter by status and type.
	items, err := svc.ListWorkItems(ctx, projectID.String(), "", "", 100)
	require.NoError(t, err)
	require.Len(t, items, 2)

	byCanonical := map[string]*graph.WorkItem{}
	for _, it := range items {
		byCanonical[it.CanonicalID] = it
	}

	a := byCanonical[objA.CanonicalID.String()]
	require.NotNil(t, a)
	require.Equal(t, "ready", a.Status)
	require.Equal(t, "BoardTask", a.Type)
	require.Equal(t, "a-1", a.Key)
	require.Equal(t, "error", a.LatestRunStatus)
	require.False(t, a.IsWorking, "a terminal run is not working")
	require.Equal(t, "deterministic", a.LatestRunFailureClass)
	require.Equal(t, 2, a.RunCount)
	require.NotNil(t, a.Name)
	require.Equal(t, nameA, *a.Name)
	require.Equal(t, graph.ObjectRef(objA.CanonicalID), a.Ref)
	require.Equal(t, "Draft the 0.99 release notes.", a.Properties["description"])

	b := byCanonical[objB.CanonicalID.String()]
	require.NotNil(t, b)
	require.Equal(t, "blocked", b.Status)
	require.Equal(t, "", b.LatestRunStatus)
	require.Equal(t, 0, b.RunCount)
	// A nameless object stays nil so a card can fall back to key/type+id.
	require.Nil(t, b.Name)
	require.Equal(t, graph.ObjectRef(objB.CanonicalID), b.Ref)

	// Status filter.
	readyOnly, err := svc.ListWorkItems(ctx, projectID.String(), "ready", "", 100)
	require.NoError(t, err)
	require.Len(t, readyOnly, 1)
	require.Equal(t, objA.CanonicalID.String(), readyOnly[0].CanonicalID)

	// Type filter.
	researchOnly, err := svc.ListWorkItems(ctx, projectID.String(), "", "Research", 100)
	require.NoError(t, err)
	require.Len(t, researchOnly, 1)
	require.Equal(t, objB.CanonicalID.String(), researchOnly[0].CanonicalID)

	// IsWorking must follow the canonical run statuses. Before #992 it compared
	// the retired queued/running/paused names, so it was false for every live
	// run and the board never showed execution state.
	nameC := "Live run task"
	objC, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "BoardTask", Key: strPtr("c-1"), Name: &nameC, Status: &ready,
	}, nil)
	require.NoError(t, err)
	insertRun(objC.CanonicalID.String(), "working", "", time.Now())

	findLive := func() *graph.WorkItem {
		t.Helper()
		items, err := svc.ListWorkItems(ctx, projectID.String(), "", "BoardTask", 100)
		require.NoError(t, err)
		for _, it := range items {
			if it.CanonicalID == objC.CanonicalID.String() {
				return it
			}
		}
		require.FailNow(t, "live item missing from the board projection")
		return nil
	}

	live := findLive()
	require.Equal(t, "working", live.LatestRunStatus)
	require.True(t, live.IsWorking, "a working run must mark the item as working")

	// A run parked on a human is still live.
	_, err = db.NewRaw(
		`UPDATE kb.agent_runs SET status = 'input-required' WHERE subject_object_id = ?::uuid`,
		objC.CanonicalID.String()).Exec(ctx)
	require.NoError(t, err)
	require.True(t, findLive().IsWorking, "an input-required run must mark the item as working")

	// Once the run is terminal the item stops showing execution.
	_, err = db.NewRaw(
		`UPDATE kb.agent_runs SET status = 'completed', completed_at = now() WHERE subject_object_id = ?::uuid`,
		objC.CanonicalID.String()).Exec(ctx)
	require.NoError(t, err)
	require.False(t, findLive().IsWorking, "a completed run is not working")
}

// TestListWorkItems_ProjectsQueueState pins the queued/executing split the board
// needs: a run is created "submitted" and its job "pending" in the same
// transaction, so the run status alone cannot say whether a worker has it — the
// job row can. Without this, a card waiting 49 minutes behind a busy worker and
// a card nothing will ever claim render identically.
func TestListWorkItems_ProjectsQueueState(t *testing.T) {
	ctx, svc, projectID, _, db := setupTwoProjectService(t)

	schemaID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'queue-state-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, schemaID, `[{"name":"BoardTask","boardEnabled":true}]`).Exec(ctx)
	require.NoError(t, err)
	assignmentID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas (id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, assignmentID, projectID, schemaID).Exec(ctx)
	require.NoError(t, err)

	agentID := uuid.NewString()
	_, err = db.NewRaw(`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id) VALUES (?,?,?,?,?)`,
		agentID, "queue-agent", "graph", "", projectID.String()).Exec(ctx)
	require.NoError(t, err)

	ready := "ready"
	// insertQueuedRun creates a submitted run with its dispatch job in the given
	// status, aged by the given duration.
	insertQueuedRun := func(key string, jobStatus string, age time.Duration) *graph.WorkItem {
		t.Helper()
		obj, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
			Type: "BoardTask", Key: strPtr(key), Status: &ready,
		}, nil)
		require.NoError(t, err)
		runID := uuid.NewString()
		_, err = db.NewRaw(`
			INSERT INTO kb.agent_runs (id, agent_id, status, subject_object_id, started_at, created_at)
			VALUES (?, ?, 'submitted', ?::uuid, NOW(), now() - make_interval(secs => ?))`,
			runID, agentID, obj.CanonicalID.String(), age.Seconds()).Exec(ctx)
		require.NoError(t, err)
		_, err = db.NewRaw(`
			INSERT INTO kb.agent_run_jobs (id, run_id, status, queue, project_id, created_at)
			VALUES (?, ?, ?, 'default', ?::uuid, now() - make_interval(secs => ?))`,
			uuid.NewString(), runID, jobStatus, projectID.String(), age.Seconds()).Exec(ctx)
		require.NoError(t, err)
		items, err := svc.ListWorkItems(ctx, projectID.String(), "", "BoardTask", 100)
		require.NoError(t, err)
		for _, it := range items {
			if it.CanonicalID == obj.CanonicalID.String() {
				return it
			}
		}
		require.FailNow(t, "queued item missing from the board projection")
		return nil
	}

	// Pending job, 49 minutes old: waiting for a worker, and the age says how
	// long. This is the "healthy backlog looks like a hang" case.
	queued := insertQueuedRun("queued-1", "pending", 49*time.Minute)
	require.True(t, queued.IsWorking, "a submitted run is live")
	require.True(t, queued.LatestRunQueued, "a submitted run with a pending job is queued")
	require.GreaterOrEqual(t, queued.LatestRunAgeSeconds, 48*60)
	require.Less(t, queued.LatestRunAgeSeconds, 51*60)

	// Processing job: the same submitted run status, but a worker owns it, so it
	// is not queued.
	running := insertQueuedRun("queued-2", "processing", 5*time.Minute)
	require.True(t, running.IsWorking)
	require.False(t, running.LatestRunQueued, "a run with a claimed job is executing, not queued")
	require.GreaterOrEqual(t, running.LatestRunAgeSeconds, 4*60)
}

// TestListWorkItems_ProjectsBlockFailureClass is the #1032 visibility guard: a
// budget-parked item must project the block's failure class, so the board can
// distinguish a spending-cap park from a poisoned item or a human cancel.
func TestListWorkItems_ProjectsBlockFailureClass(t *testing.T) {
	ctx, svc, projectID, _, db := setupTwoProjectService(t)

	schemaID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'budget-park-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, schemaID, `[{"name":"BoardTask","boardEnabled":true}]`).Exec(ctx)
	require.NoError(t, err)
	assignmentID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas (id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, assignmentID, projectID, schemaID).Exec(ctx)
	require.NoError(t, err)

	ready := "ready"
	obj, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "BoardTask", Key: strPtr("budget-parked"), Status: &ready,
	}, nil)
	require.NoError(t, err)

	_, err = db.NewRaw(`
		INSERT INTO kb.work_blocks (canonical_id, project_id, reason, failure_class, blocked_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?, 'budget', NOW(), NOW(), NOW())
	`, obj.CanonicalID.String(), projectID.String(), "dispatch refused: budget exceeded; raise budget_usd").Exec(ctx)
	require.NoError(t, err)

	items, err := svc.ListWorkItems(ctx, projectID.String(), "", "BoardTask", 100)
	require.NoError(t, err)
	require.Len(t, items, 1)
	require.True(t, items[0].Blocked)
	require.Equal(t, "budget", items[0].BlockFailureClass)
	require.Contains(t, items[0].BlockReason, "budget_usd")
}
