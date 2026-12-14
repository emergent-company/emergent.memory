package schemaregistry_test

// The relationship-type merge is the object-type merge's primitive applied to the
// edge registry (merge_edge.go). These tests drive it through the repository
// against a real database, because every refusal it makes is a statement about
// state the registry and the relationship head index hold, and the write it makes
// spans two tables and every edge of the source type.
//
// The contract they pin:
//
//   - every relationship of the source type, live or superseded, is retyped and
//     its properties are rewritten through the request's explicit mapping, while
//     a key the source type never declared rides along untouched;
//   - every property the source type declares must be mapped or dropped, or the
//     merge is a 422 naming them and nothing is written;
//   - every live registry row of the source name is archived the way a retirement
//     archives it, with superseded_by naming the target, so "what did WORKS_AT
//     become?" is answerable from the registry even when several installed
//     schemas declared it;
//   - a live endpoint pair held by both types is refused: the relationship head
//     index cannot hold both after the retype;
//   - a destination that already holds a different value follows
//     on_value_conflict;
//   - a dry run computes exactly what an applied merge would and writes nothing.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// --- fixtures ----------------------------------------------------------------

func edgeDefinition(properties string) string {
	return `{"type":"object","properties":` + properties + `}`
}

// edgeFixture is one project with a source and a target relationship type.
type edgeFixture struct {
	projectID string
	schemaID  string
	sourceID  string
	targetID  string
}

func newEdgeFixture(t *testing.T, db bun.IDB, ctx context.Context, name string) edgeFixture {
	t.Helper()
	projectID := createReconcileProject(t, ctx, db, name)
	schemaID := insertEdgeGraphSchema(t, ctx, db, name+" Schema")
	sourceID := seedEdgeRegistryRow(t, ctx, db, projectID, schemaID, "WORKS_AT",
		edgeDefinition(`{"since":{"type":"string"},"role":{"type":"string"},"legacy_code":{"type":"string"}}`))
	targetID := seedEdgeRegistryRow(t, ctx, db, projectID, schemaID, "EMPLOYED_BY",
		edgeDefinition(`{"since":{"type":"string"},"title":{"type":"string"}}`))
	return edgeFixture{projectID: projectID, schemaID: schemaID, sourceID: sourceID, targetID: targetID}
}

func insertEdgeGraphSchema(t *testing.T, ctx context.Context, db bun.IDB, name string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_schemas (id, name, version, object_type_schemas, created_at, updated_at)
		VALUES (?::uuid, ?, '1.0.0', '[]'::jsonb, now(), now())
	`, id, name).Exec(ctx)
	require.NoError(t, err, "seed graph schema %q", name)
	return id
}

func seedEdgeRegistryRow(t *testing.T, ctx context.Context, db bun.IDB, projectID, schemaID, typeName, definition string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.project_edge_schema_registry (id, project_id, schema_id, type_name, json_schema)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?::jsonb)
	`, id, projectID, schemaID, typeName, definition).Exec(ctx)
	require.NoError(t, err, "seed relationship type %q", typeName)
	return id
}

// edgeRow is the relationship state these tests read back.
type edgeRow struct {
	ID          string          `bun:"id"`
	Type        string          `bun:"type"`
	Properties  json.RawMessage `bun:"properties"`
	Version     int             `bun:"version"`
	CanonicalID string          `bun:"canonical_id"`
	Supersedes  *string         `bun:"supersedes_id"`
	DeletedAt   *string         `bun:"deleted_at"`
}

// seedEdge inserts one main-branch HEAD relationship.
func seedEdge(t *testing.T, ctx context.Context, db bun.IDB, projectID, edgeType, src, dst, properties string) string {
	t.Helper()
	return seedEdgeOnBranch(t, ctx, db, projectID, edgeType, src, dst, nil, properties)
}

