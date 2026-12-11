package schemaregistry_test

// The object-type merge is the operator-authored conversion of one live type into
// another (merge.go). These tests drive it through the repository against a real
// database, because every refusal it makes is a statement about state the
// registry holds (a live child, a projected row, a colliding key) and the write it
// makes spans two tables and every object of the source type.
//
// The contract they pin:
//
//   - objects are retyped and their properties are rewritten through the
//     request's explicit mapping, and a key the source type never declared rides
//     along untouched;
//   - every property the source type declares must be mapped or dropped, or the
//     merge is a 422 naming them and nothing is written;
//   - the source row is archived the way a retirement archives it, with
//     superseded_by naming the target rather than itself, so "what did Company
//     become?" is answerable from the registry;
//   - a live key held by both types is a refusal unless the caller asked for
//     suffixing, and a destination that already holds a different value follows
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

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// --- fixtures ----------------------------------------------------------------

// mergeObject is the object state these tests read back.
type mergeObject struct {
	ID         string          `bun:"id" json:"id"`
	Type       string          `bun:"type" json:"type"`
	Key        *string         `bun:"key" json:"key"`
	Properties json.RawMessage `bun:"properties" json:"properties"`
}

func seedMergeObject(t *testing.T, ctx context.Context, db bun.IDB, projectID, objectType string, key *string, properties string) string {
	t.Helper()
	id := uuid.NewString()
	var keyValue any
	if key != nil {
		keyValue = *key
	}
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_objects
			(id, project_id, canonical_id, type, key, properties, version, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?, ?::jsonb, 1, now(), now())
	`, id, projectID, id, objectType, keyValue, properties).Exec(ctx)
	require.NoError(t, err, "seed object %q", objectType)
	return id
}

func seedSupersededMergeObject(t *testing.T, ctx context.Context, db bun.IDB, projectID, objectType string, key *string, properties, supersedesID string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_objects
			(id, project_id, canonical_id, type, key, properties, version,
			 supersedes_id, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?, ?::jsonb, 1, ?::uuid, now(), now())
	`, id, projectID, id, objectType, key, properties, supersedesID).Exec(ctx)
	require.NoError(t, err, "seed superseded object %q", objectType)
	return id
}

// seedMergeObjectOnBranch is seedMergeObject with an explicit branch, because the
// key space that decides a collision is per branch.
func seedMergeObjectOnBranch(t *testing.T, ctx context.Context, db bun.IDB, projectID, objectType, branchID string, key *string, properties string) string {
	t.Helper()
	id := uuid.NewString()
	var keyValue any
	if key != nil {
		keyValue = *key
	}
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_objects
			(id, project_id, canonical_id, type, key, properties, version, branch_id,
			 created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, ?, ?, ?::jsonb, 1, ?::uuid, now(), now())
	`, id, projectID, id, objectType, keyValue, properties, branchID).Exec(ctx)
	require.NoError(t, err, "seed object %q on branch %s", objectType, branchID)
	return id
}

// seedMergeObjectBatch inserts count objects of one type in a single statement, so
// a test can exercise the id cursor beyond one page. Each object carries the
// properties a Company mapping expects.
func seedMergeObjectBatch(t *testing.T, ctx context.Context, db bun.IDB, projectID, objectType string, count int) {
	t.Helper()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_objects
			(id, project_id, canonical_id, type, key, properties, version, created_at, updated_at)
		SELECT generated.id, ?::uuid, generated.id, ?, 'p' || generated.n,
		       jsonb_build_object(
		           'name', 'P' || generated.n,
		           'vat', 'VAT-' || generated.n,
		           'legacy_code', 'L' || generated.n
		       ),
		       1, now(), now()
		FROM (SELECT gen_random_uuid() AS id, n FROM generate_series(1, ?) AS n) AS generated
	`, projectID, objectType, count).Exec(ctx)
	require.NoError(t, err, "seed %d %q objects", count, objectType)
}

func readMergeObject(t *testing.T, ctx context.Context, db bun.IDB, id string) mergeObject {
	t.Helper()
	var object mergeObject
	require.NoError(t, db.NewRaw(`
		SELECT id::text AS id, type, key, properties
		FROM kb.graph_objects
		WHERE id = ?::uuid
	`, id).Scan(ctx, &object))
	return object
}

func readMergeProperties(t *testing.T, object mergeObject) map[string]any {
	t.Helper()
	var properties map[string]any
	require.NoError(t, json.Unmarshal(object.Properties, &properties))
	return properties
}

// mergeRegistryRow is the live/retired registry state these tests read back.
type mergeRegistryRow struct {
	TypeName     string  `bun:"type_name"`
	Enabled      bool    `bun:"enabled"`
	SupersededBy *string `bun:"superseded_by"`
	SupersededAt *string `bun:"superseded_at"`
}

func readMergeRegistryRow(t *testing.T, ctx context.Context, db bun.IDB, projectID, id string) mergeRegistryRow {
	t.Helper()
	var row mergeRegistryRow
	require.NoError(t, db.NewRaw(`
		SELECT type_name, enabled, superseded_by::text AS superseded_by, superseded_at::text AS superseded_at
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND id = ?::uuid
	`, projectID, id).Scan(ctx, &row))
	return row
}

