package mcp

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/catalog"
	"github.com/emergent-company/emergent.memory/domain/extraction/agents"
	"github.com/emergent-company/emergent.memory/domain/graph"
	"github.com/emergent-company/emergent.memory/internal/config"
	"github.com/emergent-company/emergent.memory/internal/testdb"
)

// specialiseTestSchemaProvider installs exactly the concrete type the
// specialise/reclassify tests target. The reserved root is deliberately absent
// from the map: root validation and retyping use the catalogue root definition,
// not an installed project type.
type specialiseTestSchemaProvider struct {
	schemas *graph.ExtractionSchemas
}

func (p specialiseTestSchemaProvider) GetProjectSchemas(context.Context, string) (*graph.ExtractionSchemas, error) {
	return p.schemas, nil
}

func (p specialiseTestSchemaProvider) InvalidateProjectCache(string) {}

func specialiseTestSchemas() *graph.ExtractionSchemas {
	return &graph.ExtractionSchemas{ObjectSchemas: map[string]agents.ObjectSchema{
		"Personage": {
			Name:     "Personage",
			Required: []string{"name"},
			Properties: map[string]agents.PropertyDef{
				"name": {Type: "string"},
				"role": {Type: "string"},
			},
		},
	}}
}

func newSpecialiseTestService(t *testing.T, db bun.IDB) *Service {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{}
	cfg.Graph.MaxListLimit = 100_000
	repo := graph.NewRepository(db, log, cfg)
	graphSvc := graph.NewService(
		repo, log,
		specialiseTestSchemaProvider{schemas: specialiseTestSchemas()},
		nil, nil, nil, nil, graph.NoopEventSink{}, nil, nil,
	)
	return &Service{graphService: graphSvc, db: db, log: log}
}

func createThingForMCPTest(t *testing.T, svc *Service, projectID uuid.UUID, key, name string, props map[string]any) *graph.GraphObjectResponse {
	t.Helper()
	if props == nil {
		props = map[string]any{"name": name}
	}
	obj, err := svc.graphService.Create(context.Background(), projectID, &graph.CreateGraphObjectRequest{
		Type:       catalog.RootTypeName,
		Key:        &key,
		Name:       &name,
		Properties: props,
	}, nil)
	require.NoError(t, err)
	return obj
}

func TestEntitySpecialiseAndReclassifyToolsDB(t *testing.T) {
	db := connectTestDB(t)
	_, projectID := seedProject(t, db)
	svc := newSpecialiseTestService(t, db)
	projectUUID := uuid.MustParse(projectID)
	ctx := ContextWithTrustedInternal(context.Background(), true)

	t.Run("entity-write action=specialise moves a Thing with free properties", func(t *testing.T) {
		obj := createThingForMCPTest(t, svc, projectUUID, "ada-specialise", "Ada", map[string]any{
			"name":     "Ada",
			"role":     "analyst",
			"employer": "Babbage & Co",
		})

		res, err := svc.ExecuteTool(ctx, projectID, "entity-write", map[string]any{
			"action":    "specialise",
			"entity_id": obj.ID.String(),
			"type":      "Personage",
		})
		env := decodeEnvelope(t, res, err)
		require.Equal(t, true, env["ok"])
		data, ok := env["data"].(map[string]any)
		require.True(t, ok, "envelope must carry a data payload")
		entity, ok := data["entity"].(map[string]any)
		require.True(t, ok, "specialise must return the entity")
		assert.Equal(t, "Personage", entity["type"])
		props, _ := entity["properties"].(map[string]any)
		assert.Equal(t, "analyst", props["role"])
		assert.Equal(t, "Babbage & Co", props["employer"], "free properties carry over")
		assert.NotContains(t, props, graph.UnclassifiedMarkerKey)
	})

	t.Run("legacy entity-reclassify moves a Thing from its marker", func(t *testing.T) {
		obj := createThingForMCPTest(t, svc, projectUUID, "ada-reclassify", "Ada", map[string]any{
			"name": "Ada",
			graph.UnclassifiedMarkerKey: map[string]any{
				graph.UnclassifiedProposedTypeKey:       "Personage",
				graph.UnclassifiedProposedPropertiesKey: map[string]any{"role": "analyst"},
			},
		})

		res, err := svc.ExecuteTool(ctx, projectID, "entity-reclassify", map[string]any{
			"entity_id": obj.ID.String(),
		})
		env := decodeEnvelope(t, res, err)
		require.Equal(t, true, env["ok"])
		data, ok := env["data"].(map[string]any)
		require.True(t, ok)
		entity, ok := data["entity"].(map[string]any)
		require.True(t, ok)
		assert.Equal(t, "Personage", entity["type"])
		props, _ := entity["properties"].(map[string]any)
		assert.Equal(t, "analyst", props["role"], "legacy proposed properties are merged")
		assert.NotContains(t, props, graph.UnclassifiedMarkerKey)
	})

	t.Run("type scope and write rules refuse out-of-scope retypes", func(t *testing.T) {
		obj := createThingForMCPTest(t, svc, projectUUID, "ada-scoped", "Ada", nil)
		base := context.Background()

		denySource := ContextWithTypeScope(base, NewTypeScope([]string{"Other"}, nil))
		_, err := svc.executeSpecialiseEntity(denySource, projectID, map[string]any{
			"entity_id": obj.ID.String(),
			"type":      "Personage",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "object type is not allowed")

		denyTarget := ContextWithTypeScope(base, NewTypeScope([]string{catalog.RootTypeName}, nil))
		_, err = svc.executeSpecialiseEntity(denyTarget, projectID, map[string]any{
			"entity_id": obj.ID.String(),
			"type":      "Personage",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "target type is not allowed")

		denyRule := ContextWithAgentWriteRules(base, NewAgentWriteRules(map[string]ObjectWriteRule{
			catalog.RootTypeName: {CanUpdate: true},
			"Personage":          {CanCreate: false},
		}))
		_, err = svc.executeSpecialiseEntity(denyRule, projectID, map[string]any{
			"entity_id": obj.ID.String(),
			"type":      "Personage",
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not allowed for this agent")
	})
}

func TestSchemaCompiledTypesExposesImplicitRootDB(t *testing.T) {
	ctx := ContextWithTrustedInternal(context.Background(), true)
	tdb := testdb.SetupTestDBOrFail(t, ctx, "mcp_schema_compiled_root")
	t.Cleanup(tdb.Close)
	_, projectID := seedProject(t, tdb.DB)
	svc := newSchemaToolsService(tdb)

	res, err := svc.ExecuteTool(ctx, projectID, "schema-compiled-types", map[string]any{})
	require.NoError(t, err)
	require.NotNil(t, res)

	root, ok := res.StructuredContent["root"].(map[string]any)
	require.True(t, ok, "schema-compiled-types must expose the implicit root descriptor, got %#v", res.StructuredContent["root"])
	assert.Equal(t, catalog.RootTypeName, root["name"])
	assert.Contains(t, root["required"], "name", "the root's core requires name")
	props, ok := root["properties"].(map[string]any)
	require.True(t, ok, "the root descriptor must carry its validated core properties")
	for _, key := range []string{"name", "description", "url", "same_as", "identifier"} {
		assert.Contains(t, props, key, "root core property %q missing", key)
	}

	rows, ok := res.StructuredContent["object_types"].([]any)
	require.True(t, ok)
	for _, row := range rows {
		entry, ok := row.(map[string]any)
		require.True(t, ok)
		assert.NotEqual(t, catalog.RootTypeName, entry["name"], "the implicit root must stay out of object_types")
	}
}
