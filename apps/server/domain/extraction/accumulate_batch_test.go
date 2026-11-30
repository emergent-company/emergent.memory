package extraction

import (
	"reflect"
	"testing"
)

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
// entities, unlike DroppedObjectTypes which dedupes names), and the fold also
// lands in the payload MarkCompleted persists — the seam that made a field-only
// fold store batch 1's numbers for a chunked document.
func TestAccumulateBatchResultsFoldsRejectedTypeCounts(t *testing.T) {
	// total is batch 1 exactly as persistResults builds it: fields and DebugInfo
	// both reporting the first batch alone.
	total := &ObjectExtractionResults{
		ResolvedUnknownTypeFallback: "thing",
		RejectedObjectTypeCounts:    map[string]int{"Personnel": 2},
		DebugInfo: JSON{
			"rejected_object_type_counts": map[string]int{"Personnel": 2},
			"unknown_type_fallback":       "thing",
		},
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
	if got := total.DebugInfo["rejected_object_type_counts"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("persisted debug_info counts = %v, want %v (the fold must reach the payload, not only the field)", got, want)
	}
	if got := total.DebugInfo["unknown_type_fallback"]; got != "thing" {
		t.Fatalf("persisted debug_info fallback = %v, want thing", got)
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

// TestAccumulateBatchResultsFirstResolvedFallbackWins pins which value the run
// reports when two batches resolved differently — the only way that happens is a
// policy edited mid-run, because persistResults re-resolves the fallback per
// batch. First-wins is deliberate: the run reports the rule its first batch
// acted on rather than whichever value was in force at the end.
func TestAccumulateBatchResultsFirstResolvedFallbackWins(t *testing.T) {
	total := &ObjectExtractionResults{ResolvedUnknownTypeFallback: "quarantine"}
	accumulateBatchResults(total, &ObjectExtractionResults{ResolvedUnknownTypeFallback: "thing"})
	if total.ResolvedUnknownTypeFallback != "quarantine" {
		t.Fatalf("resolved fallback = %q, want the first batch's quarantine", total.ResolvedUnknownTypeFallback)
	}
}

// TestSyncDebugInfoRunTotals pins the boundary of the payload rebuild: the keys
// backed by an accumulated field are overwritten from the fields, and the
// measurements with no accumulated counterpart are left alone (a proposed count
// with no column of its own, or a ratio, not a sum).
func TestSyncDebugInfoRunTotals(t *testing.T) {
	result := &ObjectExtractionResults{
		ObjectsCreated:              2,
		ObjectsMerged:               1,
		RelationshipsCreated:        4,
		TotalItems:                  5,
		DroppedObjects:              3,
		DroppedRelationships:        1,
		DroppedObjectTypes:          []string{"Personnel", "Aircraft"},
		Quarantined:                 3,
		ResolvedUnknownTypeFallback: "quarantine",
		RejectedObjectTypeCounts:    map[string]int{"Personnel": 2, "Aircraft": 1},
		DebugInfo: JSON{
			"entity_count":                99, // batch 1's proposed entities
			"relationship_count":          98, // batch 1's proposed relationships
			"orphan_rate":                 0.5,
			"objects_created":             0,
			"objects_merged":              0,
			"dropped_objects":             0,
			"dropped_object_types":        []string{},
			"dropped_relationships":       0,
			"quarantined":                 0,
			"unknown_type_fallback":       "",
			"rejected_object_type_counts": map[string]int{},
		},
	}
	syncDebugInfoRunTotals(result)

	want := map[string]any{
		"objects_created":             2,
		"entity_count":                5,
		"objects_merged":              1,
		"dropped_objects":             3,
		"dropped_object_types":        []string{"Personnel", "Aircraft"},
		"dropped_relationships":       1,
		"quarantined":                 3,
		"unknown_type_fallback":       "quarantine",
		"rejected_object_type_counts": map[string]int{"Personnel": 2, "Aircraft": 1},
	}
	for key, wantValue := range want {
		if got := result.DebugInfo[key]; !reflect.DeepEqual(got, wantValue) {
			t.Fatalf("debug_info[%q] = %v, want %v", key, got, wantValue)
		}
	}
	for key, wantValue := range map[string]any{"relationship_count": 98, "orphan_rate": 0.5} {
		if got := result.DebugInfo[key]; got != wantValue {
			t.Fatalf("debug_info[%q] = %v, want batch 1's value %v left untouched (residual defect, #1622)", key, got, wantValue)
		}
	}

	// A result with no payload must not grow keys it never had. That is the empty
	// result of a run whose batch loop produced nothing, not the agent-selected
	// path: that one builds its own non-nil payload and never folds.
	bare := &ObjectExtractionResults{}
	syncDebugInfoRunTotals(bare)
	if bare.DebugInfo != nil {
		t.Fatalf("sync must not invent a payload: %v", bare.DebugInfo)
	}
	syncDebugInfoRunTotals(nil) // must not panic
}

// TestAccumulateBatchResultsFoldsItemCounts is the regression for #1614: a
// multi-batch run persisted only the first batch's item counts, so the job row
// reported one chunk's items for the whole document.
func TestAccumulateBatchResultsFoldsItemCounts(t *testing.T) {
	total := &ObjectExtractionResults{
		TotalItems:      4,
		ProcessedItems:  4,
		SuccessfulItems: 3,
		FailedItems:     1,
	}
	accumulateBatchResults(total, &ObjectExtractionResults{
		TotalItems:      6,
		ProcessedItems:  6,
		SuccessfulItems: 5,
		FailedItems:     1,
	})
	accumulateBatchResults(total, &ObjectExtractionResults{
		TotalItems:      2,
		ProcessedItems:  2,
		SuccessfulItems: 0,
		FailedItems:     2,
	})

	if total.TotalItems != 12 || total.ProcessedItems != 12 {
		t.Fatalf("item counts not summed across batches: %+v", total)
	}
	if total.SuccessfulItems != 8 || total.FailedItems != 4 {
		t.Fatalf("successful/failed items not summed across batches: %+v", total)
	}
}

// TestAccumulateBatchResultsUnionsDiscoveredTypes is the other half of #1614:
// the document's extraction-history row rendered only the types found in the
// first batch, because DiscoveredTypes was never folded.
func TestAccumulateBatchResultsUnionsDiscoveredTypes(t *testing.T) {
	total := &ObjectExtractionResults{DiscoveredTypes: JSONArray{"Person", "Place"}}
	accumulateBatchResults(total, &ObjectExtractionResults{
		DiscoveredTypes: JSONArray{"Place", "Organization"},
	})
	accumulateBatchResults(total, &ObjectExtractionResults{
		DiscoveredTypes: JSONArray{"Person", "Event"},
	})

	want := JSONArray{"Person", "Place", "Organization", "Event"}
	if !reflect.DeepEqual(total.DiscoveredTypes, want) {
		t.Fatalf("DiscoveredTypes = %v, want %v (dedupe-union across batches)",
			total.DiscoveredTypes, want)
	}
}

// TestUnionUniqueKeepsFirstSeenOrderAndNil pins the helper's identity so a
// single-batch run does not reorder or nil out what persistResults produced.
func TestUnionUniqueKeepsFirstSeenOrderAndNil(t *testing.T) {
	if got := unionUnique([]string(nil), nil); got != nil {
		t.Fatalf("empty union = %v, want nil", got)
	}
	got := unionUnique([]string{"b"}, []string{"a", "b", "c", "a"})
	if want := []string{"b", "a", "c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("union = %v, want %v", got, want)
	}
}
