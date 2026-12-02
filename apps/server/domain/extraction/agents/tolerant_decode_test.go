package agents

import (
	"strings"
	"testing"
)

// The bug this file pins (#1826): the model's array was decoded whole, so one
// element with a wrong field type failed every other element in the response.
// On the entity path that dead-lettered the job with total_items=0 (every entity
// and relationship lost); on the relationship path the error was swallowed and
// the document silently kept zero relationships.

func TestParseEntityExtractionOutput_OneBadEntityDoesNotFailTheDocument(t *testing.T) {
	// Reproduces the observed prod response: the middle entity's `properties` is
	// a prose string instead of an object.
	raw := `{"entities": [
		{"name": "Ignis", "type": "Product", "description": "A burner.", "properties": {"capacity": "5 MW"}},
		{"name": "Huma", "type": "Organization", "description": "The company.", "properties": "Founded 2018, privately held, operates a 15-strong portfolio."},
		{"name": "Vox", "type": "Product", "description": "Wax.", "properties": {}}
	]}`

	out, stats, err := ParseEntityExtractionOutputWithStats(raw)
	if err != nil {
		t.Fatalf("parse: %v (one bad entity must not fail the document)", err)
	}
	if got, want := len(out.Entities), 3; got != want {
		t.Fatalf("entities = %d, want %d", got, want)
	}
	if stats.PropertiesRepaired != 1 || stats.Dropped != 0 {
		t.Fatalf("stats = %+v, want 1 repaired / 0 dropped", stats)
	}

	// The prose is preserved as a single text property rather than discarded
	// with the entity.
	repaired := out.Entities[1]
	if repaired.Name != "Huma" || repaired.Type != "Organization" {
		t.Fatalf("repaired entity = %+v, want the Huma Organization", repaired)
	}
	if got, want := repaired.Properties["text"], "Founded 2018, privately held, operates a 15-strong portfolio."; got != want {
		t.Fatalf("properties[text] = %q, want %q", got, want)
	}
	// Neighbours are untouched.
	if out.Entities[0].Properties["capacity"] != "5 MW" {
		t.Fatalf("first entity properties changed: %+v", out.Entities[0].Properties)
	}
}

