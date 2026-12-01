package graph_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/pkg/apperror"
	"github.com/emergent-company/emergent.memory/pkg/auth"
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
func requireSourceOwnedRefusal(t *testing.T, err error, msgAndArgs ...any) {
	t.Helper()
	prefix := ""
	if len(msgAndArgs) > 0 {
		prefix = fmt.Sprint(msgAndArgs...) + ": "
	}
	require.Error(t, err, prefix)
	appErr, ok := errors.AsType[*apperror.Error](err)
	require.True(t, ok, "%swant *apperror.Error, got %T: %v", prefix, err, err)
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Equal(t, "source_owned", appErr.Code)
	require.NotEmpty(t, appErr.Details["source_id"])
}

// joinProject makes userID a member of the project with the given role. A
// membership row carries a foreign key to the user profile, so the profile is
// created first.
func joinProject(t *testing.T, ctx context.Context, db bun.IDB, projectID, userID uuid.UUID, role string) {
	t.Helper()
	_, err := db.ExecContext(ctx,
		`INSERT INTO core.user_profiles (id, zitadel_user_id, display_name) VALUES (?, ?, ?)`,
		userID, "zitadel-"+userID.String(), "member-"+userID.String()[:8])
	require.NoError(t, err)
	_, err = db.ExecContext(ctx,
		`INSERT INTO kb.project_memberships (project_id, user_id, role) VALUES (?, ?, ?)`,
		projectID, userID, role)
	require.NoError(t, err)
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

	// Work state is platform-owned and is deliberately not gated (#1701): a
	// read-only mirror must still have a claimable, completable board item.
	// Neither a status/assignee patch nor a bulk status write is refused as
	// source_owned.
	assignee := "someone-else"
	worked, err := svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Assignee: &assignee}, nil)
	require.NoError(t, err)
	require.NotNil(t, worked.Assignee)
	require.Equal(t, assignee, *worked.Assignee)

	bulk, err := svc.BulkUpdateStatus(ctx, projectID, &graph.BulkUpdateStatusRequest{
		IDs:    []string{obj.ID.String()},
		Status: "done",
	}, nil)
	require.NoError(t, err)
	require.Len(t, bulk.Results, 1)
	if bulk.Results[0].Error != nil {
		require.NotContains(t, *bulk.Results[0].Error, "source_owned",
			"work state must never be refused by the source write policy")
	}
	versions = patchVersionCount(t, db, projectID, obj.CanonicalID)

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
	require.NoError(t, repo.GuardSourceOwnedWriteForSource(ctx, db, projectID, head, &owner, nil))

	other := uuid.New().String()
	requireSourceOwnedRefusal(t, repo.GuardSourceOwnedWriteForSource(ctx, db, projectID, head, &other, nil))
	requireSourceOwnedRefusal(t, repo.GuardSourceOwnedWriteForSource(ctx, db, projectID, head, nil, nil))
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
	require.NoError(t, svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, "enrich", "enrich", summaries,
		map[uuid.UUID]*graph.BranchObjectHead{target.CanonicalID: target}))

	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")
	err := svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, "enrich", "enrich", summaries,
		map[uuid.UUID]*graph.BranchObjectHead{target.CanonicalID: target})
	requireSourceOwnedRefusal(t, err)

	// An unchanged object is not written, so it must not block a merge.
	unchanged := []*graph.BranchMergeObjectSummary{{
		CanonicalID:  target.CanonicalID,
		TargetHeadID: &target.ID,
		Status:       "unchanged",
	}}
	require.NoError(t, svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, "enrich", "enrich", unchanged,
		map[uuid.UUID]*graph.BranchObjectHead{target.CanonicalID: target}))
}

