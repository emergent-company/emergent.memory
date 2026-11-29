package schemaregistry_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/suite"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/internal/testutil"
)

// CaseCollisionSuite covers the one-off repair for object-type names that differ
// only in case. The migration that makes lower(type_name) unique cannot run over
// such a pair, so this command runs first; every test here is about what it does
// to a real project, not about the shape of its plan.
type CaseCollisionSuite struct {
	testutil.BaseSuite
}

func TestCaseCollisionSuite(t *testing.T) {
	suite.Run(t, new(CaseCollisionSuite))
}

func (s *CaseCollisionSuite) SetupSuite() {
	s.SetDBSuffix("schemaregistry_case_collision")
	s.BaseSuite.SetupSuite()
}

// SetupTest removes the hierarchy migration's case-insensitive uniqueness index
// for the duration of one test. The repair command's contract is explicitly to
// run against the PRE-migration schema, where two spellings that differ only in
// case can coexist; the migration that forbids that is precisely what this
// command exists to unblock. Each test runs in a transaction that is rolled
// back, so the index is restored afterwards.
func (s *CaseCollisionSuite) SetupTest() {
	s.BaseSuite.SetupTest()
	if s.IsExternal() {
		return
	}
	_, err := s.DB().NewRaw(
		"DROP INDEX IF EXISTS kb.uq_object_schema_registry_project_type_lower",
	).Exec(s.Ctx)
	s.Require().NoError(err, "drop the post-migration uniqueness index to recreate the pre-migration schema")
}

