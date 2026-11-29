package schemaregistry_test

// The SDK mirror of the retired-row discovery read (issue #1328). The endpoint
// exists to hand back the archived spelling nothing else produces, so these
// tests pin the path, the optional search query and the wire keys a caller
// decodes.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/auth"
	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/schemaregistry"
)

func TestListRetiredTypesRequestsTheDiscoveryRead(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if want := "/api/schema-registry/projects/proj-1/retired-types"; r.URL.Path != want {
			t.Errorf("path = %s, want %s", r.URL.Path, want)
		}
		if got := r.URL.Query().Get("search"); got != "Gadget" {
			t.Errorf("search = %q, want Gadget", got)
		}
		if got := r.Header.Get("X-API-Key"); got != "test_key" {
			t.Errorf("X-API-Key = %q, want test_key", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"id":               "33333333-3333-4333-8333-333333333333",
			"archivedTypeName": "Gadget~superseded-33333333",
			"supersededAt":     "2026-03-01T12:00:00Z",
		}})
	}))
	defer srv.Close()

	client := schemaregistry.NewClient(http.DefaultClient, srv.URL, auth.NewAPIKeyProvider("test_key"), "org-1", "proj-1")

	entries, err := client.ListRetiredTypes(context.Background(), "proj-1", "Gadget")
	if err != nil {
		t.Fatalf("ListRetiredTypes: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("len(entries) = %d, want 1", len(entries))
	}
	if entries[0].ArchivedTypeName != "Gadget~superseded-33333333" {
		t.Errorf("ArchivedTypeName = %q, want the archived spelling", entries[0].ArchivedTypeName)
	}
	if entries[0].SupersededAt.IsZero() {
		t.Error("SupersededAt is zero; the discovery read must report when the row was retired")
	}
}

func TestListRetiredTypesOmitsAnEmptySearch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, present := r.URL.Query()["search"]; present {
			t.Errorf("an empty search must not be sent: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	client := schemaregistry.NewClient(http.DefaultClient, srv.URL, auth.NewAPIKeyProvider("test_key"), "org-1", "proj-1")

	entries, err := client.ListRetiredTypes(context.Background(), "proj-1", "")
	if err != nil {
		t.Fatalf("ListRetiredTypes: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("len(entries) = %d, want 0", len(entries))
	}
}
