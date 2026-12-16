package graph_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/testutil"
)

func TestGraphSpecialiseObject(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	var gotBody map[string]any
	mock.On("POST", "/api/graph/objects/obj_123/specialise", func(w http.ResponseWriter, r *http.Request) {
		testutil.AssertHeader(t, r, "X-API-Key", "test_key")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Fatalf("decode request body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		testutil.JSONResponse(t, w, map[string]any{
			"id":      "obj_456",
			"type":    "Person",
			"version": 2,
			"properties": map[string]any{
				"name": "Ada",
			},
		})
	})

	client, _ := sdk.New(sdk.Config{
		ServerURL: mock.URL,
		Auth:      sdk.AuthConfig{Mode: "apikey", APIKey: "test_key"},
	})

	obj, err := client.Graph.SpecialiseObject(context.Background(), "obj_123", "Person")
	if err != nil {
		t.Fatalf("SpecialiseObject() error = %v", err)
	}
	if gotBody["type"] != "Person" {
		t.Errorf("request type = %v, want Person", gotBody["type"])
	}
	if obj.Type != "Person" || obj.ID != "obj_456" {
		t.Errorf("returned object = %+v, want specialised Person", obj)
	}
}

func TestGraphReclassifyObject(t *testing.T) {
	mock := testutil.NewMockServer(t)
	defer mock.Close()

	mock.On("POST", "/api/graph/objects/obj_123/reclassify", func(w http.ResponseWriter, r *http.Request) {
		testutil.AssertHeader(t, r, "X-API-Key", "test_key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		testutil.JSONResponse(t, w, map[string]any{
			"id":   "obj_456",
			"type": "Person",
		})
	})

	client, _ := sdk.New(sdk.Config{
		ServerURL: mock.URL,
		Auth:      sdk.AuthConfig{Mode: "apikey", APIKey: "test_key"},
	})

	obj, err := client.Graph.ReclassifyObject(context.Background(), "obj_123")
	if err != nil {
		t.Fatalf("ReclassifyObject() error = %v", err)
	}
	if obj.Type != "Person" || obj.ID != "obj_456" {
		t.Errorf("returned object = %+v, want reclassified Person", obj)
	}
}