func mergeRegistryRowID(t *testing.T, ctx context.Context, db bun.IDB, projectID, typeName string) string {
	t.Helper()
	var id string
	require.NoError(t, db.NewRaw(`
		SELECT id::text
		FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = ? AND superseded_at IS NULL
	`, projectID, typeName).Scan(ctx, &id))
	return id
}

// mergeLedgerRow is the header a merge writes.
type mergeLedgerRow struct {
	SourceRegistryID string  `bun:"source_registry_id"`
	TargetRegistryID string  `bun:"target_registry_id"`
	SourceTypeName   string  `bun:"source_type_name"`
	TargetTypeName   string  `bun:"target_type_name"`
	ArchivedTypeName string  `bun:"archived_type_name"`
	Mapping          string  `bun:"mapping"`
	ObjectCount      int     `bun:"object_count"`
	HistoryRowCount  int     `bun:"history_row_count"`
	CreatedBy        *string `bun:"created_by"`
}

func readMergeLedgerRow(t *testing.T, ctx context.Context, db bun.IDB, mergeID string) mergeLedgerRow {
	t.Helper()
	var row mergeLedgerRow
	require.NoError(t, db.NewRaw(`
		SELECT source_registry_id::text AS source_registry_id,
		       target_registry_id::text AS target_registry_id,
		       source_type_name, target_type_name, archived_type_name,
		       mapping::text AS mapping, object_count, history_row_count,
		       created_by::text AS created_by
		FROM kb.object_type_merges
		WHERE id = ?::uuid
	`, mergeID).Scan(ctx, &row))
	return row
}

// mergeLedgerMemberRow is one retyped object in the ledger.
type mergeLedgerMemberRow struct {
	ObjectID    string  `bun:"object_id"`
	PreviousKey *string `bun:"previous_key"`
}

func readMergeLedgerMembers(t *testing.T, ctx context.Context, db bun.IDB, mergeID string) map[string]mergeLedgerMemberRow {
	t.Helper()
	var rows []mergeLedgerMemberRow
	require.NoError(t, db.NewRaw(`
		SELECT object_id::text AS object_id, previous_key
		FROM kb.object_type_merge_objects
		WHERE merge_id = ?::uuid
	`, mergeID).Scan(ctx, &rows))
	byID := make(map[string]mergeLedgerMemberRow, len(rows))
	for _, row := range rows {
		byID[row.ObjectID] = row
	}
	return byID
}

func mergeRepository(t *testing.T, db bun.IDB, opts ...schemaregistry.RepositoryOption) *schemaregistry.Repository {
	t.Helper()
	catalogue, err := schemaregistry.NewShippedCatalogue()
	require.NoError(t, err)
	return schemaregistry.NewRepository(db, catalogue, opts...)
}

// fakeMergeEnqueuer records the object ids a merge re-queues for embedding.
type fakeMergeEnqueuer struct {
	ids []string
}

func (f *fakeMergeEnqueuer) EnqueueEmbedding(_ context.Context, objectID string) error {
	f.ids = append(f.ids, objectID)
	return nil
}

func (f *fakeMergeEnqueuer) EnqueueBatchEmbeddings(_ context.Context, objectIDs []string) (int, error) {
	f.ids = append(f.ids, objectIDs...)
	return len(objectIDs), nil
}

var _ graph.EmbeddingEnqueuer = (*fakeMergeEnqueuer)(nil)

// fakeMergeSink records the journal entries a merge writes.
type fakeMergeSink struct {
	entries []graph.LogParams
}

func (f *fakeMergeSink) Log(_ context.Context, params graph.LogParams) error {
	f.entries = append(f.entries, params)
	return nil
}

var _ graph.EventSink = (*fakeMergeSink)(nil)

func objectDefinition(properties string) string {
	return `{"type":"object","properties":` + properties + `}`
}

func seedMergeTypes(t *testing.T, ctx context.Context, db bun.IDB, projectID string) (sourceID, targetID string) {
	t.Helper()
	seedRegistryRow(t, ctx, db, projectID, "Company", "Thing",
		objectDefinition(`{"name":{"type":"string"},"vat":{"type":"string"},"legacy_code":{"type":"string"}}`))
	seedRegistryRow(t, ctx, db, projectID, "Organization", "Thing",
		objectDefinition(`{"name":{"type":"string"},"tax_id":{"type":"string"}}`))
	return mergeRegistryRowID(t, ctx, db, projectID, "Company"),
		mergeRegistryRowID(t, ctx, db, projectID, "Organization")
}

func companyMapping() []schemaregistry.MergePropertyMapping {
	return []schemaregistry.MergePropertyMapping{
		{From: "name", To: "name"},
		{From: "vat", To: "tax_id"},
		{From: "legacy_code", Drop: true},
	}
}

// --- the conversion ----------------------------------------------------------

