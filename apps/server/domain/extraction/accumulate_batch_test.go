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
