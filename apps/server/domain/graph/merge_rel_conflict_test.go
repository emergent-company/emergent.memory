package graph

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sourceStamp is a minimal `_sources` entry carrying a recency stamp, the only
// signal the newest/reconcile strategies can read for a relationship (which has
// no producing extraction job id).
func sourceStamp(extractedAt string) []any {
	return []any{map[string]any{
		"document_id":  uuid.NewString(),
		"extracted_at": extractedAt,
	}}
}

// TestResolveRelationshipConflictEnrich pins the default strategy: the target
// wins a shared key, source-only keys are added, and the conflict resolves
// rather than being dropped (the #2042 silent no-op).
func TestResolveRelationshipConflictEnrich(t *testing.T) {
	svc := &Service{}
	src := map[string]any{"confidence": "low", "src_only": "s"}
	tgt := map[string]any{"confidence": "high", "tgt_only": "t"}

	for _, strategy := range []string{"enrich", ""} {
		merged, resolution, ok := svc.resolveRelationshipConflict(context.Background(), strategy, src, tgt)
		require.True(t, ok, "enrich must resolve the conflict (strategy %q)", strategy)
		assert.Equal(t, "enriched", resolution)
		assert.Equal(t, "high", merged["confidence"], "target wins a shared key under enrich")
		assert.Equal(t, "s", merged["src_only"])
		assert.Equal(t, "t", merged["tgt_only"])
	}
}

// TestResolveRelationshipConflictOverwrite pins the source-wins strategy.
func TestResolveRelationshipConflictOverwrite(t *testing.T) {
	svc := &Service{}
	src := map[string]any{"confidence": "low", "src_only": "s"}
	tgt := map[string]any{"confidence": "high", "tgt_only": "t"}

	merged, resolution, ok := svc.resolveRelationshipConflict(context.Background(), "overwrite", src, tgt)
	require.True(t, ok)
	assert.Equal(t, "overwritten", resolution)
	assert.Equal(t, "low", merged["confidence"], "source wins a shared key under overwrite")
	assert.Equal(t, "s", merged["src_only"])
	assert.Equal(t, "t", merged["tgt_only"])
}

// TestResolveRelationshipConflictNewest pins deterministic newest-wins: the
// newer side takes the conflicting key, and an undeterminable recency (a tie)
// is left for review rather than guessed.
func TestResolveRelationshipConflictNewest(t *testing.T) {
	svc := &Service{}
	ctx := context.Background()

	srcOlder := map[string]any{
		"confidence": "low",
		"_sources":   sourceStamp("2024-01-01T00:00:00Z"),
	}
	tgtNewer := map[string]any{
		"confidence": "high",
		"_sources":   sourceStamp("2024-01-02T00:00:00Z"),
	}

	merged, resolution, ok := svc.resolveRelationshipConflict(ctx, "newest", srcOlder, tgtNewer)
	require.True(t, ok)
	assert.Equal(t, "newest_target", resolution)
	assert.Equal(t, "high", merged["confidence"])

	merged, resolution, ok = svc.resolveRelationshipConflict(ctx, "newest", tgtNewer, srcOlder)
	require.True(t, ok)
	assert.Equal(t, "newest_source", resolution)
	assert.Equal(t, "high", merged["confidence"])

	tied := map[string]any{
		"confidence": "high",
		"_sources":   sourceStamp("2024-01-01T00:00:00Z"),
	}
	_, resolution, ok = svc.resolveRelationshipConflict(ctx, "newest", srcOlder, tied)
	assert.False(t, ok, "a tie must be left for review, not resolved arbitrarily")
	assert.Equal(t, "skipped", resolution)

	// No recency signal at all is another tie.
	_, resolution, ok = svc.resolveRelationshipConflict(ctx, "newest",
		map[string]any{"confidence": "low"},
		map[string]any{"confidence": "high"})
	assert.False(t, ok)
	assert.Equal(t, "skipped", resolution)
}