func seedEdgeOnBranch(t *testing.T, ctx context.Context, db bun.IDB, projectID, edgeType, src, dst string, branchID *string, properties string) string {
	t.Helper()
	id := uuid.NewString()
	var branch any
	if branchID != nil {
		branch = *branchID
	}
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_relationships
			(id, project_id, canonical_id, type, src_id, dst_id, properties, version, branch_id)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?::uuid, ?::uuid, ?::jsonb, 1, ?::uuid)
	`, id, projectID, id, edgeType, src, dst, properties, branch).Exec(ctx)
	require.NoError(t, err, "seed relationship %q", edgeType)
	return id
}

// seedSupersededEdge inserts a historical version (supersedes_id set), which the
// head index does not constrain.
func seedSupersededEdge(t *testing.T, ctx context.Context, db bun.IDB, projectID, edgeType, src, dst, properties, supersedesID string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_relationships
			(id, project_id, canonical_id, type, src_id, dst_id, properties, version,
			 supersedes_id)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?::uuid, ?::uuid, ?::jsonb, 1, ?::uuid)
	`, id, projectID, id, edgeType, src, dst, properties, supersedesID).Exec(ctx)
	require.NoError(t, err, "seed superseded relationship %q", edgeType)
	return id
}

func readEdge(t *testing.T, ctx context.Context, db bun.IDB, id string) edgeRow {
	t.Helper()
	var row edgeRow
	require.NoError(t, db.NewRaw(`
		SELECT id::text AS id, type, properties, version, canonical_id::text AS canonical_id,
		       supersedes_id::text AS supersedes_id, deleted_at::text AS deleted_at
		FROM kb.graph_relationships
		WHERE id = ?::uuid
	`, id).Scan(ctx, &row))
	return row
}

func readEdgeProperties(t *testing.T, row edgeRow) map[string]any {
	t.Helper()
	var properties map[string]any
	require.NoError(t, json.Unmarshal(row.Properties, &properties))
	return properties
}

// edgeRegistryState is the retired/live registry state these tests read back.
type edgeRegistryState struct {
	TypeName     string  `bun:"type_name"`
	Enabled      bool    `bun:"enabled"`
	SupersededBy *string `bun:"superseded_by"`
	SupersededAt *string `bun:"superseded_at"`
}

func readEdgeRegistryState(t *testing.T, ctx context.Context, db bun.IDB, projectID, id string) edgeRegistryState {
	t.Helper()
	var row edgeRegistryState
	require.NoError(t, db.NewRaw(`
		SELECT type_name, enabled, superseded_by::text AS superseded_by,
		       superseded_at::text AS superseded_at
		FROM kb.project_edge_schema_registry
		WHERE project_id = ? AND id = ?::uuid
	`, projectID, id).Scan(ctx, &row))
	return row
}

