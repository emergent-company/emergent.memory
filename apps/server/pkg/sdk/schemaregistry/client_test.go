package schemaregistry

// The request and response mirrors are the SDK's contract with the registry
// endpoints, so these tests pin the wire shape: a caller that cannot name a
// parent cannot create a child at all, and a caller that cannot decode
// parentType/projected cannot read back what it wrote.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/emergent-company/emergent.memory/apps/server/pkg/sdk/auth"
)

func TestCreateTypeRequestMarshalsParent(t *testing.T) {
	parent := "Article"
	body, err := json.Marshal(CreateTypeRequest{
		TypeName:   "Movie",
		JSONSchema: json.RawMessage(`{"type":"object"}`),
		Parent:     &parent,
	})
	if err != nil {
		t.Fatalf("marshal CreateTypeRequest: %v", err)
	}

	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal marshalled request: %v", err)
	}
	if got := string(decoded["parent"]); got != `"Article"` {
		t.Errorf("parent = %s, want %q", got, `"Article"`)
	}

	// Omitted must stay absent rather than becoming "parent": null: the server
	// distinguishes an omitted parent (create defaults to the root, update
	// preserves the stored edge) from an empty one.
	body, err = json.Marshal(CreateTypeRequest{TypeName: "Movie"})
	if err != nil {
		t.Fatalf("marshal CreateTypeRequest without parent: %v", err)
	}
	decoded = nil
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal marshalled request: %v", err)
	}
	if _, ok := decoded["parent"]; ok {
		t.Errorf("omitted parent was marshalled as %s; want the key absent", decoded["parent"])
	}
}

func TestUpdateTypeRequestMarshalsParent(t *testing.T) {
	parent := "CreativeWork"
	body, err := json.Marshal(UpdateTypeRequest{Parent: &parent})
	if err != nil {
		t.Fatalf("marshal UpdateTypeRequest: %v", err)
	}

	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal marshalled request: %v", err)
	}
	if got := string(decoded["parent"]); got != `"CreativeWork"` {
		t.Errorf("parent = %s, want %q", got, `"CreativeWork"`)
	}

	body, err = json.Marshal(UpdateTypeRequest{Description: stringPtr("only a description")})
	if err != nil {
		t.Fatalf("marshal UpdateTypeRequest without parent: %v", err)
	}
	decoded = nil
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("unmarshal marshalled request: %v", err)
	}
	if _, ok := decoded["parent"]; ok {
		t.Errorf("omitted parent was marshalled as %s; want the key absent", decoded["parent"])
	}
}

func TestSchemaRegistryEntryDecodesHierarchy(t *testing.T) {
	var entry SchemaRegistryEntry
	err := json.Unmarshal([]byte(`{
		"id": "11111111-1111-4111-8111-111111111111",
		"type": "Movie",
		"source": "custom",
		"parentType": "CreativeWork",
		"projected": false,
		"projectedAncestors": ["CreativeWork", "Article"]
	}`), &entry)
	if err != nil {
		t.Fatalf("unmarshal SchemaRegistryEntry: %v", err)
	}

	if entry.ParentType == nil || *entry.ParentType != "CreativeWork" {
		t.Errorf("ParentType = %v, want CreativeWork", entry.ParentType)
	}
	if entry.Projected {
		t.Error("Projected = true, want false")
	}
	if len(entry.ProjectedAncestors) != 2 || entry.ProjectedAncestors[0] != "CreativeWork" || entry.ProjectedAncestors[1] != "Article" {
		t.Errorf("ProjectedAncestors = %v, want [CreativeWork Article]", entry.ProjectedAncestors)
	}
}

// TestRetireTypePostsToTheRetirePath pins the wire shape of the retirement: a
// POST on the `/retire` sub-resource rather than a delete variant (retirement is
// a state change — the row survives under another spelling), no request body,
// and a response the caller can read the server-chosen archived spelling from.
func TestRetireTypePostsToTheRetirePath(t *testing.T) {
	const retiredID = "11111111-1111-4111-8111-111111111111"

	var gotMethod, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		var body [1]byte
		if n, _ := r.Body.Read(body[:]); n > 0 {
			gotBody = string(body[:n])
		}
		if got := r.Header.Get("X-API-Key"); got != "test_key" {
			t.Errorf("X-API-Key = %q, want test_key", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id": "` + retiredID + `",
			"projectId": "proj-123",
			"typeName": "Gadget~superseded-1a2b3c4d",
			"schemaVersion": 2,
			"enabled": false,
			"supersededAt": "2026-11-29T10:00:00Z",
			"supersededBy": "` + retiredID + `"
		}`))
	}))
	defer srv.Close()

	client := NewClient(http.DefaultClient, srv.URL, auth.NewAPIKeyProvider("test_key"), "org-123", "proj-123")
	retired, err := client.RetireType(context.Background(), "proj-123", "Gadget")
	if err != nil {
		t.Fatalf("RetireType: %v", err)
	}

	if gotMethod != http.MethodPost {
		t.Errorf("method = %s, want POST: retiring keeps the row, so it is not a DELETE", gotMethod)
	}
	if want := "/api/schema-registry/projects/proj-123/types/Gadget/retire"; gotPath != want {
		t.Errorf("path = %s, want %s", gotPath, want)
	}
	if gotBody != "" {
		t.Errorf("body = %q, want an empty body: the name is in the path and the archived spelling is the server's choice", gotBody)
	}
	if retired.TypeName != "Gadget~superseded-1a2b3c4d" {
		t.Errorf("TypeName = %q, want the archived spelling the server chose", retired.TypeName)
	}
	if retired.Enabled {
		t.Error("Enabled = true, want false on a retired row")
	}
	if retired.SupersededBy != retiredID {
		t.Errorf("SupersededBy = %q, want the row's own id (%s) for a retirement with no replacement", retired.SupersededBy, retiredID)
	}
	if retired.SupersededAt.IsZero() {
		t.Error("SupersededAt is zero, want the retirement timestamp")
	}
	if retired.SupersededAt.UTC() != time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC) {
		t.Errorf("SupersededAt = %s, want 2026-11-29T10:00:00Z", retired.SupersededAt)
	}
}

func stringPtr(s string) *string { return &s }
