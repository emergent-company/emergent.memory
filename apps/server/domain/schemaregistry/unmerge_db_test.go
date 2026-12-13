package schemaregistry_test

// Unmerge is the reversal of an object-type merge, driven entirely from the
// ledger the merge wrote (unmerge.go). These tests drive it through the
// repository against a real database, because the contract is about state the
// registry and the objects hold.
//
// The contract they pin:
//
//   - merge then unmerge is a round trip: every member's type, properties and
//     key is restored, byte for byte, and the archived registry row is live
//     again under its original spelling;
//   - an unmerge records itself on the ledger row, so a second one is refused;
//   - a member written after the merge refuses the unmerge instead of silently
//     converting that later edit, and a dry run names it without writing;
//   - a dry run writes nothing.

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/domain/schemaregistry"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// readMergeUnmerged is the ledger row's unmerge stamp, which doubles as the
// idempotency guard.
func readMergeUnmerged(t *testing.T, ctx context.Context, db bun.IDB, mergeID string) (unmergedAt, unmergedBy *string) {
	t.Helper()
	var row struct {
		UnmergedAt *string `bun:"unmerged_at"`
		UnmergedBy *string `bun:"unmerged_by"`
	}
	require.NoError(t, db.NewRaw(`
		SELECT unmerged_at::text AS unmerged_at, unmerged_by::text AS unmerged_by
		FROM kb.object_type_merges
		WHERE id = ?::uuid
	`, mergeID).Scan(ctx, &row))
	return row.UnmergedAt, row.UnmergedBy
}

// requireSameKey compares two nullable object keys.
func requireSameKey(t *testing.T, want, got *string, message string) {
	t.Helper()
	if want == nil {
		require.Nil(t, got, message)
		return
	}
	require.NotNil(t, got, message)
	require.Equal(t, *want, *got, message)
}

