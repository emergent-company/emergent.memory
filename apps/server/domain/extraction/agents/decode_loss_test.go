package agents

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/session"
)

// The counters that make a partial extraction loss measurable used to live only
// in a log line. These tests pin the other half of #1826: the loss survives the
// pipeline run and reaches the job record.

func TestDecodeLoss_AddAndEmpty(t *testing.T) {
	if !(DecodeLoss{}).Empty() {
		t.Fatal("zero DecodeLoss should be Empty")
	}
	if (DecodeLoss{RelationshipDroppedElements: 1}).Empty() {
		t.Fatal("a dropped element should not be Empty")
	}

	got := DecodeLoss{EntityRepairedProperties: 1}.Add(DecodeLoss{
		EntityRepairedProperties:       2,
		EntityDroppedElements:          3,
		RelationshipRepairedProperties: 4,
		RelationshipDroppedElements:    5,
	})
	want := DecodeLoss{
		EntityRepairedProperties:       3,
		EntityDroppedElements:          3,
		RelationshipRepairedProperties: 4,
		RelationshipDroppedElements:    5,
	}
	if got != want {
		t.Fatalf("Add = %+v, want %+v", got, want)
	}
}

// TestDecodeLoss_JSONFieldNames pins the debug_info wire names. They are what an
// operator reads on a stored job after the logs have aged out, so a rename is a
// breaking change, not a refactor.
func TestDecodeLoss_JSONFieldNames(t *testing.T) {
	b, err := json.Marshal(DecodeLoss{
		EntityRepairedProperties:       1,
		EntityDroppedElements:          2,
		RelationshipRepairedProperties: 3,
		RelationshipDroppedElements:    4,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"entity_repaired_properties":1,"entity_dropped_elements":2,"relationship_repaired_properties":3,"relationship_dropped_elements":4}`
	if string(b) != want {
		t.Fatalf("JSON = %s, want %s", b, want)
	}
}

// TestRelationshipProcessorRecordsDecodeLoss runs the real processor body on the
// observed malformed shape and checks that the counters ride the same StateDelta
// as the recovered relationship set, which is how extractResults sees them.
func TestRelationshipProcessorRecordsDecodeLoss(t *testing.T) {
	ctx := context.Background()
	sessSvc := session.InMemoryService()
	resp, err := sessSvc.Create(ctx, &session.CreateRequest{AppName: "test", UserID: "u"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	// One good relationship, one whose `properties` is prose (repaired), and one
	// that is not an object at all (dropped).
	raw := `{"relationships": [
		{"source_ref": "a", "target_ref": "b", "type": "uses_technology"},
		{"source_ref": "c", "target_ref": "d", "type": "made_by", "properties": "attributed by the annual report"},
		"not a relationship"
	]}`
	if err := resp.Session.State().Set("extracted_relationships", raw); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	p := &ExtractionPipeline{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	fake := &fakeInvocation{
		StrictContextMock: agent.NewStrictContextMock(ctx),
		sess:              resp.Session,
		id:                "inv-1",
	}

	event, err := p.buildRelationshipProcessorEvent(fake)
	if err != nil {
		t.Fatalf("processor: %v", err)
	}
	delta := event.Actions.StateDelta
	if got := delta[stateKeyRelationshipRepairedProperties]; got != 1 {
		t.Fatalf("repaired_properties = %v, want 1", got)
	}
	if got := delta[stateKeyRelationshipDroppedElements]; got != 1 {
		t.Fatalf("dropped_elements = %v, want 1", got)
	}
	rels, ok := delta["extracted_relationships"].([]ExtractedRelationship)
	if !ok {
		t.Fatalf("extracted_relationships = %T, want the recovered set", delta["extracted_relationships"])
	}
	if len(rels) != 2 {
		t.Fatalf("relationships = %d, want 2 (the bad element costs itself)", len(rels))
	}
}

// TestDecodeLossFromStateAcceptsIntAndFloat covers the two shapes the session
// service can hand back: the int the processor wrote and the JSON number a
// persisted session yields. A float64 that silently read as zero would make a
// loss look like a clean run.
func TestDecodeLossFromStateAcceptsIntAndFloat(t *testing.T) {
	ctx := context.Background()
	sessSvc := session.InMemoryService()
	resp, err := sessSvc.Create(ctx, &session.CreateRequest{AppName: "test", UserID: "u"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	state := resp.Session.State()
	for key, value := range map[string]any{
		stateKeyEntityRepairedProperties:       int(2),
		stateKeyEntityDroppedElements:          float64(1),
		stateKeyRelationshipRepairedProperties: int64(3),
		stateKeyRelationshipDroppedElements:    int(4),
	} {
		if err := state.Set(key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}

	got := decodeLossFromState(state)
	want := DecodeLoss{
		EntityRepairedProperties:       2,
		EntityDroppedElements:          1,
		RelationshipRepairedProperties: 3,
		RelationshipDroppedElements:    4,
	}
	if got != want {
		t.Fatalf("decodeLossFromState = %+v, want %+v", got, want)
	}
}

// TestDecodeLossFromStateMissingKeysIsClean pins the default: a run that never
// reached the relationship pass has no relationships to have lost.
func TestDecodeLossFromStateMissingKeysIsClean(t *testing.T) {
	ctx := context.Background()
	sessSvc := session.InMemoryService()
	resp, err := sessSvc.Create(ctx, &session.CreateRequest{AppName: "test", UserID: "u"})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	if got := decodeLossFromState(resp.Session.State()); !got.Empty() {
		t.Fatalf("decodeLossFromState = %+v, want zero", got)
	}
}
