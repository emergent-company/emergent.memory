package discoveryjobs_test

import (
	"context"
	"encoding/json"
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

// TestRegisteredTypesCarryParentInNameOrder covers task 5.2's query half: the
// existing-types prompt block renders types in the order this read returns, so
// the order has to come from the query (name ascending) rather than from the
// caller or a map. The rows are inserted out of order, one holds no parent
// (NULL, meaning "child of the reserved root"), one holds the root spelled out,
// and one is retired — only live rows are offered, each with its own parent.
func TestRegisteredTypesCarryParentInNameOrder(t *testing.T) {
	ctx := context.Background()
	testDB := testutil.SetupTestDBOrFail(t, ctx, "discoveryjobs_registered_types")
	t.Cleanup(testDB.Close)
	require.NoError(t, testutil.TruncateTables(ctx, testDB.DB))
	require.NoError(t, testutil.SetupTestFixtures(ctx, testDB.DB))

	orgID := uuid.NewString()
	projectID := uuid.NewString()
	require.NoError(t, testutil.SetupFullTestProject(ctx, testDB.DB, orgID, projectID))
	projectUUID := uuid.MustParse(projectID)

	for _, row := range []struct {
		name       string
		parent     string
		superseded bool
	}{
		{name: "Movie", parent: "CreativeWork"},
		{name: "Person", parent: "Thing"},
		{name: "CreativeWork"}, // NULL parent: a child of the reserved root
		{name: "Movie~superseded-aaaaaaaa", parent: "CreativeWork", superseded: true},
	} {
		parent := "NULL"
		if row.parent != "" {
			parent = "'" + row.parent + "'"
		}
		supersededAt := "NULL"
		if row.superseded {
			supersededAt = "NOW()"
		}
		_, err := testDB.DB.NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_version, json_schema, enabled, parent_type, superseded_at)
			VALUES (?::uuid, ?, 'custom', 1, '{}'::jsonb, true, `+parent+`, `+supersededAt+`)
		`, projectID, row.name).Exec(ctx)
		require.NoError(t, err, "seed %s", row.name)
	}

	repo := discoveryjobs.NewRepository(testDB.DB, slog.New(slog.NewTextHandler(io.Discard, nil)))

	types, err := repo.RegisteredTypes(ctx, projectUUID)
	require.NoError(t, err)
	require.Equal(t, []discoveryjobs.RegisteredType{
		{Name: "CreativeWork", Definition: json.RawMessage(`{}`)},
		{Name: "Movie", Parent: "CreativeWork", Definition: json.RawMessage(`{}`)},
		{Name: "Person", Parent: "Thing", Definition: json.RawMessage(`{}`)},
	}, types,
		"live rows only, by name, each with its stored parent (NULL reads as no parent) and its declared definition")
}
