package graph

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/emergent-company/emergent.memory/domain/catalog"
)

func TestIsRootType(t *testing.T) {
	for _, name := range []string{"Thing", " thing ", "THING", "Thing\t"} {
		assert.Truef(t, IsRootType(name), "%q should resolve to the reserved root", name)
	}
	for _, name := range []string{"", "Things", "Person", "Thingy"} {
		assert.Falsef(t, IsRootType(name), "%q is not the reserved root", name)
	}
}

func TestRootObjectSchemaCarriesCatalogueCore(t *testing.T) {
	schema, err := RootObjectSchema()
	require.NoError(t, err)
	assert.Equal(t, catalog.RootTypeName, schema.Name)
	assert.Contains(t, schema.Required, "name")
	for _, prop := range []string{"name", "description", "url", "same_as", "identifier"} {
		assert.Containsf(t, schema.Properties, prop, "root core property %q", prop)
	}
}

func TestRootTypeValidationIsSchemalessGeneralObject(t *testing.T) {
	ctx := context.Background()
	projectID := uuid.New()
	// The root validates without any project schemas (including a nil provider).
	svc := newTestService(nil)

	t.Run("strict accepts core and arbitrary free properties", func(t *testing.T) {
		got, err := svc.validateObjectProperties(ctx, projectID, "Thing", map[string]any{
			"name":         "Ada",
			"description":  "A person",
			"url":          "https://example.com/ada",
			"same_as":      []any{"https://example.com/a", "https://example.com/b"},
			"identifier":   "Q42",
			"custom_field": map[string]any{"anything": true},
		}, false)
		require.NoError(t, err)
		assert.Equal(t, "Ada", got["name"])
		assert.Equal(t, "https://example.com/ada", got["url"])
		assert.Equal(t, map[string]any{"anything": true}, got["custom_field"],
			"free properties are stored as-is on a Thing")
	})

	t.Run("strict refuses missing required name and malformed core", func(t *testing.T) {
		_, err := svc.validateObjectProperties(ctx, projectID, "Thing", map[string]any{
			"description": "no name",
		}, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing required field: name")

		_, err = svc.validateObjectProperties(ctx, projectID, "Thing", map[string]any{
			"name": "Ada",
			"url":  "not a url",
		}, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "url")
	})

	t.Run("ValidateObject validates explicit Thing without project schemas", func(t *testing.T) {
		resp, err := svc.ValidateObject(ctx, projectID, &ValidateObjectRequest{
			Type:       "thing",
			Properties: map[string]any{"name": "Ada", "free": 1},
		})
		require.NoError(t, err)
		assert.True(t, resp.Valid)
		assert.Equal(t, 1, resp.CoercedProperties["free"])

		resp, err = svc.ValidateObject(ctx, projectID, &ValidateObjectRequest{
			Type:       catalog.RootTypeName,
			Properties: map[string]any{"url": "https://example.com/ada"},
		})
		require.NoError(t, err)
		assert.False(t, resp.Valid)
	})

	t.Run("lenient fallback preserves malformed core and records violations", func(t *testing.T) {
		got, err := svc.validateObjectProperties(ctx, projectID, "Thing", map[string]any{
			"name":         "Ada",
			"url":          "not a url",
			"same_as":      []any{"https://example.com/a", "also bad"},
			"custom_field": "kept",
		}, true)
		require.NoError(t, err)
		assert.Equal(t, "not a url", got["url"], "malformed core value is preserved verbatim")
		assert.Equal(t, []any{"https://example.com/a", "also bad"}, got["same_as"],
			"a partially malformed array is preserved verbatim")
		assert.Equal(t, "kept", got["custom_field"])
		violations, ok := got[SchemaViolationsProperty].([]string)
		require.True(t, ok, "violations recorded under _schema_violations")
		assert.Len(t, violations, 2)
	})
}