func countLiveEdgeRows(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) int {
	t.Helper()
	var count int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_edge_schema_registry
		WHERE project_id = ? AND lower(type_name) = lower(?) AND superseded_at IS NULL
	`, projectID, typeName).Scan(ctx, &count))
	return count
}

// edgeLedgerRow is the header an edge merge writes.
type edgeLedgerRow struct {
	SourceRegistryIDs []string `bun:"source_registry_ids"`
	TargetRegistryIDs []string `bun:"target_registry_ids"`
	SourceTypeName    string   `bun:"source_type_name"`
	TargetTypeName    string   `bun:"target_type_name"`
	ArchivedTypeNames []string `bun:"archived_type_names"`
	Mapping           string   `bun:"mapping"`
	RelationshipCount int      `bun:"relationship_count"`
	HistoryRowCount   int      `bun:"history_row_count"`
}

func readEdgeLedgerRow(t *testing.T, ctx context.Context, db bun.IDB, mergeID string) edgeLedgerRow {
	t.Helper()
	var row edgeLedgerRow
	require.NoError(t, db.NewRaw(`
		SELECT array_to_json(source_registry_ids) AS source_registry_ids,
		       array_to_json(target_registry_ids) AS target_registry_ids,
		       source_type_name, target_type_name,
		       array_to_json(archived_type_names) AS archived_type_names, mapping::text AS mapping,
		       relationship_count, history_row_count
		FROM kb.edge_type_merges
		WHERE id = ?::uuid
	`, mergeID).Scan(ctx, &row))
	return row
}

func readEdgeLedgerMembers(t *testing.T, ctx context.Context, db bun.IDB, mergeID string) map[string]bool {
	t.Helper()
	var rows []struct {
		RelationshipID string `bun:"relationship_id"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT relationship_id::text AS relationship_id
		FROM kb.edge_type_merge_relationships
		WHERE merge_id = ?::uuid
	`, mergeID).Scan(ctx, &rows))
	byID := make(map[string]bool, len(rows))
	for _, row := range rows {
		byID[row.RelationshipID] = true
	}
	return byID
}

func edgeMapping() []schemaregistry.MergePropertyMapping {
	return []schemaregistry.MergePropertyMapping{
		{From: "since", To: "since"},
		{From: "role", To: "title"},
		{From: "legacy_code", Drop: true},
	}
}

// --- the conversion ----------------------------------------------------------

func TestMergeEdgeTypeRetypesRelationshipsAndRetiresTheSource(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Applies")

	mainID := seedEdge(t, ctx, db, f.projectID, "WORKS_AT", uuid.NewString(), uuid.NewString(),
		`{"since":"2020","role":"engineer","legacy_code":"L1","notes":"a key the type never declared"}`)
	branchID := uuid.NewString()
	branchEdgeID := seedEdgeOnBranch(t, ctx, db, f.projectID, "WORKS_AT", uuid.NewString(), uuid.NewString(),
		&branchID, `{"since":"2021","role":"lead"}`)
	historyID := seedSupersededEdge(t, ctx, db, f.projectID, "WORKS_AT", uuid.NewString(), uuid.NewString(),
		`{"since":"2019","role":"intern"}`, mainID)

	enqueuer := &fakeMergeEnqueuer{}
	sink := &fakeMergeSink{}
	repo := mergeRepository(t, db,
		schemaregistry.WithEmbeddingEnqueuer(enqueuer),
		schemaregistry.WithEventSink(sink),
	)

	result, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
	})
	require.NoError(t, err)
	require.Equal(t, 2, result.RelationshipCount)
	require.Equal(t, 1, result.HistoryRowCount)
	require.Equal(t, []string{f.sourceID}, result.SourceRegistryIDs)
	require.Equal(t, []string{f.targetID}, result.TargetRegistryIDs)
	require.NotEmpty(t, result.MergeID)
	require.NotNil(t, result.SupersededAt)

	// Every row moved, live or historical, main branch or named.
	for _, id := range []string{mainID, branchEdgeID, historyID} {
		row := readEdge(t, ctx, db, id)
		require.Equal(t, "EMPLOYED_BY", row.Type)
	}
	main := readEdge(t, ctx, db, mainID)
	properties := readEdgeProperties(t, main)
	require.Equal(t, "engineer", properties["title"], "role arrived under the target's name")
	require.Equal(t, "2020", properties["since"])
	require.NotContains(t, properties, "role")
	require.NotContains(t, properties, "legacy_code")
	require.Equal(t, "a key the type never declared", properties["notes"],
		"a key the source type never declared rides along untouched")
	require.Nil(t, main.Supersedes, "a conversion is not a new version")
	require.Equal(t, 1, main.Version)
	require.Nil(t, main.DeletedAt, "a retyped live edge stays live")

	source := readEdgeRegistryState(t, ctx, db, f.projectID, f.sourceID)
	require.False(t, source.Enabled)
	require.NotNil(t, source.SupersededAt)
	require.NotNil(t, source.SupersededBy)
	require.Equal(t, f.targetID, *source.SupersededBy)
	require.True(t, strings.HasPrefix(source.TypeName, "WORKS_AT~superseded-"))
	require.Equal(t, []string{source.TypeName}, result.ArchivedTypeNames)

	target := readEdgeRegistryState(t, ctx, db, f.projectID, f.targetID)
	require.True(t, target.Enabled)
	require.Nil(t, target.SupersededAt)

	ledger := readEdgeLedgerRow(t, ctx, db, result.MergeID)
	require.Equal(t, []string{f.sourceID}, ledger.SourceRegistryIDs)
	require.Equal(t, []string{f.targetID}, ledger.TargetRegistryIDs)
	require.Equal(t, "WORKS_AT", ledger.SourceTypeName)
	require.Equal(t, "EMPLOYED_BY", ledger.TargetTypeName)
	require.Equal(t, []string{source.TypeName}, ledger.ArchivedTypeNames)
	require.Equal(t, 2, ledger.RelationshipCount)
	require.Equal(t, 1, ledger.HistoryRowCount)
	var loggedMapping []schemaregistry.MergePropertyMapping
	require.NoError(t, json.Unmarshal([]byte(ledger.Mapping), &loggedMapping))
	require.Equal(t, result.Mapping, loggedMapping)

	members := readEdgeLedgerMembers(t, ctx, db, result.MergeID)
	require.Len(t, members, 3)
	require.True(t, members[mainID] && members[branchEdgeID] && members[historyID])

	require.Equal(t, 2, result.Reembedded)
	require.ElementsMatch(t, []string{mainID, branchEdgeID}, enqueuer.ids)

	require.Len(t, sink.entries, 1)
	require.Equal(t, "edge_type", *sink.entries[0].EntityType)
	require.Equal(t, "WORKS_AT", *sink.entries[0].ObjectType)
}

func TestMergeEdgeTypeRetiresEveryLiveRowAcrossSchemas(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Edge Merge Multi Schema")
	first := insertEdgeGraphSchema(t, ctx, db, "First Schema")
	second := insertEdgeGraphSchema(t, ctx, db, "Second Schema")
	firstSource := seedEdgeRegistryRow(t, ctx, db, projectID, first, "WORKS_AT",
		edgeDefinition(`{"since":{"type":"string"},"role":{"type":"string"}}`))
	secondSource := seedEdgeRegistryRow(t, ctx, db, projectID, second, "WORKS_AT",
		edgeDefinition(`{"since":{"type":"string"}}`))
	targetID := seedEdgeRegistryRow(t, ctx, db, projectID, first, "EMPLOYED_BY",
		edgeDefinition(`{"since":{"type":"string"},"title":{"type":"string"}}`))

	repo := mergeRepository(t, db)
	result, err := repo.MergeEdgeType(ctx, projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target: "EMPLOYED_BY",
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "since", To: "since"},
			{From: "role", To: "title"},
		},
	})
	require.NoError(t, err, "the union of the source schemas' properties is the conversion's contract")
	require.ElementsMatch(t, []string{firstSource, secondSource}, result.SourceRegistryIDs)
	require.Len(t, result.ArchivedTypeNames, 2)
	require.Zero(t, countLiveEdgeRows(t, ctx, db, projectID, "WORKS_AT"))

	for _, id := range []string{firstSource, secondSource} {
		state := readEdgeRegistryState(t, ctx, db, projectID, id)
		require.False(t, state.Enabled)
		require.NotNil(t, state.SupersededAt)
		require.NotNil(t, state.SupersededBy)
	}
	// The row declared beside the target points at it; the other schema has no
	// target row, so it names the project's first target.
	require.Equal(t, targetID, *readEdgeRegistryState(t, ctx, db, projectID, firstSource).SupersededBy)
	require.Equal(t, targetID, *readEdgeRegistryState(t, ctx, db, projectID, secondSource).SupersededBy)

	ledger := readEdgeLedgerRow(t, ctx, db, result.MergeID)
	require.ElementsMatch(t, []string{firstSource, secondSource}, ledger.SourceRegistryIDs)
}

func TestMergeEdgeTypeStopsTheRetiredTypeBeingOffered(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Offering")
	_, err := db.NewRaw(`
		UPDATE kb.graph_schemas
		SET relationship_type_schemas = ?::jsonb, updated_at = now()
		WHERE id = ?::uuid
	`, `{"WORKS_AT":{"sourceTypes":["Thing"],"targetTypes":["Thing"]},"EMPLOYED_BY":{"sourceTypes":["Thing"],"targetTypes":["Thing"]}}`,
		f.schemaID).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewRaw(`
		INSERT INTO kb.project_schemas (project_id, schema_id, active, installed_at, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, true, now(), now(), now())
	`, f.projectID, f.schemaID).Exec(ctx)
	require.NoError(t, err)

	repo := mergeRepository(t, db)
	before, err := repo.ListRelationshipTypes(ctx, f.projectID)
	require.NoError(t, err)
	require.True(t, offersRelationshipType(before, "WORKS_AT"), "the source is offered before the merge")

	_, err = repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
	})
	require.NoError(t, err)

	after, err := repo.ListRelationshipTypes(ctx, f.projectID)
	require.NoError(t, err)
	require.False(t, offersRelationshipType(after, "WORKS_AT"),
		"a retired relationship type is no longer offered, even though the pack still declares it")
	require.True(t, offersRelationshipType(after, "EMPLOYED_BY"))

	// Re-declaring the spelling after the retirement is a new live type, and the
	// archived row beside it must not keep the name suppressed.
	seedEdgeRegistryRow(t, ctx, db, f.projectID, f.schemaID, "WORKS_AT",
		edgeDefinition(`{"since":{"type":"string"}}`))
	redeclared, err := repo.ListRelationshipTypes(ctx, f.projectID)
	require.NoError(t, err)
	require.True(t, offersRelationshipType(redeclared, "WORKS_AT"),
		"a live re-declaration wins over the retired spelling's suppression")
}

func offersRelationshipType(types []schemaregistry.RelationshipTypeInfo, name string) bool {
	for _, edgeType := range types {
		if edgeType.Type == name {
			return true
		}
	}
	return false
}

// --- the property contract ---------------------------------------------------

func TestMergeEdgeTypeRefusesUnmappedDeclaredPropertiesUnlessForced(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Unmapped")
	edgeID := seedEdge(t, ctx, db, f.projectID, "WORKS_AT", uuid.NewString(), uuid.NewString(),
		`{"since":"2020","role":"engineer","legacy_code":"L1"}`)
	repo := mergeRepository(t, db)

	_, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target: "EMPLOYED_BY",
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "since", To: "since"},
			{From: "role", To: "title"},
		},
	})
	requireUnprocessable(t, err, "legacy_code")
	require.Equal(t, "WORKS_AT", readEdge(t, ctx, db, edgeID).Type, "a refused merge writes nothing")
	require.Equal(t, 1, countLiveEdgeRows(t, ctx, db, f.projectID, "WORKS_AT"))

	result, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target: "EMPLOYED_BY",
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "since", To: "since"},
			{From: "role", To: "title"},
		},
		Force: true,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"legacy_code"}, result.UnmappedSourceProperties)
	properties := readEdgeProperties(t, readEdge(t, ctx, db, edgeID))
	require.Equal(t, "L1", properties["legacy_code"], "an unmapped property stays under its old name")
}

func TestMergeEdgeTypeRefusesADestinationTheTargetDoesNotDeclareUnlessForced(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Undeclared")
	edgeID := seedEdge(t, ctx, db, f.projectID, "WORKS_AT", uuid.NewString(), uuid.NewString(),
		`{"since":"2020","role":"engineer"}`)
	repo := mergeRepository(t, db)

	_, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target: "EMPLOYED_BY",
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "since", To: "since"},
			{From: "role", To: "grade"},
			{From: "legacy_code", Drop: true},
		},
	})
	requireUnprocessable(t, err, "grade")

	result, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target: "EMPLOYED_BY",
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "since", To: "since"},
			{From: "role", To: "grade"},
			{From: "legacy_code", Drop: true},
		},
		Force: true,
	})
	require.NoError(t, err)
	require.Equal(t, []string{"grade"}, result.UndeclaredOnTarget)
	require.Equal(t, "engineer", readEdgeProperties(t, readEdge(t, ctx, db, edgeID))["grade"])
}

func TestMergeEdgeTypeRefusesTheKeyConflictPolicy(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Key Policy")
	repo := mergeRepository(t, db)

	_, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:        "EMPLOYED_BY",
		Properties:    edgeMapping(),
		OnKeyConflict: schemaregistry.MergeKeyConflictSuffix,
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 400, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "on_key_conflict")
}

// --- dry run -----------------------------------------------------------------

func TestMergeEdgeTypeDryRunReportsAndWritesNothing(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Dry Run")
	edgeID := seedEdge(t, ctx, db, f.projectID, "WORKS_AT", uuid.NewString(), uuid.NewString(),
		`{"role":"engineer"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target: "EMPLOYED_BY",
		// role is the only mapped property; since and legacy_code are unmapped, so
		// a dry run reports them instead of refusing.
		Properties: []schemaregistry.MergePropertyMapping{{From: "role", To: "title"}},
		DryRun:     true,
	})
	require.NoError(t, err)
	require.True(t, result.DryRun)
	require.Equal(t, 1, result.RelationshipCount)
	require.Equal(t, []string{"legacy_code"}, result.UnmappedSourceProperties)
	require.Empty(t, result.MergeID)
	require.Empty(t, result.ArchivedTypeNames)

	require.Equal(t, "WORKS_AT", readEdge(t, ctx, db, edgeID).Type)
	require.Equal(t, 1, countLiveEdgeRows(t, ctx, db, f.projectID, "WORKS_AT"))
	var ledgers int
	require.NoError(t, db.NewRaw(`SELECT count(*) FROM kb.edge_type_merges WHERE project_id = ?::uuid`,
		f.projectID).Scan(ctx, &ledgers))
	require.Zero(t, ledgers)
}

