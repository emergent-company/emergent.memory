package graph_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/emergent-company/emergent.memory/domain/graph"
)

// simVec768 builds a pgvector literal of 768 dimensions with 1.0 at the given
// positions. Two such vectors have cosine similarity
// len(intersection)/sqrt(len(a)*len(b)), which lets a test pin a score.
func simVec768(dims ...int) string {
	vals := make([]string, 768)
	for i := range vals {
		vals[i] = "0"
	}
	for _, d := range dims {
		vals[d] = "1"
	}
	return "[" + strings.Join(vals, ",") + "]"
}

// simDims returns dims [n, m) as a slice.
func simDims(from, to int) []int {
	out := make([]int, 0, to-from)
	for i := from; i < to; i++ {
		out = append(out, i)
	}
	return out
}

// setHeadEmbedding writes embedding_v2 on one object's live main-graph head, so
// band-3 discovery can see it without an embedding worker.
func setHeadEmbedding(t *testing.T, ctx context.Context, db bun.IDB, pid, canonical uuid.UUID, vec string) {
	t.Helper()
	res, err := db.NewRaw(`
		UPDATE kb.graph_objects
		SET embedding_v2 = ?::vector, embedding_updated_at = now()
		WHERE project_id = ? AND canonical_id = ?
		  AND branch_id IS NULL AND supersedes_id IS NULL AND deleted_at IS NULL`,
		vec, pid, canonical).Exec(ctx)
	require.NoError(t, err)
	n, err := res.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), n, "exactly one live head must receive the embedding")
}

// similarDiscovery is the band-3 run configuration the tests use.
func similarDiscovery() graph.ConsolidationDiscoveryOptions {
	return graph.ConsolidationDiscoveryOptions{
		Similarity: graph.ConsolidationSimilarityOptions{Enabled: true},
	}
}

// TestConsolidationSimilarDiscoveryIsSameTypeLexicalAndIdempotent pins the band-3
// rules: near-duplicate names of one type with close embeddings and a shared
// lexical shape are proposed with their score; a same-type name that is close in
// embedding space but lexically unrelated is not; a different type is not; and a
// second run writes nothing.
func TestConsolidationSimilarDiscoveryIsSameTypeLexicalAndIdempotent(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_similar")

	ignis := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner", "Ignis", nil)
	ignisBurner := seedObject(t, ctx, svc, pid, "Burner", "ignis-burner-long", "Ignis Burner", nil)
	// Same type and an identical vector, but nothing lexical in common: the
	// prefilter keeps it out of the queue.
	furnace := seedObject(t, ctx, svc, pid, "Burner", "furnace", "Furnace", nil)
	// Lexically and vectorially close, but a different type: band 3 is
	// same-type only, and exact cross-type is band 2's job.
	brand := seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-brand", "Ignis Brand", nil)

	setHeadEmbedding(t, ctx, db, pid, ignis, simVec768(simDims(0, 10)...))
	setHeadEmbedding(t, ctx, db, pid, ignisBurner, simVec768(append(simDims(0, 9), 10)...))
	setHeadEmbedding(t, ctx, db, pid, furnace, simVec768(simDims(0, 10)...))
	setHeadEmbedding(t, ctx, db, pid, brand, simVec768(simDims(0, 10)...))

	res, err := svc.DiscoverConsolidationPairs(ctx, pid, similarDiscovery())
	require.NoError(t, err)
	require.Zero(t, res.PairsProposedExact, "no exact duplicate names exist in this fixture")
	require.Equal(t, 1, res.PairsProposedSimilar, "only the Burner near-duplicate pair qualifies")
	require.Equal(t, 1, res.PairsProposed)

	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, graph.ConsolidationBandSimilarSameType)
	require.NoError(t, err)
	require.Len(t, page.Pairs, 1)
	pair := page.Pairs[0]
	require.Equal(t, graph.ConsolidationBandSimilarSameType, pair.Band)
	require.NotNil(t, pair.Similarity, "band 3 must carry the score it was judged on")
	require.InDelta(t, 0.9, float64(*pair.Similarity), 0.001)
	names := []string{pair.AName, pair.BName}
	require.ElementsMatch(t, []string{"Ignis", "Ignis Burner"}, names)
	require.NotContains(t, names, "Furnace", "a lexically unrelated name must be filtered out")
	require.NotContains(t, names, "Ignis Brand", "near-duplicates are same-type only")

	// Idempotent: unchanged heads and scores write nothing.
	res, err = svc.DiscoverConsolidationPairs(ctx, pid, similarDiscovery())
	require.NoError(t, err)
	require.Zero(t, res.PairsProposed, "a second band-3 run must be idempotent")
	page, err = svc.ListConsolidationPairs(ctx, pid, "", 0, graph.ConsolidationBandSimilarSameType)
	require.NoError(t, err)
	require.Len(t, page.Pairs, 1, "no pair may be duplicated by a second run")
}