// TestExclusiveSourceRefusesSimilarAbsorption covers the similarity path: an
// object absorbed into an existing target versions that target, and a similarity
// summary names its target through SimilarTargetID rather than CanonicalID. Left
// out of the lookup, the absorption would write an exclusive source's target
// without ever asking the policy (#1701).
func TestExclusiveSourceRefusesSimilarAbsorption(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "similar-owner")
	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")

	target := &graph.BranchObjectHead{
		ID:            uuid.New(),
		CanonicalID:   uuid.New(),
		Type:          "Person",
		DataClass:     graph.DataClassSource,
		OwnerSourceID: &sourceID,
	}
	targets := map[uuid.UUID]*graph.BranchObjectHead{target.CanonicalID: target}

	// The summary's canonical is the source object, which is not on the target:
	// only SimilarTargetID names the object being absorbed into.
	similar := []*graph.BranchMergeObjectSummary{{
		CanonicalID:     uuid.New(),
		Status:          "similar",
		Resolution:      "absorbed-enrich",
		SimilarTargetID: &target.CanonicalID,
	}}
	requireSourceOwnedRefusal(t,
		svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, "enrich", "enrich", similar, targets))

	// A similarity parked for review writes nothing, so it must not refuse the
	// merge.
	for _, action := range []string{"suggest", ""} {
		require.NoError(t,
			svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, "enrich", action, similar, targets),
			"similarity action %q writes nothing", action)
	}

	// A conflict the strategy refuses as a whole (block) or keeps on the target
	// (preserve_target) writes nothing either.
	conflict := []*graph.BranchMergeObjectSummary{{
		CanonicalID:  target.CanonicalID,
		TargetHeadID: &target.ID,
		Status:       "conflict",
		Resolution:   "skipped",
	}}
	require.NoError(t,
		svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, "block", "enrich", conflict, targets))
	require.NoError(t,
		svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, "preserve_target", "enrich", conflict, targets))

	// A resolved conflict does version the target and is refused.
	conflict[0].Resolution = "enriched"
	requireSourceOwnedRefusal(t,
		svc.RefuseMergeOverExclusiveSourceObjects(ctx, projectID, "enrich", "enrich", conflict, targets))
}

// TestAdoptedOwnershipIsGated pins the adopted data class: a source that took a
// synthesized object into its own write path owns it, so its exclusive policy
// applies exactly like a source-classified row.
func TestAdoptedOwnershipIsGated(t *testing.T) {
	ctx, db, repo, _, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "adopting-owner")
	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")

	head := &graph.GraphObject{DataClass: graph.DataClassAdopted, OwnerSourceID: &sourceID}
	requireSourceOwnedRefusal(t, repo.GuardSourceOwnedWrite(ctx, db, projectID, head, nil))

	owner := sourceID.String()
	require.NoError(t, repo.GuardSourceOwnedWriteForSource(ctx, db, projectID, head, &owner, nil))
}

// insertWritePrincipal stores one additional writer for a source, the way the
// sources API does under the exclusive policy (#1701).
func insertWritePrincipal(t *testing.T, ctx context.Context, db bun.IDB, projectID, sourceID uuid.UUID, kind string, principalID *uuid.UUID, role *string) {
	t.Helper()
	_, err := db.ExecContext(ctx, `
		INSERT INTO kb.source_write_principals
			(id, project_id, source_id, principal_kind, principal_id, principal_role, capability)
		VALUES (?, ?, ?, ?, ?, ?, 'write')
	`, uuid.New(), projectID, sourceID, kind, principalID, role)
	require.NoError(t, err)
}

// TestExclusiveSourceAllowsListedUserPrincipal is the point of the principal
// list (#1701): an exclusive mirror stays editable by the people the source
// invites, and revoking the entry revokes the write.
func TestExclusiveSourceAllowsListedUserPrincipal(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "principal-owner")
	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")
	obj := sourceOwnedObject(t, ctx, svc, projectID, sourceID, "ext-principal", "principal-key")

	alice, bob := uuid.New(), uuid.New()
	insertWritePrincipal(t, ctx, db, projectID, sourceID, graph.SourcePrincipalUser, &alice, nil)

	renamed := "renamed by the invited principal"
	patched, err := svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, &alice)
	require.NoError(t, err, "a listed user principal may write")
	require.Equal(t, renamed, *patched.Name)
	require.Equal(t, sourceID, *patched.OwnerSourceID, "the principal's edit keeps the owner stamp")

	_, err = svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, &bob)
	requireSourceOwnedRefusal(t, err)

	// Removing the principal removes the grant.
	_, err = db.ExecContext(ctx, `DELETE FROM kb.source_write_principals WHERE project_id = ? AND source_id = ?`, projectID, sourceID)
	require.NoError(t, err)
	_, err = svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, &alice)
	requireSourceOwnedRefusal(t, err)
}