// --- value conflicts ---------------------------------------------------------

func TestMergeEdgeTypeValueConflictPolicies(t *testing.T) {
	cases := []struct {
		name    string
		policy  string
		wantErr bool
		want    string
	}{
		{name: "keep target is the default", want: "held-by-target"},
		{name: "overwrite uses the source", policy: schemaregistry.MergeValueConflictOverwrite, want: "engineer"},
		{name: "fail refuses", policy: schemaregistry.MergeValueConflictFail, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, ctx := requireReconcileDatabase(t)
			f := newEdgeFixture(t, db, ctx, "Edge Merge Value Conflict")
			// title is undeclared on the source type but present on the edge; role
			// maps onto it.
			edgeID := seedEdge(t, ctx, db, f.projectID, "WORKS_AT", uuid.NewString(), uuid.NewString(),
				`{"since":"2020","role":"engineer","title":"held-by-target"}`)
			repo := mergeRepository(t, db)

			result, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
				Target:          "EMPLOYED_BY",
				Properties:      edgeMapping(),
				OnValueConflict: tc.policy,
			})
			if tc.wantErr {
				requireUnprocessable(t, err, "title")
				require.Equal(t, "WORKS_AT", readEdge(t, ctx, db, edgeID).Type)
				return
			}
			require.NoError(t, err)
			require.Equal(t, 1, result.ValueConflictCount)
			require.Equal(t, "role", result.ValueConflicts[0].From)
			require.Equal(t, "title", result.ValueConflicts[0].To)
			require.Equal(t, tc.want, readEdgeProperties(t, readEdge(t, ctx, db, edgeID))["title"])
			require.NotContains(t, readEdgeProperties(t, readEdge(t, ctx, db, edgeID)), "role")
		})
	}
}