// TestConsolidationSimilarDiscoveryYieldsToExactBands pins the budget rule: with
// max_pairs=1 a run that has an exact duplicate to propose must spend it there,
// and band 3 only gets what the exact bands left.
func TestConsolidationSimilarDiscoveryYieldsToExactBands(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_similar_budget")

	seedObject(t, ctx, svc, pid, "Burner", "ignis-brand", "Ignis", nil)
	seedObject(t, ctx, svc, pid, "ProductBrand", "ignis-line", "Ignis", nil)

	widget := seedObject(t, ctx, svc, pid, "Part", "widget", "Widget", nil)
	widgetPro := seedObject(t, ctx, svc, pid, "Part", "widget-pro", "Widget Pro", nil)
	setHeadEmbedding(t, ctx, db, pid, widget, simVec768(simDims(0, 10)...))
	setHeadEmbedding(t, ctx, db, pid, widgetPro, simVec768(append(simDims(0, 9), 10)...))

	opts := similarDiscovery()
	opts.MaxPairs = 1

	res, err := svc.DiscoverConsolidationPairs(ctx, pid, opts)
	require.NoError(t, err)
	require.Equal(t, 1, res.PairsProposedExact, "the exact cross-type pair wins the only slot")
	require.Zero(t, res.PairsProposedSimilar, "band 3 must not crowd the exact bands out")

	// The exact pair is already proposed, so the next capped run has budget for
	// band 3.
	res, err = svc.DiscoverConsolidationPairs(ctx, pid, opts)
	require.NoError(t, err)
	require.Zero(t, res.PairsProposedExact, "the exact pair is unchanged")
	require.Equal(t, 1, res.PairsProposedSimilar)

	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, page.Pairs, 2)
}

// TestConsolidationSimilarDistinctSuppressesUntilHeadAdvances pins the negative
// verdict lifecycle for band 3 with the same rule as the exact bands: a
// `distinct` pair stays out while both heads are unchanged and reopens when one
// gains a version.
func TestConsolidationSimilarDistinctSuppressesUntilHeadAdvances(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_similar_distinct")

	widget := seedObject(t, ctx, svc, pid, "Part", "widget", "Widget", nil)
	widgetPro := seedObject(t, ctx, svc, pid, "Part", "widget-pro", "Widget Pro", nil)
	setHeadEmbedding(t, ctx, db, pid, widget, simVec768(simDims(0, 10)...))
	setHeadEmbedding(t, ctx, db, pid, widgetPro, simVec768(append(simDims(0, 9), 10)...))

	res, err := svc.DiscoverConsolidationPairs(ctx, pid, similarDiscovery())
	require.NoError(t, err)
	require.Equal(t, 1, res.PairsProposedSimilar)

	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, graph.ConsolidationBandSimilarSameType)
	require.NoError(t, err)
	require.Len(t, page.Pairs, 1)
	pairID := page.Pairs[0].ID

	_, err = svc.DecideConsolidationPair(ctx, pid, pairID, graph.ConsolidationStatusDistinct,
		"one part and its variant", "test")
	require.NoError(t, err)

	res, err = svc.DiscoverConsolidationPairs(ctx, pid, similarDiscovery())
	require.NoError(t, err)
	require.Zero(t, res.PairsProposedSimilar, "unchanged heads must not reopen a distinct band-3 pair")
	empty, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Empty(t, empty.Pairs)

	// A new version on one side is new evidence: the pair reopens, keeping its
	// identity.
	_, err = svc.Patch(ctx, pid, widgetPro, &graph.PatchGraphObjectRequest{
		Properties: map[string]any{"described_by": "a second document"},
	}, nil)
	require.NoError(t, err)
	setHeadEmbedding(t, ctx, db, pid, widgetPro, simVec768(append(simDims(0, 9), 10)...))

	res, err = svc.DiscoverConsolidationPairs(ctx, pid, similarDiscovery())
	require.NoError(t, err)
	require.Equal(t, 1, res.PairsProposedSimilar, "a head advance must reopen the pair")
	reopened, err := svc.ListConsolidationPairs(ctx, pid, "", 0, graph.ConsolidationBandSimilarSameType)
	require.NoError(t, err)
	require.Len(t, reopened.Pairs, 1)
	require.Equal(t, pairID, reopened.Pairs[0].ID)
}

