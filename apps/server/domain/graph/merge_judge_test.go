package graph

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeMergeJudge struct {
	verdict MergeJudgeVerdict
	err     error
	calls   int
	lastReq MergeJudgeRequest
}

func (f *fakeMergeJudge) JudgeSameEntity(_ context.Context, req MergeJudgeRequest) (MergeJudgeVerdict, error) {
	f.calls++
	f.lastReq = req
	return f.verdict, f.err
}

func newJudgeTestService(j MergeJudge) *Service {
	return &Service{
		mergeJudge: j,
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func similarPair() (*BranchMergeObjectSummary, map[uuid.UUID]*BranchObjectHead, map[uuid.UUID]*BranchObjectHead) {
	srcCID, tgtCID := uuid.New(), uuid.New()
	srcName := "Acme Corp"
	src := &BranchObjectHead{
		CanonicalID: srcCID,
		ID:          uuid.New(),
		Type:        "Organization",
		Name:        &srcName,
		Properties: map[string]any{
			"name":        "Acme Corp",
			"description": "A supplier",
			"_sources":    []any{"internal provenance"},
		},
	}
	tgtName := "ACME Corporation"
	tgt := &BranchObjectHead{
		CanonicalID: tgtCID,
		ID:          uuid.New(),
		Type:        "Organization",
		Name:        &tgtName,
		Properties:  map[string]any{"name": "ACME Corporation", "hq": "Berlin"},
	}
	sum := &BranchMergeObjectSummary{
		CanonicalID:       srcCID,
		Status:            "similar",
		SimilarTargetID:   &tgtCID,
		SimilarTargetName: tgtName,
		SimilarityScore:   0.94,
	}
	return sum, map[uuid.UUID]*BranchObjectHead{srcCID: src}, map[uuid.UUID]*BranchObjectHead{tgtCID: tgt}
}

// TestMergeJudgeAbsorbsConfidentSameEntity pins the merge-step contract: a
// confident "same entity" verdict keeps the pair classified as "similar" but
// overrides the preset's suggest-only action, so the automatic merge absorbs
// the duplicate instead of parking it for a reviewer nobody runs.
func TestMergeJudgeAbsorbsConfidentSameEntity(t *testing.T) {
	sum, sources, targets := similarPair()
	judge := &fakeMergeJudge{verdict: MergeJudgeVerdict{
		SameEntity:       true,
		Confidence:       0.91,
		PreferredVersion: "target",
		Model:            "decision-model-1",
	}}
	svc := newJudgeTestService(judge)

	calls, same, distinct := svc.judgeSimilarObjects(
		context.Background(), uuid.New(), DefaultMergeJudgeThreshold, 10,
		[]*BranchMergeObjectSummary{sum}, sources, targets)

	require.Equal(t, 1, calls)
	require.Equal(t, 1, same)
	require.Equal(t, 0, distinct)
	require.Equal(t, "similar", sum.Status, "a same-entity pair is still absorbed by the similar path")
	require.NotNil(t, sum.JudgeVerdict)
	assert.True(t, sum.JudgeVerdict.Decided)
	assert.Equal(t, "decision-model-1", sum.JudgeVerdict.Model)

	// Target is authoritative: enrich only fills empty source keys, overriding
	// the preset's suggest-only action.
	assert.Equal(t, "enrich", similarityActionForSummary(sum, "suggest"))
	assert.Equal(t, "enrich", similarityActionForSummary(sum, ""))

	// The judge sees the distinguishing facts, not internal provenance.
	assert.Equal(t, "Acme Corp", judge.lastReq.Source.Name)
	assert.Equal(t, "Organization", judge.lastReq.Source.Type)
	assert.NotContains(t, judge.lastReq.Source.Properties, "_sources")
	assert.Equal(t, "A supplier", judge.lastReq.Source.Description)
}

// TestMergeJudgeSourcePreferenceWins pins the "which version holds?" half of
// the contract: a source-preferred verdict maps onto the existing source-wins
// property policy, so a correction is not lost to target-wins enrichment.
func TestMergeJudgeSourcePreferenceWins(t *testing.T) {
	sum, sources, targets := similarPair()
	svc := newJudgeTestService(&fakeMergeJudge{verdict: MergeJudgeVerdict{
		SameEntity:       true,
		Confidence:       0.88,
		PreferredVersion: "source",
	}})

	_, _, distinct := svc.judgeSimilarObjects(
		context.Background(), uuid.New(), DefaultMergeJudgeThreshold, 10,
		[]*BranchMergeObjectSummary{sum}, sources, targets)

	require.Equal(t, 0, distinct)
	assert.Equal(t, "mine", similarityActionForSummary(sum, "suggest"))
}

// TestMergeJudgeDistinctPairBecomesAddition pins the other half of the
// duplicate problem: a confident "different entities" answer must not stay
// parked as a similarity suggestion, because two genuinely similar siblings
// are a legitimate graph shape. It becomes an ordinary addition.
func TestMergeJudgeDistinctPairBecomesAddition(t *testing.T) {
	sum, sources, targets := similarPair()
	svc := newJudgeTestService(&fakeMergeJudge{verdict: MergeJudgeVerdict{
		SameEntity: false,
		Confidence: 0.93,
	}})

	calls, same, distinct := svc.judgeSimilarObjects(
		context.Background(), uuid.New(), DefaultMergeJudgeThreshold, 10,
		[]*BranchMergeObjectSummary{sum}, sources, targets)

	require.Equal(t, 1, calls)
	require.Equal(t, 0, same)
	require.Equal(t, 1, distinct)
	assert.Equal(t, "added", sum.Status)
	assert.Empty(t, sum.Resolution)
	require.NotNil(t, sum.JudgeVerdict)
	assert.False(t, sum.JudgeVerdict.SameEntity)
	assert.True(t, sum.JudgeVerdict.Decided)
	// The similarity fields stay as the fresh-probe evidence.
	require.NotNil(t, sum.SimilarTargetID)
	assert.InDelta(t, 0.94, sum.SimilarityScore, 1e-6)
}

// TestMergeJudgeLowConfidenceChangesNothing pins the threshold: a calibrated
// answer below it is recorded but no action is taken, so the preset still
// leaves the pair for review.
func TestMergeJudgeLowConfidenceChangesNothing(t *testing.T) {
	for _, sameEntity := range []bool{true, false} {
		sum, sources, targets := similarPair()
		svc := newJudgeTestService(&fakeMergeJudge{verdict: MergeJudgeVerdict{
			SameEntity: sameEntity,
			Confidence: 0.5,
		}})

		calls, same, distinct := svc.judgeSimilarObjects(
			context.Background(), uuid.New(), DefaultMergeJudgeThreshold, 10,
			[]*BranchMergeObjectSummary{sum}, sources, targets)

		require.Equal(t, 1, calls)
		assert.Zero(t, same)
		assert.Zero(t, distinct)
		assert.Equal(t, "similar", sum.Status)
		require.NotNil(t, sum.JudgeVerdict)
		assert.False(t, sum.JudgeVerdict.Decided)
		assert.Equal(t, "suggest", similarityActionForSummary(sum, "suggest"))
	}
}

// TestMergeJudgeErrorLeavesPairForReview pins fail-open behaviour: a provider
// outage or malformed answer must never fail or stall a merge.
func TestMergeJudgeErrorLeavesPairForReview(t *testing.T) {
	sum, sources, targets := similarPair()
	svc := newJudgeTestService(&fakeMergeJudge{err: errors.New("provider down")})

	calls, same, distinct := svc.judgeSimilarObjects(
		context.Background(), uuid.New(), DefaultMergeJudgeThreshold, 10,
		[]*BranchMergeObjectSummary{sum}, sources, targets)

	require.Equal(t, 1, calls)
	assert.Zero(t, same)
	assert.Zero(t, distinct)
	assert.Equal(t, "similar", sum.Status)
	assert.Nil(t, sum.JudgeVerdict)
}

// TestMergeJudgeCapAndDisabled pins the two spend guards: no judge means no
// calls, and a per-run cap stops further calls even when candidates remain.
func TestMergeJudgeCapAndDisabled(t *testing.T) {
	t.Run("nil judge", func(t *testing.T) {
		sum, sources, targets := similarPair()
		svc := newJudgeTestService(nil)
		calls, same, distinct := svc.judgeSimilarObjects(
			context.Background(), uuid.New(), DefaultMergeJudgeThreshold, 10,
			[]*BranchMergeObjectSummary{sum}, sources, targets)
		assert.Zero(t, calls)
		assert.Zero(t, same)
		assert.Zero(t, distinct)
	})

	t.Run("per-run cap", func(t *testing.T) {
		first, sources, targets := similarPair()
		second, s2, t2 := similarPair()
		for k, v := range s2 {
			sources[k] = v
		}
		for k, v := range t2 {
			targets[k] = v
		}
		judge := &fakeMergeJudge{verdict: MergeJudgeVerdict{SameEntity: true, Confidence: 0.9}}
		svc := newJudgeTestService(judge)

		calls, _, _ := svc.judgeSimilarObjects(
			context.Background(), uuid.New(), DefaultMergeJudgeThreshold, 1,
			[]*BranchMergeObjectSummary{first, second}, sources, targets)

		assert.Equal(t, 1, calls)
		assert.Equal(t, 1, judge.calls)
		assert.Nil(t, second.JudgeVerdict, "the capped-out pair is left untouched")
	})
}

// TestDistinctVerdictNeverMapsToSameEntityAction is a documentation test for
// the contract: a false verdict must never map to an absorb action.
func TestDistinctVerdictNeverMapsToSameEntityAction(t *testing.T) {
	sum := &BranchMergeObjectSummary{Status: "added"}
	applyMergeJudgeVerdict(sum, MergeJudgeVerdict{SameEntity: false, Confidence: 0.99}, 0.85)
	assert.Equal(t, "suggest", similarityActionForSummary(sum, "suggest"))
}