func TestMergeEdgeTypeDoesNotCallEqualValuesAConflict(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Equal Value")
	edgeID := seedEdge(t, ctx, db, f.projectID, "WORKS_AT", uuid.NewString(), uuid.NewString(),
		`{"role":"engineer","title":"engineer"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
	})
	require.NoError(t, err)
	require.Zero(t, result.ValueConflictCount)
	require.Equal(t, "engineer", readEdgeProperties(t, readEdge(t, ctx, db, edgeID))["title"])
}

// --- endpoint-pair conflicts -------------------------------------------------

func TestMergeEdgeTypeRefusesALiveEndpointPairHeldByBothTypes(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Pair Conflict")
	src := uuid.NewString()
	dst := uuid.NewString()
	sourceEdgeID := seedEdge(t, ctx, db, f.projectID, "WORKS_AT", src, dst, `{"since":"2020","role":"engineer","legacy_code":"L1"}`)
	targetEdgeID := seedEdge(t, ctx, db, f.projectID, "EMPLOYED_BY", src, dst, `{"since":"2019","title":"staff"}`)
	repo := mergeRepository(t, db)

	_, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, src)
	require.Contains(t, appErr.Message, dst)

	require.Equal(t, "WORKS_AT", readEdge(t, ctx, db, sourceEdgeID).Type)
	require.Equal(t, "EMPLOYED_BY", readEdge(t, ctx, db, targetEdgeID).Type)
	require.Equal(t, 1, countLiveEdgeRows(t, ctx, db, f.projectID, "WORKS_AT"))

	// A dry run reports the same conflict without refusing.
	preview, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
		DryRun:     true,
	})
	require.NoError(t, err)
	require.Len(t, preview.PairConflicts, 1)
}

// --- a source that is already gone -------------------------------------------

func TestMergeEdgeTypeNamesWhatAnAlreadyMergedSourceBecame(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Twice")
	seedEdge(t, ctx, db, f.projectID, "WORKS_AT", uuid.NewString(), uuid.NewString(),
		`{"since":"2020","role":"engineer","legacy_code":"L1"}`)
	repo := mergeRepository(t, db)

	first, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
	})
	require.NoError(t, err)

	_, err = repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, first.ArchivedTypeNames[0])
	require.Contains(t, appErr.Message, "EMPLOYED_BY")
}

func TestMergeEdgeTypeRefusesAnUnknownType(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Unknown")
	repo := mergeRepository(t, db)

	_, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "NOWHERE", &schemaregistry.MergeTypeRequest{
		Target: "EMPLOYED_BY",
	})
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 404, appErr.HTTPStatus)
}

// --- paging and the transaction ----------------------------------------------

func TestMergeEdgeTypeRetypesBeyondOnePage(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Paged")
	const edges = 501
	seedEdgeBatch(t, ctx, db, f.projectID, "WORKS_AT", edges)
	repo := mergeRepository(t, db)

	result, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
	})
	require.NoError(t, err)
	require.Equal(t, edges, result.RelationshipCount)

	var left int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships
		WHERE project_id = ? AND lower(type) = 'works_at'
	`, f.projectID).Scan(ctx, &left))
	require.Zero(t, left)
	require.Len(t, readEdgeLedgerMembers(t, ctx, db, result.MergeID), edges)
}

