package agents

import (
	"encoding/json"
	"fmt"

	"google.golang.org/adk/v2/session"
)

// tolerantDecodeStats records what a lenient element-by-element decode had to
// recover, so a caller can log a loss it would otherwise not see.
//
// The counts are deliberately small: the point of the decoder is that these are
// the *only* losses, instead of the whole document.
type tolerantDecodeStats struct {
	// PropertiesRepaired counts elements whose `properties` value was not an
	// object — usually a prose string the model wrote in place of the bag — and
	// was recovered into an object.
	PropertiesRepaired int
	// Dropped counts elements that could not be decoded at all and were skipped.
	Dropped int
	// Truncated reports whether the model stopped mid-value. The caller still
	// needs it to tell "produced nothing usable" from "produced one bad element".
	Truncated bool
}

// Empty reports that nothing was repaired or dropped, i.e. the model's array was
// well formed and no logging is warranted.
func (s tolerantDecodeStats) Empty() bool {
	return s.PropertiesRepaired == 0 && s.Dropped == 0
}

// String renders the counters for a log line.
func (s tolerantDecodeStats) String() string {
	return fmt.Sprintf("repaired_properties=%d dropped_elements=%d truncated=%t",
		s.PropertiesRepaired, s.Dropped, s.Truncated)
}

// DecodeLoss is the exported, persistable counterpart of tolerantDecodeStats:
// what a lenient decode had to repair or drop across a document's model output.
//
// tolerantDecodeStats is per-array and short-lived; the job needs a record that
// outlives the pipeline run, because a log line is not answerable after the
// fact. Extraction jobs write this to debug_info, so "this document had no
// relationships" and "its relationships were thrown away by a malformed
// response" are distinguishable from the job record (#1826).
type DecodeLoss struct {
	// EntityRepairedProperties counts entities whose `properties` came back in
	// the wrong shape and were recovered rather than dropped.
	EntityRepairedProperties int `json:"entity_repaired_properties"`
	// EntityDroppedElements counts entities that could not be decoded at all.
	EntityDroppedElements int `json:"entity_dropped_elements"`
	// RelationshipRepairedProperties counts relationships whose `properties`
	// were recovered.
	RelationshipRepairedProperties int `json:"relationship_repaired_properties"`
	// RelationshipDroppedElements counts relationships that could not be
	// decoded at all.
	RelationshipDroppedElements int `json:"relationship_dropped_elements"`
}

// Empty reports that every model-output element decoded cleanly.
func (l DecodeLoss) Empty() bool {
	return l == DecodeLoss{}
}

// Add folds another decode's loss into this one. Counts add because each chunk
// of a document is its own model response and its own decode; one element
// repaired in one batch is one repaired element in the run.
func (l DecodeLoss) Add(other DecodeLoss) DecodeLoss {
	return DecodeLoss{
		EntityRepairedProperties:       l.EntityRepairedProperties + other.EntityRepairedProperties,
		EntityDroppedElements:          l.EntityDroppedElements + other.EntityDroppedElements,
		RelationshipRepairedProperties: l.RelationshipRepairedProperties + other.RelationshipRepairedProperties,
		RelationshipDroppedElements:    l.RelationshipDroppedElements + other.RelationshipDroppedElements,
	}
}

// Session-state keys the processor agents use to carry their decode counters to
// extractResults. They ride the same StateDelta as the extracted arrays, so they
// survive the runner's session write exactly as the arrays do.
const (
	stateKeyEntityRepairedProperties       = "extraction_entity_repaired_properties"
	stateKeyEntityDroppedElements          = "extraction_entity_dropped_elements"
	stateKeyRelationshipRepairedProperties = "extraction_relationship_repaired_properties"
	stateKeyRelationshipDroppedElements    = "extraction_relationship_dropped_elements"
)

// entityDecodeLossState is the entity processor's StateDelta contribution: the
// counters that would otherwise exist only in its log line (#1826).
func entityDecodeLossState(stats tolerantDecodeStats) map[string]any {
	return map[string]any{
		stateKeyEntityRepairedProperties: stats.PropertiesRepaired,
		stateKeyEntityDroppedElements:    stats.Dropped,
	}
}

// relationshipDecodeLossState is the relationship processor's counterpart to
// entityDecodeLossState.
func relationshipDecodeLossState(stats tolerantDecodeStats) map[string]any {
	return map[string]any{
		stateKeyRelationshipRepairedProperties: stats.PropertiesRepaired,
		stateKeyRelationshipDroppedElements:    stats.Dropped,
	}
}

// decodeLossFromState reads the counters the processor agents recorded. A
// missing key is zero: a run that never reached the relationship pass has no
// relationships to have lost, and that is not itself a loss.
func decodeLossFromState(state session.State) DecodeLoss {
	return DecodeLoss{
		EntityRepairedProperties:       stateInt(state, stateKeyEntityRepairedProperties),
		EntityDroppedElements:          stateInt(state, stateKeyEntityDroppedElements),
		RelationshipRepairedProperties: stateInt(state, stateKeyRelationshipRepairedProperties),
		RelationshipDroppedElements:    stateInt(state, stateKeyRelationshipDroppedElements),
	}
}

