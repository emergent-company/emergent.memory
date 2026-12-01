package pipeline

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// legacyPolicyWithRetiredKey returns p's wire form with the given extract key
// set, reproducing a policy stored while that key existed: ParseComplete made
// every write carry extract.hold_extraction_until_apply, so every stored policy
// carries it.
func legacyPolicyWithRetiredKey(t *testing.T, p Policy, key string, value any) json.RawMessage {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(p.Marshal(), &doc); err != nil {
		t.Fatalf("decode policy: %v", err)
	}
	var extract map[string]json.RawMessage
	if err := json.Unmarshal(doc["extract"], &extract); err != nil {
		t.Fatalf("decode extract section: %v", err)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encode %s: %v", key, err)
	}
	extract[key] = raw
	if doc["extract"], err = json.Marshal(extract); err != nil {
		t.Fatalf("encode extract section: %v", err)
	}
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encode policy: %v", err)
	}
	return out
}

// TestHoldExtractionUntilApplyIsRetired pins #1585: extract.hold_extraction_until_apply
// was required on every write and read by nothing, so the field is gone. The
// write shape no longer emits or requires it, a stored policy that still carries
// it parses, and a write that names it is told it no longer exists instead of
// being silently accepted as a knob.
func TestHoldExtractionUntilApplyIsRetired(t *testing.T) {
	preset := DefaultPolicy(ModeAuto)
	if bytes.Contains(preset.Marshal(), []byte("hold_extraction_until_apply")) {
		t.Fatalf("the retired key must not be emitted: %s", preset.Marshal())
	}
	// A complete policy that does not name the key is accepted, so no client is
	// required to write a knob that does nothing.
	if _, err := ParseComplete(preset.Marshal()); err != nil {
		t.Fatalf("a complete policy without the retired key must be accepted: %v", err)
	}

	// A policy stored while the key existed still parses on every read path, and
	// the key is dropped when the policy is re-encoded for a read-back.
	stored := legacyPolicyWithRetiredKey(t, preset, "hold_extraction_until_apply", true)
	parsed, err := Parse(stored)
	if err != nil {
		t.Fatalf("a stored policy carrying the retired key must still parse: %v", err)
	}
	if !parsed.Equal(preset) {
		t.Fatalf("stored policy did not resolve to the preset:\n got=%+v\nwant=%+v", parsed, preset)
	}
	if bytes.Contains(parsed.Marshal(), []byte("hold_extraction_until_apply")) {
		t.Fatalf("the retired key must not survive a read-back: %s", parsed.Marshal())
	}
	if _, err := Resolve(ModeAuto, stored); err != nil {
		t.Fatalf("Resolve over a stored policy carrying the retired key: %v", err)
	}
	if _, err := ParseComplete(stored); err == nil {
		t.Fatal("a write naming the retired key must be refused, not silently dropped")
	} else if !strings.Contains(err.Error(), "hold_extraction_until_apply") {
		t.Fatalf("the refusal must name the retired key, got %v", err)
	}

	// The tolerance is scoped to the retired key: any other unknown nested key is
	// still a typo and still refused.
	typo := legacyPolicyWithRetiredKey(t, preset, "strict_typse", true)
	if _, err := Parse(typo); err == nil {
		t.Fatal("an unknown extract key must still be refused")
	}
}