// testCatalogue is the shipped vocabulary reduced to what these tests need. The
// real catalogue is exercised by TestCatalogueFromShippedCatalogue.
func testCatalogue() schemaregistry.Catalogue {
	return schemaregistry.Catalogue{
		Spelling: map[string]string{
			"person": "Person",
		},
		Definitions: map[string]json.RawMessage{
			"Person": json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`),
		},
	}
}

func (s *CaseCollisionSuite) repairer() *schemaregistry.CaseCollisionRepairer {
	return schemaregistry.NewCaseCollisionRepairer(s.DB(), testCatalogue())
}

// --- fixtures ----------------------------------------------------------------

// seedType inserts one live registry row and walks it up to version, so the
// trigger records a snapshot at every version 1..version. The description column
// names the spelling and version, which is how the tests prove a carried snapshot
// was not overwritten by the winner's advance.
func (s *CaseCollisionSuite) seedType(typeName string, version int, properties string) string {
	id := uuid.NewString()
	definition := fmt.Sprintf(`{"type":"object","properties":%s}`, properties)
	_, err := s.DB().NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(id, project_id, type_name, source, schema_version, json_schema, description, enabled, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?, 'custom', 1, ?::jsonb, ?, true, NOW(), NOW())
	`, id, s.ProjectID, typeName, definition, fmt.Sprintf("%s v1", typeName)).Exec(s.Ctx)
	s.Require().NoError(err)
	for v := 2; v <= version; v++ {
		_, err = s.DB().NewRaw(`
			UPDATE kb.project_object_schema_registry
			SET schema_version = ?, description = ?
			WHERE id = ?::uuid
		`, v, fmt.Sprintf("%s v%d", typeName, v), id).Exec(s.Ctx)
		s.Require().NoError(err)
	}
	return id
}

// seedObject inserts one head graph object. key may be empty for an unkeyed row.
func (s *CaseCollisionSuite) seedObject(objectType, key string) string {
	id := uuid.NewString()
	var keyValue any
	if key != "" {
		keyValue = key
	}
	_, err := s.DB().NewRaw(`
		INSERT INTO kb.graph_objects
			(id, project_id, canonical_id, type, key, properties, version, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?, '{}'::jsonb, 1, NOW(), NOW())
	`, id, s.ProjectID, id, objectType, keyValue).Exec(s.Ctx)
	s.Require().NoError(err)
	return id
}

// seedPack installs one active project-scoped pack whose object_type_schemas
// declares the given types, and returns the assignment id.
func (s *CaseCollisionSuite) seedPack(name, objectTypeSchemas string) string {
	return s.seedPackWithSource(name, "manual", objectTypeSchemas)
}

// seedBuiltinPack installs one active pack with source='builtin', which is how
// the packs embedded in the server image are registered. No operator can publish
// a new version of one, so a collision whose loser it still offers has no
// operator remedy (issue #1308).
func (s *CaseCollisionSuite) seedBuiltinPack(name, objectTypeSchemas string) string {
	return s.seedPackWithSource(name, "builtin", objectTypeSchemas)
}

func (s *CaseCollisionSuite) seedPackWithSource(name, source, objectTypeSchemas string) string {
	schemaID := uuid.NewString()
	_, err := s.DB().NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, source, project_id, object_type_schemas)
		VALUES (?::uuid, ?, '1.0.0', ?, NULL, ?::jsonb)
	`, schemaID, name, source, objectTypeSchemas).Exec(s.Ctx)
	s.Require().NoError(err)
	assignmentID := uuid.NewString()
	_, err = s.DB().NewRaw(`
		INSERT INTO kb.project_schemas (id, project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, true, NOW(), NOW(), NOW())
	`, assignmentID, s.ProjectID, schemaID).Exec(s.Ctx)
	s.Require().NoError(err)
	return assignmentID
}

func (s *CaseCollisionSuite) setPackTypes(schemaName, objectTypeSchemas string) {
	_, err := s.DB().NewRaw(`
		UPDATE kb.graph_schemas SET object_type_schemas = ?::jsonb WHERE name = ?
	`, objectTypeSchemas, schemaName).Exec(s.Ctx)
	s.Require().NoError(err)
}

// --- reads used by the assertions -------------------------------------------

type liveType struct {
	ID      string `bun:"id"`
	Name    string `bun:"type_name"`
	Version int    `bun:"schema_version"`
	Schema  string `bun:"json_schema"`
}

func (s *CaseCollisionSuite) liveTypes() []liveType {
	var rows []liveType
	err := s.DB().NewRaw(`
		SELECT id, type_name, schema_version, json_schema::text AS json_schema
		FROM kb.project_object_schema_registry WHERE project_id = ?
		ORDER BY type_name
	`, s.ProjectID).Scan(s.Ctx, &rows)
	s.Require().NoError(err)
	return rows
}

type versionRow struct {
	Version     int    `bun:"schema_version"`
	TypeName    string `bun:"type_name"`
	Schema      string `bun:"json_schema"`
	Description string `bun:"description"`
}

func (s *CaseCollisionSuite) versions(registryID string) []versionRow {
	var rows []versionRow
	err := s.DB().NewRaw(`
		SELECT schema_version, type_name, json_schema::text AS json_schema, description
		FROM kb.project_object_schema_registry_versions
		WHERE registry_id = ?::uuid
		ORDER BY schema_version
	`, registryID).Scan(s.Ctx, &rows)
	s.Require().NoError(err)
	return rows
}

func (s *CaseCollisionSuite) versionNumbers(registryID string) []int {
	rows := s.versions(registryID)
	out := make([]int, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.Version)
	}
	return out
}

func (s *CaseCollisionSuite) descriptionsByVersion(registryID string) map[int]string {
	out := map[int]string{}
	for _, row := range s.versions(registryID) {
		out[row.Version] = row.Description
	}
	return out
}

func (s *CaseCollisionSuite) objectTypes() map[string]int {
	var rows []struct {
		Type  string `bun:"type"`
		Count int    `bun:"count"`
	}
	err := s.DB().NewRaw(`
		SELECT type, count(*) AS count FROM kb.graph_objects
		WHERE project_id = ? GROUP BY type
	`, s.ProjectID).Scan(s.Ctx, &rows)
	s.Require().NoError(err)
	out := map[string]int{}
	for _, row := range rows {
		out[row.Type] = row.Count
	}
	return out
}

func (s *CaseCollisionSuite) requireRefusal(err error) string {
	s.Require().Error(err)
	var refusal *schemaregistry.CaseCollisionRefusalError
	s.Require().ErrorAs(err, &refusal)
	s.NotEmpty(refusal.Reasons)
	return refusal.Error()
}

// --- the pair ---------------------------------------------------------------

// TestPairIsRepairedAndEveryVersionSurvives is the primary case: a project holds
// Person and person, which the migration would refuse. The repair keeps the
// catalogue spelling, moves the loser's objects, carries its snapshots above the
// winner's, records the merged definition, and leaves the next ordinary write at
// max+k+2 with nothing overwritten.
func (s *CaseCollisionSuite) TestPairIsRepairedAndEveryVersionSurvives() {
	s.SkipIfExternalServer("seeds registry versions and graph objects directly")

	winnerID := s.seedType("Person", 2, `{"name":{"type":"string"}}`)
	loserID := s.seedType("person", 2, `{"givenName":{"type":"string"}}`)
	s.seedObject("person", "ada")
	s.seedObject("person", "grace")
	s.seedObject("Person", "alan")

	s.Require().Len(s.liveTypes(), 2)

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(plan.Repairs, 1)

	repair := plan.Repairs[0]
	s.False(repair.Rename, "a two-row group is a collision, not a lone spelling")
	s.Equal("person", repair.Collision)
	s.Equal("Person", repair.Winner.TypeName)
	s.Equal("person", repair.Loser.TypeName)
	s.Equal([]string{"givenName"}, repair.AddedProperties)
	s.Equal(3, repair.CarriedFrom, "the winner holds v2, so the loser's snapshots start at v3")
	s.Equal(5, repair.NextVersion, "v2 + 2 carried snapshots + 1")
	s.Equal(int64(2), repair.Loser.Objects)

	// A dry run changes nothing.
	s.Require().Len(s.liveTypes(), 2)
	s.Equal([]int{1, 2}, s.versionNumbers(loserID))
	s.Equal([]int{1, 2}, s.versionNumbers(winnerID))
	s.Equal(map[string]int{"Person": 1, "person": 2}, s.objectTypes())

	applied, err := s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(applied.Repairs, 1)

	live := s.liveTypes()
	s.Require().Len(live, 1, "one live row remains, so the unique index can be created")
	s.Equal("Person", live[0].Name)
	s.Equal(winnerID, live[0].ID)
	s.Equal(5, live[0].Version)
	s.Contains(live[0].Schema, "givenName", "the merged definition keeps the loser's property")
	s.Contains(live[0].Schema, `"name"`, "and the winner's own")

	s.Equal([]int{1, 2, 3, 4, 5}, s.versionNumbers(winnerID), "no carried snapshot was overwritten")
	s.Equal(map[int]string{
		1: "Person v1",
		2: "Person v2",
		3: "person v1",
		4: "person v2",
		5: "Person v2", // the winner row's own description survives the merge
	}, s.descriptionsByVersion(winnerID))

	s.Equal(map[string]int{"Person": 3}, s.objectTypes(), "every object moved, none was dropped")

	// The next ordinary write lands at max+k+2 and does not reuse a carried
	// version.
	carried := s.descriptionsByVersion(winnerID)
	_, err = s.DB().NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET schema_version = schema_version + 1
		WHERE id = ?::uuid
	`, winnerID).Exec(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]int{1, 2, 3, 4, 5, 6}, s.versionNumbers(winnerID))
	after := s.descriptionsByVersion(winnerID)
	for version, description := range carried {
		s.Equal(description, after[version], "version %d must be untouched by the next write", version)
	}

	// Re-running is a no-op.
	again, err := s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.True(again.Empty())
}

