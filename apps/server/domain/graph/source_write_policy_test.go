package graph

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// sourceWritePolicyObject builds a HEAD row with the given ownership stamp.
func sourceWritePolicyObject(class string, owner *uuid.UUID) *GraphObject {
	return &GraphObject{DataClass: class, OwnerSourceID: owner}
}

// TestSourceOwnedWriteRefusalMatrix pins the decision the non-changeset write
// paths share (#1701): only a source-owned HEAD under the exclusive policy is
// refused, and the refusal names the owning source.
func TestSourceOwnedWriteRefusalMatrix(t *testing.T) {
	owner := uuid.New()

	tests := []struct {
		name      string
		head      *GraphObject
		policy    string
		wantCode  string
		wantOwner uuid.UUID
	}{
		{
			name:   "synthesized row is never refused",
			head:   sourceWritePolicyObject(DataClassSynthesized, nil),
			policy: SourceWritePolicyExclusive,
		},
		{
			name:   "adopted row is never refused",
			head:   sourceWritePolicyObject(DataClassAdopted, nil),
			policy: SourceWritePolicyExclusive,
		},
		{
			name:   "source row without an owner is never refused",
			head:   sourceWritePolicyObject(DataClassSource, nil),
			policy: SourceWritePolicyExclusive,
		},
		{
			name:   "shared policy keeps the pre-#1701 behaviour",
			head:   sourceWritePolicyObject(DataClassSource, &owner),
			policy: SourceWritePolicyShared,
		},
		{
			name:   "an empty policy reads as shared",
			head:   sourceWritePolicyObject(DataClassSource, &owner),
			policy: "",
		},
		{
			name:      "exclusive policy refuses a source-owned row",
			head:      sourceWritePolicyObject(DataClassSource, &owner),
			policy:    SourceWritePolicyExclusive,
			wantCode:  "source_owned",
			wantOwner: owner,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := sourceOwnedWriteRefusal(tc.head, tc.policy)
			if tc.wantCode == "" {
				require.Nil(t, err)
				return
			}
			require.NotNil(t, err)
			require.Equal(t, 409, err.HTTPStatus)
			require.Equal(t, tc.wantCode, err.Code)
			require.Equal(t, tc.wantOwner.String(), err.Details["source_id"])
			require.Contains(t, err.Message, tc.wantOwner.String())
		})
	}
}

// TestSourceOwnedWriteRefusalNilHead documents the zero case the callers rely on:
// a lookup that found no existing row has nothing to refuse.
func TestSourceOwnedWriteRefusalNilHead(t *testing.T) {
	require.Nil(t, sourceOwnedWriteRefusal(nil, SourceWritePolicyExclusive))
}
