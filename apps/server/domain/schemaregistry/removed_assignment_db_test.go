package schemaregistry_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// RemovedAssignmentReadSuite is the relationship-type half of #1246. A pack
// upgrade supersedes the older assignment by setting removed_at only, so the
// type-detail and list reads that filter active alone kept surfacing the
// retired pack's relationships. Both reads must ignore a superseded assignment
// while still honouring an assignment an operator merely disabled.
type RemovedAssignmentReadSuite struct {
	testutil.BaseSuite
}

func TestRemovedAssignmentReadSuite(t *testing.T) {
	suite.Run(t, new(RemovedAssignmentReadSuite))
}

func (s *RemovedAssignmentReadSuite) SetupSuite() {
	s.SetDBSuffix("schemaregistry_removed_assignment")
	s.BaseSuite.SetupSuite()
}

// seedPack inserts a pack with one relationship from Person to Org and assigns
// it to the suite's project in the given lifecycle state.
func (s *RemovedAssignmentReadSuite) seedPack(name, relType string, active bool, removedAt any) {
	s.T().Helper()
	schemaID := uuid.NewString()
	relationshipJSON := `{"` + relType + `":{"label":"` + relType + `","sourceTypes":["Person"],"targetTypes":["Org"]}}`
	_, err := s.DB().NewRaw(`
		INSERT INTO kb.graph_schemas
			(id, name, version, object_type_schemas, relationship_type_schemas, created_at, updated_at)
		VALUES (?::uuid, ?, '1.0.0', '[]'::jsonb, ?::jsonb, NOW(), NOW())
	`, schemaID, name, relationshipJSON).Exec(s.Ctx)
	s.Require().NoError(err)

	_, err = s.DB().NewRaw(`
		INSERT INTO kb.project_schemas
			(id, project_id, schema_id, active, installed_at, removed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, NOW(), ?::timestamptz, NOW(), NOW())
	`, uuid.NewString(), s.ProjectID, schemaID, active, removedAt).Exec(s.Ctx)
	s.Require().NoError(err)
}

func (s *RemovedAssignmentReadSuite) TestReadsIgnoreSupersededAssignments() {
	s.SkipIfExternalServer("requires direct database access to seed pack assignments")

	removedAt := "2026-01-01T00:00:00Z"
	s.seedPack("old-rel-pack", "SUPERSEDED_REL", true, removedAt)
	s.seedPack("new-rel-pack", "LIVE_REL", true, nil)
	s.seedPack("disabled-rel-pack", "DISABLED_REL", false, nil)

	// GetTypeByName joins the relationship read, so a registry row for Person is
	// needed for the type detail to resolve.
	_, err := s.DB().NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(id, project_id, type_name, source, schema_version, json_schema, enabled, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, 'Person', 'custom', 1, '{"type":"object"}'::jsonb, true, NOW(), NOW())
	`, uuid.NewString(), s.ProjectID).Exec(s.Ctx)
	s.Require().NoError(err)

	repo := schemaregistry.NewRepository(s.DB())

	dto, err := repo.GetTypeByName(s.Ctx, s.ProjectID, "Person")
	s.Require().NoError(err)
	outgoing := make([]string, 0, len(dto.OutgoingRelationships))
	for _, rel := range dto.OutgoingRelationships {
		outgoing = append(outgoing, rel.Type)
	}
	s.Contains(outgoing, "LIVE_REL")
	s.NotContains(outgoing, "SUPERSEDED_REL",
		"a superseded assignment must not supply relationships")
	s.NotContains(outgoing, "DISABLED_REL",
		"an operator-disabled assignment must not supply relationships")

	listed, err := repo.ListRelationshipTypes(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	listedNames := make([]string, 0, len(listed))
	for _, rel := range listed {
		listedNames = append(listedNames, rel.Type)
	}
	s.Contains(listedNames, "LIVE_REL")
	s.NotContains(listedNames, "SUPERSEDED_REL")
	s.NotContains(listedNames, "DISABLED_REL")
}