// TestNoOpMergeStillAdvancesTheWinner pins the version arithmetic when the merge
// adds nothing: the winner still moves past the snapshots it absorbed, so its
// next ordinary bump cannot overwrite one.
func (s *CaseCollisionSuite) TestNoOpMergeStillAdvancesTheWinner() {
	properties := `{"name":{"type":"string"}}`
	winnerID := s.seedType("Person", 1, properties)
	s.seedType("person", 1, properties)

	// The pack declares the winning spelling and already carries everything the
	// loser holds, which is the only shape the repair accepts for a declared
	// winner.
	s.seedPack("people", `[{"name":"Person","properties":{"name":{"type":"string"}}}]`)

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(plan.Repairs, 1)
	s.Empty(plan.Repairs[0].AddedProperties, "the merge adds nothing")
	s.Equal(3, plan.Repairs[0].NextVersion, "v1 + 1 carried snapshot + 1")

	_, err = s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)

	live := s.liveTypes()
	s.Require().Len(live, 1)
	s.Equal(3, live[0].Version, "the no-op merge still advances the row")
	s.Equal([]int{1, 2, 3}, s.versionNumbers(winnerID))

	_, err = s.DB().NewRaw(`
		UPDATE kb.project_object_schema_registry SET schema_version = schema_version + 1
		WHERE id = ?::uuid
	`, winnerID).Exec(s.Ctx)
	s.Require().NoError(err)
	s.Equal([]int{1, 2, 3, 4}, s.versionNumbers(winnerID))
}

