package agents

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBuildTriggerMetadataListsRegistries pins the endpoint's contract: every
// registered check appears with a JSON-serialisable params schema, and every
// registered work source appears by name. The lists come from the registries,
// so a new registration — with no change to the endpoint — is reflected here.
func TestBuildTriggerMetadataListsRegistries(t *testing.T) {
	const source = "test_metadata_work_source"
	if _, ok := LookupWorkSource(source); !ok {
		RegisterWorkSource(source, func(_ context.Context, _ string) (int, error) { return 0, nil })
	}

	meta, err := BuildTriggerMetadata()
	require.NoError(t, err)

	got := make(map[string]json.RawMessage, len(meta.Checks))
	for _, c := range meta.Checks {
		assert.NotEmpty(t, c.Type)
		assert.True(t, json.Valid(c.ParamsSchema), "check %q: paramsSchema is not valid JSON: %s", c.Type, c.ParamsSchema)
		assert.Contains(t, string(c.ParamsSchema), "object", "check %q: paramsSchema should describe an object", c.Type)
		got[c.Type] = c.ParamsSchema
	}
	for _, want := range RegisteredTriggerCheckNames() {
		assert.Contains(t, got, want)
	}
	assert.NotContains(t, got, "")
	assert.Contains(t, meta.WorkSources, source)
	assert.Equal(t, RegisteredWorkSourceNames(), meta.WorkSources)
}
