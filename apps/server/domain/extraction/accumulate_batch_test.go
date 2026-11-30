package extraction

import "testing"

func TestAccumulateBatchResultsFoldsDroppedCounts(t *testing.T) {
	total := &ObjectExtractionResults{DroppedObjectTypes: []string{"Org"}}
	batch := &ObjectExtractionResults{
		DroppedObjects:       3,
		DroppedRelationships: 1,
		DroppedObjectTypes:   []string{"Org", "Place"},
	}
	accumulateBatchResults(total, batch)

	if total.DroppedObjects != 3 || total.DroppedRelationships != 1 {
		t.Fatalf("dropped counts not folded: %+v", total)
	}
	if len(total.DroppedObjectTypes) != 2 {
		t.Fatalf("dropped types not deduped: %v", total.DroppedObjectTypes)
	}
}

// TestAccumulateBatchResultsFoldsRejectedTypeCounts pins the 8.6 report across
// batches: the counts add (two batches proposing Personnel are two rejected
// entities, unlike DroppedObjectTypes which dedupes names), and the resolved
// fallback is kept rather than blanked by a later batch.
func TestAccumulateBatchResultsFoldsRejectedTypeCounts(t *testing.T) {
	total := &ObjectExtractionResults{
		ResolvedUnknownTypeFallback: "thing",
		RejectedObjectTypeCounts:    map[string]int{"Personnel": 2},
	}
	batch := &ObjectExtractionResults{
		ResolvedUnknownTypeFallback: "thing",
		RejectedObjectTypeCounts:    map[string]int{"Personnel": 1, "Aircraft": 1},
	}
	accumulateBatchResults(total, batch)

	want := map[string]int{"Personnel": 3, "Aircraft": 1}
	for typeName, count := range want {
		if total.RejectedObjectTypeCounts[typeName] != count {
			t.Fatalf("rejected count for %s = %d, want %d (all counts: %v)",
				typeName, total.RejectedObjectTypeCounts[typeName], count, total.RejectedObjectTypeCounts)
		}
	}
	if total.ResolvedUnknownTypeFallback != "thing" {
		t.Fatalf("resolved fallback = %q, want thing", total.ResolvedUnknownTypeFallback)
	}

	// A first batch that reported nothing must not be left blank by a later one,
	// and a nil map must be allocated rather than panic.
	empty := &ObjectExtractionResults{}
	accumulateBatchResults(empty, batch)
	if empty.ResolvedUnknownTypeFallback != "thing" {
		t.Fatalf("resolved fallback = %q, want the batch's value", empty.ResolvedUnknownTypeFallback)
	}
	if len(empty.RejectedObjectTypeCounts) != 2 {
		t.Fatalf("counts not carried onto an empty total: %v", empty.RejectedObjectTypeCounts)
	}
}
