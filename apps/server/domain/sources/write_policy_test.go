package sources

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func stringPointer(v string) *string { return &v }

// TestNormalizeWritePolicy pins the accepted values and the two distinct
// "unspecified" shapes (#1701): nil means the request did not mention the
// policy (create defaults to shared), an explicit empty string is rejected by
// the update path so an update always names the policy it wants.
func TestNormalizeWritePolicy(t *testing.T) {
	tests := []struct {
		name    string
		in      *string
		want    string
		wantErr bool
	}{
		{name: "nil is unspecified", in: nil, want: ""},
		{name: "empty is unspecified", in: stringPointer(""), want: ""},
		{name: "shared", in: stringPointer(WritePolicyShared), want: WritePolicyShared},
		{name: "exclusive", in: stringPointer(WritePolicyExclusive), want: WritePolicyExclusive},
		{name: "surrounding whitespace is trimmed", in: stringPointer("  exclusive "), want: WritePolicyExclusive},
		{name: "unknown mode is rejected", in: stringPointer("private"), wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeWritePolicy(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func principalPtr(v string) *string { return &v }

// TestNormalizeWritePrincipals pins the API validation of a principal list
// (#1701). Every accepted kind survives a round trip; a malformed entry is
// refused rather than stored and quietly ignored at write time, because a
// silently dropped grant looks like a saved permission to the person who
// submitted it.
func TestNormalizeWritePrincipals(t *testing.T) {
	userID := "8a7f0f9e-31f0-4a4e-9a1c-5d2b0d1f3c11"
	agentID := "ee1b0d4c-0b6a-4f2f-9e59-2f3c0cbb7a55"

	t.Run("all kinds round-trip", func(t *testing.T) {
		got, err := NormalizeWritePrincipals([]WritePrincipal{
			{Kind: "project"},
			{Kind: "role", Role: "project_admin"},
			{Kind: "user", PrincipalID: principalPtr(userID)},
			{Kind: "agent", PrincipalID: principalPtr(agentID)},
		})
		require.NoError(t, err)
		require.Len(t, got, 4)
		require.Equal(t, WritePrincipal{Kind: "project"}, got[0])
		require.Equal(t, WritePrincipal{Kind: "role", Role: "project_admin"}, got[1])
		require.Equal(t, WritePrincipal{Kind: "user", PrincipalID: principalPtr(userID)}, got[2])
		require.Equal(t, WritePrincipal{Kind: "agent", PrincipalID: principalPtr(agentID)}, got[3])
	})

	t.Run("kind is case-insensitive and trimmed", func(t *testing.T) {
		got, err := NormalizeWritePrincipals([]WritePrincipal{{Kind: " USER ", PrincipalID: principalPtr("  " + userID + " ")}})
		require.NoError(t, err)
		require.Equal(t, WritePrincipal{Kind: "user", PrincipalID: principalPtr(userID)}, got[0])
	})

	t.Run("duplicates collapse", func(t *testing.T) {
		got, err := NormalizeWritePrincipals([]WritePrincipal{
			{Kind: "project"},
			{Kind: "project"},
			{Kind: "role", Role: "project_user"},
			{Kind: "role", Role: "project_user"},
			{Kind: "user", PrincipalID: principalPtr(userID)},
			{Kind: "user", PrincipalID: principalPtr(userID)},
		})
		require.NoError(t, err)
		require.Len(t, got, 3)
	})

	t.Run("a user and an agent with the same id are distinct", func(t *testing.T) {
		got, err := NormalizeWritePrincipals([]WritePrincipal{
			{Kind: "user", PrincipalID: principalPtr(userID)},
			{Kind: "agent", PrincipalID: principalPtr(userID)},
		})
		require.NoError(t, err)
		require.Len(t, got, 2)
	})

	t.Run("an empty list clears", func(t *testing.T) {
		got, err := NormalizeWritePrincipals(nil)
		require.NoError(t, err)
		require.Nil(t, got)
	})

	t.Run("unknown and malformed entries are refused", func(t *testing.T) {
		tests := []struct {
			name string
			in   []WritePrincipal
		}{
			{name: "unknown kind", in: []WritePrincipal{{Kind: "group"}}},
			{name: "empty kind", in: []WritePrincipal{{PrincipalID: principalPtr(userID)}}},
			{name: "user without an id", in: []WritePrincipal{{Kind: "user"}}},
			{name: "user with a non-uuid id", in: []WritePrincipal{{Kind: "user", PrincipalID: principalPtr("alice")}}},
			{name: "agent with a blank id", in: []WritePrincipal{{Kind: "agent", PrincipalID: principalPtr("   ")}}},
			{name: "role without a name", in: []WritePrincipal{{Kind: "role"}}},
			{name: "unknown role", in: []WritePrincipal{{Kind: "role", Role: "owner"}}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, err := NormalizeWritePrincipals(tc.in)
				require.Error(t, err)
			})
		}
	})

	t.Run("a list larger than the cap is refused", func(t *testing.T) {
		many := make([]WritePrincipal, 0, maxWritePrincipals+1)
		for i := 0; i <= maxWritePrincipals; i++ {
			many = append(many, WritePrincipal{Kind: "user", PrincipalID: principalPtr(uuid.New().String())})
		}
		_, err := NormalizeWritePrincipals(many)
		require.Error(t, err)
	})
}

// TestWritePrincipalsGraphRoundTrip pins that the persisted row shape and the API
// shape agree, so a saved list reads back exactly as it was posted.
func TestWritePrincipalsGraphRoundTrip(t *testing.T) {
	id := "8a7f0f9e-31f0-4a4e-9a1c-5d2b0d1f3c11"
	normalized, err := NormalizeWritePrincipals([]WritePrincipal{
		{Kind: "project"},
		{Kind: "role", Role: "project_viewer"},
		{Kind: "user", PrincipalID: principalPtr(id)},
	})
	require.NoError(t, err)

	rows, err := graphWritePrincipals(normalized)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	for _, row := range rows {
		require.Equal(t, "write", row.Capability, "the only capability shipped is write")
	}

	back := writePrincipalsFromGraph(rows)
	require.Equal(t, normalized, back)
	require.Nil(t, writePrincipalsFromGraph(nil))
}
