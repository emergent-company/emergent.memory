package mcp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// manualName and manualKey are test helpers for the human-create contract on
// entity-create: every spec needs a title, and the flat single-entity form
// rejects a caller-supplied key while the batch array keeps its keyed upsert
// contract (#1343).
func manualName(s string) *string { return &s }
func manualKey(s string) *string  { return &s }

func TestManualEntitySpecError(t *testing.T) {
	cases := []struct {
		name    string
		title   *string
		key     *string
		flat    bool
		wantErr string
	}{
		{"batch with key is allowed", manualName("Alice"), manualKey("person-alice"), false, ""},
		{"batch still requires a name", nil, manualKey("person-alice"), false, "name is required"},
		{"flat form rejects a key", manualName("Alice"), manualKey("person-alice"), true, "key is assigned by the server"},
		{"flat form requires a name", nil, nil, true, "name is required"},
		{"flat form with a name passes", manualName("Alice"), nil, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := manualEntitySpecError(tc.title, tc.key, tc.flat)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}
