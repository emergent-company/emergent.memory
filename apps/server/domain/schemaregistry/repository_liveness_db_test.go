package schemaregistry_test

import (
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// RepositoryLivenessSuite is task 2.11's DB half: after the hierarchy migration
// retires a duplicate type in place, none of the reads that enumerate, count or
// resolve a live type may see the retired row. The retired row is seeded with
// enabled = TRUE on purpose, so these assertions fail unless the live-row
// predicate (superseded_at IS NULL) -- not the enabled flag -- is what excludes
// it.
type RepositoryLivenessSuite struct {
	testutil.BaseSuite
}

func TestRepositoryLivenessSuite(t *testing.T) {
	suite.Run(t, new(RepositoryLivenessSuite))
}

func (s *RepositoryLivenessSuite) SetupSuite() {
	s.SetDBSuffix("schemaregistry_liveness")
	s.BaseSuite.SetupSuite()
}

const retiredTypeName = "Person~superseded-aaaaaaaa"

func (s *RepositoryLivenessSuite) seedLiveAndRetired() {
	s.SkipIfExternalServer("seeds registry rows directly")

	for _, row := range []struct {
		name       string
		retired    bool
		version    int
		jsonSchema string
	}{
		{name: "Person", version: 2, jsonSchema: `{"type":"object","properties":{"name":{"type":"string"}}}`},
		{name: retiredTypeName, retired: true, version: 1, jsonSchema: `{"type":"object","properties":{"archivedOnly":{"type":"string"}}}`},
	} {
		superseded := "NULL"
		if row.retired {
			superseded = "NOW()"
		}
		_, err := s.DB().NewRaw(`
			INSERT INTO kb.project_object_schema_registry
				(project_id, type_name, source, schema_version, json_schema, enabled, superseded_at)
			VALUES (?::uuid, ?, 'custom', ?, ?::jsonb, true, `+superseded+`)
		`, s.ProjectID, row.name, row.version, row.jsonSchema).Exec(s.Ctx)
		s.Require().NoError(err, "seed %s", row.name)
	}
}

// TestGetProjectTypesExcludesRetiredRow: the registry list (the UI/API source)
// must not list a retired row even when it is enabled.
func (s *RepositoryLivenessSuite) TestGetProjectTypesExcludesRetiredRow() {
	s.seedLiveAndRetired()
	repo := newRegistryRepository(s.T(), s.DB())

	rows, err := repo.GetProjectTypes(s.Ctx, s.ProjectID, schemaregistry.ListTypesQuery{})
	s.Require().NoError(err)
	s.Require().Len(rows, 1, "the list must contain only the live type")
	s.Equal("Person", rows[0].Type)
}

// TestGetTypeStatsExcludesRetiredRow: the counters must not count a retired row.
func (s *RepositoryLivenessSuite) TestGetTypeStatsExcludesRetiredRow() {
	s.seedLiveAndRetired()
	repo := newRegistryRepository(s.T(), s.DB())

	stats, err := repo.GetTypeStats(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Equal(1, stats.TotalTypes, "a retired row must not be counted as a registered type")
	s.Equal(1, stats.EnabledTypes, "the retired row is seeded enabled, so only the live-row predicate can exclude it")
	s.Equal(1, stats.CustomTypes)
}

// TestTypePropertyNamesExcludesRetiredRow: property-name resolution (scopeKey
// targets) must not offer a retired type's properties under its archived
// spelling.
func (s *RepositoryLivenessSuite) TestTypePropertyNamesExcludesRetiredRow() {
	s.seedLiveAndRetired()
	repo := newRegistryRepository(s.T(), s.DB())

	known, err := repo.TypePropertyNames(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Contains(known, "Person")
	s.NotContains(known, retiredTypeName)

	for name := range known {
		s.NotEqual(retiredTypeName, name)
	}
}

// TestGetTypeByNameExcludesRetiredRow: resolving a type by its archived spelling
// must report it as absent, not return the retired definition as if it were a
// live type.
func (s *RepositoryLivenessSuite) TestGetTypeByNameExcludesRetiredRow() {
	s.seedLiveAndRetired()
	repo := newRegistryRepository(s.T(), s.DB())

	if _, err := repo.GetTypeByName(s.Ctx, s.ProjectID, "Person"); err != nil {
		s.T().Fatalf("the live type must still resolve: %v", err)
	}
	if _, err := repo.GetTypeByName(s.Ctx, s.ProjectID, retiredTypeName); err == nil {
		s.T().Fatal("GetTypeByName returned a retired row; it must report the type as absent")
	}
}
