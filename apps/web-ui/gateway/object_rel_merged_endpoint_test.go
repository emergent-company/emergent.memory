package main

// Read-side half of #2037: a main-branch relationship row written before
// merge-time endpoint resolution can still carry the branch-local canonical a
// merge absorbed. The object page must render the entity that is live on the
// branch instead of a bare "#id"; a genuinely unresolvable endpoint keeps the
// plain unresolved text, because the row really does point nowhere then.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRelationshipEndpointResolvesThroughTheMergeLedger(t *testing.T) {
	const (
		absorbed = "0433518c-767d-41c2-8123-11a6d3e317ae"
		survivor = "89e1c912-8456-4c8c-b869-7ee1d388a207"
		orphan   = "11111111-2222-3333-4444-555555555555"
	)

	memory := &fakeMemory{
		compiled: &CompiledSchemaTypes{ObjectTypes: []CompiledType{
			{Name: "Product", Label: "Product"},
			{Name: "Organization", Label: "Organization"},
		}},
		objects: []GraphObject{
			{ID: "reki", CanonicalID: "reki", Type: "Product", Name: "Reki"},
			{ID: survivor, CanonicalID: survivor, Type: "Organization", Name: "Huma"},
		},
		relns: []GraphRelationship{
			{ID: "r1", Type: "made_by", SrcID: "reki", DstID: absorbed},
			{ID: "r2", Type: "concerns", SrcID: "reki", DstID: orphan},
		},
		mergeRedirect: map[string]string{absorbed: survivor},
	}
	e := newFollowupServer(memory)
	get := func() string {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/objects/reki/relationships?all=1", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		return rec.Body.String()
	}

	// The endpoint element the row renders for an unresolved id carries the id
	// it was asked about and data-unresolved="1"; a resolved one is an anchor to
	// the object's wiki.
	unresolvedElement := func(id string) string {
		return `data-testid="object-relationship-endpoint" data-object-id="` + id + `" data-unresolved="1"`
	}
	resolvedAnchor := func(id string) string {
		return `href="/objects/` + id + `/wiki"`
	}

	body := get()
	if !strings.Contains(body, "Huma") {
		t.Errorf("the absorbed endpoint must render the surviving organization:\n%s", body)
	}
	if !strings.Contains(body, resolvedAnchor(survivor)) {
		t.Errorf("the absorbed endpoint must link to the surviving canonical:\n%s", body)
	}
	if strings.Contains(body, unresolvedElement(absorbed)) {
		t.Errorf("the absorbed canonical must not render as an unresolved endpoint:\n%s", body)
	}
	// The genuinely unresolvable edge still falls back to the plain unresolved
	// text, so the mitigation cannot be mistaken for hiding what the row points at.
	if !strings.Contains(body, unresolvedElement(orphan)) {
		t.Errorf("an endpoint with no ledger target must stay visibly unresolved:\n%s", body)
	}

	// Without the ledger answer, the absorbed id is unresolved too: this is the
	// pre-fix rendering the mitigation repairs.
	memory.mergeRedirect = nil
	body = get()
	if !strings.Contains(body, unresolvedElement(absorbed)) {
		t.Errorf("without the ledger the endpoint must keep its own unresolved id:\n%s", body)
	}
	if strings.Contains(body, resolvedAnchor(survivor)) {
		t.Errorf("the survivor must not be reached when the ledger is not consulted:\n%s", body)
	}
}