// TestPairWithoutCatalogueSpellingUsesTheTiebreak covers a collision the
// catalogue has no opinion about: the same tiebreak the migration uses for exact
// duplicates (highest version, then most recent, then highest id) picks the
// survivor, and nothing is renamed.
func (s *CaseCollisionSuite) TestPairWithoutCatalogueSpellingUsesTheTiebreak() {
	oldID := s.seedType("Widget", 1, `{"a":{"type":"string"}}`)
	newID := s.seedType("widget", 2, `{"b":{"type":"string"}}`)

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(plan.Repairs, 1)
	s.Equal(newID, plan.Repairs[0].Winner.ID, "the higher version wins when the catalogue is silent")
	s.Equal(oldID, plan.Repairs[0].Loser.ID)

	_, err = s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	live := s.liveTypes()
	s.Require().Len(live, 1)
	s.Equal("widget", live[0].Name)
	s.Contains(live[0].Schema, `"a"`, "the loser's property survives the merge")
}

// --- the winner choice ------------------------------------------------------

// TestPackOfferedSpellingWinsOverANewerEmptySpelling is the #1308 production
// shape: "Note" carries 20 live objects and is the spelling the agent-notes pack
// declares, while "note" is empty but was written later. Recency alone picked the
// empty row, which the repair is then designed to refuse because the pack still
// offers the other spelling -- so the command could never complete for a built-in
// pack. The pack-offered spelling must win, and resolving this pair moves nothing.
func (s *CaseCollisionSuite) TestPackOfferedSpellingWinsOverANewerEmptySpelling() {
	noteID := s.seedType("Note", 1, `{"content":{"type":"string"}}`)
	s.seedType("note", 1, `{"content":{"type":"string"}}`)
	s.seedObject("Note", "observation-1")
	s.seedObject("Note", "observation-2")
	// Make the empty spelling the more recent row, which is what recency used to
	// decide on.
	_, err := s.DB().NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET updated_at = CASE WHEN type_name = 'Note' THEN NOW() - interval '2 days' ELSE NOW() END
		WHERE project_id = ?::uuid
	`, s.ProjectID).Exec(s.Ctx)
	s.Require().NoError(err)

	s.seedBuiltinPack("agent-notes", `[{"name":"Note","properties":{"content":{"type":"string"}}}]`)

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(plan.Repairs, 1)
	s.Equal(noteID, plan.Repairs[0].Winner.ID, "the spelling the live pack offers must win")
	s.Equal("Note", plan.Repairs[0].Winner.TypeName)
	s.Equal("note", plan.Repairs[0].Loser.TypeName)
	s.Equal(int64(0), plan.Repairs[0].Loser.Objects)

	_, err = s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)

	live := s.liveTypes()
	s.Require().Len(live, 1)
	s.Equal("Note", live[0].Name)
	s.Equal(map[string]int{"Note": 2}, s.objectTypes(), "the winning spelling keeps its objects; none moved")
}

// TestObjectCarryingSpellingWinsOverANewerEmptyOne: with no pack opinion, the
// spelling carrying graph objects wins even when the empty spelling has a higher
// schema_version. Renaming the object-carrying row would strand data under a
// spelling the registry no longer holds, and nothing rewrites graph_objects.type.
func (s *CaseCollisionSuite) TestObjectCarryingSpellingWinsOverANewerEmptyOne() {
	olderID := s.seedType("Widget", 1, `{"label":{"type":"string"}}`)
	s.seedType("widget", 2, `{"label":{"type":"string"}}`)
	s.seedObject("Widget", "one")

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(plan.Repairs, 1)
	s.Equal(olderID, plan.Repairs[0].Winner.ID, "carrying objects outranks the recency tiebreak")
	s.Equal("Widget", plan.Repairs[0].Winner.TypeName)
	s.Equal(int64(0), plan.Repairs[0].Loser.Objects)

	_, err = s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	live := s.liveTypes()
	s.Require().Len(live, 1)
	s.Equal("Widget", live[0].Name)
	s.Equal(map[string]int{"Widget": 1}, s.objectTypes())
}

// TestBuiltinLoserRefusalNamesTheProductNotAnOperatorAction: when the loser is
// offered by a pack that ships in the server image, telling the operator to
// release a new pack version is impossible to follow. The refusal must say the
// collision is product-only instead.
func (s *CaseCollisionSuite) TestBuiltinLoserRefusalNamesTheProductNotAnOperatorAction() {
	s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	s.seedType("person", 1, `{"name":{"type":"string"}}`)
	s.seedObject("Person", "ada")
	// Both spellings are offered, so neither is promoted by the winner rule; the
	// catalogue spelling wins and the legacy builtin pack still declares the loser.
	s.seedPack("people", `[{"name":"Person","properties":{"name":{"type":"string"}}}]`)
	assignmentID := s.seedBuiltinPack("legacy", `[{"name":"person","properties":{"name":{"type":"string"}}}]`)

	_, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	message := s.requireRefusal(err)
	s.Contains(message, "can only be resolved by the product")
	s.Contains(message, "built-in pack")
	s.Contains(message, "legacy")
	s.Contains(message, assignmentID)
	s.NotContains(message, "release a pack version", "an operator cannot release a built-in pack")

	_, err = s.repairer().Apply(s.Ctx, s.ProjectID)
	s.requireRefusal(err)
	s.Require().Len(s.liveTypes(), 2, "a refused repair changes nothing")
}

// --- the refusals -----------------------------------------------------------

// TestRefusesLoserStillOfferedByAnActivePack: renaming the registry row while a
// pack keeps offering the old spelling would reintroduce the split on the next
// extraction run. Both spellings are pack-offered here, so the winner is decided
// by the catalogue spelling and the loser is genuinely the one a pack still
// declares. (When only one spelling is pack-offered, the new winner rule keeps
// that one instead of renaming it -- see the winner-choice tests above.)
func (s *CaseCollisionSuite) TestRefusesLoserStillOfferedByAnActivePack() {
	s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	s.seedType("person", 1, `{"name":{"type":"string"}}`)
	s.seedPack("people", `[{"name":"Person","properties":{"name":{"type":"string"}}}]`)
	assignmentID := s.seedPack("legacy", `[{"name":"person","properties":{"name":{"type":"string"}}}]`)

	_, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	message := s.requireRefusal(err)
	s.Contains(message, "person")
	s.Contains(message, "legacy")
	s.Contains(message, assignmentID)

	_, err = s.repairer().Apply(s.Ctx, s.ProjectID)
	s.requireRefusal(err)
	s.Require().Len(s.liveTypes(), 2, "a refused repair changes nothing")
}

// TestRefusesDeclaredWinnerThatWouldGainProperties: a pack declares the winning
// spelling, so its next install rewrites that definition and would drop a
// property the merge added. Once the pack carries it, the same run succeeds.
func (s *CaseCollisionSuite) TestRefusesDeclaredWinnerThatWouldGainProperties() {
	s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	s.seedType("person", 1, `{"name":{"type":"string"},"nickname":{"type":"string"}}`)
	assignmentID := s.seedPack("people", `[{"name":"Person","properties":{"name":{"type":"string"}}}]`)

	_, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	message := s.requireRefusal(err)
	s.Contains(message, "nickname", "the message names the property the pack lacks")
	s.Contains(message, "people")
	s.Contains(message, assignmentID)

	s.setPackTypes("people", `[{"name":"Person","properties":{"name":{"type":"string"},"nickname":{"type":"string"}}}]`)

	applied, err := s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(applied.Repairs, 1)
	s.Equal([]string{"nickname"}, applied.Repairs[0].AddedProperties)

	live := s.liveTypes()
	s.Require().Len(live, 1)
	s.Equal("Person", live[0].Name)
	s.Contains(live[0].Schema, "nickname")
}

// TestRefusesIncompatiblePropertyDeclaration: the same property declared with a
// different type is a conflict for a human, not something an ordering rule should
// settle.
func (s *CaseCollisionSuite) TestRefusesIncompatiblePropertyDeclaration() {
	s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	s.seedType("person", 1, `{"name":{"type":"integer"}}`)

	_, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	message := s.requireRefusal(err)
	s.Contains(message, "name")
	s.Contains(message, "type=string")
	s.Contains(message, "type=integer")
	s.Contains(message, "by hand")
}

// TestRefusesRetypeThatWouldCollideOnAKey: the upsert unique index forbids two
// live heads with the same (project, branch, type, key), so two live heads that
// share a key must be resolved by hand rather than merged into one.
func (s *CaseCollisionSuite) TestRefusesRetypeThatWouldCollideOnAKey() {
	s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	s.seedType("person", 1, `{"name":{"type":"string"}}`)
	s.seedObject("Person", "ada")
	s.seedObject("person", "ada")

	_, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	message := s.requireRefusal(err)
	s.Contains(message, "ada")
	s.Contains(message, "would collide")
}

// --- the lone row -----------------------------------------------------------

// TestLoneSpellingIsRenamedWithoutRemovingAVersion: a single row that case-matches
// a catalogue name does not block the migration, but it is the spelling the next
// catalogue install would collide with, so the same command renames it and merges
// the catalogue definition in.
func (s *CaseCollisionSuite) TestLoneSpellingIsRenamedWithoutRemovingAVersion() {
	registryID := s.seedType("person", 2, `{"nickname":{"type":"string"}}`)
	s.seedObject("person", "ada")

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(plan.Repairs, 1, "a lone catalogue case-match is reported, not refused")
	s.True(plan.Repairs[0].Rename)
	s.Equal("Person", plan.Repairs[0].Winner.TypeName)
	s.Equal("person", plan.Repairs[0].Loser.TypeName)
	s.Equal([]string{"name"}, plan.Repairs[0].AddedProperties, "the catalogue definition is merged in")
	s.Equal(3, plan.Repairs[0].NextVersion)

	applied, err := s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(applied.Repairs, 1)

	live := s.liveTypes()
	s.Require().Len(live, 1, "the row is renamed, never deleted")
	s.Equal(registryID, live[0].ID)
	s.Equal("Person", live[0].Name)
	s.Equal(3, live[0].Version)
	s.Contains(live[0].Schema, "nickname")
	s.Contains(live[0].Schema, `"name"`)
	s.Equal([]int{1, 2, 3}, s.versionNumbers(registryID), "no version was deleted")
	s.Equal(map[string]int{"Person": 1}, s.objectTypes())

	again, err := s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.True(again.Empty(), "the renamed row matches the catalogue exactly")
}

// TestLoneRowRefusesWhenAPackStillOffersTheOldSpelling covers the same pack rule
// for the one-row shape.
func (s *CaseCollisionSuite) TestLoneRowRefusesWhenAPackStillOffersTheOldSpelling() {
	s.seedType("person", 1, `{"name":{"type":"string"}}`)
	assignmentID := s.seedPack("legacy", `[{"name":"person","properties":{"name":{"type":"string"}}}]`)

	_, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	message := s.requireRefusal(err)
	s.Contains(message, "person")
	s.Contains(message, assignmentID)
}

// TestUnrelatedTypesAreLeftAlone: a project with no case collision plans nothing,
// and a type that matches the catalogue exactly is not touched.
func (s *CaseCollisionSuite) TestUnrelatedTypesAreLeftAlone() {
	personID := s.seedType("Person", 4, `{"name":{"type":"string"}}`)
	s.seedType("Company", 1, `{"legalName":{"type":"string"}}`)

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.True(plan.Empty())
	s.Equal([]int{1, 2, 3, 4}, s.versionNumbers(personID))
}

// TestCatalogueFromShippedCatalogue proves the CLI's catalogue wiring: the real
// catalogue yields an exact spelling per case-folded name and a registry-shaped
// definition per type.
func (s *CaseCollisionSuite) TestCatalogueFromShippedCatalogue() {
	cat, err := catalog.Load()
	s.Require().NoError(err)

	catalogue := schemaregistry.CatalogueFrom(cat)
	s.Equal(catalog.RootTypeName, catalogue.Spelling["thing"])
	s.Equal("Person", catalogue.Spelling["person"])

	var doc map[string]any
	s.Require().NoError(json.Unmarshal(catalogue.Definitions["Person"], &doc))
	s.Equal("object", doc["type"])
	props, ok := doc["properties"].(map[string]any)
	s.Require().True(ok, "Person keeps its properties")
	s.Contains(props, "name")

	// Every catalogue type round-trips through its own spelling, so a lone row
	// spelled in any case can find it.
	for _, t := range cat.Types {
		s.Equal(t.Name, catalogue.Spelling[strings.ToLower(t.Name)], "spelling for %s", t.Name)
		s.NotEmpty(catalogue.Definitions[t.Name], "definition for %s", t.Name)
	}
}

// --- the pack rules, in the shapes that used to slip through ---------------

// TestRefusesPackThatDeclaresTheWinnerIncompatibly: carrying the key is not
// enough. A pack that declares `nickname` as an integer would retype the property
// the merge kept as a string on its next install, so the refusal has to compare
// the declarations and not just the keys.
func (s *CaseCollisionSuite) TestRefusesPackThatDeclaresTheWinnerIncompatibly() {
	s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	s.seedType("person", 1, `{"name":{"type":"string"},"nickname":{"type":"string"}}`)
	assignmentID := s.seedPack("people", `[{"name":"Person","properties":{"name":{"type":"string"},"nickname":{"type":"integer"}}}]`)

	_, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	message := s.requireRefusal(err)
	s.Contains(message, "nickname")
	s.Contains(message, "type=integer")
	s.Contains(message, "type=string")
	s.Contains(message, assignmentID)
	s.Require().Len(s.liveTypes(), 2, "a refused repair changes nothing")
}

// TestSupersededPackDoesNotBlockTheRepair: a superseded assignment is retired by
// removed_at and extraction no longer reads it (GetProjectSchemas filters
// active = true AND removed_at IS NULL), so the spelling it declares cannot
// re-create the split. The row keeps the legacy pre-#1246 shape (removed_at set
// while active is still true): liveness is both signals, and this one is dead.
func (s *CaseCollisionSuite) TestSupersededPackDoesNotBlockTheRepair() {
	s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	s.seedType("person", 1, `{"name":{"type":"string"}}`)
	assignmentID := s.seedPack("legacy", `[{"name":"person","properties":{"name":{"type":"string"}}}]`)
	_, err := s.DB().NewRaw(`UPDATE kb.project_schemas SET removed_at = NOW() WHERE id = ?::uuid`, assignmentID).Exec(s.Ctx)
	s.Require().NoError(err)

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err, "a retired assignment must not refuse the repair")
	s.Require().Len(plan.Repairs, 1)

	applied, err := s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(applied.Repairs, 1)
	live := s.liveTypes()
	s.Require().Len(live, 1)
	s.Equal("Person", live[0].Name)
}

// TestRefusesUnreadablePackPayload: a pack whose type payload is in neither shape
// must refuse, not declare nothing. Treating it as empty would fail open on the
// one rule the design says must refuse rather than guess.
func (s *CaseCollisionSuite) TestRefusesUnreadablePackPayload() {
	s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	s.seedType("person", 1, `{"name":{"type":"string"}}`)
	assignmentID := s.seedPack("broken", `{"unexpected":"scalar"}`)

	_, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	message := s.requireRefusal(err)
	s.Contains(message, assignmentID)
	s.Contains(message, "cannot be read")

	_, err = s.repairer().Apply(s.Ctx, s.ProjectID)
	s.requireRefusal(err)
	s.Require().Len(s.liveTypes(), 2)
}

// TestLoneRowRefusesADeclaredWinnerThatLacksTheMergedProperty covers the one-row
// half of the declared-winner rule: the catalogue adds `name`, and a pack that
// declares the catalogue spelling without it would drop it on its next install.
func (s *CaseCollisionSuite) TestLoneRowRefusesADeclaredWinnerThatLacksTheMergedProperty() {
	s.seedType("person", 1, `{"nickname":{"type":"string"}}`)
	assignmentID := s.seedPack("people", `[{"name":"Person","properties":{"nickname":{"type":"string"}}}]`)

	_, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	message := s.requireRefusal(err)
	s.Contains(message, "name")
	s.Contains(message, assignmentID)

	s.setPackTypes("people", `[{"name":"Person","properties":{"nickname":{"type":"string"},"name":{"type":"string"}}}]`)

	applied, err := s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(applied.Repairs, 1)
	live := s.liveTypes()
	s.Require().Len(live, 1)
	s.Equal("Person", live[0].Name)
}

// TestLoneRowRefusesARetypeThatWouldCollideOnAKey is the one-row counterpart of
// the key-clash check: objects may already exist under the catalogue spelling with
// no registry row, so the collision is real even though there is one row.
func (s *CaseCollisionSuite) TestLoneRowRefusesARetypeThatWouldCollideOnAKey() {
	s.seedType("person", 1, `{"name":{"type":"string"}}`)
	s.seedObject("Person", "ada")
	s.seedObject("person", "ada")

	_, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	message := s.requireRefusal(err)
	s.Contains(message, "ada")
	s.Contains(message, "would collide")
}

// TestMultiGroupProjectIsRepairedWholly: two collisions in one project are both
// planned and both applied, and each carries its own versions.
func (s *CaseCollisionSuite) TestMultiGroupProjectIsRepairedWholly() {
	personID := s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	s.seedType("person", 1, `{"nickname":{"type":"string"}}`)
	widgetID := s.seedType("Widget", 2, `{"label":{"type":"string"}}`)
	s.seedType("widget", 1, `{"size":{"type":"integer"}}`)

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(plan.Repairs, 2, "both groups are planned")
	s.Equal("Person", plan.Repairs[0].Winner.TypeName, "groups are ordered by folded name")
	s.Equal("Widget", plan.Repairs[1].Winner.TypeName)

	applied, err := s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(applied.Repairs, 2)

	live := s.liveTypes()
	s.Require().Len(live, 2, "one row per group remains")
	s.Equal([]string{"Person", "Widget"}, []string{live[0].Name, live[1].Name})
	s.Contains(live[0].Schema, "nickname")
	s.Contains(live[1].Schema, "size")
	s.Equal([]int{1, 2, 3}, s.versionNumbers(personID), "v1, carried v1, advance")
	s.Equal([]int{1, 2, 3, 4}, s.versionNumbers(widgetID), "v1..v2, carried v1, advance")
}

// TestNewlyRequiredAndDroppedLiveConfigAreReported: the plan says what the merge
// tightens and what the loser's row takes with it, instead of applying either
// silently.
func (s *CaseCollisionSuite) TestNewlyRequiredAndDroppedLiveConfigAreReported() {
	s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	loserID := s.seedType("person", 1, `{"nickname":{"type":"string"}}`)
	_, err := s.DB().NewRaw(`
		UPDATE kb.project_object_schema_registry
		SET json_schema = '{"type":"object","properties":{"nickname":{"type":"string"}},"required":["nickname"]}'::jsonb,
		    description = 'a person from the legacy importer',
		    ui_config = '{"icon":"user"}'::jsonb,
		    extraction_config = '{"system_prompt":"extract people"}'::jsonb
		WHERE id = ?::uuid
	`, loserID).Exec(s.Ctx)
	s.Require().NoError(err)

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(plan.Repairs, 1)
	repair := plan.Repairs[0]
	s.Equal([]string{"nickname"}, repair.NewlyRequired)
	s.ElementsMatch([]string{"description", "ui_config", "extraction_config"}, repair.LoserLiveConfig)

	_, err = s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	live := s.liveTypes()
	s.Require().Len(live, 1)
	s.Contains(live[0].Schema, `"required": ["nickname"]`, "the loser's constraint is kept, and reported")
}

// TestNewlyRequiredIsPerRepair reproduces the three-row group Person, PERSON,
// person: each loser newly requires its own property, and the second repair must
// report only its own tightening rather than the first loser's key again. The
// merged definition still carries the union of both constraints.
func (s *CaseCollisionSuite) TestNewlyRequiredIsPerRepair() {
	s.seedType("Person", 1, `{"name":{"type":"string"}}`)
	upperID := s.seedType("PERSON", 1, `{"badge":{"type":"string"}}`)
	lowerID := s.seedType("person", 1, `{"nickname":{"type":"string"}}`)

	for _, row := range []struct {
		id, schema string
	}{
		{upperID, `{"type":"object","properties":{"badge":{"type":"string"}},"required":["badge"]}`},
		{lowerID, `{"type":"object","properties":{"nickname":{"type":"string"}},"required":["nickname"]}`},
	} {
		_, err := s.DB().NewRaw(`
			UPDATE kb.project_object_schema_registry SET json_schema = ?::jsonb WHERE id = ?::uuid
		`, row.schema, row.id).Exec(s.Ctx)
		s.Require().NoError(err)
	}

	plan, err := s.repairer().Plan(s.Ctx, s.ProjectID)
	s.Require().NoError(err)
	s.Require().Len(plan.Repairs, 2, "the three-row group has two losers")

	requiredByLoser := map[string][]string{}
	for _, repair := range plan.Repairs {
		requiredByLoser[repair.Loser.TypeName] = repair.NewlyRequired
	}
	s.Equal([]string{"badge"}, requiredByLoser["PERSON"], "the first repair reports only its own tightening")
	s.Equal([]string{"nickname"}, requiredByLoser["person"], "the second must not re-report the first loser's key")

	_, err = s.repairer().Apply(s.Ctx, s.ProjectID)
	s.Require().NoError(err)

	live := s.liveTypes()
	s.Require().Len(live, 1)
	var merged struct {
		Required []string `json:"required"`
	}
	s.Require().NoError(json.Unmarshal([]byte(live[0].Schema), &merged))
	s.ElementsMatch([]string{"badge", "nickname"}, merged.Required, "the merged definition keeps both constraints")
}