func TestParseEntityExtractionOutput_PropertiesStringHoldingJSONObjectIsParsed(t *testing.T) {
	// The model sometimes serialises the bag into a string. That is still the
	// object it meant, so it is parsed rather than flattened to text.
	raw := `{"entities": [
		{"name": "Io", "type": "Product", "properties": "{\"capacity\": \"5 MW\", \"medium\": \"heat\"}"}
	]}`

	out, stats, err := ParseEntityExtractionOutputWithStats(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(out.Entities) != 1 {
		t.Fatalf("entities = %d, want 1", len(out.Entities))
	}
	if stats.PropertiesRepaired != 1 {
		t.Fatalf("stats = %+v, want 1 repaired", stats)
	}
	props := out.Entities[0].Properties
	if props["capacity"] != "5 MW" || props["medium"] != "heat" {
		t.Fatalf("properties = %+v, want the parsed object", props)
	}
	if _, flattened := props["text"]; flattened {
		t.Fatalf("properties were flattened to text: %+v", props)
	}
}

func TestParseEntityExtractionOutput_DropsOnlyTheUndecodableElement(t *testing.T) {
	// The other observed shape: a bare string where an entity object belongs.
	raw := `{"entities": [
		{"name": "A", "type": "Organization"},
		"not an entity",
		{"name": "B", "type": "Person"}
	]}`

	out, stats, err := ParseEntityExtractionOutputWithStats(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got, want := len(out.Entities), 2; got != want {
		t.Fatalf("entities = %d, want %d", got, want)
	}
	if stats.Dropped != 1 || stats.PropertiesRepaired != 0 {
		t.Fatalf("stats = %+v, want 1 dropped / 0 repaired", stats)
	}
}

// TestParseEntityExtractionOutput_TruncatedBeforeAnyEntitiesStillFails guards the
// one case that must keep failing: a response cut off before a single usable
// entity is a real failure the job should retry, not a document to index empty.
func TestParseEntityExtractionOutput_TruncatedBeforeAnyEntitiesStillFails(t *testing.T) {
	for _, raw := range []string{
		`{"entities": [{"name": "Half a name`,
		`{"entit`,
	} {
		if _, _, err := ParseEntityExtractionOutputWithStats(raw); err == nil {
			t.Fatalf("parse(%q) = nil error, want a truncation failure", raw)
		}
	}
}

// TestParseRelationshipExtractionOutput_KeepsTheGoodRelationships is the
// relationship half: previously the parse error was swallowed at the call site
// and the document reported success with zero relationships.
func TestParseRelationshipExtractionOutput_KeepsTheGoodRelationships(t *testing.T) {
	raw := `{"relationships": [
		{"source_ref": "a", "target_ref": "b", "type": "uses_technology"},
		{"source_ref": "c", "target_ref": "d", "type": "made_by", "properties": "attributed by the annual report"},
		{"source_ref": "e", "target_ref": "f", "type": "located_at"}
	]}`

	out, stats, err := ParseRelationshipExtractionOutputWithStats(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got, want := len(out.Relationships), 3; got != want {
		t.Fatalf("relationships = %d, want %d", got, want)
	}
	if stats.PropertiesRepaired != 1 || stats.Dropped != 0 {
		t.Fatalf("stats = %+v, want 1 repaired / 0 dropped", stats)
	}
	if got := out.Relationships[1].Properties["text"]; got != "attributed by the annual report" {
		t.Fatalf("properties[text] = %q, want the prose", got)
	}
}

// TestParseRelationships_RecoverableOutputReportsNoProblem pins the call-site
// half: the degraded-set path must not fire when a bad element was repaired.
func TestParseRelationships_RecoverableOutputReportsNoProblem(t *testing.T) {
	raw := `{"relationships": [
		{"source_ref": "a", "target_ref": "b", "type": "uses_technology"},
		{"source_ref": "c", "target_ref": "d", "type": "made_by", "properties": "prose"}
	]}`

	rels, problem := parseRelationships(raw)
	if problem != "" {
		t.Fatalf("problem = %q, want none (the array was recoverable)", problem)
	}
	if len(rels) != 2 {
		t.Fatalf("relationships = %d, want 2", len(rels))
	}
}

// TestParseEntityExtractionOutput_AllElementsDroppedStillFails pins the guard the
// first version of this fix lost: if every element is malformed, the document must
// fail and retry — returning an empty success would mark it complete with
// total_items=0, which is exactly the outcome the ticket is about.
func TestParseEntityExtractionOutput_AllElementsDroppedStillFails(t *testing.T) {
	raw := `{"entities": ["not an entity", {"name": 42}, "still not one"]}`

	out, stats, err := ParseEntityExtractionOutputWithStats(raw)
	if err == nil {
		t.Fatalf("parse = %+v, nil error; want a failure so the job retries", out)
	}
	if stats.Dropped != 3 {
		t.Fatalf("stats = %+v, want 3 dropped", stats)
	}
	if !strings.Contains(err.Error(), "no usable ones") {
		t.Fatalf("error = %q, want it to name the unusable-element case", err)
	}
}

// TestParseRelationshipExtractionOutput_AllElementsDroppedReportsProblem is the
// relationship half: the pipeline degrades to zero relationships either way, but a
// total loss must be visible as a problem rather than look like a clean empty set.
func TestParseRelationshipExtractionOutput_AllElementsDroppedReportsProblem(t *testing.T) {
	raw := `{"relationships": ["nope", {"source_ref": 1}]}`

	if _, _, err := ParseRelationshipExtractionOutputWithStats(raw); err == nil {
		t.Fatal("parse = nil error; want a problem so the caller warns")
	}
	if _, problem := parseRelationships(raw); problem == "" {
		t.Fatal("parseRelationships problem = \"\"; want the loss reported")
	}
}

// TestDecodeEntitiesFromAny_MapShapeUsesTheSameDecoder pins the divergence the
// review found: the `map[string]any` branch used to hand-decode and silently drop
// the prod entity, while the string path repaired it.
func TestDecodeEntitiesFromAny_MapShapeUsesTheSameDecoder(t *testing.T) {
	state := map[string]any{
		"entities": []any{
			map[string]any{"name": "Huma", "type": "Organization", "properties": "founded 2018"},
			map[string]any{"name": "Vox", "type": "Product"},
		},
	}

	entities, stats, err := decodeEntitiesFromAny(state)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := len(entities), 2; got != want {
		t.Fatalf("entities = %d, want %d (the map shape must not drop what the string shape repairs)", got, want)
	}
	if stats.PropertiesRepaired != 1 {
		t.Fatalf("stats = %+v, want 1 repaired", stats)
	}
	if entities[0].Properties["text"] != "founded 2018" {
		t.Fatalf("properties = %+v, want the prose preserved", entities[0].Properties)
	}
}

func TestRepairPropertiesString_LeavesOtherFailuresAlone(t *testing.T) {
	// A failure that is not the properties string must not be "repaired" into an
	// entity: dropping it is honest, guessing is not.
	for _, elem := range []string{
		`"a bare string"`,                                               // not an object
		`{"name": "A", "type": "Organization"}`,                         // no properties at all
		`{"name": "A", "type": "Organization", "properties": {"a": 1}}`, // already an object
	} {
		if repaired, ok := repairPropertiesString(jsonRaw(elem)); ok {
			t.Fatalf("repairPropertiesString(%s) = %s, true; want false", elem, repaired)
		}
	}
}

// TestParseEntityExtractionOutput_RepairDoesNotRescueOtherFieldErrors pins that
// repairing `properties` is not a general-purpose rescue: an element that is
// wrong in another field is dropped and counted, never invented into an entity.
func TestParseEntityExtractionOutput_RepairDoesNotRescueOtherFieldErrors(t *testing.T) {
	raw := `{"entities": [
		{"name": 42, "type": "Organization", "properties": "prose"},
		{"name": "Good", "type": "Organization"}
	]}`

	out, stats, err := ParseEntityExtractionOutputWithStats(raw)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got, want := len(out.Entities), 1; got != want {
		t.Fatalf("entities = %d, want %d", got, want)
	}
	if stats.Dropped != 1 {
		t.Fatalf("stats = %+v, want 1 dropped", stats)
	}
	if out.Entities[0].Name != "Good" {
		t.Fatalf("kept the wrong entity: %+v", out.Entities[0])
	}
}

// jsonRaw is a test-local alias so the table above reads as JSON.
func jsonRaw(s string) []byte { return []byte(s) }

func TestTolerantDecodeStats_EmptyAndString(t *testing.T) {
	if !(tolerantDecodeStats{}).Empty() {
		t.Fatal("zero stats should be Empty")
	}
	if (tolerantDecodeStats{PropertiesRepaired: 1}).Empty() {
		t.Fatal("a repair should not be Empty")
	}
	if got, want := (tolerantDecodeStats{PropertiesRepaired: 2, Dropped: 1, Truncated: true}).String(),
		"repaired_properties=2 dropped_elements=1 truncated=true"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}
