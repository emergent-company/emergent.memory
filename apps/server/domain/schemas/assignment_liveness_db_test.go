package schemas_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TestAssignmentRetirementClearsActive pins the liveness invariant decided in
// #1246: removed_at retires an assignment and is written together with
// active = false, so every reader that still filters active alone agrees with
// the ones that filter removed_at. The operator toggle (UpdateAssignment) stays
// a separate concept: it disables a live assignment without retiring it.
func TestAssignmentRetirementClearsActive(t *testing.T) {
	ctx, repo, db, projectID := setupTypeRegistryTest(t)

	createAndAssign := func(version string) string {
		t.Helper()
		pack, err := repo.CreatePack(ctx, projectID, &schemas.CreatePackRequest{
			Name: "ot-core", Version: version,
			ObjectTypeSchemasSnake: json.RawMessage(`[{"name":"Person","properties":{"name":{"type":"string"}}}]`),
		})
		require.NoError(t, err)
		assigned, err := repo.AssignPackWithTypes(ctx, projectID, testutil.AdminUser.ID,
			&schemas.AssignPackRequest{SchemaID: pack.ID})
		require.NoError(t, err)
		require.NotEmpty(t, assigned.AssignmentID)
		return assigned.AssignmentID
	}

	oldAssignment := createAndAssign("1.0.0")
	newAssignment := createAndAssign("2.0.0")

	require.NoError(t, repo.SupersedeAssignments(ctx, projectID, "ot-core", mustPackID(t, ctx, db, projectID, "ot-core", "2.0.0")))

	old := assignmentState(t, ctx, db, oldAssignment)
	assert.False(t, old.Active, "a superseded assignment must be inactive")
	assert.NotNil(t, old.RemovedAt, "a superseded assignment must be retired")

	live := assignmentState(t, ctx, db, newAssignment)
	assert.True(t, live.Active, "the current assignment stays active")
	assert.Nil(t, live.RemovedAt)

	// The operator toggle still works on a live assignment and must not retire it.
	inactive := false
	require.NoError(t, repo.UpdateAssignment(ctx, projectID, newAssignment,
		&schemas.UpdateAssignmentRequest{Active: &inactive}))
	disabled := assignmentState(t, ctx, db, newAssignment)
	assert.False(t, disabled.Active)
	assert.Nil(t, disabled.RemovedAt, "disabling an assignment must not retire it")

	// Retirement is terminal for the PATCH path: re-assigning the pack is how an
	// operator restores a retired assignment.
	require.NoError(t, repo.DeleteAssignment(ctx, projectID, newAssignment))
	retired := assignmentState(t, ctx, db, newAssignment)
	assert.False(t, retired.Active)
	assert.NotNil(t, retired.RemovedAt)

	active := true
	require.Error(t, repo.UpdateAssignment(ctx, projectID, newAssignment,
		&schemas.UpdateAssignmentRequest{Active: &active}),
		"a retired assignment must not be mutable through UpdateAssignment")
	after := assignmentState(t, ctx, db, newAssignment)
	assert.False(t, after.Active, "a rejected update must leave the retired row inactive")
}

type assignmentStateRow struct {
	Active    bool       `bun:"active"`
	RemovedAt *time.Time `bun:"removed_at"`
}

func assignmentState(t *testing.T, ctx context.Context, db bun.IDB, assignmentID string) assignmentStateRow {
	t.Helper()
	var row assignmentStateRow
	require.NoError(t, db.NewRaw(
		`SELECT active, removed_at FROM kb.project_schemas WHERE id = ?::uuid`, assignmentID,
	).Scan(ctx, &row))
	return row
}

func mustPackID(t *testing.T, ctx context.Context, db bun.IDB, projectID, name, version string) string {
	t.Helper()
	var id string
	require.NoError(t, db.NewRaw(
		`SELECT id FROM kb.graph_schemas WHERE project_id = ?::uuid AND name = ? AND version = ?`,
		projectID, name, version,
	).Scan(ctx, &id))
	return id
}
