package discoveryjobs_test

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/discoveryjobs"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TestRegisteredTypeNamesExcludesRetiredRows covers task 2.11 for discovery:
// RegisteredTypeNames feeds the "existing types" prompt and the semantic
// reconcile, so a retired `~superseded` spelling must not be offered to the
// model as a type it may reuse. The retired row is seeded with enabled = TRUE,
// so only the live-row predicate can exclude it.
func TestRegisteredTypeNamesExcludesRetiredRows(t *testing.T) {
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "discoveryjobs_registered_names")
	t.Cleanup(testDB.Close)
	require.NoError(t, testutil.TruncateTables(ctx, testDB.DB))
	require.NoError(t, testutil.SetupTestFixtures(ctx, testDB.DB))

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	require.NoError(t, testutil.SetupFullTestProject(ctx, testDB.DB, orgID, projectID))
	projectUUID := uuid.MustParse(projectID)

	for _, row := range []struct {
		name       string
		superseded bool
	}{
		{name: "Person"},
		{name: "Person~superseded-aaaaaaaa", superseded: true},
	} {
		supersededAt := "NULL"
		if row.superseded {
			supersededAt = "NOW()"
		}
		_, err := testDB.DB.NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_version, json_schema, enabled, superseded_at)
			VALUES (?::uuid, ?, 'custom', 1, '{}'::jsonb, true, `+supersededAt+`)
		`, projectID, row.name).Exec(ctx)
		require.NoError(t, err, "seed %s", row.name)
	}

	repo := discoveryjobs.NewRepository(testDB.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	names, err := repo.RegisteredTypeNames(ctx, projectUUID)
	require.NoError(t, err)
	require.Equal(t, []string{"Person"}, names,
		"a retired row must not be offered to discovery as a registered type")
}