func TestMergeTypeRetypesObjectsAndRetiresTheSource(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Applies")
	sourceID, targetID := seedMergeTypes(t, ctx, db, projectID)

	acme := "acme"
	beta := "beta"
	acmeID := seedMergeObject(t, ctx, db, projectID, "Company", &acme,
		`{"name":"Acme","vat":"VAT-1","legacy_code":"L1","notes":"an object key the type never declared"}`)
	betaID := seedMergeObject(t, ctx, db, projectID, "Company", &beta,
		`{"name":"Beta","vat":"VAT-2"}`)
	historyID := seedSupersededMergeObject(t, ctx, db, projectID, "Company", &acme,
		`{"name":"Acme (old)","vat":"VAT-0"}`, acmeID)

	enqueuer := &fakeMergeEnqueuer{}
	sink := &fakeMergeSink{}
	repo := mergeRepository(t, db,
		schemaregistry.WithEmbeddingEnqueuer(enqueuer),
		schemaregistry.WithEventSink(sink),
	)

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)

	require.Equal(t, "Company", result.Source)
	require.Equal(t, "Organization", result.Target)
	require.Equal(t, 2, result.ObjectCount)
	require.Equal(t, 1, result.HistoryRowCount)
	require.NotEmpty(t, result.ArchivedTypeName)
	require.True(t, strings.HasPrefix(result.ArchivedTypeName, "Company~superseded-"),
		"the archived spelling carries the retirement marker, got %q", result.ArchivedTypeName)
	require.NotNil(t, result.SupersededAt)
	// Only the live objects are re-queued: an embedding row exists per live
	// object, and a superseded snapshot is not one.
	require.Equal(t, 2, result.Reembedded)
	require.Len(t, enqueuer.ids, 2)
	require.NotContains(t, enqueuer.ids, historyID)

	// The live objects are retyped and converted.
	acmeRow := readMergeObject(t, ctx, db, acmeID)
	require.Equal(t, "Organization", acmeRow.Type)
	acmeProps := readMergeProperties(t, acmeRow)
	require.Equal(t, "Acme", acmeProps["name"])
	require.Equal(t, "VAT-1", acmeProps["tax_id"], "vat moves to tax_id")
	require.NotContains(t, acmeProps, "vat")
	require.NotContains(t, acmeProps, "legacy_code", "a dropped property is removed")
	require.Equal(t, "an object key the type never declared", acmeProps["notes"],
		"a key the source type never declared rides along")

	require.Equal(t, "Organization", readMergeObject(t, ctx, db, betaID).Type)
	require.Equal(t, "Organization", readMergeObject(t, ctx, db, historyID).Type,
		"a superseded snapshot moves with its type")

	// No object is left under the source spelling, in any case variant.
	var left int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		WHERE project_id = ? AND lower(type) = 'company'
	`, projectID).Scan(ctx, &left))
	require.Zero(t, left)

	// The source row is archived, not deleted: same id, marker spelling, retired,
	// and superseded_by names the row that replaced it.
	archived := readMergeRegistryRow(t, ctx, db, projectID, sourceID)
	require.Equal(t, result.ArchivedTypeName, archived.TypeName)
	require.False(t, archived.Enabled)
	require.NotNil(t, archived.SupersededAt)
	require.NotNil(t, archived.SupersededBy)
	require.Equal(t, targetID, *archived.SupersededBy,
		"superseded_by names the target row, not the retired row itself")

	// The target is untouched.
	target := readMergeRegistryRow(t, ctx, db, projectID, targetID)
	require.Equal(t, "Organization", target.TypeName)
	require.Nil(t, target.SupersededAt)

	// The retired type is no longer offered.
	types, err := repo.GetProjectTypes(ctx, projectID, schemaregistry.ListTypesQuery{})
	require.NoError(t, err)
	offered := make(map[string]bool, len(types))
	for _, entry := range types {
		offered[entry.Type] = true
	}
	require.True(t, offered["Organization"])
	require.False(t, offered["Company"])

	// The conversion is in the journal.
	require.Len(t, sink.entries, 1)
	require.Equal(t, graph.EventTypeMerge, sink.entries[0].EventType)
	require.Equal(t, "object_type", *sink.entries[0].EntityType)
	require.Equal(t, sourceID, sink.entries[0].EntityID.String())

	// And it recorded itself, so it can be undone: the header names the
	// conversion, and the membership names every row it retyped.
	require.NotEmpty(t, result.MergeID)
	ledger := readMergeLedgerRow(t, ctx, db, result.MergeID)
	require.Equal(t, sourceID, ledger.SourceRegistryID)
	require.Equal(t, targetID, ledger.TargetRegistryID)
	require.Equal(t, "Company", ledger.SourceTypeName)
	require.Equal(t, "Organization", ledger.TargetTypeName)
	require.Equal(t, result.ArchivedTypeName, ledger.ArchivedTypeName)
	require.Equal(t, 2, ledger.ObjectCount)
	require.Equal(t, 1, ledger.HistoryRowCount)
	var loggedMapping []schemaregistry.MergePropertyMapping
	require.NoError(t, json.Unmarshal([]byte(ledger.Mapping), &loggedMapping))
	require.Equal(t, companyMapping(), loggedMapping)

	members := readMergeLedgerMembers(t, ctx, db, result.MergeID)
	require.Len(t, members, 3, "live and superseded rows are both recorded")
	for _, id := range []string{acmeID, betaID, historyID} {
		require.Contains(t, members, id)
		require.Nil(t, members[id].PreviousKey, "no key moved in this merge")
	}
}

func TestMergeTypeRefusesUnmappedDeclaredPropertiesUnlessForced(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Unmapped")
	seedMergeTypes(t, ctx, db, projectID)

	acme := "acme"
	acmeID := seedMergeObject(t, ctx, db, projectID, "Company", &acme,
		`{"name":"Acme","vat":"VAT-1","legacy_code":"L1"}`)
	repo := mergeRepository(t, db)

	_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "name", To: "name"},
			{From: "vat", To: "tax_id"},
		},
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 422, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "legacy_code")

	// Nothing was written: the object and the type are untouched.
	require.Equal(t, "Company", readMergeObject(t, ctx, db, acmeID).Type)
	var live int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Company' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &live))
	require.Equal(t, 1, live)

	// force is the acknowledged-loss variant of the same request. The unmapped
	// declared property is not dropped: its value stays on the objects under its
	// old name, which is the same "written undeclared" outcome as a destination
	// the target does not declare, and it is reported.
	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Force:  true,
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "name", To: "name"},
			{From: "vat", To: "tax_id"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"legacy_code"}, result.UnmappedSourceProperties)

	props := readMergeProperties(t, readMergeObject(t, ctx, db, acmeID))
	require.Equal(t, "L1", props["legacy_code"], "an unmapped declared property keeps its value")
	require.Equal(t, "VAT-1", props["tax_id"])
}

func TestMergeTypeRefusesADestinationTheTargetDoesNotDeclareUnlessForced(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Undeclared")
	seedMergeTypes(t, ctx, db, projectID)
	seedMergeObject(t, ctx, db, projectID, "Company", nil, `{"name":"Acme","vat":"VAT-1"}`)
	repo := mergeRepository(t, db)

	_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "name", To: "name"},
			{From: "vat", To: "number"},
			{From: "legacy_code", Drop: true},
		},
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 422, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "number")

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Force:  true,
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "name", To: "name"},
			{From: "vat", To: "number"},
			{From: "legacy_code", Drop: true},
		},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"number"}, result.UndeclaredOnTarget)
}

// --- the dry run -------------------------------------------------------------

func TestMergeTypeDryRunReportsAndWritesNothing(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Dry Run")
	seedMergeTypes(t, ctx, db, projectID)

	acme := "acme"
	acmeID := seedMergeObject(t, ctx, db, projectID, "Company", &acme,
		`{"name":"Acme","vat":"VAT-1","legacy_code":"L1"}`)
	seedMergeObject(t, ctx, db, projectID, "Organization", &acme, `{"name":"Acme Inc","tax_id":"T-1"}`)
	enqueuer := &fakeMergeEnqueuer{}
	repo := mergeRepository(t, db, schemaregistry.WithEmbeddingEnqueuer(enqueuer))

	// A dry run does not refuse an unmapped property: it reports it, so the
	// mapping can be authored from the response.
	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		DryRun: true,
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "name", To: "name"},
			{From: "vat", To: "tax_id"},
		},
	})
	require.NoError(t, err)
	require.True(t, result.DryRun)
	require.Equal(t, []string{"legacy_code"}, result.UnmappedSourceProperties)
	require.Equal(t, 1, result.ObjectCount)
	require.Len(t, result.KeyConflicts, 1, "the shared key is reported, not refused")
	require.Equal(t, "acme", result.KeyConflicts[0].Key)
	require.Empty(t, result.ArchivedTypeName)
	require.Empty(t, enqueuer.ids)

	// Nothing moved.
	require.Equal(t, "Company", readMergeObject(t, ctx, db, acmeID).Type)
	require.Empty(t, result.MergeID, "a dry run records nothing")
	var retired int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NOT NULL
	`, projectID).Scan(ctx, &retired))
	require.Zero(t, retired)
	var ledgers int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.object_type_merges WHERE project_id = ?::uuid
	`, projectID).Scan(ctx, &ledgers))
	require.Zero(t, ledgers)
}

// --- object keys -------------------------------------------------------------

func TestMergeTypeRefusesCollidingObjectKeysUnlessSuffixRequested(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Key Conflict")
	seedMergeTypes(t, ctx, db, projectID)

	acme := "acme"
	sourceID := seedMergeObject(t, ctx, db, projectID, "Company", &acme, `{"name":"Acme","vat":"VAT-1"}`)
	seedMergeObject(t, ctx, db, projectID, "Organization", &acme, `{"name":"Acme Inc","tax_id":"T-1"}`)
	repo := mergeRepository(t, db)

	_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "acme")

	// Nothing was written by the refusal.
	require.Equal(t, "Company", readMergeObject(t, ctx, db, sourceID).Type)

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:        "Organization",
		Properties:    companyMapping(),
		OnKeyConflict: schemaregistry.MergeKeyConflictSuffix,
	})
	require.NoError(t, err)
	require.Len(t, result.KeyRewrites, 1)
	require.Equal(t, "acme", result.KeyRewrites[0].Key)
	require.Equal(t, "acme~Company", result.KeyRewrites[0].NewKey)

	moved := readMergeObject(t, ctx, db, sourceID)
	require.Equal(t, "Organization", moved.Type)
	require.NotNil(t, moved.Key)
	require.Equal(t, "acme~Company", *moved.Key)

	// The rename is in the ledger, so an unmerge can put the key back.
	require.NotEmpty(t, result.MergeID)
	resolution := readMergeLedgerMembers(t, ctx, db, result.MergeID)
	require.Len(t, resolution, 1)
	require.NotNil(t, resolution[sourceID].PreviousKey)
	require.Equal(t, "acme", *resolution[sourceID].PreviousKey)
}

// --- property value conflicts ------------------------------------------------

func TestMergeTypeValueConflictPolicies(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Value Conflict")
	seedMergeTypes(t, ctx, db, projectID)
	objectID := seedMergeObject(t, ctx, db, projectID, "Company", nil,
		`{"name":"Acme","vat":"from-company","tax_id":"already-here"}`)
	repo := mergeRepository(t, db)

	// fail: the merge refuses, naming the destination, and writes nothing.
	_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:          "Organization",
		Properties:      companyMapping(),
		OnValueConflict: schemaregistry.MergeValueConflictFail,
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 422, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "tax_id")
	require.Equal(t, "Company", readMergeObject(t, ctx, db, objectID).Type)

	// keep_target (default): the value already under the destination wins.
	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.ValueConflictCount)
	require.Len(t, result.ValueConflicts, 1)
	require.Equal(t, "vat", result.ValueConflicts[0].From)
	require.Equal(t, "tax_id", result.ValueConflicts[0].To)

	props := readMergeProperties(t, readMergeObject(t, ctx, db, objectID))
	require.Equal(t, "already-here", props["tax_id"])
	require.NotContains(t, props, "vat")
}

func TestMergeTypeOverwriteValueConflictUsesTheSourceValue(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Overwrite")
	seedMergeTypes(t, ctx, db, projectID)
	objectID := seedMergeObject(t, ctx, db, projectID, "Company", nil,
		`{"name":"Acme","vat":"from-company","tax_id":"already-here"}`)
	repo := mergeRepository(t, db)

	_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:          "Organization",
		Properties:      companyMapping(),
		OnValueConflict: schemaregistry.MergeValueConflictOverwrite,
	})
	require.NoError(t, err)

	props := readMergeProperties(t, readMergeObject(t, ctx, db, objectID))
	require.Equal(t, "from-company", props["tax_id"])
	require.NotContains(t, props, "vat")
}

// --- state refusals ----------------------------------------------------------

func TestMergeTypeRefusesASourceWithLiveChildren(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Children")
	seedMergeTypes(t, ctx, db, projectID)
	seedRegistryRow(t, ctx, db, projectID, "Subsidiary", "Company", objectDefinition(`{"name":{"type":"string"}}`))
	repo := mergeRepository(t, db)

	_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Force:  true,
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "Subsidiary")
}

func TestMergeTypeRefusesAProjectedTarget(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Projected Target")
	seedRegistryRow(t, ctx, db, projectID, "Company", "Thing",
		objectDefinition(`{"name":{"type":"string"}}`))
	// A projected row exists only to make a descendant's ancestor chain resolve.
	_, err := db.NewRaw(`
		INSERT INTO kb.project_object_schema_registry
			(project_id, type_name, source, schema_version, json_schema, parent_type, enabled, projected)
		VALUES (?, 'Organization', 'catalog', 1, ?::jsonb, 'Thing', true, true)
	`, projectID, objectDefinition(`{"name":{"type":"string"}}`)).Exec(ctx)
	require.NoError(t, err)
	repo := mergeRepository(t, db)

	_, err = repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Force:  true,
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "projected")
}

func TestMergeTypeRefusesAnUnknownType(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Unknown")
	seedMergeTypes(t, ctx, db, projectID)
	repo := mergeRepository(t, db)

	_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Nowhere", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Force:  true,
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 404, appErr.HTTPStatus)
}

func TestMergeTypeRefusesTheReservedRoot(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Root")
	seedMergeTypes(t, ctx, db, projectID)
	repo := mergeRepository(t, db)

	_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Thing", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Force:  true,
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 422, appErr.HTTPStatus)
}

// --- the request's own shape -------------------------------------------------

// TestMergeTypeRefusesToMergeATypeIntoItself pins the cheapest refusal: a source
// that is its own target would archive the type it is moving onto.
func TestMergeTypeRefusesToMergeATypeIntoItself(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Self")
	seedMergeTypes(t, ctx, db, projectID)
	repo := mergeRepository(t, db)

	// Compared case-insensitively: the registry folds case, so "company" is the
	// same type as "Company".
	_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "company",
		Force:  true,
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 400, appErr.HTTPStatus)

	var live int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND superseded_at IS NULL
	`, projectID).Scan(ctx, &live))
	require.Equal(t, 2, live, "a refused request retires nothing")
}