func TestMergeEdgeTypeRollsBackEveryPageWhenALaterOneFails(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Paged Rollback")
	const edges = 501
	seedEdgeBatch(t, ctx, db, f.projectID, "WORKS_AT", edges)

	// The failing row sorts last, so the first page is written before it is read.
	_, err := db.NewRaw(`
		UPDATE kb.graph_relationships
		SET properties = properties || '{"title":"held-by-the-target"}'::jsonb
		WHERE id = (
			SELECT id FROM kb.graph_relationships
			WHERE project_id = ? AND type = 'WORKS_AT'
			ORDER BY id DESC LIMIT 1
		)
	`, f.projectID).Exec(ctx)
	require.NoError(t, err)

	repo := mergeRepository(t, db)
	_, err = repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:          "EMPLOYED_BY",
		Properties:      edgeMapping(),
		OnValueConflict: schemaregistry.MergeValueConflictFail,
	})
	requireUnprocessable(t, err, "title")

	var stillSource int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships
		WHERE project_id = ? AND type = 'WORKS_AT'
	`, f.projectID).Scan(ctx, &stillSource))
	require.Equal(t, edges, stillSource, "a rolled-back merge retypes no page at all")
	require.Equal(t, 1, countLiveEdgeRows(t, ctx, db, f.projectID, "WORKS_AT"))

	var ledgers int
	require.NoError(t, db.NewRaw(`SELECT count(*) FROM kb.edge_type_merges WHERE project_id = ?::uuid`,
		f.projectID).Scan(ctx, &ledgers))
	require.Zero(t, ledgers, "a rolled-back merge records nothing")
}

// seedEdgeBatch inserts count live main-branch edges of one type in one
// statement, with distinct endpoints so the head index accepts every row.
func seedEdgeBatch(t *testing.T, ctx context.Context, db bun.IDB, projectID, edgeType string, count int) {
	t.Helper()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_relationships
			(id, project_id, canonical_id, type, src_id, dst_id, properties, version)
		SELECT generated.id, ?::uuid, generated.id, ?, generated.id, generated.id,
		       jsonb_build_object(
		           'since', '2020',
		           'role', 'engineer',
		           'legacy_code', 'L' || generated.n
		       ),
		       1
		FROM (SELECT gen_random_uuid() AS id, n FROM generate_series(1, ?) AS n) AS generated
	`, projectID, edgeType, count).Exec(ctx)
	require.NoError(t, err, "seed %d %q relationships", count, edgeType)
}

