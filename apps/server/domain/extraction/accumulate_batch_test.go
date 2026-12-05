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
		SchemaViolations:     2,
	}
	accumulateBatchResults(total, batch)

	if total.SchemaViolations != 2 {
		t.Fatalf("schema violations not folded: %+v", total)
	}
	if total.DroppedObjects != 3 || total.DroppedRelationships != 1 {
		t.Fatalf("dropped counts not folded: %+v", total)
	}
	if len(total.DroppedObjectTypes) != 2 {
		t.Fatalf("dropped types not deduped: %v", total.DroppedObjectTypes)
	}
}

// TestAccumulateBatchResultsFoldsRejectedTypeCounts pins the 8.6 report across
// batches: the counts add (two batches proposing Personnel are two rejected
// entities, unlike DroppedObjectTypes which dedupes names), and the run-total
// rewrite lands in the payload MarkCompleted persists — the seam that made a
// field-only fold store batch 1's numbers for a chunked document.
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
	syncDebugInfoRunPayload(total) // the run's post-loop rewrites, after the fold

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

// TestAccumulateBatchResultsFirstResolvedFallbackWins pins the fold's rule for
// ResolvedUnknownTypeFallback: a total that already carries a value keeps it.
// Since #1626 the worker supplies a per-run constant (the policy is resolved once
// in processJob), so the two-different-values case below is not reachable from
// persistResults — the rule is pinned because the fold must not silently become
// last-wins for a caller that varies it, and because an empty total has to
// inherit the batch's value.
func TestAccumulateBatchResultsFirstResolvedFallbackWins(t *testing.T) {
	total := &ObjectExtractionResults{ResolvedUnknownTypeFallback: "quarantine"}
	accumulateBatchResults(total, &ObjectExtractionResults{ResolvedUnknownTypeFallback: "thing"})
	if total.ResolvedUnknownTypeFallback != "quarantine" {
		t.Fatalf("resolved fallback = %q, want the first batch's quarantine", total.ResolvedUnknownTypeFallback)
	}
}

// TestSyncDebugInfoRunTotals pins the boundary of this rewrite: keys backed by an
// accumulated field are overwritten from the fields, and the two
// proposed-measurement keys are left to syncDebugInfoProposedTotals — the sibling
// #1625 added, which the run applies in the same post-loop step (see
// TestSyncDebugInfoRunPayloadRebuildsEveryProposedKey).
func TestSyncDebugInfoRunTotals(t *testing.T) {
	result := &ObjectExtractionResults{
		ObjectsCreated:              2,
		ObjectsMerged:               1,
		RelationshipsCreated:        4,
		ProposedRelationships:       7,
		OrphanEntities:              2,
		TotalItems:                  5,
		DroppedObjects:              3,
		DroppedRelationships:        1,
		DroppedObjectTypes:          []string{"Personnel", "Aircraft"},
		Quarantined:                 3,
		SchemaViolations:            2,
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
		"schema_violations":           2,
		"unknown_type_fallback":       "quarantine",
		"rejected_object_type_counts": map[string]int{"Personnel": 2, "Aircraft": 1},
	}
	for key, wantValue := range want {
		if got := result.DebugInfo[key]; !reflect.DeepEqual(got, wantValue) {
			t.Fatalf("debug_info[%q] = %v, want %v", key, got, wantValue)
		}
	}
	// This function touches only its own keys: the proposed measurements are the
	// sibling rewrite's job, so they are still batch 1's value at this point.
	// TestSyncDebugInfoRunPayloadRebuildsEveryProposedKey pins that the run applies
	// both.
	if got := result.DebugInfo["relationship_count"]; got != 98 {
		t.Fatalf("debug_info[relationship_count] = %v, want batch 1's 98 left to syncDebugInfoProposedTotals", got)
	}
	if got := result.DebugInfo["orphan_rate"]; got != 0.5 {
		t.Fatalf("debug_info[orphan_rate] = %v, want batch 1's 0.5 left to syncDebugInfoProposedTotals", got)
	}

	// A result with no payload must not grow keys it never had. That is the empty
	// result of a run whose batch loop produced nothing, not the agent-selected
	// path: that one builds its own non-nil payload and never folds.
	bare := &ObjectExtractionResults{}
	syncDebugInfoRunPayload(bare)
	if bare.DebugInfo != nil {
		t.Fatalf("sync must not invent a payload: %v", bare.DebugInfo)
	}
	syncDebugInfoRunPayload(nil) // must not panic
}

// TestSyncDebugInfoRunPayloadRebuildsEveryProposedKey pins the step
// processSingleJob runs once after the batch loop: entity_count is rebuilt here
// from the folded TotalItems (8.6), and relationship_count / orphan_rate come
// from the sibling rewrite #1625 added. Dropping either half leaves one proposed
// key at the last batch's value, so this fails if the pair stops being applied
// together.
func TestSyncDebugInfoRunPayloadRebuildsEveryProposedKey(t *testing.T) {
	result := &ObjectExtractionResults{
		ProposedRelationships: 7,
		OrphanEntities:        2,
		TotalItems:            5,
		DebugInfo: JSON{
			"entity_count":       99,  // last batch's proposed entities
			"relationship_count": 98,  // last batch's proposed relationships
			"orphan_rate":        0.5, // last batch's rate
		},
	}
	syncDebugInfoRunPayload(result)

	want := map[string]any{
		"entity_count":       5,   // folded TotalItems
		"relationship_count": 7,   // folded ProposedRelationships
		"orphan_rate":        0.4, // folded OrphanEntities over TotalItems
	}
	for key, wantValue := range want {
		if got := result.DebugInfo[key]; got != wantValue {
			t.Fatalf("debug_info[%q] = %v, want %v (both rewrites must run)", key, got, wantValue)
		}
	}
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
