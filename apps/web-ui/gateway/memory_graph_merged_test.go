package main

// Read-side half of #2037 at the client boundary: the server reports an id it
// resolved through the merge ledger in merged_from[old]=survivor, while items
// holds the survivor under its own id. relationshipEndpointObject matches an edge
// endpoint against GraphObject.ID/CanonicalID, so the client has to add an entry
// keyed by the OLD id or the row still renders a bare "#id". fakeMemory
// synthesises that alias itself, so only this test covers the real mapping code.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestListGraphObjectsIncludingMergedAliasesAbsorbedID(t *testing.T) {
	const (
		absorbed = "0433518c-767d-41c2-8123-11a6d3e317ae"
		survivor = "89e1c912-8456-4c8c-b869-7ee1d388a207"
	)

	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/graph/objects/search" {
			t.Errorf("path = %s, want /api/graph/objects/search", r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		// The survivor comes back under its own id; the absorbed id appears only
		// in merged_from, which is what the server's include_merged lookup adds.
		_, _ = io.WriteString(w, `{"items":[{"id":"`+survivor+`","canonical_id":"`+survivor+`",`+
			`"type":"Organization","name":"Huma"}],"merged_from":{"`+absorbed+`":"`+survivor+`"}}`)
	}))
	defer srv.Close()

	m := NewMemoryClient(srv.URL, "proj-1")
	lookup, err := m.ListGraphObjectsIncludingMerged(context.Background(), "", []string{absorbed})
	if err != nil {
		t.Fatalf("ListGraphObjectsIncludingMerged: %v", err)
	}
	objects := lookup.Objects
	if !strings.Contains(gotQuery, "include_merged=true") {
		t.Errorf("query = %q, want include_merged=true", gotQuery)
	}
	if !strings.Contains(gotQuery, "ids="+absorbed) {
		t.Errorf("query = %q, want the requested id", gotQuery)
	}

	var alias, direct *GraphObject
	for i := range objects {
		switch objects[i].ID {
		case absorbed:
			alias = &objects[i]
		case survivor:
			direct = &objects[i]
		}
	}
	if direct == nil {
		t.Fatalf("the survivor must be returned as itself: %+v", objects)
	}
	if alias == nil {
		t.Fatalf("no entry keyed by the absorbed id, so the endpoint cannot resolve: %+v", objects)
	}
	if alias.Name != "Huma" || alias.Type != "Organization" {
		t.Errorf("alias = %+v, want the survivor's label and type", *alias)
	}
	if alias.CanonicalID != survivor {
		t.Errorf("alias canonical_id = %q, want %q so the link opens the live entity", alias.CanonicalID, survivor)
	}
	if len(objects) != 2 {
		t.Errorf("got %d objects, want the survivor plus one alias", len(objects))
	}
	if len(lookup.Unrenderable) != 0 {
		t.Errorf("unrenderable = %v, want none: an absorbed id resolves to the live survivor", lookup.Unrenderable)
	}

	// Opt-in: a plain object lookup must not grow alias rows a caller did not ask
	// for — the objects browser renders everything it is handed.
	plain, err := m.ListGraphObjects(context.Background(), "", "", []string{absorbed})
	if err != nil {
		t.Fatalf("ListGraphObjects: %v", err)
	}
	if strings.Contains(gotQuery, "include_merged") {
		t.Errorf("query = %q, want include_merged absent", gotQuery)
	}
	if len(plain) != 1 || plain[0].ID != survivor {
		t.Errorf("plain lookup = %+v, want only the survivor the server returned", plain)
	}
}