// TestMergeTypeRefusesAMalformedMapping pins the shape rules the mapping has to
// satisfy before it is even applied to a project. The last case is the semantic
// one: a destination that is also a source would make the result depend on the
// order the entries were listed.
func TestMergeTypeRefusesAMalformedMapping(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Mapping Shape")
	seedMergeTypes(t, ctx, db, projectID)
	repo := mergeRepository(t, db)

	cases := []struct {
		name       string
		properties []schemaregistry.MergePropertyMapping
		wantInMsg  string
	}{
		{
			name: "duplicate source",
			properties: []schemaregistry.MergePropertyMapping{
				{From: "vat", To: "tax_id"},
				{From: "vat", Drop: true},
			},
			wantInMsg: "more than once",
		},
		{
			name: "two sources onto one destination",
			properties: []schemaregistry.MergePropertyMapping{
				{From: "vat", To: "tax_id"},
				{From: "legacy_code", To: "tax_id"},
			},
			wantInMsg: "cannot share one destination",
		},
		{
			name: "to and drop together",
			properties: []schemaregistry.MergePropertyMapping{
				{From: "vat", To: "tax_id", Drop: true},
			},
			wantInMsg: "not both",
		},
		{
			name: "neither to nor drop",
			properties: []schemaregistry.MergePropertyMapping{
				{From: "vat"},
			},
			wantInMsg: "to is required",
		},
		{
			name: "destination that is a mapped source",
			properties: []schemaregistry.MergePropertyMapping{
				{From: "vat", To: "legacy_code"},
				{From: "legacy_code", To: "name"},
			},
			wantInMsg: "cannot also be a source",
		},
		{
			name: "destination that is a dropped source",
			properties: []schemaregistry.MergePropertyMapping{
				{From: "vat", To: "legacy_code"},
				{From: "legacy_code", Drop: true},
			},
			wantInMsg: "would be deleted",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
				Target:     "Organization",
				Properties: tc.properties,
				DryRun:     true,
			})
			require.Error(t, err)
			var appErr *apperror.Error
			require.ErrorAs(t, err, &appErr)
			require.Equal(t, 400, appErr.HTTPStatus)
			require.Contains(t, appErr.Message, tc.wantInMsg)
		})
	}
}

