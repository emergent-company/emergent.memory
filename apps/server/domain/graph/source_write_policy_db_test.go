package graph_test

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
)

// source_write_policy_db_test.go covers #1701: a source-owned object whose owner
// opted into exclusive writes is refused to every non-changeset writer, while a
// shared source keeps the pre-#1701 behaviour.

// setSourceWritePolicy flips a kb.sources row between shared and exclusive.
func setSourceWritePolicy(t *testing.T, ctx context.Context, db bun.IDB, sourceID uuid.UUID, policy string) {
	t.Helper()
	_, err := db.ExecContext(ctx,
		`UPDATE kb.sources SET write_policy = ? WHERE id = ?`, policy, sourceID)
	require.NoError(t, err)
}

// sourceOwnedObject creates one object through the owning source's changeset and
// returns the version it created. The object is a real source-owned HEAD
// (data_class = 'source', owner_source_id set) written the way a source writes.
func sourceOwnedObject(t *testing.T, ctx context.Context, svc *graph.Service, projectID, sourceID uuid.UUID, externalID, key string) *graph.GraphObjectResponse {
	t.Helper()
	name := "Source owned " + externalID
	resp, err := svc.ApplyChangeset(sourcePushCtx(ctx), projectID, &graph.ApplyChangesetRequest{
		SourceID: sourceID,
		Objects: []graph.ChangesetObjectItem{{
			Type:       "Person",
			Name:       &name,
			Key:        &key,
			Properties: map[string]any{"external_id": externalID},
			ExternalID: externalID,
		}},
	}, nil)
	require.NoError(t, err)
	require.Len(t, resp.Results, 1)
	require.Equal(t, graph.ChangesetOutcomeCreated, resp.Results[0].Outcome)
	require.NotNil(t, resp.Results[0].CanonicalID)

	obj, err := svc.GetByID(ctx, projectID, *resp.Results[0].CanonicalID, true)
	require.NoError(t, err)
	require.Equal(t, graph.DataClassSource, obj.DataClass)
	require.NotNil(t, obj.OwnerSourceID)
	require.Equal(t, sourceID, *obj.OwnerSourceID)
	return obj
}

// requireSourceOwnedRefusal asserts the write failed with the 409 source_owned
// shape, not merely with some error.
func requireSourceOwnedRefusal(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "want *apperror.Error, got %T: %v", err, err)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Equal(t, "source_owned", appErr.Code)
	require.NotEmpty(t, appErr.Details["source_id"])
}

// TestExclusiveSourceRefusesNonSourceWrites is the core of #1701: PATCH, upsert,
// tombstone and status writes all refuse a source-owned object once its owner
// opts into exclusive writes, and none of them writes a version.
func TestExclusiveSourceRefusesNonSourceWrites(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "exclusive-owner")
	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")

	obj := sourceOwnedObject(t, ctx, svc, projectID, sourceID, "ext-1", "exclusive-key")
	versions := patchVersionCount(t, db, projectID, obj.CanonicalID)

	renamed := "renamed by someone else"
	_, err := svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, nil)
	requireSourceOwnedRefusal(t, err)
	require.Equal(t, versions, patchVersionCount(t, db, projectID, obj.CanonicalID),
		"a refused patch must not append a version")

	// The upsert path resolves the same object by (type, key) and is refused
	// before it writes.
	_, _, err = svc.CreateOrUpdate(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       "Person",
		Key:        strPtr("exclusive-key"),
		Properties: map[string]any{"external_id": "upsert-attempt"},
	}, nil)
	requireSourceOwnedRefusal(t, err)
	require.Equal(t, versions, patchVersionCount(t, db, projectID, obj.CanonicalID))

	err = svc.Delete(ctx, projectID, obj.ID, nil, nil, nil)
	requireSourceOwnedRefusal(t, err)
	require.Equal(t, versions, patchVersionCount(t, db, projectID, obj.CanonicalID))

	bulk, err := svc.BulkUpdateStatus(ctx, projectID, &graph.BulkUpdateStatusRequest{
		IDs:    []string{obj.ID.String()},
		Status: "done",
	}, nil)
	require.NoError(t, err)
	require.Equal(t, 0, bulk.Success)
	require.Equal(t, 1, bulk.Failed)
	require.Len(t, bulk.Results, 1)
	require.NotNil(t, bulk.Results[0].Error)
	require.Contains(t, *bulk.Results[0].Error, "source_owned")
	require.Equal(t, versions, patchVersionCount(t, db, projectID, obj.CanonicalID))

	// The owning source's changeset is still the one writer that may change it.
	updated := "renamed by its owner"
	resp, err := svc.ApplyChangeset(sourcePushCtx(ctx), projectID, &graph.ApplyChangesetRequest{
		SourceID: sourceID,
		Objects: []graph.ChangesetObjectItem{{
			Type:                "Person",
			Name:                &updated,
			Key:                 strPtr("exclusive-key"),
			Properties:          map[string]any{"external_id": "ext-1"},
			ExternalID:          "ext-1",
			ExternalRevisionSeq: seq(2),
		}},
	}, nil)
	require.NoError(t, err)
	require.Len(t, resp.Results, 1)
	require.Equal(t, graph.ChangesetOutcomeUpdated, resp.Results[0].Outcome)
	require.Equal(t, versions+1, patchVersionCount(t, db, projectID, obj.CanonicalID))
}