// TestExclusiveSourceAllowsRolePrincipal pins that a role principal follows the
// project membership, not the principal list's own roster: the same user is
// refused before joining and admitted after.
func TestExclusiveSourceAllowsRolePrincipal(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "role-owner")
	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")
	obj := sourceOwnedObject(t, ctx, svc, projectID, sourceID, "ext-role", "role-key")

	alice := uuid.New()
	role := "project_user"
	insertWritePrincipal(t, ctx, db, projectID, sourceID, graph.SourcePrincipalRole, nil, &role)

	renamed := "renamed by a role holder"
	_, err := svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, &alice)
	requireSourceOwnedRefusal(t, err, "a non-member holds no role")

	joinProject(t, ctx, db, projectID, alice, role)

	patched, err := svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, &alice)
	require.NoError(t, err, "a member holding the listed role may write")
	require.Equal(t, renamed, *patched.Name)

	// A different role is not the listed one.
	bob := uuid.New()
	joinProject(t, ctx, db, projectID, bob, "project_viewer")
	_, err = svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, &bob)
	requireSourceOwnedRefusal(t, err)
}

// TestExclusiveSourceProjectPrincipalIsCollaborative pins the explicit
// "everyone in this project may write this source" case: any attributed user or
// agent writes, while an unidentified writer still does not.
func TestExclusiveSourceProjectPrincipalIsCollaborative(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "project-owner")
	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")
	obj := sourceOwnedObject(t, ctx, svc, projectID, sourceID, "ext-project", "project-key")

	insertWritePrincipal(t, ctx, db, projectID, sourceID, graph.SourcePrincipalProject, nil, nil)

	renamed := "renamed by anyone in the project"
	_, err := svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, nil)
	requireSourceOwnedRefusal(t, err, "an unattributed writer is not a project principal")

	alice := uuid.New()
	patched, err := svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, &alice)
	require.NoError(t, err, "any attributed writer the project admits may write")
	require.Equal(t, renamed, *patched.Name)
}

// TestExclusiveSourceAllowsListedAgent pins that an agent principal matches the
// agent actor stamped on an agent run, not a user with the same id.
func TestExclusiveSourceAllowsListedAgent(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "agent-owner")
	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")
	obj := sourceOwnedObject(t, ctx, svc, projectID, sourceID, "ext-agent", "agent-key")

	agentID := uuid.New()
	insertWritePrincipal(t, ctx, db, projectID, sourceID, graph.SourcePrincipalAgent, &agentID, nil)

	// The same id as a user is not the agent principal.
	_, err := svc.Patch(ctx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: strPtr("agent edit")}, &agentID)
	requireSourceOwnedRefusal(t, err)

	agentCtx := auth.WithActor(ctx, graph.ActorAgent, &agentID)
	renamed := "renamed by the listed agent"
	patched, err := svc.Patch(agentCtx, projectID, obj.ID, &graph.PatchGraphObjectRequest{Name: &renamed}, &agentID)
	require.NoError(t, err, "a listed agent principal may write")
	require.Equal(t, renamed, *patched.Name)
}

// TestExternalRefUpsertStampsSourceOwnership pins the ownership half of the
// feature (#1701): a github_app mirror is written through CreateOrUpdateByExternalRef,
// so that path has to stamp the owner — otherwise write_policy has no subject —
// and attribute the write to the source rather than the credential carrying it.
func TestExternalRefUpsertStampsSourceOwnership(t *testing.T) {
	ctx, db, _, svc, projectID := setupProvenanceTest(t)
	sourceID := createTestSource(t, ctx, db, projectID, "mirror-owner")
	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")

	name := "Mirrored issue"
	ref := graph.ExternalRefIdentity{SourceID: sourceID.String(), ExternalID: "gh-issue-1"}
	resp, created, err := svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       "Person",
		Name:       &name,
		Properties: map[string]any{"title": name},
	}, nil, ref)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, graph.DataClassSource, resp.DataClass)
	require.NotNil(t, resp.OwnerSourceID)
	require.Equal(t, sourceID, *resp.OwnerSourceID)
	require.NotNil(t, resp.ActorType)
	require.Equal(t, graph.ActorSource, *resp.ActorType, "the source, not the relaying credential, is the author")
	require.NotNil(t, resp.ActorID)
	require.Equal(t, sourceID, *resp.ActorID)

	// The owner re-syncs its own mirror through the same path under the
	// exclusive policy: the owner is always allowed.
	updated := "Mirrored issue v2"
	_, created, err = svc.CreateOrUpdateByExternalRef(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type:       "Person",
		Name:       &updated,
		Properties: map[string]any{"title": updated},
	}, nil, ref)
	require.NoError(t, err)
	require.False(t, created)

	// A person cannot edit the mirror.
	person := uuid.New()
	_, err = svc.Patch(ctx, projectID, resp.ID, &graph.PatchGraphObjectRequest{Name: &name}, &person)
	requireSourceOwnedRefusal(t, err)
}

