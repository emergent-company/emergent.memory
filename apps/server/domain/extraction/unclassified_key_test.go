package extraction

import "testing"

// TestUnclassifiedObjectKeyScopesToProposedType is the #1594 core: two proposed
// types that share a name are different entities, so they must not resolve to
// the same root object. A shared key makes the second write upsert onto the
// first and replace its `_unclassified` marker, dropping the first proposal.
func TestUnclassifiedObjectKeyScopesToProposedType(t *testing.T) {
	vendor := unclassifiedObjectKey("Acme", "Vendor")
	customer := unclassifiedObjectKey("Acme", "Customer")

	if vendor == customer {
		t.Fatalf("keys for two proposed types sharing a name are identical (%q); the second proposal would collapse onto the first", vendor)
	}
	if vendor != "Acme [Vendor]" {
		t.Errorf("key = %q, want the name scoped by the proposed type", vendor)
	}
	if customer != "Acme [Customer]" {
		t.Errorf("key = %q, want the name scoped by the proposed type", customer)
	}
}

// TestUnclassifiedObjectKeyKeepsRepeatedMentionIdentity pins the behaviour the
// bare-name key existed for: repeated mentions of one entity — same name, same
// proposed type — still collapse onto a single object.
func TestUnclassifiedObjectKeyKeepsRepeatedMentionIdentity(t *testing.T) {
	first := unclassifiedObjectKey("Acme", "Vendor")
	second := unclassifiedObjectKey("  Acme  ", " Vendor ")

	if first != second {
		t.Errorf("keys differ for the same (name, type) mention: %q vs %q", first, second)
	}
}

// TestUnclassifiedObjectKeyEdgeCases pins the no-key and no-type paths: an
// unnamed entity takes the create path and has nothing to collide with, and an
// entity with no proposed type has nothing to disambiguate.
func TestUnclassifiedObjectKeyEdgeCases(t *testing.T) {
	if got := unclassifiedObjectKey("   ", "Vendor"); got != "" {
		t.Errorf("empty name key = %q, want empty", got)
	}
	if got := unclassifiedObjectKey("Acme", "  "); got != "Acme" {
		t.Errorf("missing proposed type key = %q, want the bare name", got)
	}
}