// TestSharedSourceKeepsNonSourceWrites pins the backward-compatibility half: with
// the default policy a person still edits a source-owned object and the version
// inherits the owner stamp, exactly as #152 required.
func TestSharedSourceKeepsNonSourceWrites(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "shared-owner")

	obj := sourceOwnedObject(t, ctx, svc, projectID, sourceID, "ext-shared", "shared-key")
	versions := patchVersionCount(t, db, projectID, obj.CanonicalID)

	renamed := "renamed by a person"
	patched, err := svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, nil)
	require.NoError(t, err)
	require.Equal(t, renamed, *patched.Name)
	require.Equal(t, graph.DataClassSource, patched.DataClass)
	require.NotNil(t, patched.OwnerSourceID)
	require.Equal(t, sourceID, *patched.OwnerSourceID, "a shared-policy edit keeps the owner stamp")
	require.Equal(t, versions+1, patchVersionCount(t, db, projectID, obj.CanonicalID))

	require.NoError(t, svc.Delete(ctx, projectID, obj.ID, nil, nil, nil))
}

// TestGuardSourceOwnedWriteForSourceLetsTheOwnerWrite pins the one exemption the
// upsert path needs: the source the record belongs to may write it, anyone else
// (or a key-based upsert that names no source) is refused.
func TestGuardSourceOwnedWriteForSourceLetsTheOwnerWrite(t *testing.T) {
	ctx, db, repo, _, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "self-writer")
	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")

	head := &graph.GraphObject{DataClass: graph.DataClassSource, OwnerSourceID: &sourceID}
	owner := sourceID.String()
	require.NoError(t, repo.GuardSourceOwnedWriteForSource(ctx, db, projectID, head, &owner))

	other := uuid.New().String()
	requireSourceOwnedRefusal(t, repo.GuardSourceOwnedWriteForSource(ctx, db, projectID, head, &other))
	requireSourceOwnedRefusal(t, repo.GuardSourceOwnedWriteForSource(ctx, db, projectID, head, nil))
}

// TestExclusiveSourceRefusesMergeIntoOwnedTarget covers the branch-merge write
// path: a merge that would version an exclusive source's target object is
// refused before anything is applied.
func TestExclusiveSourceRefusesMergeIntoOwnedTarget(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "merge-owner")

	target := &graph.BranchObjectHead{
		ID:            uuid.New(),
		CanonicalID:   uuid.New(),
		Type:          "Person",
		DataClass:     graph.DataClassSource,
		OwnerSourceID: &sourceID,
	}
	summaries := []*graph.BranchMergeObjectSummary{{
		CanonicalID:  target.CanonicalID,
		TargetHeadID: &target.ID,
		Status:       "fast_forward",
	}}

	// Shared (the default) does not refuse the merge.
	require.NoError(t, svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, summaries,
		map[uuid.UUID]*graph.BranchObjectHead{target.CanonicalID: target}))

	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")
	err := svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, summaries,
		map[uuid.UUID]*graph.BranchObjectHead{target.CanonicalID: target})
	requireSourceOwnedRefusal(t, err)

	// An unchanged object is not written, so it must not block a merge.
	unchanged := []*graph.BranchMergeObjectSummary{{
		CanonicalID:  target.CanonicalID,
		TargetHeadID: &target.ID,
		Status:       "unchanged",
	}}
	require.NoError(t, svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, unchanged,
		map[uuid.UUID]*graph.BranchObjectHead{target.CanonicalID: target}))
}