// TestMergeTypeReportsMappingsTheSourceDoesNotDeclare pins the other direction of
// the coverage contract: an object may carry a key its type never declared, so a
// mapping that names one is reported, not refused, and it still moves the value.
func TestMergeTypeReportsMappingsTheSourceDoesNotDeclare(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Unknown Source Property")
	seedMergeTypes(t, ctx, db, projectID)
	objectID := seedMergeObject(t, ctx, db, projectID, "Company", nil,
		`{"vat":"VAT-1","nickname":"the object's own key"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "vat", To: "tax_id"},
			{From: "legacy_code", Drop: true},
			{From: "nickname", To: "name"},
		},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"nickname"}, result.UnknownSourceProperties)

	props := readMergeProperties(t, readMergeObject(t, ctx, db, objectID))
	require.Equal(t, "the object's own key", props["name"], "the undeclared key is still moved")
	require.Equal(t, "VAT-1", props["tax_id"])
	require.NotContains(t, props, "nickname")
}

// --- property value conflicts ------------------------------------------------

// TestMergeTypeDoesNotCallEqualValuesAConflict pins the case that keeps the
// default policy from rewriting objects that need no decision.
func TestMergeTypeDoesNotCallEqualValuesAConflict(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Equal Values")
	seedMergeTypes(t, ctx, db, projectID)
	objectID := seedMergeObject(t, ctx, db, projectID, "Company", nil,
		`{"vat":"same-value","tax_id":"same-value"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:          "Organization",
		Properties:      companyMapping(),
		OnValueConflict: schemaregistry.MergeValueConflictFail,
	})
	require.NoError(t, err)
	require.Zero(t, result.ValueConflictCount)
	require.Empty(t, result.ValueConflicts)

	props := readMergeProperties(t, readMergeObject(t, ctx, db, objectID))
	require.Equal(t, "same-value", props["tax_id"])
	require.NotContains(t, props, "vat")
}

