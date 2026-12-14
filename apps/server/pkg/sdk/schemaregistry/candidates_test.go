package schemaregistry_test

// The SDK mirrors of the convergence discovery reads: the path, the query
// encoding and the wire keys a caller decodes.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/auth"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaregistry"
)

func TestCatalogueTypesRequestsTheDiscoveryRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if want := "/api/schema-registry/projects/proj-1/catalog/types"; r.URL.Path != want {
			t.Errorf("path = %s, want %s", r.URL.Path, want)
		}
		if got := r.URL.Query().Get("query"); got != "organ" {
			t.Errorf("query = %q, want organ", got)
		}
		if got := r.URL.Query().Get("category"); got != "business" {
			t.Errorf("category = %q, want business", got)
		}
		if got := r.URL.Query().Get("installed"); got != "true" {
			t.Errorf("installed = %q, want true", got)
		}
		if got := r.URL.Query().Get("limit"); got != "5" {
			t.Errorf("limit = %q, want 5", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"version": "1.16.0",
			"total":   1,
			"types": []map[string]any{{
				"name":       "Organization",
				"label":      "Organization",
				"category":   "business",
				"origin":     "catalog",
				"installed":  true,
				"properties": []string{"name", "url"},
			}},
		})
	}))
	defer srv.Close()

	client := schemaregistry.NewClient(http.DefaultClient, srv.URL, auth.NewAPIKeyProvider("test_key"), "org-1", "proj-1")

	result, err := client.CatalogueTypes(context.Background(), "proj-1", schemaregistry.CatalogueTypesQuery{
		Query: "organ", Category: "business", InstalledOnly: true, Limit: 5,
	})
	if err != nil {
		t.Fatalf("CatalogueTypes: %v", err)
	}
	if result.Version != "1.16.0" || result.Total != 1 || len(result.Types) != 1 {
		t.Fatalf("result = %+v, want one installed catalogue type", result)
	}
	if got := result.Types[0]; got.Name != "Organization" || !got.Installed || got.Origin != "catalog" {
		t.Errorf("type = %+v, want the installed catalogue Organization", got)
	}
}

func TestMergeCandidatesRequestsTheRankedShortlist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want := "/api/schema-registry/projects/proj-1/types/Company/merge/candidates"; r.URL.Path != want {
			t.Errorf("path = %s, want %s", r.URL.Path, want)
		}
		if got := r.URL.Query().Get("limit"); got != "3" {
			t.Errorf("limit = %q, want 3", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"source":            "Company",
			"source_origin":     "project",
			"source_properties": []string{"name", "tax_id"},
			"candidates": []map[string]any{{
				"name":                       "Organization",
				"origin":                     "catalog",
				"installed":                  true,
				"shared_properties":          []string{"name"},
				"unmapped_source_properties": []string{"tax_id"},
				"property_overlap":           0.5,
			}},
		})
	}))
	defer srv.Close()

	client := schemaregistry.NewClient(http.DefaultClient, srv.URL, auth.NewAPIKeyProvider("test_key"), "org-1", "proj-1")

	result, err := client.MergeCandidates(context.Background(), "proj-1", "Company", 3)
	if err != nil {
		t.Fatalf("MergeCandidates: %v", err)
	}
	if result.Source != "Company" || len(result.Candidates) != 1 {
		t.Fatalf("result = %+v, want one candidate for Company", result)
	}
	candidate := result.Candidates[0]
	if candidate.Name != "Organization" || candidate.PropertyOverlap != 0.5 {
		t.Errorf("candidate = %+v, want the Organization at overlap 0.5", candidate)
	}
	if len(candidate.UnmappedSourceProperties) != 1 || candidate.UnmappedSourceProperties[0] != "tax_id" {
		t.Errorf("unmapped = %v, want tax_id", candidate.UnmappedSourceProperties)
	}
}
