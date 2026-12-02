package agents

import (
	"encoding/json"
	"fmt"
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