// TestMergeTypeComparesNumbersExactly pins that equality is decided on the stored
// values, not on float64: two distinct 19-digit identifiers are different values,
// and treating them as equal would let the default policy overwrite one silently.
func TestMergeTypeComparesNumbersExactly(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Number Equality")
	seedMergeTypes(t, ctx, db, projectID)
	objectID := seedMergeObject(t, ctx, db, projectID, "Company", nil,
		`{"vat":1234567890123456789,"tax_id":1234567890123456790}`)
	repo := mergeRepository(t, db)

	// fail: the two are different values, so the merge refuses.
	_, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:          "Organization",
		Properties:      companyMapping(),
		OnValueConflict: schemaregistry.MergeValueConflictFail,
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 422, appErr.HTTPStatus)

	// keep_target: the destination keeps its own identifier exactly.
	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.ValueConflictCount)

	var props map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(readMergeObject(t, ctx, db, objectID).Properties, &props))
	require.Equal(t, "1234567890123456790", string(props["tax_id"]))
}

// --- object keys -------------------------------------------------------------

// TestMergeTypeSuffixLengthensWhenTheFirstCandidateIsTaken pins the `~N` loop: a
// project that already holds `<key>~<source>` gets the next free nonce rather
// than a duplicate key.
func TestMergeTypeSuffixLengthensWhenTheFirstCandidateIsTaken(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Key Suffix Nonce")
	seedMergeTypes(t, ctx, db, projectID)

	acme := "acme"
	taken := "acme~Company"
	// The target already holds both the key and the first candidate spelling.
	seedMergeObject(t, ctx, db, projectID, "Organization", &acme, `{"name":"Acme Inc"}`)
	seedMergeObject(t, ctx, db, projectID, "Organization", &taken, `{"name":"Acme Company"}`)
	sourceID := seedMergeObject(t, ctx, db, projectID, "Company", &acme, `{"name":"Acme","vat":"VAT-1"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:        "Organization",
		Properties:    companyMapping(),
		OnKeyConflict: schemaregistry.MergeKeyConflictSuffix,
	})
	require.NoError(t, err)
	require.Len(t, result.KeyRewrites, 1)
	require.Equal(t, "acme~Company~2", result.KeyRewrites[0].NewKey)

	moved := readMergeObject(t, ctx, db, sourceID)
	require.NotNil(t, moved.Key)
	require.Equal(t, "acme~Company~2", *moved.Key)
}

// TestMergeTypeDoesNotCollideKeysAcrossBranches pins that the key space is per
// branch: the same spelling held on different branches is two objects, not a
// collision, and neither key is rewritten.
func TestMergeTypeDoesNotCollideKeysAcrossBranches(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Branch Keys")
	seedMergeTypes(t, ctx, db, projectID)

	branchID := uuid.NewString()
	acme := "acme"
	// The source holds the key on a branch, the target on the main branch.
	sourceID := seedMergeObjectOnBranch(t, ctx, db, projectID, "Company", branchID, &acme, `{"name":"Acme","vat":"VAT-1"}`)
	targetID := seedMergeObject(t, ctx, db, projectID, "Organization", &acme, `{"name":"Acme Inc","tax_id":"T-1"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)
	require.Empty(t, result.KeyConflicts)
	require.Empty(t, result.KeyRewrites)

	moved := readMergeObject(t, ctx, db, sourceID)
	require.Equal(t, "Organization", moved.Type)
	require.NotNil(t, moved.Key)
	require.Equal(t, "acme", *moved.Key, "a branch-scoped key is not rewritten")

	untouched := readMergeObject(t, ctx, db, targetID)
	require.NotNil(t, untouched.Key)
	require.Equal(t, "acme", *untouched.Key)
}

// --- coverage across pages ----------------------------------------------------

// TestMergeTypeRetypesBeyondOnePage pins the id cursor: a type larger than one
// page is converted completely, and every row is in the ledger.
func TestMergeTypeRetypesBeyondOnePage(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Paged")
	seedMergeTypes(t, ctx, db, projectID)
	const objects = 501
	seedMergeObjectBatch(t, ctx, db, projectID, "Company", objects)
	repo := mergeRepository(t, db)

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)
	require.Equal(t, objects, result.ObjectCount)

	var left int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		WHERE project_id = ? AND lower(type) = 'company'
	`, projectID).Scan(ctx, &left))
	require.Zero(t, left)

	require.Len(t, readMergeLedgerMembers(t, ctx, db, result.MergeID), objects)
}

// TestMergeTypeRollsBackEveryPageWhenALaterOneFails pins the transaction: the
// pages written before the failing one are undone with it, so a merge either
// converts the whole type or none of it.
func TestMergeTypeRollsBackEveryPageWhenALaterOneFails(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Paged Rollback")
	seedMergeTypes(t, ctx, db, projectID)
	const objects = 501
	seedMergeObjectBatch(t, ctx, db, projectID, "Company", objects)

	// The failing row sorts last, so the first page is written before it is read.
	_, err := db.NewRaw(`
		UPDATE kb.graph_objects
		SET properties = properties || '{"tax_id":"held-by-the-target"}'::jsonb
		WHERE id = (
			SELECT id FROM kb.graph_objects
			WHERE project_id = ? AND type = 'Company'
			ORDER BY id DESC LIMIT 1
		)
	`, projectID).Exec(ctx)
	require.NoError(t, err)

	repo := mergeRepository(t, db)
	_, err = repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:          "Organization",
		Properties:      companyMapping(),
		OnValueConflict: schemaregistry.MergeValueConflictFail,
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 422, appErr.HTTPStatus)

	var stillCompany int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects
		WHERE project_id = ? AND type = 'Company'
	`, projectID).Scan(ctx, &stillCompany))
	require.Equal(t, objects, stillCompany, "a rolled-back merge retypes no page at all")

	var liveTypes int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.project_object_schema_registry
		WHERE project_id = ? AND type_name = 'Company' AND superseded_at IS NULL
	`, projectID).Scan(ctx, &liveTypes))
	require.Equal(t, 1, liveTypes, "the source type is still live")

	var ledgers int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.object_type_merges WHERE project_id = ?::uuid
	`, projectID).Scan(ctx, &ledgers))
	require.Zero(t, ledgers, "a rolled-back merge records nothing")
}

