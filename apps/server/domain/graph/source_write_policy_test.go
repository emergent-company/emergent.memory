package graph

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func swpStr(s string) *string { return &s }

func swpUUID(id uuid.UUID) *uuid.UUID { return &id }

// swpPrincipal builds a stored principal row of the given kind.
func swpPrincipal(kind string, id *uuid.UUID, role *string) SourceWritePrincipal {
	return SourceWritePrincipal{
		Kind:        kind,
		PrincipalID: id,
		Role:        role,
		Capability:  SourceCapabilityWrite,
	}
}

// TestSourceWritePermittedMatrix is the whole decision of the exclusive write
// policy, without a database (#1701): the owner always writes; a listed
// principal writes; everyone else is refused — including the system, which must
// not get a blanket exemption or extraction and agents could overwrite a mirror
// the source declared read-only.
func TestSourceWritePermittedMatrix(t *testing.T) {
	owner := uuid.New()
	alice := uuid.New()
	bob := uuid.New()
	agent := uuid.New()
	stranger := uuid.New()

	tests := []struct {
		name       string
		principals []SourceWritePrincipal
		actor      sourceWriteActor
		want       bool
	}{
		{
			name:  "the owning source writes its own objects",
			actor: sourceWriteActor{Type: ActorSource, ID: swpUUID(owner)},
			want:  true,
		},
		{
			name:  "a different source is a third party",
			actor: sourceWriteActor{Type: ActorSource, ID: swpUUID(stranger)},
		},
		{
			name:  "the system is not a blanket writer",
			actor: sourceWriteActor{Type: ActorSystem},
		},
		{
			name:  "an anonymous user is not a blanket writer",
			actor: sourceWriteActor{Type: ActorUser},
		},
		{
			name:       "a listed user writes",
			principals: []SourceWritePrincipal{swpPrincipal(SourcePrincipalUser, swpUUID(alice), nil)},
			actor:      sourceWriteActor{Type: ActorUser, ID: swpUUID(alice)},
			want:       true,
		},
		{
			name:       "an unlisted user does not",
			principals: []SourceWritePrincipal{swpPrincipal(SourcePrincipalUser, swpUUID(alice), nil)},
			actor:      sourceWriteActor{Type: ActorUser, ID: swpUUID(bob)},
		},
		{
			name:       "a user principal does not admit an agent with the same id",
			principals: []SourceWritePrincipal{swpPrincipal(SourcePrincipalUser, swpUUID(alice), nil)},
			actor:      sourceWriteActor{Type: ActorAgent, ID: swpUUID(alice)},
		},
		{
			name:       "a listed agent writes",
			principals: []SourceWritePrincipal{swpPrincipal(SourcePrincipalAgent, swpUUID(agent), nil)},
			actor:      sourceWriteActor{Type: ActorAgent, ID: swpUUID(agent)},
			want:       true,
		},
		{
			name:       "a role principal admits a holder of that role",
			principals: []SourceWritePrincipal{swpPrincipal(SourcePrincipalRole, nil, swpStr("project_user"))},
			actor:      sourceWriteActor{Type: ActorUser, ID: swpUUID(alice), Role: "project_user"},
			want:       true,
		},
		{
			name:       "a role principal does not admit another role",
			principals: []SourceWritePrincipal{swpPrincipal(SourcePrincipalRole, nil, swpStr("project_admin"))},
			actor:      sourceWriteActor{Type: ActorUser, ID: swpUUID(alice), Role: "project_user"},
		},
		{
			name:       "a role principal does not admit a non-member",
			principals: []SourceWritePrincipal{swpPrincipal(SourcePrincipalRole, nil, swpStr("project_viewer"))},
			actor:      sourceWriteActor{Type: ActorUser, ID: swpUUID(alice)},
		},
		{
			name:       "the project principal admits a member",
			principals: []SourceWritePrincipal{swpPrincipal(SourcePrincipalProject, nil, nil)},
			actor:      sourceWriteActor{Type: ActorUser, ID: swpUUID(alice)},
			want:       true,
		},
		{
			name:       "the project principal admits an agent",
			principals: []SourceWritePrincipal{swpPrincipal(SourcePrincipalProject, nil, nil)},
			actor:      sourceWriteActor{Type: ActorAgent, ID: swpUUID(agent)},
			want:       true,
		},
		{
			name:       "the project principal does not admit an unidentified actor",
			principals: []SourceWritePrincipal{swpPrincipal(SourcePrincipalProject, nil, nil)},
			actor:      sourceWriteActor{Type: ActorUser},
		},
		{
			name: "a principal of another capability grants nothing",
			principals: []SourceWritePrincipal{{
				Kind:        SourcePrincipalUser,
				PrincipalID: swpUUID(alice),
				Capability:  "read",
			}},
			actor: sourceWriteActor{Type: ActorUser, ID: swpUUID(alice)},
		},
		{
			name:       "no principals leaves the owner alone",
			principals: nil,
			actor:      sourceWriteActor{Type: ActorUser, ID: swpUUID(alice)},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, sourceWritePermitted(owner, tc.principals, tc.actor))
		})
	}
}

