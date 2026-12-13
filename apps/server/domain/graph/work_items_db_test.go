package graph_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/runstatus"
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

	// A runtime agent (kb.agents) plus two runs for objA: an older completed run
	// and a newer failed run — the projection must pick the newest (failed, with
	// its failure class). 00113 renamed the retired success/error spellings, so
	// seed the canonical values; a retired literal would model a row the
	// projection can no longer produce.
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
	insertRun(objA.CanonicalID.String(), string(runstatus.Success), "", time.Now().Add(-time.Hour))
	insertRun(objA.CanonicalID.String(), string(runstatus.Error), "deterministic", time.Now())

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
	require.Equal(t, string(runstatus.Error), a.LatestRunStatus)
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

// TestListWorkItems_NewestPerType pins the two properties the board page depends
// on: rows are newest first, and the limit is applied per (project, type) — a
// busy type cannot crowd every other type off the page.
//
// The old query ended `ORDER BY updated_at ASC LIMIT n`, so the board fetched the
// OLDEST n rows of every type together. In production that window held 677 board
// objects dated 2026-11-15..19, with none of the four items then in review or
// revision, while all 42 ready issues were newer than the window — the board read
// as broken without anything having failed.
func TestListWorkItems_NewestPerType(t *testing.T) {
	ctx, svc, projectID, _, db := setupTwoProjectService(t)

	schemaID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'newest-per-type-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, schemaID, `[{"name":"BoardTask","boardEnabled":true},{"name":"ReviewLane","boardEnabled":true}]`).Exec(ctx)
	require.NoError(t, err)
	assignmentID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas (id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, assignmentID, projectID, schemaID).Exec(ctx)
	require.NoError(t, err)

	ready := "ready"
	// create ages one object by rewriting updated_at, so "newest" is a fact the
	// test owns rather than a side effect of insert order.
	create := func(objType, key string, age time.Duration) *graph.GraphObjectResponse {
		t.Helper()
		obj, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
			Type: objType, Key: strPtr(key), Status: &ready,
		}, nil)
		require.NoError(t, err)
		_, err = db.NewRaw(`
			UPDATE kb.graph_objects
			SET updated_at = now() - make_interval(secs => ?)
			WHERE canonical_id = ?::uuid AND supersedes_id IS NULL AND branch_id IS NULL`,
			age.Seconds(), obj.CanonicalID.String()).Exec(ctx)
		require.NoError(t, err)
		return obj
	}

	taskOld := create("BoardTask", "task-old", 3*time.Hour)
	taskMid := create("BoardTask", "task-mid", 2*time.Hour)
	taskNew := create("BoardTask", "task-new", time.Hour)
	laneOld := create("ReviewLane", "lane-old", 3*time.Hour)
	laneMid := create("ReviewLane", "lane-mid", 2*time.Hour)
	laneNew := create("ReviewLane", "lane-new", time.Hour)

	items, err := svc.ListWorkItems(ctx, projectID.String(), "", "", 2)
	require.NoError(t, err)
	require.Len(t, items, 4, "limit is per type: two types × two items")

	// The newest two of each type survive; the oldest of each is cut.
	got := map[string]bool{}
	for _, it := range items {
		got[it.CanonicalID] = true
	}
	for _, want := range []*graph.GraphObjectResponse{taskMid, taskNew, laneMid, laneNew} {
		require.True(t, got[want.CanonicalID.String()], "%s should be inside the newest-per-type window", *want.Key)
	}
	for _, cut := range []*graph.GraphObjectResponse{taskOld, laneOld} {
		require.False(t, got[cut.CanonicalID.String()], "%s should be outside the newest-per-type window", *cut.Key)
	}

	// And the rows come back newest first, tiebroken by canonical id so the
	// order is total.
	for i := 1; i < len(items); i++ {
		prev, cur := items[i-1], items[i]
		require.False(t, cur.UpdatedAt.After(prev.UpdatedAt),
			"row %d (%s) is newer than its predecessor (%s)", i, cur.Key, prev.Key)
		if cur.UpdatedAt.Equal(prev.UpdatedAt) {
			require.Less(t, cur.CanonicalID, prev.CanonicalID, "equal updated_at must fall back to canonical_id DESC")
		}
	}
}