// --- the rewrite itself ------------------------------------------------------

func TestMergeEdgeTypeRewritesInPlaceWithoutANewVersion(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge In Place")
	id := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_relationships
			(id, project_id, canonical_id, type, src_id, dst_id, properties, version)
		VALUES (?::uuid, ?::uuid, ?::uuid, 'WORKS_AT', ?::uuid, ?::uuid, '{}'::jsonb, 3)
	`, id, f.projectID, id, uuid.NewString(), uuid.NewString()).Exec(ctx)
	require.NoError(t, err)

	repo := mergeRepository(t, db)
	result, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.RelationshipCount)

	row := readEdge(t, ctx, db, id)
	require.Equal(t, "EMPLOYED_BY", row.Type)
	require.Equal(t, 3, row.Version, "retyping creates no new version")
	require.Equal(t, id, row.CanonicalID, "retyping keeps the row's identity")
	require.Empty(t, readEdgeProperties(t, row), "an edge with no properties stays an empty object")

	var rows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_relationships WHERE canonical_id = ?::uuid
	`, id).Scan(ctx, &rows))
	require.Equal(t, 1, rows, "retyping creates no new edge row")
}

func TestMergeEdgeTypeMovesACaseVariantStoredSpelling(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge Case Variant")
	edgeID := seedEdge(t, ctx, db, f.projectID, "works_at", uuid.NewString(), uuid.NewString(),
		`{"since":"2020","role":"engineer","legacy_code":"L1"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.RelationshipCount)
	require.Equal(t, "EMPLOYED_BY", readEdge(t, ctx, db, edgeID).Type)
}

func TestMergeEdgeTypeWarnsWhenTheSinksAreNotWired(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	f := newEdgeFixture(t, db, ctx, "Edge Merge No Sinks")
	seedEdge(t, ctx, db, f.projectID, "WORKS_AT", uuid.NewString(), uuid.NewString(),
		`{"since":"2020","role":"engineer","legacy_code":"L1"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeEdgeType(ctx, f.projectID, uuid.NewString(), "WORKS_AT", &schemaregistry.MergeTypeRequest{
		Target:     "EMPLOYED_BY",
		Properties: edgeMapping(),
	})
	require.NoError(t, err)
	require.Zero(t, result.Reembedded)
	warnings := strings.Join(result.Warnings, "\n")
	require.Contains(t, warnings, "not queued for re-embedding")
	require.Contains(t, warnings, "not journalled")
}

// --- helpers -----------------------------------------------------------------

// requireUnprocessable asserts the refusal is a 422 naming a key part of its
// message, which is the shape both merges use for a property-contract violation.
func requireUnprocessable(t *testing.T, err error, fragment string) {
	t.Helper()
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 422, appErr.HTTPStatus, appErr.Message)
	require.Contains(t, appErr.Message, fragment)
}
