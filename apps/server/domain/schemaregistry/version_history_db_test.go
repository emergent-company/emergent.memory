package schemaregistry_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// TypeVersionHistorySuite pins the read path from #1236: after an operator
// repair carries another registry row's version history onto the winning row,
// the history endpoint must return the carried versions even though their
// stored type_name still holds the old spelling.
type TypeVersionHistorySuite struct {
	testutil.BaseSuite
}

func TestTypeVersionHistorySuite(t *testing.T) {
	suite.Run(t, new(TypeVersionHistorySuite))
}

func (s *TypeVersionHistorySuite) SetupSuite() {
	s.SetDBSuffix("schemaregistry_version_history")
	s.BaseSuite.SetupSuite()
}

func (s *TypeVersionHistorySuite) TestHistoryIncludesVersionsWrittenUnderOldSpelling() {
	s.SkipIfExternalServer("requires direct database access to seed version rows")

	registryID := uuid.NewString()

	// The registry row is at version 3; the trigger records that snapshot.
	_, err := s.DB().NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(id, project_id, type_name, source, schema_version, json_schema, enabled, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, 'Person', 'custom', 3, '{"type":"object"}'::jsonb, true, NOW(), NOW())
	`, registryID, s.ProjectID).Exec(s.Ctx)
	s.Require().NoError(err)

	// Simulate the repair: two older snapshots now belong to the winning
	// registry row but keep the spelling in force when they were written.
	for _, version := range []int{1, 2} {
		_, err = s.DB().NewRaw(`
			INSERT INTO kb.project_object_schema_registry_versions
				(registry_id, project_id, type_name, schema_version, source, json_schema, enabled, created_at)
			VALUES (?::uuid, ?::uuid, 'person', ?, 'custom', '{"type":"object"}'::jsonb, true, NOW())
		`, registryID, s.ProjectID, version).Exec(s.Ctx)
		s.Require().NoError(err)
	}

	repo := newRegistryRepository(s.T(), s.DB())
	history, err := repo.GetTypeVersionHistory(s.Ctx, s.ProjectID, "Person")
	s.Require().NoError(err)

	s.Require().Len(history.Versions, 3, "carried versions keyed by registry_id must not be dropped")
	s.Equal(3, history.CurrentVersion)

	s.Equal(3, history.Versions[0].SchemaVersion)
	s.Equal("Person", history.Versions[0].TypeName)
	s.True(history.Versions[0].Active)

	s.Equal(2, history.Versions[1].SchemaVersion)
	s.Equal("person", history.Versions[1].TypeName)
	s.False(history.Versions[1].Active)

	s.Equal(1, history.Versions[2].SchemaVersion)
	s.Equal("person", history.Versions[2].TypeName)
	s.False(history.Versions[2].Active)
}

// TestHistoryOfARetiredTypeIsReadableUnderTheArchivedSpelling is #1319: a
// retirement keeps the definition history, so the archived spelling RetireType
// returned must read it. The definition read stays live-only on purpose — the
// same spelling is still absent from GetTypeByName — and the original spelling
// does not reach the retired row's history after the retirement freed it.
func (s *TypeVersionHistorySuite) TestHistoryOfARetiredTypeIsReadableUnderTheArchivedSpelling() {
	s.SkipIfExternalServer("requires the registry write path to retire a type")

	repo := newRegistryRepository(s.T(), s.DB())
	_, err := repo.CreateType(s.Ctx, s.ProjectID, testutil.AdminUser.ID, &schemaregistry.CreateTypeRequest{
		TypeName:   "Gadget",
		JSONSchema: emptyTypeSchema(),
	})
	s.Require().NoError(err)
	_, err = repo.UpdateType(s.Ctx, s.ProjectID, "Gadget", &schemaregistry.UpdateTypeRequest{
		JSONSchema: jsonSchemaWithProperty(),
	})
	s.Require().NoError(err)

	retired, err := repo.RetireType(s.Ctx, s.ProjectID, "Gadget")
	s.Require().NoError(err)

	history, err := repo.GetTypeVersionHistory(s.Ctx, s.ProjectID, retired.ArchivedTypeName)
	s.Require().NoError(err, "the archived spelling addresses the preserved history")
	s.Equal(retired.ArchivedTypeName, history.TypeName)
	s.Equal(2, history.CurrentVersion)
	s.Require().Len(history.Versions, 2)
	s.True(history.Versions[0].Active, "the last snapshot is the one the retired row holds")
	s.False(history.Versions[1].Active)

	// The archived spelling is not a live type definition for consumers.
	_, err = repo.GetTypeByName(s.Ctx, s.ProjectID, retired.ArchivedTypeName)
	s.Require().Error(err)
	s.Contains(err.Error(), "type not found")

	// The original spelling no longer reaches the retired row's history: the
	// retirement freed it, and a row that is not there anymore is a 404.
	_, err = repo.GetTypeVersionHistory(s.Ctx, s.ProjectID, "Gadget")
	s.Require().Error(err)
	s.Contains(err.Error(), "type not found")
}

// TestVersionHistoryReportsTheParentEdgeInForce is #1649: the version trigger
// copies parent_type into kb.project_object_schema_registry_versions whenever a
// re-parent bumps a version, so the history read must return it. Without it a
// client can see that a type's version changed but not the supertype each
// snapshot was written under, which makes a re-parent unexplainable through the
// API.
func TestVersionHistoryReportsTheParentEdgeInForce(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Version History Parent")
	seedRegistryRow(t, ctx, db, projectID, "CreativeWork", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Person", "Thing", `{"type":"object"}`)
	seedRegistryRow(t, ctx, db, projectID, "Movie", "CreativeWork", `{"type":"object"}`)

	repo := newRegistryRepository(t, db)
	_, err := repo.UpdateType(ctx, projectID, "Movie", &schemaregistry.UpdateTypeRequest{
		Parent: stringPtr("Person"),
	})
	require.NoError(t, err)

	history, err := repo.GetTypeVersionHistory(ctx, projectID, "Movie")
	require.NoError(t, err)
	require.Equal(t, 2, history.CurrentVersion)
	require.Len(t, history.Versions, 2)

	// Newest first: the re-parent's snapshot is Person, the one before it is
	// CreativeWork. Each version explains the edge in force at that version,
	// not the live edge.
	require.Equal(t, 2, history.Versions[0].SchemaVersion)
	require.NotNil(t, history.Versions[0].ParentType)
	require.Equal(t, "Person", *history.Versions[0].ParentType)
	require.Equal(t, 1, history.Versions[1].SchemaVersion)
	require.NotNil(t, history.Versions[1].ParentType)
	require.Equal(t, "CreativeWork", *history.Versions[1].ParentType)

	// A direct child of the reserved root reports the root (or null for a row
	// written before the hierarchy column existed), never an invented parent.
	seedRegistryRow(t, ctx, db, projectID, "Recipe", nil, `{"type":"object"}`)
	rootHistory, err := repo.GetTypeVersionHistory(ctx, projectID, "Recipe")
	require.NoError(t, err)
	require.Len(t, rootHistory.Versions, 1)
	require.Nil(t, rootHistory.Versions[0].ParentType)
}