// TestListWorkItemsWorkingOn_Attribution pins the agent dashboard's "Working on
// now" selector: an object is the definition's work while a LIVE run on its
// subject is attributed to the definition.
//
// The run's own agent_definition_id is NULL for every live run in production
// (the #873 backfill did not cover them), so the attribution has to fall back to
// the agent row's column; filtering on the run column alone returns nothing, which
// is the failure this test exists to prevent.
func TestListWorkItemsWorkingOn_Attribution(t *testing.T) {
	ctx, svc, projectID, _, db := setupTwoProjectService(t)

	schemaID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'working-on-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, schemaID, `[{"name":"BoardTask","boardEnabled":true}]`).Exec(ctx)
	require.NoError(t, err)
	assignmentID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas (id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, assignmentID, projectID, schemaID).Exec(ctx)
	require.NoError(t, err)

	defA, defB := uuid.NewString(), uuid.NewString()
	for _, def := range []struct{ id, name string }{{defA, "coding"}, {defB, "reviewer"}} {
		_, err = db.NewRaw(`
			INSERT INTO kb.agent_definitions (id, project_id, name, visibility)
			VALUES (?::uuid, ?::uuid, ?, 'project')`, def.id, projectID.String(), def.name).Exec(ctx)
		require.NoError(t, err)
	}

	agentA, agentB := uuid.NewString(), uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id, agent_definition_id)
		VALUES (?::uuid, 'coding-agent', 'graph', '', ?::uuid, ?::uuid)`,
		agentA, projectID.String(), defA).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id, agent_definition_id)
		VALUES (?::uuid, 'reviewer-agent', 'graph', '', ?::uuid, ?::uuid)`,
		agentB, projectID.String(), defB).Exec(ctx)
	require.NoError(t, err)

	ready := "ready"
	create := func(key string) *graph.GraphObjectResponse {
		t.Helper()
		obj, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
			Type: "BoardTask", Key: strPtr(key), Status: &ready,
		}, nil)
		require.NoError(t, err)
		return obj
	}
	insertRun := func(agentID, subject, status string, runDefinition any) {
		t.Helper()
		_, err := db.NewRaw(`
			INSERT INTO kb.agent_runs (id, agent_id, status, subject_object_id, agent_definition_id, started_at, created_at)
			VALUES (?::uuid, ?::uuid, ?, ?::uuid, ?, NOW(), NOW())`,
			uuid.NewString(), agentID, status, subject, runDefinition).Exec(ctx)
		require.NoError(t, err)
	}

	// A: executing via the agent row's definition only — the production shape.
	liveViaAgent := create("live-via-agent")
	insertRun(agentA, liveViaAgent.CanonicalID.String(), "working", nil)

	// A: attributed on the run row itself (the backfilled shape).
	liveViaRun := create("live-via-run")
	insertRun(agentA, liveViaRun.CanonicalID.String(), "submitted", defA)

	// A: a paused run is live on purpose — a human answering must not make the
	// item look idle and get it executed twice.
	paused := create("paused-via-agent")
	insertRun(agentA, paused.CanonicalID.String(), "input-required", nil)

	// A: a terminal run is not live.
	finished := create("finished-via-agent")
	insertRun(agentA, finished.CanonicalID.String(), "completed", nil)

	// B: live, but somebody else's work.
	otherAgent := create("other-agent-live")
	insertRun(agentB, otherAgent.CanonicalID.String(), "working", nil)

	items, err := svc.ListWorkItemsWorkingOn(ctx, projectID.String(), defA, 10)
	require.NoError(t, err)

	got := map[string]bool{}
	for _, it := range items {
		got[it.CanonicalID] = true
	}
	require.True(t, got[liveViaAgent.CanonicalID.String()], "a live run attributed through the agent row must be returned")
	require.True(t, got[liveViaRun.CanonicalID.String()], "a live run attributed on the run row must be returned")
	require.True(t, got[paused.CanonicalID.String()], "input-required is live: the item is still owned by the run")
	require.False(t, got[finished.CanonicalID.String()], "a terminal run is not work in progress")
	require.False(t, got[otherAgent.CanonicalID.String()], "another definition's live run is not this agent's work")
	require.Len(t, items, 3)
}

// TestListWorkItemVersions_NarrowProjection verifies the work-insights stats read
// returns the narrow WorkItemVersion projection — identity, version, status and
// created_at — rather than full GraphObject rows, and that it still returns every
// version of an item that is currently open (issue #1817).
func TestListWorkItemVersions_NarrowProjection(t *testing.T) {
	ctx, svc, projectID, _, db := setupTwoProjectService(t)

	// A schema pack declaring BoardTask board-enabled for this project.
	schemaID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'narrow-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, schemaID, `[{"name":"BoardTask","boardEnabled":true}]`).Exec(ctx)
	require.NoError(t, err)

	assignmentID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas (id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, assignmentID, projectID, schemaID).Exec(ctx)
	require.NoError(t, err)

	ready, inProgress := "ready", "in_progress"
	obj, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       "BoardTask",
		Key:        strPtr("narrow-1"),
		Status:     &ready,
		Properties: map[string]any{"description": "a body the stats read must not carry"},
	}, nil)
	require.NoError(t, err)

	claimed, err := svc.ClaimWorkObject(ctx, projectID.String(), obj.CanonicalID.String(), ready, inProgress)
	require.NoError(t, err)
	require.True(t, claimed)

	versions, err := svc.ListWorkItemVersions(ctx, projectID.String(), "done", time.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, versions, 2, "an open item's full history is returned")

	require.Equal(t, obj.CanonicalID, versions[0].CanonicalID)
	require.Equal(t, 1, versions[0].Version)
	require.NotNil(t, versions[0].Status)
	require.Equal(t, ready, *versions[0].Status)
	require.False(t, versions[0].CreatedAt.IsZero(), "the version timestamp is selected")

	require.Equal(t, 2, versions[1].Version)
	require.NotNil(t, versions[1].Status)
	require.Equal(t, inProgress, *versions[1].Status)
}

