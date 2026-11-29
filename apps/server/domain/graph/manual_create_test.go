package graph

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A hand-created object must carry a name; the internal key is assigned by the
// server, so a caller-supplied key is rejected instead of stored (#1343).
func TestValidateManualCreateFields(t *testing.T) {
	cases := []struct {
		name    string
		title   *string
		key     *string
		wantErr string
	}{
		{"name only", strPtr("Alice Chen"), nil, ""},
		{"name and empty key", strPtr("Alice Chen"), strPtr(""), ""},
		{"missing name", nil, nil, "name is required"},
		{"blank name", strPtr("   "), nil, "name is required"},
		{"caller key rejected", strPtr("Alice Chen"), strPtr("person-alice"), "key is assigned by the server"},
		{"caller key rejected before a missing name", nil, strPtr("person-alice"), "key is assigned by the server"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateManualCreateFields(tc.title, tc.key)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestValidateManualCreateRequest(t *testing.T) {
	err := ValidateManualCreateRequest(&CreateGraphObjectRequest{Type: "person", Name: strPtr("Alice")})
	assert.NoError(t, err)

	err = ValidateManualCreateRequest(&CreateGraphObjectRequest{Type: "person", Name: strPtr("Alice"), Key: strPtr("a")})
	require.Error(t, err)

	err = ValidateManualCreateRequest(&CreateGraphObjectRequest{Type: "person"})
	require.Error(t, err)
}
