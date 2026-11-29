package agents

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"

	"github.com/emergent-company/emergent.memory/domain/scheduler"
)

const projectSyncProjectID = "p-delete-me"

func newProjectSyncService(t *testing.T) (*TriggerService, *scheduler.Scheduler, sqlmock.Sqlmock) {
	t.Helper()
	sqldb, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sqldb.Close() })

	repo := NewRepository(bun.NewDB(sqldb, pgdialect.New()))
	sched := scheduler.NewScheduler(agentDeleteTestLogger())
	ts := NewTriggerService(sched, nil, repo, nil, agentDeleteTestLogger())
	return ts, sched, mock
}

func expectProjectAgents(mock sqlmock.Sqlmock, projectID string, rows ...agentSyncRow) {
	columns := []string{"id", "project_id", "name", "enabled", "trigger_type", "cron_schedule"}
	result := sqlmock.NewRows(columns)
	for _, r := range rows {
		result.AddRow(r.id, projectID, r.name, r.enabled, r.triggerType, r.cronSchedule)
	}
	mock.ExpectQuery(`(?s)SELECT .* FROM "kb"\."agents" AS "a" WHERE .*project_id = '` + projectID + `'.*ORDER BY .*created_at.* DESC`).
		WillReturnRows(result)
}

func expectProjectDeletionState(mock sqlmock.Sqlmock, projectID string, deletedAt any) {
	rows := sqlmock.NewRows([]string{"deleted_at"})
	rows.AddRow(deletedAt)
	mock.ExpectQuery(`(?s)SELECT "deleted_at" FROM kb\.projects WHERE \(id = '` + projectID + `'\)`).
		WillReturnRows(rows)
}

type agentSyncRow struct {
	id           string
	name         string
	enabled      bool
	triggerType  string
	cronSchedule string
}

// TestSyncProjectAgents_DeletedProjectTearsDownRegistrations proves a project
// soft-delete stops its agents in the same operation: both the cron task and
// the event listener disappear, so a scheduled agent cannot keep waking against
// a project the UI reports as gone (#1287).
func TestSyncProjectAgents_DeletedProjectTearsDownRegistrations(t *testing.T) {
	ts, sched, mock := newProjectSyncService(t)

	agent := makeTestAgent("a1", "diane-deploy-monitor", projectSyncProjectID, &ReactionConfig{
		ObjectTypes: []string{"document"},
		Events:      []ReactionEventType{EventTypeCreated},
	})
	agent.TriggerType = TriggerTypeSchedule
	agent.CronSchedule = "0 * * * *"
	// Simulate the state at delete time: the startup sync registered both the
	// cron task and the event listener.
	require.NoError(t, sched.AddCronTask(triggerTaskName(agent.ID), "0 0 * * * *", func(context.Context) error {
		return nil
	}))
	ts.registerEventTrigger(agent)
	require.Contains(t, sched.ListTasks(), triggerTaskName(agent.ID))
	require.Len(t, ts.GetEventListeners("document:created"), 1)

	expectProjectAgents(mock, projectSyncProjectID, agentSyncRow{
		id: agent.ID, name: agent.Name, enabled: true,
		triggerType: string(TriggerTypeSchedule), cronSchedule: "0 * * * *",
	})
	expectProjectDeletionState(mock, projectSyncProjectID, "2026-11-29 11:52:38+00")

	require.NoError(t, ts.SyncProjectAgents(context.Background(), projectSyncProjectID))

	assert.NotContains(t, sched.ListTasks(), triggerTaskName(agent.ID), "cron task must be removed")
	assert.Empty(t, ts.GetEventListeners("document:created"), "event listener must be removed")
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestSyncProjectAgents_ActiveProjectReRegisters proves the restore path is the
// mirror of the delete path: a project that is active again gets its enabled
// agents re-registered instead of staying dormant until the next restart.
func TestSyncProjectAgents_ActiveProjectReRegisters(t *testing.T) {
	ts, sched, mock := newProjectSyncService(t)

	expectProjectAgents(mock, projectSyncProjectID, agentSyncRow{
		id: "a1", name: "diane-deploy-monitor", enabled: true,
		triggerType: string(TriggerTypeSchedule), cronSchedule: "0 * * * *",
	})
	expectProjectDeletionState(mock, projectSyncProjectID, nil)

	require.NoError(t, ts.SyncProjectAgents(context.Background(), projectSyncProjectID))

	assert.Contains(t, sched.ListTasks(), triggerTaskName("a1"))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestSyncProjectAgents_DisabledAgentStaysUnregistered ensures the reconcile
// does not resurrect a deliberately disabled agent when it re-syncs an active
// project.
func TestSyncProjectAgents_DisabledAgentStaysUnregistered(t *testing.T) {
	ts, sched, mock := newProjectSyncService(t)

	expectProjectAgents(mock, projectSyncProjectID, agentSyncRow{
		id: "a1", name: "disabled", enabled: false,
		triggerType: string(TriggerTypeSchedule), cronSchedule: "0 * * * *",
	})
	expectProjectDeletionState(mock, projectSyncProjectID, nil)

	require.NoError(t, ts.SyncProjectAgents(context.Background(), projectSyncProjectID))

	assert.NotContains(t, sched.ListTasks(), triggerTaskName("a1"))
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestSyncProjectAgents_NilRepositoryIsNoOp keeps the helper safe for the
// trigger-only unit wiring (no DB) used elsewhere in this package.
func TestSyncProjectAgents_NilRepositoryIsNoOp(t *testing.T) {
	ts := newTestTriggerService()
	assert.NoError(t, ts.SyncProjectAgents(context.Background(), "p1"))
	assert.NoError(t, ts.SyncProjectAgents(context.Background(), ""))
}