// TestConsolidationSimilarQueueOrdersByScore pins the queue contract for band 3:
// the page is ordered by descending similarity and the cursor walks it without
// replaying or skipping a pair.
func TestConsolidationSimilarQueueOrdersByScore(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_similar_order")

	// Three independent same-type pairs with scores 0.99, 0.95 and 0.90. Each
	// type holds exactly its own pair, so no cross-pair candidates exist.
	type pairSpec struct {
		typ, nameA, nameB string
		overlap           int
	}
	specs := []pairSpec{
		{typ: "AlphaType", nameA: "Alpha", nameB: "Alpha One", overlap: 99},
		{typ: "BravoType", nameA: "Bravo", nameB: "Bravo One", overlap: 95},
		{typ: "CharlieType", nameA: "Charlie", nameB: "Charlie One", overlap: 90},
	}
	// Base vector: 100 ones over dims [0,100); the second side shares `overlap`
	// of them and is filled with distinct dims, so cosine similarity is
	// overlap/100.
	base := simDims(0, 100)
	for i, spec := range specs {
		a := seedObject(t, ctx, svc, pid, spec.typ, strings.ToLower(spec.nameA)+"-a", spec.nameA, nil)
		b := seedObject(t, ctx, svc, pid, spec.typ, strings.ToLower(spec.nameB)+"-b", spec.nameB, nil)
		setHeadEmbedding(t, ctx, db, pid, a, simVec768(base...))
		extra := make([]int, 0, spec.overlap)
		extra = append(extra, base[:spec.overlap]...)
		for j := 0; j < 100-spec.overlap; j++ {
			extra = append(extra, 200+i*20+j)
		}
		setHeadEmbedding(t, ctx, db, pid, b, simVec768(extra...))
	}

	res, err := svc.DiscoverConsolidationPairs(ctx, pid, similarDiscovery())
	require.NoError(t, err)
	require.Equal(t, 3, res.PairsProposedSimilar)

	first, err := svc.ListConsolidationPairs(ctx, pid, "", 2, graph.ConsolidationBandSimilarSameType)
	require.NoError(t, err)
	require.Len(t, first.Pairs, 2)
	require.NotEmpty(t, first.NextCursor)
	second, err := svc.ListConsolidationPairs(ctx, pid, first.NextCursor, 2, graph.ConsolidationBandSimilarSameType)
	require.NoError(t, err)
	require.Len(t, second.Pairs, 1)
	require.Empty(t, second.NextCursor)

	all := append(append([]graph.ConsolidationPairView{}, first.Pairs...), second.Pairs...)
	require.Len(t, all, 3)
	last := float32(1)
	for _, p := range all {
		require.NotNil(t, p.Similarity)
		require.LessOrEqual(t, float64(*p.Similarity), float64(last), "band-3 queue must be ordered by similarity desc")
		last = *p.Similarity
	}
	require.InDelta(t, 0.99, float64(*all[0].Similarity), 0.001)
	require.InDelta(t, 0.90, float64(*all[2].Similarity), 0.001)
}

// TestConsolidationSimilarDiscoveryWalksAnchorsAcrossRuns pins the sweep
// watermark: with an anchor budget smaller than the corpus, each run examines the
// next slice of canonical ids (so the tail is reached), and once the sweep wraps a
// further run changes nothing.
func TestConsolidationSimilarDiscoveryWalksAnchorsAcrossRuns(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_similar_walk")

	// Three same-type pairs with an identical 0.9 score.
	for _, typ := range []string{"AlphaType", "BravoType", "CharlieType"} {
		slug := strings.ToLower(typ)
		a := seedObject(t, ctx, svc, pid, typ, slug+"-one", typ+" one", nil)
		b := seedObject(t, ctx, svc, pid, typ, slug+"-two", typ+" two", nil)
		setHeadEmbedding(t, ctx, db, pid, a, simVec768(simDims(0, 10)...))
		setHeadEmbedding(t, ctx, db, pid, b, simVec768(append(simDims(0, 9), 10)...))
	}

	opts := graph.ConsolidationDiscoveryOptions{
		Similarity: graph.ConsolidationSimilarityOptions{Enabled: true, MaxAnchors: 2},
	}

	// Six embedded anchors, two per run: three runs cover the corpus.
	total := 0
	for run := 1; run <= 3; run++ {
		res, err := svc.DiscoverConsolidationPairs(ctx, pid, opts)
		require.NoError(t, err)
		total += res.PairsProposedSimilar
	}
	require.Equal(t, 3, total, "the bounded walk must reach every pair across runs")

	// The fourth run starts past the last anchor and finds nothing, resetting the
	// watermark for the next sweep.
	res, err := svc.DiscoverConsolidationPairs(ctx, pid, opts)
	require.NoError(t, err)
	require.Zero(t, res.PairsProposedSimilar)
}