// TestBlockMergeWithConflictReportsInsteadOfRefusing pins the same agreement at
// the MergeBranch level: a `block` merge that found a conflict applies nothing,
// so its answer must stay the conflict report even when the plan holds a summary
// that would trip the write-policy guard if the merge ran. The guard only runs
// for a merge that applies; the same branch with a strategy that applies is
// refused.
func TestBlockMergeWithConflictReportsInsteadOfRefusing(t *testing.T) {
	ctx, db, repo, svc, projectID := setupDeterministicMergeTest(t, "graph_block_merge_policy")
	sourceID := createTestSource(t, ctx, db, projectID, "block-merge-owner")
	setSourceWritePolicy(t, ctx, db, sourceID, "exclusive")

	barry := "Barry Farber"
	_, err := svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "Person", Key: strPtr("policy-target"), Name: &barry,
		Properties: map[string]any{"name": barry, "role": "host"},
	}, nil)
	require.NoError(t, err)
	robin := "Robin Hood"
	_, err = svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "Person", Key: strPtr("policy-conflict"), Name: &robin,
		Properties: map[string]any{"name": robin, "role": "outlaw"},
	}, nil)
	require.NoError(t, err)

	branch := &graph.Branch{ID: uuid.New(), ProjectID: projectID, Name: "block-src"}
	require.NoError(t, repo.CreateBranch(ctx, branch))
	// Additive change: a fast-forward into the exclusive source's object, which
	// is a write and therefore guarded when the merge actually applies.
	_, err = svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "Person", Key: strPtr("policy-target"), Name: &barry, BranchID: &branch.ID,
		Properties: map[string]any{"name": barry, "role": "host", "city": "New York"},
	}, nil)
	require.NoError(t, err)
	// A genuine value conflict on a different object, so a block merge stops.
	_, err = svc.Create(ctx, projectID, &graph.CreateGraphObjectRequest{
		Type: "Person", Key: strPtr("policy-conflict"), Name: &robin, BranchID: &branch.ID,
		Properties: map[string]any{"name": robin, "role": "noble"},
	}, nil)
	require.NoError(t, err)

	// The fast-forward target belongs to the exclusive source.
	_, err = db.ExecContext(ctx, `
		UPDATE kb.graph_objects SET data_class = 'source', owner_source_id = ?
		WHERE project_id = ? AND key = 'policy-target' AND branch_id IS NULL AND supersedes_id IS NULL`,
		sourceID, projectID)
	require.NoError(t, err)

	resp, err := svc.MergeBranch(ctx, projectID, nil, &graph.BranchMergeRequest{
		// Policy empty so the legacy conflict strategy is the effective action:
		// a named preset would ignore ConflictStrategy.
		SourceBranchID: branch.ID, Execute: true, ConflictStrategy: "block",
	})
	require.NoError(t, err, "a block merge that applies nothing must not be refused")
	require.False(t, resp.Applied, "a block merge with a conflict applies nothing")
	require.NotZero(t, resp.ConflictCount)
	require.Nil(t, branchMergedAt(t, ctx, db, branch.ID))

	_, err = svc.MergeBranch(ctx, projectID, nil, &graph.BranchMergeRequest{
		SourceBranchID: branch.ID, Execute: true, ConflictStrategy: "enrich",
	})
	var appErr *apperror.Error
	require.ErrorAs(t, err, &appErr, "a merge that applies must be refused")
	require.Equal(t, 409, appErr.HTTPStatus)
	require.Nil(t, branchMergedAt(t, ctx, db, branch.ID))
}