// TestUnmergeTypeRoundTripsAMerge is the acceptance round trip: merge, unmerge,
// and every member object plus the live registry row is exactly what it was
// before.
//
// The mapping deliberately leaves `legacy_code` unmapped (with force) rather
// than dropping it: a dropped property's value is genuinely gone, which the dry
// run test covers, and a round-trip claim over a lossy conversion would be
// false.
func TestUnmergeTypeRoundTripsAMerge(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Unmerge Round Trip")
	sourceID, targetID := seedMergeTypes(t, ctx, db, projectID)

	acme := "acme"
	beta := "beta"
	sourceAcmeID := seedMergeObject(t, ctx, db, projectID, "Company", &acme,
		`{"name":"Acme","vat":"VAT-1","legacy_code":"L1","notes":"a key the type never declared"}`)
	sourceBetaID := seedMergeObject(t, ctx, db, projectID, "Company", &beta,
		`{"name":"Beta","vat":"VAT-2"}`)
	historyID := seedSupersededMergeObject(t, ctx, db, projectID, "Company", &beta,
		`{"name":"Beta (old)","vat":"VAT-0"}`, sourceBetaID)
	// The target holds `acme` live too, so the merge has to rename the source
	// object's key and the unmerge has to put it back.
	seedMergeObject(t, ctx, db, projectID, "Organization", &acme,
		`{"name":"Acme Inc","tax_id":"T-1"}`)

	before := map[string]mergeObject{
		sourceAcmeID: readMergeObject(t, ctx, db, sourceAcmeID),
		sourceBetaID: readMergeObject(t, ctx, db, sourceBetaID),
		historyID:    readMergeObject(t, ctx, db, historyID),
	}
	beforeRegistry := readMergeRegistryRow(t, ctx, db, projectID, sourceID)

	enqueuer := &fakeMergeEnqueuer{}
	sink := &fakeMergeSink{}
	repo := mergeRepository(t, db,
		schemaregistry.WithEmbeddingEnqueuer(enqueuer),
		schemaregistry.WithEventSink(sink),
	)

	merged, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target: "Organization",
		Force:  true,
		Properties: []schemaregistry.MergePropertyMapping{
			{From: "name", To: "name"},
			{From: "vat", To: "tax_id"},
		},
		OnKeyConflict: schemaregistry.MergeKeyConflictSuffix,
	})
	require.NoError(t, err)
	require.Equal(t, 2, merged.ObjectCount)
	require.Equal(t, 1, merged.HistoryRowCount)
	require.Len(t, merged.KeyRewrites, 1)
	require.Equal(t, "acme~Company", merged.KeyRewrites[0].NewKey)
	require.NotEmpty(t, merged.MergeID)
	require.Len(t, enqueuer.ids, 2)
	enqueuer.ids = nil

	unmerged, err := repo.UnmergeType(ctx, projectID, uuid.NewString(), merged.MergeID, &schemaregistry.UnmergeTypeRequest{})
	require.NoError(t, err)

	require.False(t, unmerged.DryRun)
	require.Equal(t, merged.MergeID, unmerged.MergeID)
	require.Equal(t, "Company", unmerged.Source)
	require.Equal(t, "Organization", unmerged.Target)
	require.Equal(t, sourceID, unmerged.SourceRegistryID)
	require.Equal(t, targetID, unmerged.TargetRegistryID)
	require.Equal(t, merged.ArchivedTypeName, unmerged.ArchivedTypeName)
	require.Equal(t, 2, unmerged.ObjectCount)
	require.Equal(t, 1, unmerged.HistoryRowCount)
	require.Empty(t, unmerged.UnrestorableProperties, "nothing was dropped in this mapping")
	require.Len(t, unmerged.KeyRestores, 1)
	require.Equal(t, sourceAcmeID, unmerged.KeyRestores[0].ObjectID)
	require.Equal(t, "acme", unmerged.KeyRestores[0].PreviousKey)
	require.Equal(t, "acme~Company", unmerged.KeyRestores[0].CurrentKey)
	require.Empty(t, unmerged.EditedObjects)
	require.NotNil(t, unmerged.UnmergedAt)
	require.Equal(t, 2, unmerged.Reembedded, "the live members are re-queued for embedding")
	require.Len(t, enqueuer.ids, 2)

	// Every member is exactly what it was: type, key and properties bytes.
	for id, want := range before {
		got := readMergeObject(t, ctx, db, id)
		require.Equal(t, want.Type, got.Type, "type of %s", id)
		requireSameKey(t, want.Key, got.Key, "key of "+id)
		require.Equal(t, string(want.Properties), string(got.Properties),
			"properties of %s are restored byte for byte", id)
	}

	// The registry row is live again under its old spelling, identical on every
	// field the merge changed.
	restored := readMergeRegistryRow(t, ctx, db, projectID, sourceID)
	require.Equal(t, beforeRegistry.TypeName, restored.TypeName)
	require.Equal(t, beforeRegistry.Enabled, restored.Enabled)
	require.Nil(t, restored.SupersededAt)
	require.Nil(t, restored.SupersededBy)

	// The archived spelling is gone from the registry and the type is offered
	// again; the target is untouched.
	types, err := repo.GetProjectTypes(ctx, projectID, schemaregistry.ListTypesQuery{})
	require.NoError(t, err)
	offered := make(map[string]bool, len(types))
	for _, entry := range types {
		offered[entry.Type] = true
	}
	require.True(t, offered["Company"])
	require.True(t, offered["Organization"])
	require.Equal(t, "Organization", readMergeRegistryRow(t, ctx, db, projectID, targetID).TypeName)

	// The unmerge recorded itself: the ledger row carries the stamp and the
	// conversion is no longer in effect.
	unmergedAt, _ := readMergeUnmerged(t, ctx, db, merged.MergeID)
	require.NotNil(t, unmergedAt)

	// And it was journalled under its own event type.
	require.Len(t, sink.entries, 2)
	require.Equal(t, graph.EventTypeMerge, sink.entries[0].EventType)
	require.Equal(t, graph.EventTypeUnmerge, sink.entries[1].EventType)
	require.Equal(t, merged.MergeID, sink.entries[1].Metadata["merge_id"])
}

// TestUnmergeTypeRefusesAMemberWrittenAfterTheMerge is the acceptance refusal: a
// retyped object edited after the merge cannot be restored honestly, because the
// ledger holds no "as merged" snapshot.
func TestUnmergeTypeRefusesAMemberWrittenAfterTheMerge(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Unmerge Edited Member")
	sourceID, _ := seedMergeTypes(t, ctx, db, projectID)
	acme := "acme"
	objectID := seedMergeObject(t, ctx, db, projectID, "Company", &acme,
		`{"name":"Acme","vat":"VAT-1","legacy_code":"L1"}`)
	repo := mergeRepository(t, db)

	merged, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)

	// A write after the merge committed. The timestamp is put well past the
	// merge's own so the test cannot race a clock tick.
	_, err = db.NewRaw(`
		UPDATE kb.graph_objects
		SET properties = properties || '{"notes":"edited after the merge"}'::jsonb,
		    updated_at = '2999-01-01T00:00:00Z'::timestamptz
		WHERE id = ?::uuid
	`, objectID).Exec(ctx)
	require.NoError(t, err)

	_, err = repo.UnmergeType(ctx, projectID, uuid.NewString(), merged.MergeID, &schemaregistry.UnmergeTypeRequest{})
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, objectID)
	require.Contains(t, appErr.Message, "written after the merge")

	// The refusal wrote nothing.
	require.Equal(t, "Organization", readMergeObject(t, ctx, db, objectID).Type)
	require.NotNil(t, readMergeRegistryRow(t, ctx, db, projectID, sourceID).SupersededAt,
		"the source row is still archived")
	unmergedAt, _ := readMergeUnmerged(t, ctx, db, merged.MergeID)
	require.Nil(t, unmergedAt)

	// A dry run reports the member instead of refusing, so the operator can see
	// what has moved on.
	preview, err := repo.UnmergeType(ctx, projectID, uuid.NewString(), merged.MergeID, &schemaregistry.UnmergeTypeRequest{DryRun: true})
	require.NoError(t, err)
	require.True(t, preview.DryRun)
	require.Len(t, preview.EditedObjects, 1)
	require.Equal(t, objectID, preview.EditedObjects[0].ObjectID)
	require.Nil(t, preview.UnmergedAt)
	require.Equal(t, "Organization", readMergeObject(t, ctx, db, objectID).Type)
}

