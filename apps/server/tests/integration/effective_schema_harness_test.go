package integration

// The DB test harness (internal/testutil) must build the graph service the way
// schemas.Module wires the composed server: over each type's *effective*
// property set, not its own declaration alone. Before this, every DB test that
// went through testutil.NewTestServer validated the declared-only schema, so a
// test could pass a write production now refuses (a catalogue type inherits the
// reserved root's required `name`; a child inherits a bound, enum or required
// entry from any ancestor).
//
// This suite talks to the harness over HTTP — the same path a user takes — with
// a three-level synthetic chain whose constraints all live on the grandparent,
// so the assertion can only pass if the harness provider resolved the chain.
// Synthetic names are deliberate: a catalogue chain would also inherit the
// reserved root and mix that rule into the result.
//
// Database-backed: skipped when Postgres is unreachable; REQUIRE_DB=1 makes the
// absence a failure (see internal/testdb.SkipOrFatal, reached via BaseSuite).

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"

	"github.com/emergent-company/emergent.memory/domain/schemas"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// effectiveHarnessPack mirrors the fixture of
// graph/effective_property_write_db_test.go, but drives the harness rather than
// a hand-built provider:
//
//	FixtureMachine  runtime: integer, maximum 240   hullClass: enum [compact, full]
//	                required: [runtime]
//	  FixtureVehicle  (declares nothing of its own)
//	    FixtureCar    vin: string
const effectiveHarnessPack = `{
  "FixtureMachine": {
    "parent": "Thing",
    "properties": {
      "runtime":   {"type": "integer", "maximum": 240},
      "hullClass": {"type": "string", "enum": ["compact", "full"]}
    },
    "required": ["runtime"]
  },
  "FixtureVehicle": {"parent": "FixtureMachine"},
  "FixtureCar": {
    "parent": "FixtureVehicle",
    "properties": {"vin": {"type": "string"}}
  }
}`

func TestEffectiveSchemaHarnessSuite(t *testing.T) {
	suite.Run(t, new(EffectiveSchemaHarnessSuite))
}

type EffectiveSchemaHarnessSuite struct {
	testutil.BaseSuite
}

func (s *EffectiveSchemaHarnessSuite) SetupSuite() {
	s.SetDBSuffix("effectiveharness")
	s.BaseSuite.SetupSuite()
}

// TestHarnessValidatesAgainstTheEffectiveSet installs the pack directly (no
// install-path validation to mask the provider's read) and asserts the effect:
// an inherited integer coerces, an inherited bound, enum and required entry
// refuse the write. Every assertion flips if the harness provider is
// declared-only.
func (s *EffectiveSchemaHarnessSuite) TestHarnessValidatesAgainstTheEffectiveSet() {
	// The server must read the rows this test writes, so an external server
	// (whose DB this test cannot seed) cannot exercise it.
	s.SkipIfExternalServer("seeds a schema pack directly in the harness database")

	projectID := s.ProjectID
	pack := &schemas.GraphMemorySchema{
		ID:                      uuid.NewString(),
		Name:                    "effective-harness-pack-" + uuid.NewString()[:8],
		Version:                 "1.0.0",
		ObjectTypeSchemas:       json.RawMessage(effectiveHarnessPack),
		RelationshipTypeSchemas: json.RawMessage(`{}`),
		UIConfigs:               json.RawMessage(`{}`),
		ExtractionPrompts:       json.RawMessage(`{}`),
		ProjectID:               &projectID,
	}
	_, err := s.DB().NewInsert().Model(pack).Exec(s.Ctx)
	s.Require().NoError(err, "insert harness schema pack")
	_, err = s.DB().NewInsert().Model(&schemas.ProjectMemorySchema{
		ID: uuid.NewString(), ProjectID: projectID, SchemaID: pack.ID,
		Active: true, InstalledAt: time.Now(),
	}).Exec(s.Ctx)
	s.Require().NoError(err, "assign harness schema pack")

	// An inherited integer declaration coerces "60" to 60, which is observable
	// in the stored object: a declared-only provider leaves it a string.
	resp := s.createObject(map[string]any{
		"runtime":   "60",
		"hullClass": "compact",
		"vin":       "1HGCM82633A004352",
	})
	s.Require().Equalf(201, resp.StatusCode, "inherited properties must be accepted: %s", resp.Body)
	var created struct {
		Properties map[string]any `json:"properties"`
	}
	s.Require().NoError(json.Unmarshal(resp.Body, &created))
	s.Assert().Equal(float64(60), created.Properties["runtime"],
		"the inherited integer declaration must coerce on the harness write path")

	// A value past the grandparent's maximum is refused by the harness.
	resp = s.createObject(map[string]any{"runtime": 300, "hullClass": "full"})
	s.Assert().Equalf(400, resp.StatusCode, "inherited maximum must refuse the write: %s", resp.Body)
	s.Assert().Contains(string(resp.Body), "maximum")

	// The grandparent's enum is enforced after coercion.
	resp = s.createObject(map[string]any{"runtime": 60, "hullClass": "hovercraft"})
	s.Assert().Equalf(400, resp.StatusCode, "inherited enum must refuse the write: %s", resp.Body)
	s.Assert().Contains(string(resp.Body), "hullClass")

	// The grandparent's required entry is enforced: the object carries vin only.
	resp = s.createObject(map[string]any{"vin": "WBA3A5C51DF"})
	s.Assert().Equalf(400, resp.StatusCode, "inherited required must refuse the write: %s", resp.Body)
	s.Assert().Contains(string(resp.Body), "missing required field: runtime")
}

func (s *EffectiveSchemaHarnessSuite) createObject(properties map[string]any) *testutil.HTTPResponse {
	s.T().Helper()
	return s.Client.POST("/api/graph/objects",
		testutil.WithAuth("e2e-test-user"),
		testutil.WithOrgID(s.OrgID),
		testutil.WithProjectID(s.ProjectID),
		testutil.WithJSONBody(map[string]any{
			"type":       "FixtureCar",
			"name":       "harness fixture car",
			"properties": properties,
			"labels":     []string{},
		}),
	)
}