// TestConsolidationSimilarDiscoveryDoesNotDowngradeExactPair pins the band
// precedence on the queue side: a pair the exact bands already own keeps its
// band and its decision even when the same two objects also pass the band-3
// vectors.
func TestConsolidationSimilarDiscoveryDoesNotDowngradeExactPair(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_similar_downgrade")

	plantA := seedObject(t, ctx, svc, pid, "Site", "plant-7-a", "Plant 7", nil)
	plantB := seedObject(t, ctx, svc, pid, "Site", "plant-7-b", "Plant 7", nil)
	setHeadEmbedding(t, ctx, db, pid, plantA, simVec768(simDims(0, 10)...))
	setHeadEmbedding(t, ctx, db, pid, plantB, simVec768(simDims(0, 10)...))

	res, err := svc.DiscoverConsolidationPairs(ctx, pid, similarDiscovery())
	require.NoError(t, err)
	require.Equal(t, 1, res.PairsProposedExact)
	require.Zero(t, res.PairsProposedSimilar, "an exact pair must not be re-proposed as band 3")

	var rows int
	require.NoError(t, db.NewRaw(`
		SELECT count(*) FROM kb.consolidation_pairs
		WHERE project_id = ? AND band = ?`, pid, graph.ConsolidationBandSimilarSameType).Scan(ctx, &rows))
	require.Zero(t, rows)

	page, err := svc.ListConsolidationPairs(ctx, pid, "", 0, "")
	require.NoError(t, err)
	require.Len(t, page.Pairs, 1)
	require.Equal(t, graph.ConsolidationBandExactSameType, page.Pairs[0].Band)
}

// TestConsolidationSimilarQueueCursorSurvivesANullScore pins the band-3 page
// boundary for a row with no score. The ORDER BY and the keyset predicate both
// COALESCE similarity to -1, so a NULL-scored last row on a full page must still
// yield a cursor; otherwise the caller reads a truncated queue as drained.
func TestConsolidationSimilarQueueCursorSurvivesANullScore(t *testing.T) {
	ctx, db, _, svc, pid := setupDeterministicMergeTest(t, "graph_consol_similar_null_cursor")

	// Three same-type pairs inserted as proposed band-3 rows with a NULL score.
	// Band 3 always writes a score today; this pins the schema-permitted case so
	// a later writer that leaves it NULL cannot silently strand the queue.
	insert := func(typ, nameA, nameB string, at time.Time) {
		t.Helper()
		a := seedObject(t, ctx, svc, pid, typ, strings.ToLower(nameA)+"-a", nameA, nil)
		b := seedObject(t, ctx, svc, pid, typ, strings.ToLower(nameB)+"-b", nameB, nil)
		lo, hi := a, b
		if lo.String() > hi.String() {
			lo, hi = hi, lo
		}
		_, err := db.NewRaw(`
			INSERT INTO kb.consolidation_pairs
				(project_id, a_canonical_id, b_canonical_id, band, similarity,
				 name_key, status, created_at, updated_at)
			VALUES (?, ?, ?, ?, NULL, ?, 'proposed', ?, ?)`,
			pid, lo, hi, graph.ConsolidationBandSimilarSameType, nameA, at, at).Exec(ctx)
		require.NoError(t, err)
	}
	base := time.Now().Add(-time.Hour).UTC()
	insert("AlphaType", "Alpha", "Alpha One", base)
	insert("BravoType", "Bravo", "Bravo One", base.Add(time.Minute))
	insert("CharlieType", "Charlie", "Charlie One", base.Add(2*time.Minute))

	first, err := svc.ListConsolidationPairs(ctx, pid, "", 2, graph.ConsolidationBandSimilarSameType)
	require.NoError(t, err)
	require.Len(t, first.Pairs, 2)
	require.NotEmpty(t, first.NextCursor,
		"a full page must yield a cursor even when its last row has no score")

	second, err := svc.ListConsolidationPairs(ctx, pid, first.NextCursor, 2, graph.ConsolidationBandSimilarSameType)
	require.NoError(t, err)
	require.Len(t, second.Pairs, 1)
	require.Empty(t, second.NextCursor)

	all := append(append([]graph.ConsolidationPairView{}, first.Pairs...), second.Pairs...)
	require.Len(t, all, 3)
	seen := make(map[uuid.UUID]bool, len(all))
	for _, p := range all {
		require.Nil(t, p.Similarity)
		require.False(t, seen[p.ID], "a NULL-scored row must not replay across a page boundary")
		seen[p.ID] = true
	}
}