// TestListWorkItems_ProjectsWorkObjectClaim verifies the board reads the
// execution claim (kb.work_leases, scope work_object) instead of inferring the
// owner from the latest run: the holder and its expiry ride on the card, and a
// lapsed lease is still named with its past expiry rather than dropped, because
// the holder run outlives the lease.
func TestListWorkItems_ProjectsWorkObjectClaim(t *testing.T) {
	ctx, svc, projectID, _, db := setupTwoProjectService(t)

	schemaID := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, 'claim-pack', '1.0.0', ?::jsonb, '{}'::jsonb, NOW(), NOW())
	`, schemaID, `[{"name":"BoardTask","boardEnabled":true}]`).Exec(ctx)
	require.NoError(t, err)

	assignmentID := uuid.NewString()
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas (id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, assignmentID, projectID, schemaID).Exec(ctx)
	require.NoError(t, err)

	ready := "ready"
	mkObject := func(key string) *graph.GraphObjectResponse {
		name := "Item " + key
		obj, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
			Type: "BoardTask", Key: strPtr(key), Name: &name, Status: &ready,
		}, nil)
		require.NoError(t, err)
		return obj
	}
	held := mkObject("claim-held")
	expired := mkObject("claim-expired")

	agentID := uuid.NewString()
	_, err = db.NewRaw(`INSERT INTO kb.agents (id, name, strategy_type, cron_schedule, project_id)
		VALUES (?,?,?,?,?)`, agentID, "claim-agent", "graph", "", projectID.String()).Exec(ctx)
	require.NoError(t, err)

	insertRun := func(subjectCanonical string) string {
		runID := uuid.NewString()
		_, err := db.NewRaw(`
			INSERT INTO kb.agent_runs (id, agent_id, status, subject_object_id, started_at, created_at)
			VALUES (?, ?, 'working', ?::uuid, NOW(), NOW())`,
			runID, agentID, subjectCanonical).Exec(ctx)
		require.NoError(t, err)
		return runID
	}
	insertLease := func(subjectCanonical, runID, expiry string) {
		_, err := db.NewRaw(`
			INSERT INTO kb.work_leases (project_id, scope, target_id, slot, holder_run_id, expires_at)
			VALUES (?::uuid, 'work_object', ?::uuid, 0, ?::uuid, `+expiry+`)`,
			projectID, subjectCanonical, runID).Exec(ctx)
		require.NoError(t, err)
	}

	heldRun := insertRun(held.CanonicalID.String())
	insertLease(held.CanonicalID.String(), heldRun, "now() + interval '1 hour'")
	expiredRun := insertRun(expired.CanonicalID.String())
	insertLease(expired.CanonicalID.String(), expiredRun, "now() - interval '1 hour'")

	items, err := svc.ListWorkItems(ctx, projectID.String(), "", "", 100)
	require.NoError(t, err)

	byCanonical := map[string]*graph.WorkItem{}
	for _, it := range items {
		byCanonical[it.CanonicalID] = it
	}

	got := byCanonical[held.CanonicalID.String()]
	require.NotNil(t, got)
	require.Equal(t, heldRun, got.ClaimedByRunID)
	require.Equal(t, "claim-agent", got.ClaimedByAgentName)
	require.NotNil(t, got.ClaimedAt)
	require.NotNil(t, got.ClaimExpiresAt)

	dead := byCanonical[expired.CanonicalID.String()]
	require.NotNil(t, dead)
	require.Equal(t, expiredRun, dead.ClaimedByRunID,
		"a lapsed lease still names its holder; the board must not call a locked object free")
	require.NotNil(t, dead.ClaimExpiresAt)
	require.True(t, dead.ClaimExpiresAt.Before(time.Now()),
		"the lapsed lease is reported with its past expiry, not hidden")
}