// TestUnmergeTypeRefusesASecondUnmerge pins the ledger stamp as the idempotency
// guard: an undone conversion cannot be undone again.
func TestUnmergeTypeRefusesASecondUnmerge(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Unmerge Twice")
	seedMergeTypes(t, ctx, db, projectID)
	seedMergeObject(t, ctx, db, projectID, "Company", nil, `{"name":"Acme","vat":"VAT-1","legacy_code":"L1"}`)
	repo := mergeRepository(t, db)

	merged, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)
	_, err = repo.UnmergeType(ctx, projectID, uuid.NewString(), merged.MergeID, nil)
	require.NoError(t, err)

	_, err = repo.UnmergeType(ctx, projectID, uuid.NewString(), merged.MergeID, nil)
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "already unmerged")
}

// TestUnmergeTypeDryRunWritesNothing pins that the preview and the applied
// reversal cannot disagree about what they see, and that the preview changes
// nothing.
func TestUnmergeTypeDryRunWritesNothing(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Unmerge Dry Run")
	sourceID, _ := seedMergeTypes(t, ctx, db, projectID)
	acme := "acme"
	objectID := seedMergeObject(t, ctx, db, projectID, "Company", &acme,
		`{"name":"Acme","vat":"VAT-1","legacy_code":"L1"}`)
	enqueuer := &fakeMergeEnqueuer{}
	repo := mergeRepository(t, db, schemaregistry.WithEmbeddingEnqueuer(enqueuer))

	merged, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)
	require.Len(t, enqueuer.ids, 1)
	enqueuer.ids = nil

	preview, err := repo.UnmergeType(ctx, projectID, uuid.NewString(), merged.MergeID, &schemaregistry.UnmergeTypeRequest{DryRun: true})
	require.NoError(t, err)
	require.True(t, preview.DryRun)
	require.Equal(t, 1, preview.ObjectCount)
	require.Equal(t, merged.MergeID, preview.MergeID)
	require.Equal(t, []string{"legacy_code"}, preview.UnrestorableProperties,
		"a dropped property is reported, because its value is gone")
	require.Nil(t, preview.UnmergedAt)
	require.Empty(t, enqueuer.ids, "a dry run queues nothing")

	// Nothing was written.
	require.Equal(t, "Organization", readMergeObject(t, ctx, db, objectID).Type)
	require.NotNil(t, readMergeRegistryRow(t, ctx, db, projectID, sourceID).SupersededAt)
	unmergedAt, _ := readMergeUnmerged(t, ctx, db, merged.MergeID)
	require.Nil(t, unmergedAt)
}

// TestUnmergeTypeRefusesWhenTheOriginalSpellingIsTaken pins the registry half of
// the refusal: a type re-declared under the source spelling since the merge
// cannot be shadowed by the archived row coming back.
func TestUnmergeTypeRefusesWhenTheOriginalSpellingIsTaken(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Unmerge Spelling Taken")
	seedMergeTypes(t, ctx, db, projectID)
	seedMergeObject(t, ctx, db, projectID, "Company", nil, `{"name":"Acme","vat":"VAT-1","legacy_code":"L1"}`)
	repo := mergeRepository(t, db)

	merged, err := repo.MergeType(ctx, projectID, uuid.NewString(), "Company", &schemaregistry.MergeTypeRequest{
		Target:     "Organization",
		Properties: companyMapping(),
	})
	require.NoError(t, err)

	seedRegistryRow(t, ctx, db, projectID, "Company", "Thing", objectDefinition(`{"name":{"type":"string"}}`))

	_, err = repo.UnmergeType(ctx, projectID, uuid.NewString(), merged.MergeID, nil)
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Contains(t, appErr.Message, "live type is now spelled")
}

// TestUnmergeTypeRefusesAnUnknownMerge pins the 404: a merge id from another
// project, or an id that never existed, is not found rather than leaked.
func TestUnmergeTypeRefusesAnUnknownMerge(t *testing.T) {
	db, ctx := requireReconcileDatabase(t)
	projectID := createReconcileProject(t, ctx, db, "Unmerge Unknown")
	repo := mergeRepository(t, db)

	_, err := repo.UnmergeType(ctx, projectID, uuid.NewString(), uuid.NewString(), nil)
	require.Error(t, err)
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr)
	require.Equal(t, 404, appErr.HTTPStatus)
}