// TestResolveRelationshipConflictReconcile pins the deterministic-first
// reconcile strategy for relationships: no residual after normalisation writes
// the deterministic result; a genuine residual falls back to newest-wins; an
// undeterminable residual is left for review.
func TestResolveRelationshipConflictReconcile(t *testing.T) {
	svc := &Service{}
	ctx := context.Background()

	// Case/whitespace-only drift normalises away: no residual.
	srcClean := map[string]any{"role": "Data processor"}
	tgtClean := map[string]any{"role": "data  processor"}
	merged, resolution, ok := svc.resolveRelationshipConflict(ctx, "reconcile", srcClean, tgtClean)
	require.True(t, ok)
	assert.Equal(t, "reconciled", resolution)
	assert.Equal(t, "data  processor", merged["role"], "target wins the deterministic tie")

	// A genuine residual with determinable recency falls back to newest.
	srcNewer := map[string]any{
		"role":     "Masseuse and musician",
		"_sources": sourceStamp("2024-01-02T00:00:00Z"),
	}
	tgtOlder := map[string]any{
		"role":     "Masseuse",
		"_sources": sourceStamp("2024-01-01T00:00:00Z"),
	}
	merged, resolution, ok = svc.resolveRelationshipConflict(ctx, "reconcile", srcNewer, tgtOlder)
	require.True(t, ok)
	assert.Equal(t, "reconcile_fallback_newest", resolution)
	assert.Equal(t, "Masseuse and musician", merged["role"])

	// A genuine residual with no determinable recency is left for review.
	_, resolution, ok = svc.resolveRelationshipConflict(ctx, "reconcile",
		map[string]any{"role": "Masseuse and musician"},
		map[string]any{"role": "Masseuse"})
	assert.False(t, ok)
	assert.Equal(t, "skipped", resolution)
}

// TestRelationshipConflictResolutionLabels pins the labels the merge plan shows
// and which of them leave the edge on the source branch: preserve_target and
// block never write, while the resolving strategies do.
func TestRelationshipConflictResolutionLabels(t *testing.T) {
	svc := &Service{}
	ctx := context.Background()
	src := map[string]any{"confidence": "low"}
	tgt := map[string]any{"confidence": "high"}

	cases := []struct {
		strategy   string
		resolution string
		resolvable bool
	}{
		{"enrich", "enriched", true},
		{"overwrite", "overwritten", true},
		{"preserve_target", "skipped", false},
		{"block", "", false},
	}
	for _, tc := range cases {
		got, ok := svc.relationshipConflictResolution(ctx, tc.strategy, src, tgt)
		assert.Equal(t, tc.resolution, got, "strategy %q", tc.strategy)
		assert.Equal(t, tc.resolvable, ok, "strategy %q", tc.strategy)
	}
}

// TestResolveRelationshipConflictNonResolvingStrategies pins the two strategies
// that must never write a relationship version: preserve_target keeps the target
// head as-is, and block applies nothing at all. It calls the resolver directly,
// not just the label helper: when the resolver lacked these cases it fell
// through to the enrich default, so a "partial" merge wrote the source's
// properties onto the target head and reported the conflict as enriched while
// the plan had labelled it skipped (#2090).
func TestResolveRelationshipConflictNonResolvingStrategies(t *testing.T) {
	svc := &Service{}
	ctx := context.Background()
	src := map[string]any{"confidence": "low", "src_only": "s"}
	tgt := map[string]any{"confidence": "high"}

	cases := []struct {
		strategy   string
		resolution string
	}{
		{"preserve_target", "skipped"},
		{"block", ""},
	}
	for _, tc := range cases {
		merged, resolution, ok := svc.resolveRelationshipConflict(ctx, tc.strategy, src, tgt)
		assert.False(t, ok, "strategy %q must not resolve the conflict", tc.strategy)
		assert.Nil(t, merged, "strategy %q must not produce properties to write", tc.strategy)
		assert.Equal(t, tc.resolution, resolution, "strategy %q", tc.strategy)

		// The plan's label and the applied behaviour must not drift apart.
		label, resolvable := svc.relationshipConflictResolution(ctx, tc.strategy, src, tgt)
		assert.Equal(t, resolution, label, "label and resolver must agree for %q", tc.strategy)
		assert.Equal(t, ok, resolvable, "label and resolver must agree for %q", tc.strategy)
	}
}