// stateInt reads an int-valued state key. The in-memory session service hands
// back the int the processor wrote; a persisted session hands it back as a JSON
// number, so both shapes are accepted.
func stateInt(state session.State, key string) int {
	v, err := state.Get(key)
	if err != nil {
		return 0
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	}
	return 0
}

// decodeElementArray decodes a model response of the shape `{"<key>": [...]}`
// one element at a time.
//
// Decoding the whole array into []T at once makes one malformed element poison
// every other element in the response. That is how a single entity whose
// `properties` came back as a prose string dead-lettered a whole document
// (`total_items=0`, every entity and relationship lost), and how the equivalent
// relationship failure silently produced zero relationships for a document
// (#1826). Here a bad element costs itself: its `properties` are repaired when
// the shape is recognisable, otherwise the element is dropped and counted.
func decodeElementArray[T any](raw, key string) ([]T, tolerantDecodeStats, error) {
	var stats tolerantDecodeStats

	var envelope map[string]json.RawMessage
	_, truncated, err := decodeModelJSONMeta(raw, &envelope)
	stats.Truncated = truncated
	if err != nil {
		return nil, stats, err
	}

	arrayRaw, ok := envelope[key]
	if !ok || len(arrayRaw) == 0 || string(arrayRaw) == "null" {
		return nil, stats, nil
	}

	var elements []json.RawMessage
	if err := json.Unmarshal(arrayRaw, &elements); err != nil {
		return nil, stats, fmt.Errorf("field %q is not an array: %w", key, err)
	}

	out := make([]T, 0, len(elements))
	for _, elem := range elements {
		var item T
		if err := json.Unmarshal(elem, &item); err == nil {
			out = append(out, item)
			continue
		}

		repaired, ok := repairPropertiesString(elem)
		if !ok {
			stats.Dropped++
			continue
		}
		if err := json.Unmarshal(repaired, &item); err != nil {
			stats.Dropped++
			continue
		}
		stats.PropertiesRepaired++
		out = append(out, item)
	}

	return out, stats, nil
}

// decodeEntitiesFromAny normalises the several shapes the entity output takes in
// session state — the raw model string, an already-parsed value, or a map the
// ADK session re-encoded — into one decode path.
//
// Each shape used to have its own rule: the string path failed the document on a
// bad element while the map path silently skipped it. One shape must not be
// laxer than another, so all of them go through the tolerant decoder (#1826).
func decodeEntitiesFromAny(raw any) ([]ExtractedEntity, tolerantDecodeStats, error) {
	switch v := raw.(type) {
	case *EntityExtractionOutput:
		return v.Entities, tolerantDecodeStats{}, nil
	case []ExtractedEntity:
		return v, tolerantDecodeStats{}, nil
	case string:
		out, stats, err := ParseEntityExtractionOutputWithStats(v)
		if err != nil {
			return nil, stats, err
		}
		return out.Entities, stats, nil
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return nil, tolerantDecodeStats{}, fmt.Errorf("marshal %T: %w", v, err)
		}
		out, stats, err := ParseEntityExtractionOutputWithStats(string(data))
		if err != nil {
			return nil, stats, err
		}
		return out.Entities, stats, nil
	}
}

// repairPropertiesString rewrites an element whose `properties` value is a JSON
// string into one whose `properties` is an object, which is the only field shape
// observed to break a whole document.
//
// It only touches the one field: the rest of the element is passed through as the
// model wrote it, so this cannot invent an entity that was not there. A string
// holding a JSON object is what the model meant, so it is parsed; anything else
// (prose, a bare value) is preserved as a single `text` property rather than
// discarded, because the property bag is worth less than the entity's name, type
// and description. Undeclared property names pass through graph validation
// untouched, so a `text` field cannot cause a rejection.
func repairPropertiesString(elem json.RawMessage) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(elem, &fields); err != nil {
		// Not an object at all (for example a bare string element): nothing to
		// repair, and decoding it would mean guessing what the model intended.
		return nil, false
	}

	propsRaw, ok := fields["properties"]
	if !ok {
		return nil, false
	}

	var prose string
	if err := json.Unmarshal(propsRaw, &prose); err != nil {
		// Not a string, so this element failed for some other reason; repairing
		// `properties` would not help.
		return nil, false
	}

	var asObject map[string]any
	if err := json.Unmarshal([]byte(prose), &asObject); err == nil && asObject != nil {
		fields["properties"], _ = json.Marshal(asObject)
	} else {
		fields["properties"], _ = json.Marshal(map[string]string{"text": prose})
	}

	repaired, err := json.Marshal(fields)
	if err != nil {
		return nil, false
	}
	return repaired, true
}
