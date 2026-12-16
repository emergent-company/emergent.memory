package schemas_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/testutil"
)

func TestGetCompiledTypesDecodesImplicitRoot(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.On("GET", "/api/schemas/projects/proj_test/compiled-types", func(w http.ResponseWriter, r *http.Request) {
		testutil.AssertHeader(t, r, "X-API-Key", "test_key")
		testutil.JSONResponse(t, w, map[string]any{
			"root": map[string]any{
				"name":        "Thing",
				"description": "general object",
				"required":    []string{"name"},
				"properties": map[string]any{
					"name": map[string]any{"type": "string"},
				},
			},
			"objectTypes": []map[string]any{
				{"name": "Person"},
			},
			"relationshipTypes": []any{},
		})
	})

	client, err := sdk.New(sdk.Config{
		ServerURL: mock.URL,
		Auth:      sdk.AuthConfig{Mode: "apikey", APIKey: "test_key"},
	})
	if err != nil {
		t.Fatalf("sdk.New: %v", err)
	}
	client.Schemas.SetContext("", "proj_test")

	got, err := client.Schemas.GetCompiledTypes(context.Background())
	if err != nil {
		t.Fatalf("GetCompiledTypes() error = %v", err)
	}
	if got.Root == nil {
		t.Fatal("compiled types must decode the implicit root descriptor")
	}
	if got.Root.Name != "Thing" {
		t.Errorf("root name = %q, want Thing", got.Root.Name)
	}
	if len(got.Root.Required) != 1 || got.Root.Required[0] != "name" {
		t.Errorf("root required = %v, want [name]", got.Root.Required)
	}
	if len(got.ObjectTypes) != 1 || got.ObjectTypes[0].Name != "Person" {
		t.Errorf("object types = %+v, want only Person", got.ObjectTypes)
	}
}
