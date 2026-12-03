package mcp

import (
	"context"
	"testing"
)

// TestRunEvidenceCoverage pins the chunked-evidence rule (#1821): a file read in
// byte ranges is only covered once the recorded ranges reach every byte, and a
// range that starts past a gap never completes it.
func TestRunEvidenceCoverage(t *testing.T) {
	ctx := ContextWithNewToolResultCache(context.Background())
	const key = "githubapp:prdiff-file:owner/repo#7@sha:catalog.json"

	if RunHasEvidenceCoverage(ctx, key, 10) {
		t.Fatal("coverage reported for a key with no ranges")
	}

	MarkRunEvidenceRange(ctx, key, 5, 10)
	if RunHasEvidenceCoverage(ctx, key, 10) {
		t.Fatal("a trailing range alone must not cover the file")
	}

	MarkRunEvidenceRange(ctx, key, 0, 6)
	if !RunHasEvidenceCoverage(ctx, key, 10) {
		t.Fatal("overlapping ranges must cover the whole file")
	}

	// Adjacent, out-of-order ranges also cover: the merge sorts them.
	other := "other"
	MarkRunEvidenceRange(ctx, other, 4, 8)
	MarkRunEvidenceRange(ctx, other, 0, 4)
	if !RunHasEvidenceCoverage(ctx, other, 8) {
		t.Fatal("adjacent ranges must cover the whole file regardless of arrival order")
	}

	// Without a run cache nothing is observed: evidence is never assumed.
	if RunHasEvidenceCoverage(context.Background(), key, 10) {
		t.Fatal("coverage must be false when ctx carries no run cache")
	}
}

// TestRunEvidenceCoverageEmptyFile pins that a zero-byte file has no ranges to
// union and therefore needs the whole-file evidence mark explicitly.
func TestRunEvidenceCoverageEmptyFile(t *testing.T) {
	ctx := ContextWithNewToolResultCache(context.Background())
	if RunHasEvidenceCoverage(ctx, "empty", 0) {
		t.Fatal("a zero-byte file must not be covered without whole-file evidence")
	}
	MarkRunEvidence(ctx, "empty")
	if !RunHasEvidenceCoverage(ctx, "empty", 0) {
		t.Fatal("whole-file evidence must cover a zero-byte file")
	}
}

// TestRunEvidenceRangeIgnoresInvalidRanges pins that an inverted or empty range
// records nothing, so a caller bug cannot manufacture coverage.
func TestRunEvidenceRangeIgnoresInvalidRanges(t *testing.T) {
	ctx := ContextWithNewToolResultCache(context.Background())
	MarkRunEvidenceRange(ctx, "k", -1, 5)
	MarkRunEvidenceRange(ctx, "k", 5, 5)
	MarkRunEvidenceRange(ctx, "k", 6, 4)
	if RunHasEvidenceCoverage(ctx, "k", 5) {
		t.Fatal("invalid ranges must not cover anything")
	}
}

// TestRunEvidenceCoverageWholeFileSupersedesRanges pins that a file already
// certified by whole-file evidence stays covered when a later call records a
// non-covering range. The range union must not downgrade a complete read.
func TestRunEvidenceCoverageWholeFileSupersedesRanges(t *testing.T) {
	ctx := ContextWithNewToolResultCache(context.Background())
	const key = "both"
	MarkRunEvidenceRange(ctx, key, 0, 2)
	MarkRunEvidence(ctx, key)
	if !RunHasEvidenceCoverage(ctx, key, 10) {
		t.Fatal("whole-file evidence must satisfy coverage regardless of recorded ranges")
	}
	MarkRunEvidenceRange(ctx, key, 0, 1)
	if !RunHasEvidenceCoverage(ctx, key, 10) {
		t.Fatal("a later non-covering range must not downgrade whole-file evidence")
	}
}
