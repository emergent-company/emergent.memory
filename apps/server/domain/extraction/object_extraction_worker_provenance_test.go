package extraction

import (
	"testing"
	"time"
)

// TestBuildSourcesArrayKeepsSubSecondPrecision pins #1838: a backfill enqueues a
// whole slice of extraction jobs within the same second, so `extracted_at` must
// keep the job's sub-second created_at. Second granularity made every job in the
// slice stamp the same value, which the merge recency comparison read as a tie
// and left the branch stranded.
func TestBuildSourcesArrayKeepsSubSecondPrecision(t *testing.T) {
	doc := "doc-1"
	base := time.Date(2026, 12, 2, 18, 35, 3, 123456000, time.UTC)

	arr := buildSourcesArray(&ObjectExtractionJob{ID: "job-a", SourceID: &doc, CreatedAt: base}, 3)
	if len(arr) != 1 {
		t.Fatalf("buildSourcesArray returned %d entries, want 1", len(arr))
	}
	entry, ok := arr[0].(map[string]any)
	if !ok {
		t.Fatalf("buildSourcesArray entry is %T, want map[string]any", arr[0])
	}
	got, _ := entry["extracted_at"].(string)
	const want = "2026-12-02T18:35:03.123456Z"
	if got != want {
		t.Fatalf("extracted_at = %q, want %q (sub-second precision must survive)", got, want)
	}

	// Existing readers parse `extracted_at` with RFC 3339, which accepts the
	// fractional-second form, so the stamped value stays backward compatible.
	parsed, err := time.Parse(time.RFC3339, got)
	if err != nil {
		t.Fatalf("RFC 3339 parse of stamped extracted_at %q failed: %v", got, err)
	}
	if !parsed.Equal(base) {
		t.Fatalf("parsed extracted_at = %v, want %v", parsed, base)
	}

	// Two jobs enqueued in the same second must produce distinguishable stamps.
	second := time.Date(2026, 12, 2, 18, 35, 3, 123457000, time.UTC)
	entry2 := buildSourcesArray(&ObjectExtractionJob{ID: "job-b", SourceID: &doc, CreatedAt: second}, 3)[0].(map[string]any)
	if entry2["extracted_at"] == entry["extracted_at"] {
		t.Fatalf("jobs enqueued %v apart stamped identical extracted_at %q", second.Sub(base), entry["extracted_at"])
	}
}

// TestBuildSourcesArrayNoDocumentSource pins the guard: a job without a resolved
// source document stamps no provenance at all.
func TestBuildSourcesArrayNoDocumentSource(t *testing.T) {
	if got := buildSourcesArray(&ObjectExtractionJob{ID: "job-a", CreatedAt: time.Now()}, 0); got != nil {
		t.Fatalf("buildSourcesArray without SourceID = %v, want nil", got)
	}
}
