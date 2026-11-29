package schemaregistry

// The request and response mirrors are the SDK's contract with the registry
// endpoints, so these tests pin the wire shape: a caller that cannot name a
// parent cannot create a child at all, and a caller that cannot decode
// parentType/projected cannot read back what it wrote.

import (
	"encoding/json"
	"testing"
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

func stringPtr(s string) *string { return &s }
