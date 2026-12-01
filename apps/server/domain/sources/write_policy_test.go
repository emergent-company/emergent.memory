package sources

import (
	"testing"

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
