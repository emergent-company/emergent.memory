package mcp

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// entityMergeDefinition returns the advertised definition for the consolidation
// tool from the static catalog.
func entityMergeDefinition(t *testing.T) ToolDefinition {
	t.Helper()
	for _, tool := range staticLegacyToolCatalog(100) {
		if tool.Name == "entity-merge" {
			return tool
		}
	}
	t.Fatalf("entity-merge is not in the static catalog")
	return ToolDefinition{}
}

// TestEntityMergeCatalogAdvertisesEveryAction keeps the advertised action enum
// and the handler's switch from drifting: an action the catalog offers but the
// handler does not know is a tool call that can only fail.
func TestEntityMergeCatalogAdvertisesEveryAction(t *testing.T) {
	def := entityMergeDefinition(t)
	want := []string{"discover", "queue", "preview", "merge", "distinct", "defer"}

	action, ok := def.InputSchema.Properties["action"]
	if !ok {
		t.Fatalf("entity-merge has no action property")
	}
	if !slices.Equal(action.Enum, want) {
		t.Fatalf("action enum drifted:\n got: %v\nwant: %v", action.Enum, want)
	}
	for _, name := range want {
		if !strings.Contains(def.Description, "action="+name) {
			t.Errorf("description does not document action=%s", name)
		}
	}
}

// TestEntityMergeCatalogAdvertisesBandThreeOptIn pins the band-3 switch to the
// schema: the handler reads `similar`, so a caller must be able to see it and
// learn that it is the expensive, opt-in band.
func TestEntityMergeCatalogAdvertisesBandThreeOptIn(t *testing.T) {
	def := entityMergeDefinition(t)
	prop, ok := def.InputSchema.Properties["similar"]
	if !ok {
		t.Fatalf("entity-merge schema does not offer similar for action=discover")
	}
	if prop.Type != "boolean" {
		t.Fatalf("similar must be a boolean, got %q", prop.Type)
	}
	if !strings.Contains(strings.ToLower(prop.Description), "band 3") {
		t.Fatalf("similar description does not explain that it enables band 3: %q", prop.Description)
	}
}

// TestEntityMergeCatalogAdvertisesDropBudget pins the guard the decider relies
// on to merge without a preview: the budget is advertised, integer-typed, and
// its description says 0 means a refused, write-free merge. A handler that reads
// an argument the schema hides is an argument no model can pass.
func TestEntityMergeCatalogAdvertisesDropBudget(t *testing.T) {
	def := entityMergeDefinition(t)
	prop, ok := def.InputSchema.Properties["max_relationships_dropped"]
	if !ok {
		t.Fatalf("entity-merge schema does not offer max_relationships_dropped")
	}
	if prop.Type != "integer" {
		t.Fatalf("max_relationships_dropped must be an integer, got %q", prop.Type)
	}
	desc := strings.ToLower(prop.Description)
	for _, want := range []string{"budget", "0", "refused"} {
		if !strings.Contains(desc, want) {
			t.Errorf("max_relationships_dropped description is missing %q: %q", want, prop.Description)
		}
	}
}

// TestEntityMergeDispatchesDefer proves `defer` reaches the decision branch
// rather than the unknown-action fallback. It needs no database: the action
// validates its arguments before touching the graph service.
func TestEntityMergeDispatchesDefer(t *testing.T) {
	svc := &Service{graphService: &graph.Service{}}
	projectID := uuid.NewString()

	_, err := svc.executeEntityMerge(context.Background(), projectID, map[string]any{"action": "defer"})
	if err == nil {
		t.Fatalf("defer without pair_id must fail")
	}
	if !strings.Contains(err.Error(), "pair_id") {
		t.Fatalf("defer must be dispatched to the verdict branch; got %v", err)
	}

	_, err = svc.executeEntityMerge(context.Background(), projectID, map[string]any{"action": "nope"})
	if err == nil || !strings.Contains(err.Error(), "unknown action") {
		t.Fatalf("an unknown action must be refused; got %v", err)
	}
}