// TestMergeTypeMovesACaseVariantStoredSpelling pins the lower(type) match: nothing
// normalises the column, so an object stored as "company" is the same type to the
// registry and moves with it.
func TestMergeTypeMovesACaseVariantStoredSpelling(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Case Variant")
	seedMergeTypes(t, ctx, db, projectID)
	objectID := seedMergeObject(t, ctx, db, projectID, "company", nil,
		`{"name":"Acme","vat":"VAT-1"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.ObjectCount)
	require.Equal(t, "Organization", readMergeObject(t, ctx, db, objectID).Type)
}

// --- a source that is already gone -------------------------------------------

// TestMergeTypeNamesWhatAnAlreadyMergedSourceBecame pins the answer a retried
// conversion gets: not a bare 404, but the spelling it was archived as and the
// live type it became.
func TestMergeTypeNamesWhatAnAlreadyMergedSourceBecame(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Twice")
	seedMergeTypes(t, ctx, db, projectID)
	seedMergeObject(t, ctx, db, projectID, "Company", nil, `{"name":"Acme","vat":"VAT-1"}`)
	repo := mergeRepository(t, db)

	first, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)

	_, err = repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, first.ArchivedTypeName)
	require.Contains(t, appErr.Message, "Organization")
}

// --- the rewrite itself -------------------------------------------------------

// TestMergeTypeRewritesInPlaceWithoutANewVersion pins that a conversion is not an
// edit of the object's content: the row keeps its version, its identity and its
// (empty) properties object, and no new row appears for it.
func TestMergeTypeRewritesInPlaceWithoutANewVersion(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge In Place")
	seedMergeTypes(t, ctx, db, projectID)

	id := uuid.NewString()
	_, err := db.NewRaw(`
		INSERT INTO kb.graph_objects
			(id, project_id, canonical_id, type, properties, version, created_at, updated_at)
		VALUES (?::uuid, ?::uuid, ?::uuid, 'Company', '{}'::jsonb, 3, now(), now())
	`, id, projectID, id).Exec(ctx)
	require.NoError(t, err)

	repo := mergeRepository(t, db)
	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)
	require.Equal(t, 1, result.ObjectCount)

	object := readMergeObject(t, ctx, db, id)
	require.Equal(t, "Organization", object.Type)
	props := readMergeProperties(t, object)
	require.Empty(t, props, "an object with no properties stays an empty object")

	var version int
	require.NoError(t, db.NewRaw(`SELECT version FROM kb.graph_objects WHERE id = ?::uuid`, id).Scan(ctx, &version))
	require.Equal(t, 3, version, "retyping creates no new version")

	var rows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.graph_objects WHERE canonical_id = ?::uuid
	`, id).Scan(ctx, &rows))
	require.Equal(t, 1, rows, "retyping creates no new object row")
}