// TestSourceWritePermittedIgnoresAnotherSourcesPrincipals pins that a principal
// list is scoped to the source that owns the object: the list is read per owner,
// so an entry naming the same user for a different source cannot leak in.
func TestSourceWritePermittedIgnoresAnotherSourcesPrincipals(t *testing.T) {
	owner := uuid.New()
	alice := uuid.New()

	// The owner's list is empty; alice is a principal of some other source.
	require.False(t, sourceWritePermitted(owner, nil, sourceWriteActor{Type: ActorUser, ID: swpUUID(alice)}))
}

// TestSourceOwnedWriteRefusalNamesTheOwner pins the 409 shape #1701 asks for: the
// refusal carries the owning source id so a client can name it and offer to
// change the policy.
func TestSourceOwnedWriteRefusalNamesTheOwner(t *testing.T) {
	owner := uuid.New()
	err := sourceOwnedWriteRefusal(owner)
	require.Equal(t, 409, err.HTTPStatus)
	require.Equal(t, "source_owned", err.Code)
	require.Equal(t, owner.String(), err.Details["source_id"])
	require.Contains(t, err.Message, owner.String())
}

// TestSourceWorkLocalPatchIsNotContent pins the work-state carve-out (#1701): a
// patch that only moves status or assignee writes platform-owned fields, so it
// is always allowed on a read-only mirror, while anything that changes content
// is not.
func TestSourceWorkLocalPatchIsNotContent(t *testing.T) {
	tests := []struct {
		name string
		req  *PatchGraphObjectRequest
		want bool
	}{
		{name: "nil request", req: nil},
		{name: "empty patch", req: &PatchGraphObjectRequest{}, want: true},
		{name: "status field", req: &PatchGraphObjectRequest{Status: swpStr("done")}, want: true},
		{name: "assignee field", req: &PatchGraphObjectRequest{Assignee: swpStr("alice")}, want: true},
		{name: "status and assignee", req: &PatchGraphObjectRequest{Status: swpStr("done"), Assignee: swpStr("alice")}, want: true},
		{name: "status property", req: &PatchGraphObjectRequest{Properties: map[string]any{"status": "done"}}, want: true},
		{name: "assignee property", req: &PatchGraphObjectRequest{Properties: map[string]any{"assignee": "alice"}}, want: true},
		{name: "a name is content", req: &PatchGraphObjectRequest{Name: swpStr("renamed")}},
		{name: "a key is content", req: &PatchGraphObjectRequest{Key: swpStr("k")}},
		{name: "labels are content", req: &PatchGraphObjectRequest{Labels: []string{"x"}}},
		{name: "a label replacement is content", req: &PatchGraphObjectRequest{ReplaceLabels: true}},
		{name: "a body property is content", req: &PatchGraphObjectRequest{Properties: map[string]any{"body": "edited"}}},
		{
			name: "status mixed with content is content",
			req:  &PatchGraphObjectRequest{Status: swpStr("done"), Name: swpStr("renamed")},
		},
		{
			name: "a property bag mixing status and content is content",
			req:  &PatchGraphObjectRequest{Properties: map[string]any{"status": "done", "title": "edited"}},
		},
		{name: "a branch move is content", req: &PatchGraphObjectRequest{BranchID: swpUUID(uuid.New())}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, sourceWorkLocalPatch(tc.req))
		})
	}
}