// TestMergeTypeAcceptsAnIdentityEntry pins that `a -> a` is a no-op rather than a
// refused chain: it moves nothing, so it cannot be order-dependent.
func TestMergeTypeAcceptsAnIdentityEntry(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge Identity Mapping")
	seedMergeTypes(t, ctx, db, projectID)
	objectID := seedMergeObject(t, ctx, db, projectID, "Company", nil, `{"vat":"VAT-1","legacy_code":"L-1"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Properties: []schemaregistry.MergePropertyMapping{
			// `name` is declared by both types, so this entry is a no-op and must
			// not be read as a chain by the guard.
			{From: "name", To: "name"},
			{From: "vat", To: "tax_id"},
			{From: "legacy_code", Drop: true},
		},
	})
	require.NoError(t, err)

	props := readMergeProperties(t, readMergeObject(t, ctx, db, objectID))
	require.Equal(t, "VAT-1", props["tax_id"])
	require.NotContains(t, props, "legacy_code")
	require.Empty(t, result.UnmappedSourceProperties)
}

// TestMergeTypeWarnsWhenTheSinksAreNotWired pins that a repository built without
// the embedding enqueuer or the journal says so, instead of reporting a silent
// `reembedded: 0` as if the objects needed no work.
func TestMergeTypeWarnsWhenTheSinksAreNotWired(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Merge No Sinks")
	seedMergeTypes(t, ctx, db, projectID)
	seedMergeObject(t, ctx, db, projectID, "Company", nil, `{"vat":"VAT-1"}`)
	repo := mergeRepository(t, db)

	result, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)
	require.Zero(t, result.Reembedded)

	warnings := strings.Join(result.Warnings, "\n")
	require.Contains(t, warnings, "not queued for re-embedding")
	require.Contains(t, warnings, "not journalled")
}
